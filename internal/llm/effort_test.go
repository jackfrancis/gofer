package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// effortServer answers every model call with a plain text reply (in the shape the
// endpoint's path selects) and records each request body as a generic JSON object.
func effortServer(t *testing.T, path, reply string) (string, func() []map[string]any) {
	t.Helper()
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if path == "/responses" {
			out, _ := json.Marshal(map[string]any{"output": []any{map[string]any{
				"type": "message", "content": []any{map[string]any{"type": "output_text", "text": reply}},
			}}})
			_, _ = w.Write(out)
			return
		}
		out, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": reply}}}})
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + path, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), bodies...)
	}
}

// sentEffort is the reasoning effort a request body carries, in either API's shape,
// or "" for none; present reports whether either field is there at all.
func sentEffort(t *testing.T, b map[string]any) (effort string, present bool) {
	t.Helper()
	if v, ok := b["reasoning_effort"]; ok {
		s, _ := v.(string)
		return s, true
	}
	if v, ok := b["reasoning"]; ok {
		m, _ := v.(map[string]any)
		s, _ := m["effort"].(string)
		return s, true
	}
	return "", false
}

var testEfforts = map[string]string{worklist.EffortMedium: "medium", worklist.EffortMax: "xhigh"}

// The converser sends the effort value its model maps for the level the context
// carries, on both APIs, in every round; with no level, or a model with no mapping,
// it sends no effort field at all.
func TestConverserSendsTurnEffort(t *testing.T) {
	for _, path := range []string{"/chat/completions", "/responses"} {
		for name, tc := range map[string]struct {
			efforts map[string]string
			level   string
			want    string
		}{
			"max":                  {testEfforts, worklist.EffortMax, "xhigh"},
			"medium":               {testEfforts, worklist.EffortMedium, "medium"},
			"no level":             {testEfforts, "", ""},
			"no mapping":           {nil, worklist.EffortMax, ""},
			"level not mapped":     {map[string]string{worklist.EffortMax: "high"}, worklist.EffortMedium, ""},
			"unknown level in ctx": {testEfforts, "turbo", ""},
		} {
			t.Run(path+"/"+name, func(t *testing.T) {
				endpoint, bodies := effortServer(t, path, "an answer")
				c := NewConverser(Config{Endpoint: endpoint, Model: "m", Token: "t", Efforts: tc.efforts})
				ctx := context.Background()
				if tc.level != "" {
					ctx = worklist.WithEffort(ctx, tc.level)
				}
				if _, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "hello", nil); err != nil {
					t.Fatalf("Reply: %v", err)
				}
				got := bodies()
				if len(got) == 0 {
					t.Fatal("no model call")
				}
				for _, b := range got {
					effort, present := sentEffort(t, b)
					if tc.want == "" && present {
						t.Fatalf("sent an effort field (%q), want none: %v", effort, b)
					}
					if effort != tc.want {
						t.Fatalf("sent effort %q, want %q", effort, tc.want)
					}
					if _, temp := b["temperature"]; path == "/chat/completions" && temp == (tc.want != "") {
						t.Fatalf("temperature sent = %v with effort %q, want it only without one: %v", temp, tc.want, b)
					}
				}
			})
		}
	}
}

// The review drafter sends the effort for its context's level; the ranker, research
// and the turn reading never send one, even under a context that carries a level.
func TestOnlyTurnAnsweringModelsSendEffort(t *testing.T) {
	ctx := worklist.WithEffort(context.Background(), worklist.EffortMax)

	endpoint, bodies := effortServer(t, "/chat/completions", `{"summary":"s","comments":[]}`)
	d := NewReviewDrafter(Config{Endpoint: endpoint, Model: "m", Token: "t", Efforts: testEfforts})
	_, _ = d.DraftReview(ctx, worklist.DraftInput{Item: worklist.WorkItem{ID: "i"}})
	if got := bodies(); len(got) != 1 {
		t.Fatalf("drafter made %d calls, want 1", len(got))
	} else if effort, _ := sentEffort(t, got[0]); effort != "xhigh" {
		t.Fatalf("drafter sent effort %q, want xhigh", effort)
	}

	endpoint, bodies = effortServer(t, "/chat/completions", `{"relevance":0.5,"impact":0.5,"engagement":0.5,"urgency":0.5,"rationale":"r"}`)
	r := NewRanker(Config{Endpoint: endpoint, Model: "m", Token: "t", Efforts: testEfforts})
	_, _ = r.Propose(ctx, worklist.WorkItem{ID: "i"})
	_, _ = NewResearchRanker(Config{Endpoint: endpoint, Model: "m", Token: "t", Efforts: testEfforts}).Research(ctx, worklist.WorkItem{ID: "i"})
	_, _ = NewTurnReader(Config{Endpoint: endpoint, Model: "m", Token: "t", Efforts: testEfforts}).ReadTurn(ctx, worklist.WorkItem{ID: "i"})
	got := bodies()
	if len(got) == 0 {
		t.Fatal("no ranking, research or turn-reading call was made")
	}
	for _, b := range got {
		if effort, present := sentEffort(t, b); present {
			t.Fatalf("a ranking, research or turn-reading call sent effort %q, want none", effort)
		}
	}
}

// A chatRequest with no effort marshals with no reasoning_effort field, so a model
// that refuses the parameter never sees it, and with its temperature (even 0); one
// with an effort marshals without a temperature, which reasoning models refuse.
func TestChatRequestEffortAndTemperature(t *testing.T) {
	decode := func(r chatRequest) map[string]any {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		return b
	}
	b := decode(chatRequest{Model: "m", Temperature: 0.3})
	if _, ok := b["reasoning_effort"]; ok {
		t.Fatalf("empty effort marshalled: %v", b)
	}
	if b["temperature"] != 0.3 {
		t.Fatalf("temperature = %v, want 0.3", b["temperature"])
	}
	if b := decode(chatRequest{Model: "m"}); b["temperature"] != 0.0 {
		t.Fatalf("a zero temperature must still be sent, got %v", b)
	}
	b = decode(chatRequest{Model: "m", Temperature: 0.3, ReasoningEffort: "high", ToolChoice: "auto"})
	if _, ok := b["temperature"]; ok {
		t.Fatalf("a request with an effort sent a temperature: %v", b)
	}
	if b["reasoning_effort"] != "high" || b["model"] != "m" || b["tool_choice"] != "auto" {
		t.Fatalf("a request with an effort lost a field: %v", b)
	}
}

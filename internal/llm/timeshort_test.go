package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// shrinkReserves sets the forced-answer reserves for one test.
func shrinkReserves(t *testing.T, answer, reply time.Duration) {
	t.Helper()
	oldA, oldR := answerReserveMin, replyReserve
	answerReserveMin, replyReserve = answer, reply
	t.Cleanup(func() { answerReserveMin, replyReserve = oldA, oldR })
}

// toolHungryServer asks for a tool on every round it may, after delay, and answers
// in text once tool_choice forbids tools. It records each round's tool_choice.
func toolHungryServer(t *testing.T, delay time.Duration) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		choices []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice string `json:"tool_choice"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		choices = append(choices, req.ToolChoice)
		n := len(choices)
		mu.Unlock()
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		if req.ToolChoice == "none" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"what I found"}}]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"tool_calls": []any{map[string]any{"id": "c" + string(rune('0'+n)), "type": "function",
				"function": map[string]any{"name": "github_read_file", "arguments": `{"path":"a"}`}}},
		}}}})
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), choices...)
	}
}

// When the run's deadline would not cover another tool round and the answer, the loop
// answers from what it gathered instead of running into the deadline, which would
// post nothing; the answer says it was cut short.
func TestConverserAnswersEarlyWhenTimeRunsShort(t *testing.T) {
	shrinkReserves(t, 400*time.Millisecond, 100*time.Millisecond)
	srv, choices := toolHungryServer(t, 150*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	c := NewConverser(Config{Endpoint: srv.URL + "/chat/completions", Model: "m", Token: "t"})
	reply, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "review this", &fakeToolBox{result: "file body"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	got := choices()
	if len(got) < 2 || len(got) > maxToolIterations {
		t.Fatalf("rounds = %v, want an early forced answer before the tool ceiling", got)
	}
	if got[len(got)-1] != "none" {
		t.Fatalf("the last round was not forced to answer: %v", got)
	}
	if !strings.HasPrefix(reply, "what I found") || !strings.HasSuffix(reply, timeShortNote) {
		t.Fatalf("reply = %q, want the gathered answer marked as cut short", reply)
	}
}

// With time to spare (or no deadline), the loop runs to the tool ceiling as before.
func TestConverserUsesItsRoundsWithTimeToSpare(t *testing.T) {
	shrinkReserves(t, 10*time.Millisecond, 10*time.Millisecond)
	srv, choices := toolHungryServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := NewConverser(Config{Endpoint: srv.URL + "/chat/completions", Model: "m", Token: "t"})
	reply, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "review this", &fakeToolBox{result: "file body"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if got := choices(); len(got) != maxToolIterations+1 {
		t.Fatalf("rounds = %d, want all %d", len(got), maxToolIterations+1)
	}
	if !strings.HasSuffix(reply, partialResearchNote) {
		t.Fatalf("reply = %q, want the research-limit note", reply)
	}
}

func TestTimeRunsShort(t *testing.T) {
	shrinkReserves(t, time.Minute, 10*time.Second)
	if timeRunsShort(context.Background(), time.Hour) {
		t.Fatal("a context with no deadline ran short")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if timeRunsShort(ctx, 10*time.Second) {
		t.Fatal("2m left, a 10s slowest call: 70s needed, not short")
	}
	if !timeRunsShort(ctx, time.Minute) {
		t.Fatal("2m left, a 1m slowest call: 2m10s needed, short")
	}
}

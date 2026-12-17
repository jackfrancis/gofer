package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
		t.Fatal("2m left, a 10s slowest call: a 10s round then 70s answering, 80s needed, not short")
	}
	if !timeRunsShort(ctx, 40*time.Second) {
		t.Fatal("2m left, a 40s slowest call: a 40s round then 90s answering, 2m10s needed, short")
	}
}

// roundTripFunc is an http.RoundTripper from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Another tool round is itself a model call: the loop starts one only when the answer
// still fits whole after it. Reserving only the answer let the round eat half of its
// margin, and when calls grew slower (as a long transcript at a high effort makes
// them) the forced answer ran into the deadline and the turn posted nothing. This
// replays the kubernetes/autoscaler#10905 review at the production reserves, in
// synctest's fake time so it is exact: after round 5 the run has 7m47s left, which
// covers a 3m48s round 6 and a 5m answer only if just the answer is reserved.
func TestAnotherRoundLeavesTheWholeAnswerNeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shrinkReserves(t, 90*time.Second, 30*time.Second)
		// The slowest call is 2m27s by round 5, and each later call is slower still.
		delays := []time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second,
			147 * time.Second, 146 * time.Second, 228 * time.Second}
		const answerTakes = 5 * time.Minute
		var rounds []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				ToolChoice string `json:"tool_choice"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			rounds = append(rounds, req.ToolChoice)
			n := len(rounds)
			delay, body := answerTakes, `{"choices":[{"message":{"content":"what I found"}}]}`
			if req.ToolChoice != "none" {
				if n > len(delays) {
					t.Errorf("round %d asked for tools; the test models only %d tool rounds", n, len(delays))
					n = len(delays)
				}
				delay = delays[n-1]
				b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
					"tool_calls": []any{map[string]any{"id": fmt.Sprintf("c%d", n), "type": "function",
						"function": map[string]any{"name": "github_read_file", "arguments": `{"path":"a"}`}}},
				}}}})
				body = string(b)
			}
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})

		// Rounds 0-5 take 333s, so a 800s run has 7m47s left after round 5.
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Second)
		defer cancel()
		c := NewConverser(Config{Endpoint: "http://model.test/chat/completions", Model: "m", Token: "t",
			Client: &http.Client{Transport: rt}})
		reply, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "review this", &fakeToolBox{result: "file body"})
		if err != nil {
			t.Fatalf("Reply: %v (another round left too little time to answer); rounds = %v", err, rounds)
		}
		if !strings.HasPrefix(reply, "what I found") || !strings.HasSuffix(reply, timeShortNote) {
			t.Fatalf("reply = %q, want the gathered answer marked as cut short", reply)
		}
		want := []string{"auto", "auto", "auto", "auto", "auto", "auto", "none"}
		if strings.Join(rounds, ",") != strings.Join(want, ",") {
			t.Fatalf("rounds = %v, want %v: six tool rounds, then the answer instead of round 6", rounds, want)
		}
	})
}

// slowToolBox's tool runs until its context ends, as a CI search can, and records
// each call it ran.
type slowToolBox struct {
	mu  sync.Mutex
	ran []string
}

func (s *slowToolBox) Definitions() []worklist.ToolDef { return (&fakeToolBox{}).Definitions() }

func (s *slowToolBox) Invoke(ctx context.Context, name string, _ json.RawMessage) (string, error) {
	s.mu.Lock()
	s.ran = append(s.ran, name)
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(30 * time.Second):
		return "too late", nil
	}
}

// A slow tool cannot spend the time the answer needs: tool calls run under a deadline
// that leaves the answer reserve, the round's remaining calls are skipped once it
// passes (each still answered, as the API requires), and the next round answers.
func TestSlowToolLeavesTimeToAnswer(t *testing.T) {
	shrinkReserves(t, 400*time.Millisecond, 100*time.Millisecond)
	var (
		mu     sync.Mutex
		rounds []string
		gotIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice string `json:"tool_choice"`
			Messages   []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
				Content    string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		rounds = append(rounds, req.ToolChoice)
		for _, m := range req.Messages {
			if m.Role == "tool" {
				gotIDs = append(gotIDs, m.ToolCallID+": "+m.Content)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if req.ToolChoice == "none" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"what I found"}}]}`))
			return
		}
		call := func(id string) map[string]any {
			return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "github_read_file", "arguments": `{"path":"a"}`}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
			"tool_calls": []any{call("c1"), call("c2")},
		}}}})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	tools := &slowToolBox{}
	c := NewConverser(Config{Endpoint: srv.URL + "/chat/completions", Model: "m", Token: "t"})
	reply, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "review this", tools)
	if err != nil {
		t.Fatalf("Reply: %v (the slow tool spent the answer's time)", err)
	}
	if !strings.HasPrefix(reply, "what I found") || !strings.HasSuffix(reply, timeShortNote) {
		t.Fatalf("reply = %q, want the gathered answer marked as cut short", reply)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(rounds) != 2 || rounds[1] != "none" {
		t.Fatalf("rounds = %v, want a tool round then a forced answer", rounds)
	}
	if len(tools.ran) != 1 {
		t.Fatalf("ran %d tool calls, want only the first (the second skipped)", len(tools.ran))
	}
	if len(gotIDs) != 2 || !strings.HasPrefix(gotIDs[0], "c1: tool error") || !strings.HasPrefix(gotIDs[1], "c2: "+toolSkippedResult) {
		t.Fatalf("tool results = %q, want c1's deadline error and c2 skipped", gotIDs)
	}
}

// ctxToolBox records the context its tool ran under.
type ctxToolBox struct {
	reserved bool
	deadline time.Time
	has      bool
}

func (c *ctxToolBox) Definitions() []worklist.ToolDef { return (&fakeToolBox{}).Definitions() }

func (c *ctxToolBox) Invoke(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
	c.reserved = worklist.AnswerReserved(ctx)
	c.deadline, c.has = ctx.Deadline()
	return "file body", nil
}

// Tools run under the reserved deadline and are told so (worklist.AnswerReserved),
// so a tool with a reserve of its own does not count the answer's time twice. With no
// run deadline they are neither bounded nor marked.
func TestToolsRunUnderTheMarkedToolDeadline(t *testing.T) {
	shrinkReserves(t, 10*time.Second, 5*time.Second)
	srv, _ := toolHungryServer(t, 0)
	c := NewConverser(Config{Endpoint: srv.URL + "/chat/completions", Model: "m", Token: "t"})

	runEnd := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), runEnd)
	defer cancel()
	tools := &ctxToolBox{}
	if _, err := c.Reply(ctx, worklist.WorkItem{ID: "i"}, "", "", nil, "q", tools); err != nil {
		t.Fatal(err)
	}
	if !tools.reserved || !tools.has {
		t.Fatalf("tool context: reserved=%v deadline=%v, want both", tools.reserved, tools.has)
	}
	if want := runEnd.Add(-15 * time.Second); tools.deadline.After(want.Add(time.Second)) || tools.deadline.Before(want.Add(-time.Second)) {
		t.Fatalf("tool deadline %v, want the run's less the 15s answer need (%v)", tools.deadline, want)
	}

	tools = &ctxToolBox{}
	if _, err := c.Reply(context.Background(), worklist.WorkItem{ID: "i"}, "", "", nil, "q", tools); err != nil {
		t.Fatal(err)
	}
	if tools.reserved || tools.has {
		t.Fatalf("with no run deadline: reserved=%v deadline=%v, want neither", tools.reserved, tools.has)
	}
}

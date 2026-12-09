package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The ranker's client (wrapped by NewRanker via httpretry) retries a 429 rate
// limit instead of failing the run: the endpoint 429s once, then returns a valid
// score, and Propose succeeds. This is the fix for a "Review all PRs" burst that
// otherwise leaves rate-limited items stalled.
func TestRankerRetriesRateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests) // first attempt: rate limited
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"relevance\":0.5,\"impact\":0.5,\"engagement\":0.5,\"urgency\":0.5,\"confidence\":1,\"rationale\":\"ok\"}"}}]}`))
	}))
	defer srv.Close()

	r := NewRanker(Config{Endpoint: srv.URL, Model: "m", Token: "t"})
	prop, err := r.Propose(context.Background(), worklist.WorkItem{ID: "x"})
	if err != nil {
		t.Fatalf("Propose should recover after a 429 retry, got: %v", err)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected a retry (>=2 calls), got %d", calls.Load())
	}
	if prop.Relevance != 0.5 || prop.Confidence != 1 {
		t.Fatalf("unexpected proposal after retry: %+v", prop)
	}
}

// The default model clients carry no client timeout, and a caller-supplied client
// is honored as-is. A client timeout is the regression this guards: it is a fixed
// cap whatever the run has left, so a slow call (a draft of a large diff at max
// effort) ended at five minutes with ten of the run's fifteen left, and the run
// posted nothing. Each call is bounded by its context instead (callContext).
func TestModelClientTimeout(t *testing.T) {
	if defaultModelTimeout < 2*time.Minute {
		t.Fatalf("defaultModelTimeout = %v; a tool-calling reasoning turn needs minutes", defaultModelTimeout)
	}
	cfg := Config{Endpoint: "https://example.invalid/chat/completions", Model: "m", Token: "t"}
	for name, c := range map[string]*http.Client{
		"ranker":         NewRanker(cfg).client,
		"converser":      NewConverser(cfg).client,
		"researchRanker": NewResearchRanker(cfg).client,
		"turnReader":     NewTurnReader(cfg).client,
		"reviewDrafter":  NewReviewDrafter(cfg).client,
	} {
		if c.Timeout != 0 {
			t.Errorf("%s default client timeout = %v, want none (the call's context bounds it)", name, c.Timeout)
		}
	}

	own := &http.Client{Timeout: 7 * time.Second}
	if got := modelClient(Config{Client: own}).Timeout; got != 7*time.Second {
		t.Fatalf("a caller-supplied client's timeout = %v, want 7s", got)
	}
}

// callContext gives a call under a deadline until replyReserve before it, however
// far off that is, and a call with no deadline defaultModelTimeout.
func TestCallContext(t *testing.T) {
	runEnd := time.Now().Add(15 * time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), runEnd)
	defer cancel()
	cctx, ccancel := callContext(ctx)
	defer ccancel()
	if got, _ := cctx.Deadline(); !got.Equal(runEnd.Add(-replyReserve)) {
		t.Fatalf("call deadline = %v, want the run's less replyReserve (%v)", got, runEnd.Add(-replyReserve))
	}

	before := time.Now()
	nctx, ncancel := callContext(context.Background())
	defer ncancel()
	got, ok := nctx.Deadline()
	if !ok || got.Before(before.Add(defaultModelTimeout)) || got.After(time.Now().Add(defaultModelTimeout)) {
		t.Fatalf("call deadline with no run deadline = %v (set %v), want defaultModelTimeout from now", got, ok)
	}
}

// A model call that never answers ends replyReserve before the run's deadline, not
// at it, so the run is left time to fail cleanly (or post what it has).
func TestChatEndsBeforeRunDeadline(t *testing.T) {
	shrinkReserves(t, 0, time.Second)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select { // never answers
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	defer srv.Close()
	defer close(stop) // before Close, which waits for the handler

	runEnd := time.Now().Add(1500 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), runEnd)
	defer cancel()
	d := NewReviewDrafter(Config{Endpoint: srv.URL, Model: "m", Token: "t"})
	if _, err := d.DraftReview(ctx, worklist.DraftInput{Item: worklist.WorkItem{ID: "x"}}); err == nil {
		t.Fatal("DraftReview succeeded against a model that never answered")
	}
	if left := time.Until(runEnd); left < 700*time.Millisecond {
		t.Fatalf("the call ended %v before the run's deadline, want about replyReserve (1s)", left)
	}
}

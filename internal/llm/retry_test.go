package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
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

// callContext reserves the time to post a result once, against the run's own
// deadline: a call directly under the run gets until replyReserve before it, however
// far off that is; a stage that already ends earlier (the turn reading keeps 45s
// back) keeps its own deadline rather than losing replyReserve again, which with 60s
// left would put the call's deadline in the past. Outside a run a caller's deadline
// stands as it is, and a call with no deadline gets defaultModelTimeout.
func TestCallContext(t *testing.T) {
	deadlineOf := func(t *testing.T, ctx context.Context) time.Time {
		t.Helper()
		cctx, cancel := callContext(ctx)
		defer cancel()
		d, ok := cctx.Deadline()
		if !ok {
			t.Fatal("the call has no deadline")
		}
		return d
	}

	runEnd := time.Now().Add(15 * time.Minute)
	run, cancel := context.WithDeadline(context.Background(), runEnd)
	defer cancel()
	run = worklist.WithRunDeadline(run)
	if got := deadlineOf(t, worklist.WithEffort(run, worklist.EffortMax)); !got.Equal(runEnd.Add(-replyReserve)) {
		t.Fatalf("call deadline = %v, want the run's less replyReserve (%v)", got, runEnd.Add(-replyReserve))
	}

	shortEnd := time.Now().Add(60 * time.Second)
	short, cancel2 := context.WithDeadline(context.Background(), shortEnd)
	defer cancel2()
	short = worklist.WithRunDeadline(short)
	stage, cancel3 := context.WithDeadline(short, shortEnd.Add(-45*time.Second)) // turnReadReserve
	defer cancel3()
	if got := deadlineOf(t, stage); !got.Equal(shortEnd.Add(-45 * time.Second)) {
		t.Fatalf("a stage call's deadline = %v, want the stage's own (%v), reserved once", got, shortEnd.Add(-45*time.Second))
	}

	plainEnd := time.Now().Add(time.Minute)
	plain, cancel4 := context.WithDeadline(context.Background(), plainEnd)
	defer cancel4()
	if got := deadlineOf(t, plain); !got.Equal(plainEnd) {
		t.Fatalf("outside a run the call's deadline = %v, want the caller's (%v)", got, plainEnd)
	}

	before := time.Now()
	if got := deadlineOf(t, context.Background()); got.Before(before.Add(defaultModelTimeout)) || got.After(time.Now().Add(defaultModelTimeout)) {
		t.Fatalf("call deadline with no deadline at all = %v, want defaultModelTimeout from now", got)
	}
}

// deadlineRecorder records the deadline each model request carried as it left.
type deadlineRecorder struct {
	mu   sync.Mutex
	seen []time.Time
}

func (d *deadlineRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	if dl, ok := r.Context().Deadline(); ok {
		d.mu.Lock()
		d.seen = append(d.seen, dl)
		d.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A model call that never answers, on either API shape (the draft that failed was on
// /responses), reaches the server with the run's deadline less replyReserve and ends
// then, not at the run's deadline, so the run is left time to fail cleanly or post.
func TestChatEndsBeforeRunDeadline(t *testing.T) {
	shrinkReserves(t, 0, time.Second)
	for _, path := range []string{"/chat/completions", "/responses"} {
		t.Run(path, func(t *testing.T) {
			var reached atomic.Int32
			stop := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					reached.Add(1)
				}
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
			ctx = worklist.WithRunDeadline(ctx)
			rec := &deadlineRecorder{}
			d := NewReviewDrafter(Config{Endpoint: srv.URL + path, Model: "m", Token: "t", Client: &http.Client{Transport: rec}})
			if _, err := d.DraftReview(ctx, worklist.DraftInput{Item: worklist.WorkItem{ID: "x"}}); err == nil {
				t.Fatal("DraftReview succeeded against a model that never answered")
			}
			left := time.Until(runEnd)
			if reached.Load() != 1 {
				t.Fatalf("the model was asked %d times at %s, want once", reached.Load(), path)
			}
			rec.mu.Lock()
			seen := rec.seen
			rec.mu.Unlock()
			if len(seen) != 1 || !seen[0].Equal(runEnd.Add(-replyReserve)) {
				t.Fatalf("the request carried deadlines %v, want the run's less replyReserve (%v)", seen, runEnd.Add(-replyReserve))
			}
			if left < 700*time.Millisecond {
				t.Fatalf("the call ended %v before the run's deadline, want about replyReserve (1s)", left)
			}
		})
	}
}

// The turn reading keeps its own write-back reserve: with less time left than that
// reserve plus replyReserve, the reader still asks the model and reads the turn,
// since the stage's deadline already leaves the run its time to post.
func TestTurnReadingReservedOnce(t *testing.T) {
	shrinkReserves(t, 0, time.Second)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"outcome\":\"my_turn\"}"}}]}`))
	}))
	defer srv.Close()

	runEnd := time.Now().Add(2 * time.Second)
	run, cancel := context.WithDeadline(context.Background(), runEnd)
	defer cancel()
	run = worklist.WithRunDeadline(run)
	stage, cancel2 := context.WithDeadline(run, runEnd.Add(-1200*time.Millisecond)) // 0.8s left, under replyReserve
	defer cancel2()
	got, err := NewTurnReader(Config{Endpoint: srv.URL, Model: "m", Token: "t"}).ReadTurn(stage, turnItem("can you rebase?"))
	if err != nil {
		t.Fatalf("ReadTurn with the stage's time left: %v", err)
	}
	if asked.Load() != 1 || got.Outcome != worklist.TurnMine {
		t.Fatalf("asked %d times, reading %+v; want one request and a my_turn reading", asked.Load(), got)
	}
}

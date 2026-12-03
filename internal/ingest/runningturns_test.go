package ingest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// statusDispatcher accepts every run under a fresh id (none when noID is set) and
// reports each run's phase from phases, or statusErr for every read.
type statusDispatcher struct {
	mu        sync.Mutex
	n         int
	noID      bool
	phases    map[string]string
	statusErr error
	reads     int
}

func (d *statusDispatcher) Submit(context.Context, RunSpec) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.noID {
		return "", nil
	}
	d.n++
	return fmt.Sprintf("run-%d", d.n), nil
}

func (d *statusDispatcher) Status(_ context.Context, id string) (RunStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	if d.statusErr != nil {
		return RunStatus{}, d.statusErr
	}
	return RunStatus{Phase: d.phases[id]}, nil
}

func (d *statusDispatcher) set(id, phase string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.phases[id] = phase
}

// all accepts every run, as a caller asking about all of them would.
func all(worklist.TurnRef) bool { return true }

// turns lists the turn of each ref, for comparing results.
func turns(refs []worklist.TurnRef) map[string]string {
	out := map[string]string{}
	for _, r := range refs {
		out[r.Turn] = r.Item
	}
	return out
}

// RunningTurns names the owner's runs still answering a turn, as the backend reports
// them: a slow run past the thread's heuristic window is still waited for, while one
// that ended (failed or succeeded) is not, and is not asked about again. Another
// owner's runs never count, and a run the probe filter refuses is not asked about
// but reported from what gofer already knows.
func TestRunningTurnsFollowsTheBackend(t *testing.T) {
	ctx := context.Background()
	d := &statusDispatcher{phases: map[string]string{}}
	ig := New(d, "", "", nil, "", "")
	for _, ref := range []struct {
		owner string
		ref   worklist.TurnRef
	}{
		{"github:1", worklist.TurnRef{Item: "item-a", Turn: "t1"}}, // run-1
		{"github:1", worklist.TurnRef{Item: "item-a", Turn: "t2"}}, // run-2
		{"github:1", worklist.TurnRef{Item: "item-b", Turn: "t3"}}, // run-3
		{"github:2", worklist.TurnRef{Item: "item-a", Turn: "t4"}}, // run-4
	} {
		if err := ig.Converse(ctx, ref.owner, ref.ref, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"run-1", "run-2", "run-3"} {
		d.set(id, "Running")
	}
	got := turns(ig.RunningTurns(ctx, "github:1", all))
	if len(got) != 3 || got["t1"] != "item-a" || got["t2"] != "item-a" || got["t3"] != "item-b" {
		t.Fatalf("running turns of github:1 = %v, want t1, t2 (item-a) and t3 (item-b)", got)
	}
	// A run the probe filter leaves out is not asked about, and is reported from what
	// gofer already knows: run-2 ended unobserved, so it still counts.
	d.set("run-2", "Failed")
	reads := d.reads
	onlyB := func(r worklist.TurnRef) bool { return r.Item == "item-b" }
	if got := turns(ig.RunningTurns(ctx, "github:1", onlyB)); len(got) != 3 || d.reads != reads+1 {
		t.Fatalf("probing item-b only = %v after %d status reads, want all three after one", got, d.reads-reads)
	}

	d.set("run-1", "Succeeded")
	d.set("run-2", "Failed")
	if got := turns(ig.RunningTurns(ctx, "github:1", all)); len(got) != 1 || got["t3"] != "item-b" {
		t.Fatalf("runs the backend reports ended still count as running: %v", got)
	}
	reads = d.reads
	if got := turns(ig.RunningTurns(ctx, "github:1", all)); len(got) != 1 || d.reads != reads+1 {
		t.Fatalf("ended runs were probed again (%d reads for one live run) or counted: %v", d.reads-reads, got)
	}
}

// LocalRunningTurns answers from what gofer already knows, with no backend call: a
// run not yet seen to end counts, one a probe saw end does not.
func TestLocalRunningTurnsAsksNothing(t *testing.T) {
	ctx := context.Background()
	d := &statusDispatcher{phases: map[string]string{}}
	ig := New(d, "", "", nil, "", "")
	for _, turn := range []string{"t1", "t2"} {
		if err := ig.Converse(ctx, "github:1", worklist.TurnRef{Item: "item-a", Turn: turn}, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	d.set("run-1", "Failed") // not yet observed
	if got := turns(ig.LocalRunningTurns("github:1")); len(got) != 2 || d.reads != 0 {
		t.Fatalf("local running turns = %v after %d status reads, want t1 and t2 and none", got, d.reads)
	}
	ig.RunningTurns(ctx, "github:1", all) // observes run-1's failure
	if got := turns(ig.LocalRunningTurns("github:1")); len(got) != 1 || got["t2"] != "item-a" {
		t.Fatalf("a run seen failed still counts locally: %v", got)
	}
}

// A failed status read counts the run as still running, until its deadline: the
// thread keeps waiting rather than offering a retry while the run may still answer.
// Past the deadline it no longer counts, and the backend is not asked.
func TestRunningTurnsUnknownStatusUntilTheDeadline(t *testing.T) {
	ctx := context.Background()
	d := &statusDispatcher{phases: map[string]string{}, statusErr: errors.New("status unavailable")}
	ig := New(d, "", "", nil, "", "")
	ref := worklist.TurnRef{Item: "item-a", Turn: "t1"}
	if err := ig.Converse(ctx, "github:1", ref, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := turns(ig.RunningTurns(ctx, "github:1", all)); got["t1"] != "item-a" {
		t.Fatalf("a run whose status could not be read is not counted: %v", got)
	}

	key := runKey{owner: "github:1", task: taskConverse, item: "item-a", turn: "t1"}
	ig.mu.Lock()
	ig.runs[key].at = time.Now().Add(-converseDeadline - time.Second)
	ig.mu.Unlock()
	reads := d.reads
	if got := ig.RunningTurns(ctx, "github:1", all); len(got) != 0 {
		t.Fatalf("a run past its deadline still counts: %v", got)
	}
	if got := ig.LocalRunningTurns("github:1"); len(got) != 0 {
		t.Fatalf("a run past its deadline still counts locally: %v", got)
	}
	if d.reads != reads {
		t.Fatalf("a run past its deadline was probed")
	}
}

// A backend that gives no run id (NoopDispatcher) has nothing to wait for, and an
// owner gofer dispatched nothing for has no running turn: the caller's heuristic
// covers both.
func TestRunningTurnsNothingToProbe(t *testing.T) {
	ctx := context.Background()
	d := &statusDispatcher{phases: map[string]string{}, noID: true}
	ig := New(d, "", "", nil, "", "")
	if got := ig.RunningTurns(ctx, "github:1", all); got != nil {
		t.Fatalf("no run dispatched, yet running turns %v", got)
	}
	if err := ig.Converse(ctx, "github:1", worklist.TurnRef{Item: "item-a", Turn: "t1"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := ig.RunningTurns(ctx, "github:1", all); len(got) != 0 {
		t.Fatalf("a run with no id to probe counts as running: %v", got)
	}
	if got := ig.LocalRunningTurns("github:1"); len(got) != 0 {
		t.Fatalf("a run with no id to probe counts as running locally: %v", got)
	}
}

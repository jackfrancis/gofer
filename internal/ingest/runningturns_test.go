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

// RunningTurns names the turns of one item a converse run is still answering, as
// the backend reports them: a slow run past the thread's heuristic window is still
// waited for, while one that ended (failed or succeeded) is not. Another item's runs
// and another owner's never count.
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
	d.set("run-1", "Running")
	d.set("run-2", "Running")
	got := ig.RunningTurns(ctx, "github:1", "item-a")
	if len(got) != 2 || !got["t1"] || !got["t2"] {
		t.Fatalf("running turns of item-a = %v, want t1 and t2 only", got)
	}

	d.set("run-1", "Succeeded")
	d.set("run-2", "Failed")
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); len(got) != 0 {
		t.Fatalf("runs the backend reports ended still count as running: %v", got)
	}
	reads := d.reads
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); len(got) != 0 || d.reads != reads {
		t.Fatalf("an ended run was probed again (%d reads, then %d) or counted: %v", reads, d.reads, got)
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
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); !got["t1"] {
		t.Fatalf("a run whose status could not be read is not counted: %v", got)
	}

	key := runKey{owner: "github:1", task: taskConverse, item: "item-a", turn: "t1"}
	ig.mu.Lock()
	ig.runs[key].at = time.Now().Add(-converseDeadline - time.Second)
	ig.mu.Unlock()
	reads := d.reads
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); len(got) != 0 {
		t.Fatalf("a run past its deadline still counts: %v", got)
	}
	if d.reads != reads {
		t.Fatalf("a run past its deadline was probed")
	}
}

// A backend that gives no run id (NoopDispatcher) has nothing to wait for, and a
// turn gofer dispatched nothing for is not running: the caller's heuristic covers
// both.
func TestRunningTurnsNothingToProbe(t *testing.T) {
	ctx := context.Background()
	d := &statusDispatcher{phases: map[string]string{}, noID: true}
	ig := New(d, "", "", nil, "", "")
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); got != nil {
		t.Fatalf("no run dispatched, yet running turns %v", got)
	}
	if err := ig.Converse(ctx, "github:1", worklist.TurnRef{Item: "item-a", Turn: "t1"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := ig.RunningTurns(ctx, "github:1", "item-a"); len(got) != 0 {
		t.Fatalf("a run with no id to probe counts as running: %v", got)
	}
}

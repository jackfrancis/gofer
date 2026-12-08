package ingest

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// LastRefresh reports when the latest successful whole refresh started, and, for an
// item refreshed alone since, when its own did; a failed run counts for nothing, a
// later whole refresh supersedes the item's own time, and all of it survives a
// restart through the ledger.
func TestLastRefresh(t *testing.T) {
	ctx := context.Background()
	d := &gateDispatcher{phase: "Running"}
	l := newMemLedger()
	ig := restart(t, d, l)
	const owner = "github:1"
	if whole, items := ig.LastRefresh(owner); !whole.IsZero() || items != nil {
		t.Fatalf("no refresh yet: %v %v", whole, items)
	}

	// A failed whole refresh is not a refresh that happened.
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	d.set("Failed")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if whole, _ := ig.LastRefresh(owner); !whole.IsZero() {
		t.Fatalf("a failed run counted: %v", whole)
	}

	// A successful one counts from when the backend accepted it.
	d.set("Running")
	before := time.Now()
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	if whole, _ := ig.LastRefresh(owner); !whole.IsZero() {
		t.Fatal("a run in flight counted")
	}
	d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	whole, items := ig.LastRefresh(owner)
	if whole.Before(before) || whole.After(after) || items != nil {
		t.Fatalf("after a whole refresh: %v %v, want a time in [%v, %v]", whole, items, before, after)
	}

	// An item refresh records the item alone.
	d.set("Running")
	if err := ig.RefreshItem(ctx, owner, "github:o/r#7"); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	w2, items := ig.LastRefresh(owner)
	if !w2.Equal(whole) || len(items) != 1 || !items["github:o/r#7"].After(whole) {
		t.Fatalf("after an item refresh: %v %v", w2, items)
	}
	items["github:o/r#7"] = time.Time{} // the caller's copy
	if _, again := ig.LastRefresh(owner); again["github:o/r#7"].IsZero() {
		t.Fatal("LastRefresh returned the Ingestor's own map")
	}

	// It survives a restart.
	ig = restart(t, d, l)
	if w3, items := ig.LastRefresh(owner); !w3.Equal(whole) || len(items) != 1 || items["github:o/r#7"].IsZero() {
		t.Fatalf("after a restart: %v %v", w3, items)
	}

	// A later whole refresh covers the item: its own entry goes.
	d.set("Running")
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	w4, items := ig.LastRefresh(owner)
	if !w4.After(whole) || items != nil {
		t.Fatalf("after a second whole refresh: %v %v", w4, items)
	}
	if rec := l.get(owner); !rec.Refreshed.Equal(w4) || len(rec.ItemsRefreshed) != 0 {
		t.Fatalf("ledger = %+v", rec)
	}
}

// The item times kept are bounded: past maxItemRefreshTimes the oldest go, and a
// stored record's are read back the same way, dropping any the whole refresh covers.
func TestItemRefreshTimesBounded(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stored := map[string]time.Time{"covered": base.Add(-time.Hour), "": base.Add(time.Hour)}
	for n := range maxItemRefreshTimes + 5 {
		stored[fmt.Sprintf("item-%04d", n)] = base.Add(time.Duration(n+1) * time.Second)
	}
	got := keptItemTimes(stored, base)
	if len(got) != maxItemRefreshTimes {
		t.Fatalf("kept %d, want %d", len(got), maxItemRefreshTimes)
	}
	for _, gone := range []string{"covered", "", "item-0000", "item-0004"} {
		if _, ok := got[gone]; ok {
			t.Errorf("kept %q", gone)
		}
	}
	if _, ok := got[fmt.Sprintf("item-%04d", maxItemRefreshTimes+4)]; !ok {
		t.Error("dropped the newest")
	}
}

// slowAck is a backend that runs the workload as soon as Submit arrives but whose
// acceptance reaches gofer only after a delay: entered records when the run started.
type slowAck struct {
	*gateDispatcher
	entered time.Time
}

func (d *slowAck) Submit(ctx context.Context, spec RunSpec) (string, error) {
	d.entered = time.Now()
	time.Sleep(30 * time.Millisecond)
	return d.gateDispatcher.Submit(ctx, spec)
}

// A run's time is never later than the backend could have started reading GitHub:
// it is taken before dispatch, not when the acceptance arrived.
func TestLastRefreshTimedBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	d := &slowAck{gateDispatcher: &gateDispatcher{phase: "Running"}}
	ig := New(d, "", "", nil, "", "")
	if err := ig.Refresh(ctx, "github:1"); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, "github:1"); err != nil {
		t.Fatal(err)
	}
	if whole, _ := ig.LastRefresh("github:1"); whole.IsZero() || whole.After(d.entered) {
		t.Fatalf("recorded %v, after the backend got the run at %v", whole, d.entered)
	}
}

// An item refresh in flight across a restart keeps its scope: its success records the
// item alone, leaving the whole refresh's time and other items' times as they were. A
// record that kept no scope (written before it was) records nothing, never a whole
// refresh.
func TestLastRefreshScopeSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &gateDispatcher{phase: "Running"}
	l := newMemLedger()
	ig := restart(t, d, l)
	for _, step := range []func() error{
		func() error { return ig.Refresh(ctx, owner) },
		func() error { return ig.RefreshItem(ctx, owner, "github:o/r#1") },
	} {
		d.set("Running")
		if err := step(); err != nil {
			t.Fatal(err)
		}
		d.set("Succeeded")
		if _, _, err := ig.RefreshState(ctx, owner); err != nil {
			t.Fatal(err)
		}
	}
	whole, items := ig.LastRefresh(owner)
	d.set("Running")
	if err := ig.RefreshItem(ctx, owner, "github:o/r#2"); err != nil {
		t.Fatal(err)
	}
	if rec := l.get(owner); !rec.RunScopeKnown || len(rec.RunItems) != 1 || rec.RunStarted.IsZero() {
		t.Fatalf("the ledger lost the run's scope: %+v", rec)
	}

	ig = restart(t, d, l)
	if got := ig.LocalItemRefresh(owner); len(got) != 1 || got[0] != "github:o/r#2" {
		t.Fatalf("restored run refreshes %v, want its item", got)
	}
	d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	w2, items2 := ig.LastRefresh(owner)
	if !w2.Equal(whole) || !items2["github:o/r#1"].Equal(items["github:o/r#1"]) || !items2["github:o/r#2"].After(whole) {
		t.Fatalf("after the restored item run: whole %v (was %v), items %v", w2, whole, items2)
	}

	// A record from before scopes were kept.
	l2 := newMemLedger()
	_ = l2.PutIngestRun(ctx, owner, IngestRecord{Gen: 1, RunGen: 1, RunID: "run-9", RunAt: time.Now(), Refreshed: whole})
	ig = restart(t, d, l2)
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if w3, items3 := ig.LastRefresh(owner); !w3.Equal(whole) || items3 != nil {
		t.Fatalf("a run of unknown scope was recorded: %v %v", w3, items3)
	}
}

// A run that succeeded while nobody watched (no page polling, the next scheduled tick
// past its deadline) still counts: the tick asks the backend how it went before
// replacing it, in process and after a restart.
func TestLastRefreshRecordsAnUnwatchedSuccess(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &gateDispatcher{phase: "Running"}
	l := newMemLedger()
	ig := restart(t, d, l)
	expire := func() {
		ig.mu.Lock()
		ig.runs[ingestKey(owner)].at = time.Now().Add(-2 * retryAfter)
		ig.mu.Unlock()
	}
	if ok, err := ig.ScheduledRefresh(ctx, owner); err != nil || !ok {
		t.Fatalf("tick 1: %v %v", ok, err)
	}
	d.set("Succeeded")
	expire()
	d.set("Succeeded")
	if ok, err := ig.ScheduledRefresh(ctx, owner); err != nil || !ok {
		t.Fatalf("tick 2: %v %v", ok, err)
	}
	first, _ := ig.LastRefresh(owner)
	if first.IsZero() {
		t.Fatal("the first tick's unwatched success was not recorded")
	}

	// The second run succeeds and passes its deadline across a restart.
	expire()
	_ = ig.persist(owner)
	ig = restart(t, d, l)
	if _, active := ig.LocalRefreshState(owner); active {
		t.Fatal("an expired run counts as in flight after a restart")
	}
	if ok, err := ig.ScheduledRefresh(ctx, owner); err != nil || !ok {
		t.Fatalf("tick 3: %v %v", ok, err)
	}
	if second, _ := ig.LastRefresh(owner); !second.After(first) {
		t.Fatalf("the run expired across the restart was not recorded: %v, first %v", second, first)
	}

	// A failed final read still replaces the run, recording nothing.
	d.set("Running")
	expire()
	before, _ := ig.LastRefresh(owner)
	d.mu.Lock()
	d.phase = "Unknown"
	d.mu.Unlock()
	if ok, err := ig.ScheduledRefresh(ctx, owner); err != nil || !ok {
		t.Fatalf("tick 4: %v %v", ok, err)
	}
	if after, _ := ig.LastRefresh(owner); !after.Equal(before) {
		t.Fatal("a run of unknown outcome was recorded")
	}
}

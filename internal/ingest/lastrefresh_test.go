package ingest

import (
	"context"
	"errors"
	"fmt"
	"sync"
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

// blockedStatus is a backend whose status reads wait for gate, whatever their
// context says, and are counted.
type blockedStatus struct {
	*gateDispatcher
	smu   sync.Mutex
	reads int
	gate  chan struct{}
}

func (d *blockedStatus) Status(ctx context.Context, id string) (RunStatus, error) {
	d.smu.Lock()
	d.reads++
	g := d.gate
	d.smu.Unlock()
	if g != nil {
		<-g
	}
	return d.gateDispatcher.Status(ctx, id)
}

func (d *blockedStatus) count() int {
	d.smu.Lock()
	defer d.smu.Unlock()
	return d.reads
}

// expireRun puts owner's ingest run past its deadline, as if nobody had watched it.
func expireRun(ig *Ingestor, owner string) {
	ig.mu.Lock()
	ig.runs[ingestKey(owner)].at = time.Now().Add(-2 * retryAfter)
	ig.mu.Unlock()
}

// A run that succeeded while the radar was closed, and passed its deadline, counts
// once the owner comes back: the render starts the backend lookup without waiting on
// it, and the status poll waits on it (bounded) and then reports the success, never
// the run as in flight. With no schedule, nothing else would ever ask.
func TestStatusPollRecordsAnUnwatchedSuccess(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &blockedStatus{gateDispatcher: &gateDispatcher{phase: "Running"}}
	ig := New(d, "", "", nil, "", "")
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	expireRun(ig, owner)
	d.smu.Lock()
	d.gate = make(chan struct{})
	d.smu.Unlock()

	start := time.Now()
	done, active := ig.LocalRefreshState(owner) // the render
	if active || done != 1 {
		t.Fatalf("render: done %d active %v", done, active)
	}
	if time.Since(start) > time.Second {
		t.Fatal("the render waited on the backend")
	}
	if whole, _ := ig.LastRefresh(owner); !whole.IsZero() {
		t.Fatal("recorded before the backend answered")
	}
	if !ig.LastRefreshSettling(owner) {
		t.Fatal("not settling while the backend is asked")
	}
	for wait := time.Now().Add(5 * time.Second); d.count() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("the render did not start the lookup")
		}
	}
	close(d.gate)
	if _, active, err := ig.RefreshState(ctx, owner); err != nil || active {
		t.Fatalf("poll: active %v err %v", active, err)
	}
	if whole, _ := ig.LastRefresh(owner); whole.IsZero() {
		t.Fatal("the poll did not record the unwatched success")
	}
	if ig.LastRefreshSettling(owner) {
		t.Fatal("still settling once the outcome was learned")
	}
	if n := d.count(); n != 1 {
		t.Fatalf("%d status reads, want the render's one, shared by the poll", n)
	}
	// Learned, the outcome is never asked again.
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if n := d.count(); n != 1 {
		t.Fatalf("%d status reads after the outcome was known", n)
	}
}

// One run has at most one final lookup outstanding, whoever asks: a backend that
// ignores cancellation, and replacements the backend refuses (each restoring the
// expired run), leave one status read for it, which still records the success when
// it comes.
func TestFinalLookupSharedAcrossRetries(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &blockedStatus{gateDispatcher: &gateDispatcher{phase: "Running"}}
	ig := New(d, "", "", nil, "", "")
	ig.finalProbeWait = 20 * time.Millisecond
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	expireRun(ig, owner)
	d.smu.Lock()
	d.gate = make(chan struct{})
	d.smu.Unlock()
	for n := range 3 {
		d.mu.Lock()
		d.failNext = true
		d.mu.Unlock()
		if err := ig.Refresh(ctx, owner); !errors.Is(err, ErrNotAccepted) {
			t.Fatalf("retry %d: %v, want a refusal", n, err)
		}
		_, _, _ = ig.RefreshState(ctx, owner)
	}
	if n := d.count(); n != 1 {
		t.Fatalf("%d status reads outstanding for one run, want 1", n)
	}
	close(d.gate)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if whole, _ := ig.LastRefresh(owner); !whole.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shared lookup's success was not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Final lookups that learn nothing stop after maxFinalReads: the run then counts as
// ended with its outcome unknown, and polls stop asking.
func TestFinalLookupsBounded(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &blockedStatus{gateDispatcher: &gateDispatcher{phase: "Running"}}
	ig := New(d, "", "", nil, "", "")
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if ig.LastRefreshSettling(owner) {
		t.Fatal("a run within its deadline counts as settling")
	}
	expireRun(ig, owner) // still "Running" as the backend tells it
	if !ig.LastRefreshSettling(owner) {
		t.Fatal("an expired run of unknown outcome is not settling")
	}
	for range maxFinalReads + 3 {
		if _, active, _ := ig.RefreshState(ctx, owner); active {
			t.Fatal("an expired run counts as in flight")
		}
	}
	if n := d.count(); n != maxFinalReads {
		t.Fatalf("%d status reads, want %d", n, maxFinalReads)
	}
	if ig.LastRefreshSettling(owner) {
		t.Fatal("still settling once gofer stopped asking")
	}
	if whole, _ := ig.LastRefresh(owner); !whole.IsZero() {
		t.Fatal("a run of unknown outcome was recorded")
	}
}

// A final lookup the backend never answers (ignoring cancellation) stops counting as
// settling after settleCutoff lookup bounds, so an idle thread stops watching it,
// while it stays the one lookup every caller shares: no second status read starts.
func TestStalledLookupStopsSettling(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	d := &blockedStatus{gateDispatcher: &gateDispatcher{phase: "Running"}}
	ig := New(d, "", "", nil, "", "")
	ig.finalProbeWait = 20 * time.Millisecond
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	d.set("Succeeded")
	expireRun(ig, owner)
	d.smu.Lock()
	d.gate = make(chan struct{})
	d.smu.Unlock()
	defer close(d.gate)
	ig.LocalRefreshState(owner) // the thread's render starts the lookup
	if !ig.LastRefreshSettling(owner) {
		t.Fatal("not settling while the lookup is outstanding")
	}
	time.Sleep(settleCutoff*ig.finalProbeWait + 20*time.Millisecond)
	if ig.LastRefreshSettling(owner) {
		t.Fatal("still settling on a lookup past its cutoff")
	}
	for range 3 {
		if _, active, _ := ig.RefreshState(ctx, owner); active {
			t.Fatal("a stalled lookup counts as a refresh in flight")
		}
	}
	if n := d.count(); n != 1 {
		t.Fatalf("%d status reads, want the stalled one alone", n)
	}
}

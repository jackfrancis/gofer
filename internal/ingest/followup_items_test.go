package ingest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

// scopeParam returns what d's n-th submission (0-based) refreshes alone: its items
// parameter, else its item parameter, and whether either was set. A run naming items
// must name the same ones as focus_items, and one naming an item none.
func scopeParam(t *testing.T, d *gateDispatcher, n int) (string, bool) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.specs[n].Parameters
	focus, focused := p[FocusItemsParam]
	if v, ok := p[ItemsParam]; ok {
		if !focused || focus != v {
			t.Fatalf("items %q without the same focus_items (%q, %v)", v, focus, focused)
		}
		if d.specs[n].Deadline != ingestDeadline {
			t.Fatalf("a run of several items has deadline %v", d.specs[n].Deadline)
		}
		return v, true
	}
	if focused {
		t.Fatalf("focus_items %q without items", focus)
	}
	if v, ok := p["item"]; ok {
		if d.specs[n].Deadline != itemRefreshDeadline {
			t.Fatalf("a one-item run has deadline %v", d.specs[n].Deadline)
		}
		return v, true
	}
	return "", false
}

// RefreshFollowUpItems records the debt before it returns, so the next page counts a
// refresh in flight, and dispatches in the background a run that refreshes only the
// items named (sorted, deduplicated), which pays the debt.
func TestRefreshFollowUpItemsRefreshesOnlyThoseItems(t *testing.T) {
	d := &gateDispatcher{phase: "Running", hold: make(chan struct{})}
	ig := fastFollowUps(d, time.Minute)
	ig.RefreshFollowUpItems("github:1", []string{"github:o/r#2", "github:o/r#1", "github:o/r#2", "bad,id"})
	if _, active := ig.LocalRefreshState("github:1"); !active || !owed(ig, "github:1") {
		t.Fatalf("the debt must be recorded before the call returns: active %v, owed %v", active, owed(ig, "github:1"))
	}
	close(d.hold)
	waitCount(t, d, 1)
	if v, ok := scopeParam(t, d, 0); !ok || v != "github:o/r#1,github:o/r#2" {
		t.Fatalf("items = %q (%v), want the two items, sorted", v, ok)
	}
	if got := ig.LocalItemRefresh("github:1"); !slices.Equal(got, []string{"github:o/r#1", "github:o/r#2"}) {
		t.Fatalf("LocalItemRefresh = %q, want both items", got)
	}
	stays(t, d, 1, "the accepted run paid the debt")
}

// A debt for one item is paid by a run of that item, sent as the item parameter
// every item-refreshing runtime knows, with the one-item deadline.
func TestRefreshFollowUpOneItem(t *testing.T) {
	d := &gateDispatcher{phase: "Running"}
	ig := fastFollowUps(d, time.Minute)
	ig.RefreshFollowUpItems("github:1", []string{"github:o/r#1"})
	waitCount(t, d, 1)
	if v, ok := scopeParam(t, d, 0); !ok || v != "github:o/r#1" {
		t.Fatalf("item = %q (%v), want the item", v, ok)
	}
	stays(t, d, 1, "the accepted run paid the debt")
}

// Items owed while a run is in flight join one debt: the run that pays it refreshes
// all of them. A whole refresh owed (an unhide) makes it whole, before or after.
func TestRefreshFollowUpItemsJoin(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		owe       func(ig *Ingestor)
		wantParam string
		wantSet   bool
	}{
		"items": {func(ig *Ingestor) {
			ig.RefreshFollowUpItems("github:1", []string{"b"})
			ig.RefreshFollowUpItems("github:1", []string{"a"})
		}, "a,b", true},
		"items then whole": {func(ig *Ingestor) {
			ig.RefreshFollowUpItems("github:1", []string{"b"})
			_ = ig.RefreshFollowUp(ctx, "github:1")
		}, "", false},
		"whole then items": {func(ig *Ingestor) {
			_ = ig.RefreshFollowUp(ctx, "github:1")
			ig.RefreshFollowUpItems("github:1", []string{"b"})
		}, "", false},
		"too many": {func(ig *Ingestor) {
			ids := make([]string, maxRefreshItems+1)
			for i := range ids {
				ids[i] = fmt.Sprintf("github:o/r#%d", i)
			}
			ig.RefreshFollowUpItems("github:1", ids)
		}, "", false},
		"none": {func(ig *Ingestor) {
			ig.RefreshFollowUpItems("github:1", nil)
		}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &gateDispatcher{phase: "Running"}
			ig := fastFollowUps(d, time.Minute)
			if err := ig.Refresh(ctx, "github:1"); err != nil { // the run in flight
				t.Fatal(err)
			}
			tc.owe(ig)
			stays(t, d, 1, "nothing overlaps the run in flight")
			d.set("Succeeded")
			waitCount(t, d, 2)
			if v, ok := scopeParam(t, d, 1); ok != tc.wantSet || v != tc.wantParam {
				t.Fatalf("items = %q (set %v), want %q (set %v)", v, ok, tc.wantParam, tc.wantSet)
			}
			if _, ok := scopeParam(t, d, 0); ok {
				t.Fatal("a plain Refresh refreshes the whole worklist")
			}
			stays(t, d, 2, "one run pays the debt")
		})
	}
}

// A run still owed counts as a refresh in flight even while no run is: the run that
// held it up ended, and the owed one has not started (the no-script radar keeps its
// refresh through that gap). Once the owed run is accepted and ends, nothing is.
func TestOwedRunCountsAsInFlight(t *testing.T) {
	ctx := context.Background()
	d := &gateDispatcher{phase: "Running"}
	ig := fastFollowUps(d, time.Minute)
	ig.followUpPoll = time.Hour // the worker never gets to try within the test
	if err := ig.Refresh(ctx, "github:1"); err != nil {
		t.Fatal(err)
	}
	ig.RefreshFollowUpItems("github:1", []string{"a"})
	stays(t, d, 1, "the run in flight holds the follow-up")
	d.set("Succeeded")
	if _, active, err := ig.RefreshState(ctx, "github:1"); err != nil || !active {
		t.Fatalf("an owed run is in flight: active %v, err %v", active, err)
	}
	if _, active := ig.LocalRefreshState("github:1"); !active {
		t.Fatal("local state: an owed run is in flight")
	}
	if _, err := ig.dispatchIngestIf(ctx, "github:1", refreshGate, true, nil); err != nil { // a click pays it
		t.Fatal(err)
	}
	if owed(ig, "github:1") {
		t.Fatal("the click's run paid the debt")
	}
	if _, active, _ := ig.RefreshState(ctx, "github:1"); active {
		t.Fatal("the paying run ended: nothing is in flight")
	}
}

// probeDispatcher accepts every run with a new id and holds each status read until
// release is closed, then answers it with phase.
type probeDispatcher struct {
	mu      sync.Mutex
	n       int
	phase   string
	arrived chan struct{}
	release chan struct{}
}

func (d *probeDispatcher) Submit(context.Context, RunSpec) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	return fmt.Sprintf("run-%d", d.n), nil
}

func (d *probeDispatcher) Status(context.Context, string) (RunStatus, error) {
	d.arrived <- struct{}{}
	<-d.release
	d.mu.Lock()
	defer d.mu.Unlock()
	return RunStatus{Phase: d.phase}, nil
}

// A status read that waits on run A while A ends and run B starts answers that B is
// in flight, not A's end alone: the run, the debt and the version are read after the
// probe.
func TestRefreshStateReadsTheCurrentRunAfterItsProbe(t *testing.T) {
	ctx := context.Background()
	d := &probeDispatcher{phase: "Succeeded", arrived: make(chan struct{}, 1), release: make(chan struct{})}
	ig := New(d, "", "", nil, "", "")
	if err := ig.Refresh(ctx, "github:1"); err != nil { // run A
		t.Fatal(err)
	}
	type state struct {
		active bool
		err    error
	}
	got := make(chan state, 1)
	go func() {
		_, active, err := ig.RefreshState(ctx, "github:1")
		got <- state{active, err}
	}()
	<-d.arrived // the read of A's status is outstanding
	ig.mu.Lock()
	a := ig.runs[ingestKey("github:1")]
	a.succeeded = true // A is seen to end elsewhere (the follow-up worker's probe)
	ig.markDoneLocked(ingestKey("github:1"), a)
	ig.mu.Unlock()
	if _, err := ig.dispatchIngestIf(ctx, "github:1", refreshGate, true, nil); err != nil { // run B
		t.Fatal(err)
	}
	close(d.release) // A's status answers: Succeeded
	if s := <-got; s.err != nil || !s.active {
		t.Fatalf("RefreshState = active %v, err %v; run B is in flight", s.active, s.err)
	}
}

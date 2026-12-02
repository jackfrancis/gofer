package ingest

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// rankParam returns the rank_items parameter of d's n-th submission (0-based) and
// whether it was set.
func rankParam(d *gateDispatcher, n int) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.specs[n].Parameters[RankItemsParam]
	return v, ok
}

// RefreshFollowUpItems records the debt before it returns, so the next page counts a
// refresh in flight, and dispatches in the background a run that ranks only the
// items named (sorted, deduplicated).
func TestRefreshFollowUpItemsRanksOnlyThoseItems(t *testing.T) {
	d := &gateDispatcher{phase: "Running", hold: make(chan struct{})}
	ig := fastFollowUps(d, time.Minute)
	ig.RefreshFollowUpItems("github:1", []string{"github:o/r#2", "github:o/r#1", "github:o/r#2", "bad,id"})
	if _, active := ig.LocalRefreshState("github:1"); !active || !owed(ig, "github:1") {
		t.Fatalf("the debt must be recorded before the call returns: active %v, owed %v", active, owed(ig, "github:1"))
	}
	close(d.hold)
	waitCount(t, d, 1)
	if v, ok := rankParam(d, 0); !ok || v != "github:o/r#1,github:o/r#2" {
		t.Fatalf("rank_items = %q (%v), want the two items, sorted", v, ok)
	}
	stays(t, d, 1, "the accepted run paid the debt")
}

// Items owed while a run is in flight join one debt: the run that pays it ranks all
// of them. A whole refresh owed (an unhide) makes it whole, before or after.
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
			ids := make([]string, maxRankItems+1)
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
			if v, ok := rankParam(d, 1); ok != tc.wantSet || v != tc.wantParam {
				t.Fatalf("rank_items = %q (set %v), want %q (set %v)", v, ok, tc.wantParam, tc.wantSet)
			}
			if _, ok := rankParam(d, 0); ok {
				t.Fatal("a plain Refresh ranks as any refresh does")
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

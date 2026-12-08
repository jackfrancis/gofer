package ingest

import (
	"context"
	"slices"
	"testing"
	"time"
)

// RefreshItem dispatches a github-ingest run naming the item, with the shorter
// one-item deadline, and holds the owner's ingest key while it runs: neither a
// Refresh, a tick nor another item's refresh starts meanwhile, and the next goes once
// it ends. Its end raises the refresh version like any ingest run's, so the radar
// reloads.
func TestRefreshItemDispatchesThroughTheIngestGate(t *testing.T) {
	ctx := context.Background()
	d := &gateDispatcher{phase: "Running"}
	ig := New(d, "aud", "http://gofer", nil, "", "")
	if err := ig.RefreshItem(ctx, "github:1", "github:o/r#7"); err != nil {
		t.Fatal(err)
	}
	if d.count() != 1 {
		t.Fatalf("submitted %d runs, want 1", d.count())
	}
	spec := d.specs[0]
	if spec.TaskRef != taskIngest || spec.Parameters["item"] != "github:o/r#7" || spec.Parameters["owner"] != "github:1" || spec.Deadline != itemRefreshDeadline {
		t.Fatalf("spec = %+v", spec)
	}
	if got := ig.LocalItemRefresh("github:1"); !slices.Equal(got, []string{"github:o/r#7"}) {
		t.Fatalf("LocalItemRefresh = %q, want the item", got)
	}
	if _, active := ig.LocalRefreshState("github:1"); !active {
		t.Fatal("an item refresh in flight is a refresh in flight")
	}

	_ = ig.Refresh(ctx, "github:1")
	_ = ig.RefreshItem(ctx, "github:1", "github:o/r#8")
	if ok, _ := ig.ScheduledRefresh(ctx, "github:1"); ok || d.count() != 1 {
		t.Fatalf("started a run while the item refresh is in flight: %d runs", d.count())
	}

	d.set("Succeeded")
	done, _, err := ig.RefreshState(ctx, "github:1")
	if err != nil || done != 1 {
		t.Fatalf("refresh version = %d (err %v), want 1 once the item run ended", done, err)
	}
	if got := ig.LocalItemRefresh("github:1"); got != nil {
		t.Fatalf("LocalItemRefresh = %q after the run ended", got)
	}
	if err := ig.Refresh(ctx, "github:1"); err != nil || d.count() != 2 {
		t.Fatalf("Refresh after the item run ended: %d runs (err %v)", d.count(), err)
	}
	if _, ok := d.specs[1].Parameters["item"]; ok || d.specs[1].Deadline != ingestDeadline {
		t.Fatalf("a whole refresh carried an item or the item deadline: %+v", d.specs[1])
	}
	if got := ig.LocalItemRefresh("github:1"); got != nil {
		t.Fatalf("LocalItemRefresh = %q during a whole refresh", got)
	}
}

// An item refresh needs an item.
func TestRefreshItemRequiresAnItem(t *testing.T) {
	d := &gateDispatcher{phase: "Running"}
	ig := New(d, "", "", nil, "", "")
	if err := ig.RefreshItem(context.Background(), "github:1", ""); err == nil || d.count() != 0 {
		t.Fatalf("err = %v, runs = %d", err, d.count())
	}
}

// A one-item refresh does not pay a whole follow-up debt (an unhidden item waits on a
// run that reads every item): the follow-up still runs once the item refresh ends.
func TestRefreshItemDoesNotPayAFollowUp(t *testing.T) {
	ctx := context.Background()
	d := &gateDispatcher{phase: "Running"}
	ig := fastFollowUps(d, time.Minute)
	if err := ig.RefreshItem(ctx, "github:1", "github:o/r#7"); err != nil {
		t.Fatal(err)
	}
	if err := ig.RefreshFollowUp(ctx, "github:1"); err != nil {
		t.Fatal(err)
	}
	stays(t, d, 1, "a follow-up must not overlap the item refresh")
	if !owed(ig, "github:1") {
		t.Fatal("the debt was dropped")
	}
	d.set("Succeeded")
	waitCount(t, d, 2)
	if _, ok := d.specs[1].Parameters["item"]; ok {
		t.Fatalf("the follow-up was another item refresh: %+v", d.specs[1])
	}

	// And an item refresh accepted while a debt stands leaves it standing.
	d2 := &gateDispatcher{phase: "Running"}
	ig2 := fastFollowUps(d2, time.Minute)
	_ = ig2.Refresh(ctx, "github:1")
	_ = ig2.RefreshFollowUp(ctx, "github:1")
	ig2.mu.Lock()
	f := ig2.followUps["github:1"]
	r := &run{gen: f.after + 1, items: []string{"github:o/r#7"}}
	ig2.payFollowUpLocked(ingestKey("github:1"), r)
	stillOwed := ig2.followUps["github:1"] == f
	ig2.mu.Unlock()
	if !stillOwed {
		t.Fatal("an item refresh paid the follow-up debt")
	}
}

// An item refresh pays a debt owed for items it covers, and only that: one owed for
// the clicked item is paid by its own refresh, one owed for another item is not.
func TestItemRefreshPaysADebtItCovers(t *testing.T) {
	for name, tc := range map[string]struct {
		owed, ran []string
		pays      bool
	}{
		"the same item":   {[]string{"a"}, []string{"a"}, true},
		"all of them":     {[]string{"a", "b"}, []string{"a", "b", "c"}, true},
		"another item":    {[]string{"a"}, []string{"b"}, false},
		"some of them":    {[]string{"a", "b"}, []string{"a"}, false},
		"a whole run":     {[]string{"a"}, nil, true},
		"before the debt": {[]string{"a"}, []string{"a"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &gateDispatcher{phase: "Running"}
			ig := fastFollowUps(d, time.Minute)
			ig.followUpPoll = time.Hour // the worker never tries within the test
			_ = ig.Refresh(context.Background(), "github:1")
			ig.RefreshFollowUpItems("github:1", tc.owed)
			ig.mu.Lock()
			defer ig.mu.Unlock()
			f := ig.followUps["github:1"]
			gen := f.after + 1
			if name == "before the debt" {
				gen = f.after
			}
			ig.payFollowUpLocked(ingestKey("github:1"), &run{gen: gen, items: tc.ran})
			if paid := ig.followUps["github:1"] == nil; paid != tc.pays {
				t.Fatalf("paid = %v, want %v", paid, tc.pays)
			}
		})
	}
}

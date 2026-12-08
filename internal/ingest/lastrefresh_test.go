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

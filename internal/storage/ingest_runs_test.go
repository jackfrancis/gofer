package storage

import (
	"slices"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
)

// Each owner's last ingest run is replaced in place and survives reopening the
// database, as a restarted web tier reads it.
func TestIngestRunsPersist(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db := open(t, dir)
	s := db.Worklist()
	if got, err := s.IngestRuns(ctx); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v, %v", got, err)
	}
	at := time.Date(2026, 11, 20, 12, 0, 0, 123, time.UTC)
	if err := s.PutIngestRun(ctx, "github:1", ingest.IngestRecord{Gen: 1, RunGen: 1, Pending: true, RunAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIngestRun(ctx, "github:1", ingest.IngestRecord{Gen: 2, Done: 1, RunGen: 2, RunID: "run-2", RunAt: at.Add(time.Minute), RunUntil: at.Add(11 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIngestRun(ctx, "github:2", ingest.IngestRecord{Gen: 7, Done: 7, Refreshed: at.Add(2 * time.Minute),
		ItemsRefreshed: map[string]time.Time{"github:o/r#1": at.Add(3 * time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	// The current run's scope: an item refresh, a whole refresh (known, no items).
	if err := s.PutIngestRun(ctx, "github:3", ingest.IngestRecord{Gen: 1, RunGen: 1, RunID: "run-3", RunAt: at,
		RunStarted: at.Add(-time.Second), RunItems: []string{"github:o/r#1", "github:o/r#2"}, RunScopeKnown: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIngestRun(ctx, "github:4", ingest.IngestRecord{Gen: 1, RunGen: 1, RunID: "run-4", RunAt: at,
		RunStarted: at.Add(-time.Second), RunScopeKnown: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIngestRun(ctx, "", ingest.IngestRecord{Gen: 1}); err == nil {
		t.Fatal("an empty owner must be refused")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := open(t, dir).Worklist().IngestRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ingest.IngestRecord{
		"github:1": {Gen: 2, Done: 1, RunGen: 2, RunID: "run-2", RunAt: at.Add(time.Minute), RunUntil: at.Add(11 * time.Minute)},
		"github:3": {Gen: 1, RunGen: 1, RunID: "run-3", RunAt: at, RunStarted: at.Add(-time.Second), RunItems: []string{"github:o/r#1", "github:o/r#2"}, RunScopeKnown: true},
		"github:4": {Gen: 1, RunGen: 1, RunID: "run-4", RunAt: at, RunStarted: at.Add(-time.Second), RunScopeKnown: true},
		"github:2": {Gen: 7, Done: 7, Refreshed: at.Add(2 * time.Minute), ItemsRefreshed: map[string]time.Time{"github:o/r#1": at.Add(3 * time.Minute)}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for o, w := range want {
		g := got[o]
		if g.Gen != w.Gen || g.Done != w.Done || g.RunGen != w.RunGen || g.RunID != w.RunID || g.Pending != w.Pending || !g.RunAt.Equal(w.RunAt) || !g.RunUntil.Equal(w.RunUntil) ||
			!g.Refreshed.Equal(w.Refreshed) || len(g.ItemsRefreshed) != len(w.ItemsRefreshed) ||
			g.RunScopeKnown != w.RunScopeKnown || !g.RunStarted.Equal(w.RunStarted) || !slices.Equal(g.RunItems, w.RunItems) {
			t.Fatalf("%s: got %+v, want %+v", o, g, w)
		}
		for id, at := range w.ItemsRefreshed {
			if !g.ItemsRefreshed[id].Equal(at) {
				t.Fatalf("%s: item %s refreshed at %v, want %v", o, id, g.ItemsRefreshed[id], at)
			}
		}
	}
}

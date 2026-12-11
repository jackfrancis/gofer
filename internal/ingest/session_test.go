package ingest

import (
	"context"
	"errors"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// A work session turn is a github-converse run naming the session and the turn, with
// the chosen model and its effort mapping, and no item. A second dispatch of the same
// turn while the first runs shares it; the gate reports the run until the backend says
// it ended.
func TestConverseSession(t *testing.T) {
	d := &recordDispatcher{}
	ig := New(d, "gofer-agent", "http://gofer/sink", nil, "https://api.example/chat", "model-x")
	ig.UseEfforts("https://other/chat", "model-y", map[string]string{worklist.EffortMax: "high"})
	ctx := context.Background()
	if err := ig.ConverseSession(ctx, "github:1", "sess", "t1", "https://other/chat", "model-y"); err != nil {
		t.Fatal(err)
	}
	if len(d.specs) != 1 {
		t.Fatalf("want one run, got %d", len(d.specs))
	}
	p := d.specs[0].Parameters
	if d.specs[0].TaskRef != "github-converse" || p[SessionParam] != "sess" || p["turn"] != "t1" || p["item"] != "" ||
		p["ai_endpoint"] != "https://other/chat" || p["ai_model"] != "model-y" || p[EffortMaxParam] != "high" || p["owner"] != "github:1" {
		t.Fatalf("session run intent = %+v", d.specs[0])
	}
	// The record dispatcher reports every run Succeeded: the turn is free again (a
	// Retry starts a new run), and nothing runs.
	if err := ig.ConverseSession(ctx, "github:1", "sess", "t1", "", ""); err != nil || len(d.specs) != 2 {
		t.Fatalf("a run the backend says ended frees the turn, got %v, %d runs", err, len(d.specs))
	}
	// A first render asks the backend nothing: the run gofer records as live is
	// running as far as it knows.
	cd := &countingDispatcher{}
	ig3 := New(cd, "gofer-agent", "http://gofer/sink", nil, "https://api.example/chat", "model-x")
	if err := ig3.ConverseSession(ctx, "github:1", "sess", "t1", "", ""); err != nil {
		t.Fatal(err)
	}
	if !ig3.SessionRunning(ctx, "github:1", "sess", "t1", false) || cd.statusCalls != 0 {
		t.Fatalf("without probe the record decides and no status is read, got %d reads", cd.statusCalls)
	}
	if ig3.SessionRunning(ctx, "github:1", "sess", "t1", true) || cd.statusCalls != 1 {
		t.Fatalf("with probe the backend's Succeeded ends it, got %d reads", cd.statusCalls)
	}
	if ig.SessionRunning(ctx, "github:1", "sess", "t1", true) {
		t.Fatal("a run the backend reports Succeeded is no longer running")
	}
	// While the backend says it runs, a second dispatch shares it.
	rd := &runningDispatcher{}
	ig2 := New(rd, "gofer-agent", "http://gofer/sink", nil, "https://api.example/chat", "model-x")
	if err := ig2.ConverseSession(ctx, "github:1", "sess", "t1", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ig2.ConverseSession(ctx, "github:1", "sess", "t1", "", ""); !errors.Is(err, ErrRunShared) || len(rd.specs) != 1 {
		t.Fatalf("a dispatch while the run is running shares it, got %v, %d runs", err, len(rd.specs))
	}
	if !ig2.SessionRunning(ctx, "github:1", "sess", "t1", true) {
		t.Fatal("a running run is reported running")
	}
	if ig.SessionRunning(ctx, "github:1", "sess", "other", true) {
		t.Fatal("no run answers another turn")
	}
	if err := ig.ConverseSession(ctx, "google:1", "sess", "t1", "", ""); !errors.Is(err, ErrNotAccepted) {
		t.Fatalf("a non-GitHub account's run is refused, got %v", err)
	}
}

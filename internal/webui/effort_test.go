package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// A Discuss turn records Max effort only when the composer asked for it and the
// chosen model accepts an effort; every other turn records none, which a run answers
// at medium.
func TestThreadPostRecordsAskedEffort(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	opts := []ModelOption{
		{Value: "c0|deep", Label: "deep", Endpoint: "https://default", Model: "deep", Effort: true},
		{Value: "c1|plain", Label: "plain", Endpoint: "https://second", Model: "plain"},
	}
	for name, tc := range map[string]struct{ form, want string }{
		"max on a model with effort":    {"id=pr1&content=hi&choice=c0|deep&effort=max", worklist.EffortMax},
		"medium on a model with effort": {"id=pr1&content=hi&choice=c0|deep&effort=medium", ""},
		"no effort field":               {"id=pr1&content=hi&choice=c0|deep", ""},
		"max on a model without effort": {"id=pr1&content=hi&choice=c1|plain&effort=max", ""},
		"an unknown level":              {"id=pr1&content=hi&choice=c0|deep&effort=turbo", ""},
	} {
		t.Run(name, func(t *testing.T) {
			store := worklist.NewMemoryStore()
			store.Seed("u1", worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest})
			pipe := &recordPipeline{}
			h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: store, pipeline: pipe, convEnabled: true, options: opts, now: func() time.Time { return now }}
			req := httptest.NewRequest(http.MethodPost, "/items/thread", strings.NewReader(tc.form))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			h.ThreadPost(httptest.NewRecorder(), req)
			if len(pipe.converseModels) != 1 {
				t.Fatalf("dispatched %d runs, want 1", len(pipe.converseModels))
			}
			it, ok, err := store.Get(context.Background(), "u1", "pr1")
			if err != nil || !ok || len(it.Thread) != 1 {
				t.Fatalf("stored item %+v (%v, %v)", it, ok, err)
			}
			if got := it.Thread[0].Effort; got != tc.want {
				t.Fatalf("the turn records effort %q, want %q", got, tc.want)
			}
		})
	}
}

// The composer offers the Effort picker, Medium first and selected, only when some
// offered model accepts an effort; a max turn is tagged in the thread.
func TestComposerEffortPicker(t *testing.T) {
	pr := worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, Thread: []worklist.Message{
		{ID: "q1", Role: worklist.RoleUser, Content: "dig deeper", Effort: worklist.EffortMax},
		{ID: "q2", Role: worklist.RoleUser, Content: "and this?"},
	}}
	on := renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true, ModelOptions: []ModelOption{{Value: "c0|deep", Label: "deep", Effort: true}}})
	if !strings.Contains(on, `name="effort"`) || !strings.Contains(on, `<option value="medium" selected>Medium</option>`) || !strings.Contains(on, `<option value="max">Max</option>`) {
		t.Fatalf("expected the Effort picker with Medium selected, got:\n%s", on)
	}
	if strings.Count(on, ">max effort</span>") != 1 {
		t.Fatalf("expected exactly the max turn tagged, got:\n%s", on)
	}
	off := renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true, ModelOptions: []ModelOption{{Value: "c0|plain", Label: "plain"}}})
	if strings.Contains(off, `name="effort"`) {
		t.Fatalf("no model accepts an effort, yet the picker is offered:\n%s", off)
	}
}

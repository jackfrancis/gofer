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

// Hide all hides every visible turn of the item's thread in one write and returns to
// the thread; a read-only thread (a hidden item), one with a reply in flight, another
// owner's request, and an anonymous one change nothing.
func TestHideAllMessages(t *testing.T) {
	now := time.Now().UTC()
	answered := []worklist.Message{
		{ID: "q", Role: worklist.RoleUser, Content: "q", At: now.Add(-time.Hour)},
		{ID: "a", Role: worklist.RoleAgent, ReplyTo: "q", Content: "a", At: now.Add(-59 * time.Minute)},
	}
	pending := []worklist.Message{{ID: "p", Role: worklist.RoleUser, Content: "still running", At: now.Add(-time.Minute)}}
	clone := func(m []worklist.Message) []worklist.Message { return append([]worklist.Message(nil), m...) }
	store := worklist.NewMemoryStore()
	store.Seed("u1",
		worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, Thread: clone(answered)},
		worklist.WorkItem{ID: "pr-pending", Type: worklist.TypePullRequest, Thread: clone(pending)},
		worklist.WorkItem{ID: "pr-hidden", Type: worklist.TypePullRequest, Thread: clone(answered), Meta: worklist.Metadata{HiddenAt: now}})
	store.Seed("u2", worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, Thread: clone(answered)})
	h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: store, pipeline: &recordPipeline{}, convEnabled: true, now: time.Now}
	post := func(h *Handler, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/items/thread/hide-all", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.HideAllMessages(rec, req)
		return rec
	}
	hiddenTurns := func(owner, id string) int {
		it, found, err := store.Get(context.Background(), owner, id)
		if err != nil || !found {
			t.Fatalf("%s/%s missing (%v)", owner, id, err)
		}
		n := 0
		for _, m := range it.Thread {
			if m.Hidden {
				n++
			}
		}
		return n
	}

	rec := post(h, "id=pr1")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/items/thread?id=pr1"+threadEnd {
		t.Fatalf("status %d to %q, want 303 back to the thread", rec.Code, rec.Header().Get("Location"))
	}
	if n := hiddenTurns("u1", "pr1"); n != 2 {
		t.Fatalf("Hide all hid %d of 2 turns", n)
	}
	if n := hiddenTurns("u2", "pr1"); n != 0 {
		t.Fatal("Hide all must not touch another owner's item")
	}
	post(h, "id=pr-pending")
	if n := hiddenTurns("u1", "pr-pending"); n != 0 {
		t.Fatal("Hide all changes nothing while a reply is in flight: it would land visible")
	}
	post(h, "id=pr-hidden")
	if n := hiddenTurns("u1", "pr-hidden"); n != 0 {
		t.Fatal("a hidden item's thread is read-only")
	}
	if rec := post(h, "id=missing"); rec.Code != http.StatusSeeOther {
		t.Fatalf("an unknown item is a safe no-op, status %d", rec.Code)
	}
	anon := &Handler{sessions: fakeSessions{nil}, store: store, pipeline: &recordPipeline{}, now: time.Now}
	if post(anon, "id=pr-pending"); hiddenTurns("u1", "pr-pending") != 0 {
		t.Fatal("an anonymous request must not hide anything")
	}
}

// The thread offers Hide all while it has a visible turn and no reply is pending,
// and not on a hidden item's read-only thread.
func TestThreadOffersHideAll(t *testing.T) {
	now := time.Now().UTC()
	page := func(it worklist.WorkItem) string {
		store := worklist.NewMemoryStore()
		store.Seed("u1", it)
		h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, nil, true, []ModelOption{{Value: "d", Label: "default", Endpoint: "e", Model: "m"}})
		return getThread(h, "/items/thread?id="+it.ID).Body.String()
	}
	const form = `action="/items/thread/hide-all"`
	answered := worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "A PR"}, Thread: []worklist.Message{
		{ID: "q", Role: worklist.RoleUser, Content: "q", At: now.Add(-time.Hour)},
		{ID: "a", Role: worklist.RoleAgent, ReplyTo: "q", Content: "a", At: now.Add(-59 * time.Minute)},
	}}
	if out := page(answered); !strings.Contains(out, form) || !strings.Contains(out, ">Hide all</button>") {
		t.Fatalf("an answered thread offers Hide all, got:\n%s", out)
	}
	allHidden := answered
	allHidden.Thread = []worklist.Message{answered.Thread[0], answered.Thread[1]}
	allHidden.Thread[0].Hidden, allHidden.Thread[1].Hidden = true, true
	if strings.Contains(page(allHidden), form) {
		t.Fatal("nothing left to hide: no Hide all")
	}
	pending := answered
	pending.Thread = append([]worklist.Message{}, answered.Thread...)
	pending.Thread = append(pending.Thread, worklist.Message{ID: "p", Role: worklist.RoleUser, Content: "next", At: now.Add(-time.Minute)})
	if strings.Contains(page(pending), form) {
		t.Fatal("no Hide all while a reply is pending")
	}
	hidden := answered
	hidden.Meta.HiddenAt = now
	if strings.Contains(page(hidden), form) {
		t.Fatal("a hidden item's read-only thread offers no Hide all")
	}
}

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

// postHideAll posts body to Hide all as h.
func postHideAll(h *Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/thread/hide-all", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.HideAllMessages(rec, req)
	return rec
}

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
	pr := func(id string, issue int64, thread []worklist.Message) worklist.WorkItem {
		return worklist.WorkItem{ID: id, Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{IssueID: issue}, Thread: clone(thread)}
	}
	hiddenItem := pr("pr-hidden", 3, answered)
	hiddenItem.Meta.HiddenAt = now
	store := worklist.NewMemoryStore()
	store.Seed("u1", pr("pr1", 1, answered), pr("pr-pending", 2, pending), hiddenItem)
	store.Seed("u2", pr("pr1", 1, answered))
	h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: store, pipeline: &recordPipeline{}, convEnabled: true, now: time.Now}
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

	rec := postHideAll(h, "id=pr1&key=gh-1")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/items/thread?id=pr1"+threadEnd {
		t.Fatalf("status %d to %q, want 303 back to the thread", rec.Code, rec.Header().Get("Location"))
	}
	if n := hiddenTurns("u1", "pr1"); n != 2 {
		t.Fatalf("Hide all hid %d of 2 turns", n)
	}
	if n := hiddenTurns("u2", "pr1"); n != 0 {
		t.Fatal("Hide all must not touch another owner's item")
	}
	postHideAll(h, "id=pr-pending&key=gh-2")
	if n := hiddenTurns("u1", "pr-pending"); n != 0 {
		t.Fatal("Hide all changes nothing while a reply is in flight")
	}
	postHideAll(h, "id=pr-hidden&key=gh-3")
	if n := hiddenTurns("u1", "pr-hidden"); n != 0 {
		t.Fatal("a hidden item's thread is read-only")
	}
	if rec := postHideAll(h, "id=missing&key=gh-9"); rec.Code != http.StatusSeeOther {
		t.Fatalf("an unknown item is a safe no-op, status %d", rec.Code)
	}
	anon := &Handler{sessions: fakeSessions{nil}, store: store, pipeline: &recordPipeline{}, now: time.Now}
	if postHideAll(anon, "id=pr1&key=gh-1"); hiddenTurns("u2", "pr1") != 0 {
		t.Fatal("an anonymous request must not hide anything")
	}
}

// The form names the GitHub item the page showed: once another GitHub item holds the
// path (the earlier one archived), or for a form naming none, nothing is hidden.
func TestHideAllBoundToItemShown(t *testing.T) {
	old := time.Now().Add(-time.Hour).UTC()
	thread := []worklist.Message{
		{ID: "q", Role: worklist.RoleUser, Content: "the replacement's question", At: old},
		{ID: "a", Role: worklist.RoleAgent, ReplyTo: "q", Content: "its answer", At: old},
	}
	store := worklist.NewMemoryStore()
	store.Seed("u1", worklist.WorkItem{ID: "o/r#1", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{IssueID: 2}, Thread: thread})
	h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: store, pipeline: &recordPipeline{}, convEnabled: true, now: time.Now}
	for _, body := range []string{"id=o%2Fr%231&key=gh-1", "id=o%2Fr%231"} {
		if rec := postHideAll(h, body); rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: status %d, want 303", body, rec.Code)
		}
		it, _, _ := store.Get(context.Background(), "u1", "o/r#1")
		for _, m := range it.Thread {
			if m.Hidden {
				t.Fatalf("%s: hid a turn of another GitHub item's conversation", body)
			}
		}
	}
}

// A Hide all whose write fails says nothing was hidden, with a way back to the thread,
// instead of redirecting as if it worked.
func TestHideAllReportsFailedWrite(t *testing.T) {
	mem := worklist.NewMemoryStore()
	mem.Seed("u1", worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{IssueID: 1},
		Thread: []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "q", At: time.Now().Add(-time.Hour)}}})
	h := New(fakeSessions{&session.User{ID: "u1"}}, failingStore{mem}, &recordPipeline{}, reconnectProviders{}, true, nil)
	rec := postHideAll(h, "id=pr1&key=gh-1")
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Location") != "" {
		t.Fatalf("status %d to %q, want a 500 page, not a redirect", rec.Code, rec.Header().Get("Location"))
	}
	out := rec.Body.String()
	if !strings.Contains(out, "Nothing was hidden") || !strings.Contains(out, `href="/items/thread?id=pr1#end">Try again</a>`) {
		t.Fatalf("the page must say nothing was hidden and lead back to the thread, got:\n%s", out)
	}
}

// hideAllThread renders it's thread page for its owner u1.
func hideAllThread(t *testing.T, it worklist.WorkItem) string {
	t.Helper()
	store := worklist.NewMemoryStore()
	store.Seed("u1", it)
	h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, nil, true, []ModelOption{{Value: "d", Label: "default", Endpoint: "e", Model: "m"}})
	return getThread(h, "/items/thread?id="+it.ID).Body.String()
}

// The thread offers Hide all, naming the item it shows, while it has a visible turn
// and no reply is pending, and not on a hidden item's read-only thread.
func TestThreadOffersHideAll(t *testing.T) {
	now := time.Now().UTC()
	const form = `action="/items/thread/hide-all"`
	answered := worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "A PR", IssueID: 7}, Thread: []worklist.Message{
		{ID: "q", Role: worklist.RoleUser, Content: "q", At: now.Add(-time.Hour)},
		{ID: "a", Role: worklist.RoleAgent, ReplyTo: "q", Content: "a", At: now.Add(-59 * time.Minute)},
	}}
	out := hideAllThread(t, answered)
	if !strings.Contains(out, form) || !strings.Contains(out, `name="key" value="gh-7"`) || !strings.Contains(out, ">Hide all</button>") {
		t.Fatalf("an answered thread offers Hide all, naming the item shown, got:\n%s", out)
	}
	allHidden := answered
	allHidden.Thread = []worklist.Message{answered.Thread[0], answered.Thread[1]}
	allHidden.Thread[0].Hidden, allHidden.Thread[1].Hidden = true, true
	if strings.Contains(hideAllThread(t, allHidden), form) {
		t.Fatal("nothing left to hide: no Hide all")
	}
	pending := answered
	pending.Thread = append([]worklist.Message{}, answered.Thread...)
	pending.Thread = append(pending.Thread, worklist.Message{ID: "p", Role: worklist.RoleUser, Content: "next", At: now.Add(-time.Minute)})
	if strings.Contains(hideAllThread(t, pending), form) {
		t.Fatal("no Hide all while a reply is pending")
	}
	hidden := answered
	hidden.Meta.HiddenAt = now
	if strings.Contains(hideAllThread(t, hidden), form) {
		t.Fatal("a hidden item's read-only thread offers no Hide all")
	}
}

// Every marker Hide all can hide (a draft, 2nd-opinion or consensus request, a
// notice) offers its own Unhide once hidden, so each turn can be brought back.
func TestHiddenMarkersOfferUnhide(t *testing.T) {
	old := time.Now().Add(-time.Hour).UTC()
	it := worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "A PR", IssueID: 7}, Thread: []worklist.Message{
		{ID: "d", Role: worklist.RoleUser, Kind: worklist.KindDraftReviewRequest, Content: "draft", At: old},
		{ID: "s", Role: worklist.RoleUser, Kind: worklist.KindReviewRequest, Content: worklist.IndependentReviewPrompt, At: old},
		{ID: "c", Role: worklist.RoleUser, Kind: worklist.KindSynthesisRequest, Content: "compare", At: old},
		{ID: "n", Role: worklist.RoleAgent, ReplyTo: "c", Notice: worklist.NoticePanelInputs, Content: "a review is missing", At: old},
		{ID: "r", Role: worklist.RoleAgent, Notice: worklist.NoticeReconnect, Content: "sign in", At: old},
	}}
	if !it.HideAll(old.Add(time.Hour), time.Minute) {
		t.Fatal("HideAll hides the markers")
	}
	out := hideAllThread(t, it)
	for _, key := range []string{"d", "s", "c", "n", "r"} {
		if !strings.Contains(out, `name="msg" value="`+key+`">
  <input type="hidden" name="hidden" value="false">`) {
			t.Errorf("hidden marker %s offers no Unhide, got:\n%s", key, out)
		}
	}
	if !strings.Contains(out, "Hidden consensus request") {
		t.Error("a hidden consensus request is shown, so it can be unhidden")
	}
}

// A Hide all that finds the last visible turn already hidden (another tab hid it
// meanwhile) still saves its mark, so a late answer to it lands hidden.
func TestHideAllSavesMarkOnly(t *testing.T) {
	store := worklist.NewMemoryStore()
	store.Seed("u1", worklist.WorkItem{ID: "pr1", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{IssueID: 1},
		Thread: []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "q", At: time.Now().Add(-10 * time.Minute), Hidden: true, HiddenRev: 1}}})
	h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: store, pipeline: &recordPipeline{}, convEnabled: true, now: time.Now}
	if rec := postHideAll(h, "id=pr1&key=gh-1"); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303", rec.Code)
	}
	it, _, _ := store.Get(context.Background(), "u1", "pr1")
	if q := it.Thread[0]; !q.HiddenByAll || q.HiddenRev != 1 {
		t.Fatalf("the mark is saved, revision kept; got %+v", q)
	}
	if ok, _ := worklist.AppendReply(&it, "q", worklist.Message{ID: "late", Content: "late"}); !ok || !it.Thread[1].Hidden {
		t.Fatalf("a late answer lands hidden, got %+v", it.Thread)
	}
}

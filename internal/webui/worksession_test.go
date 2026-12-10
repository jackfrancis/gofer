package webui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// sessionPipeline is recordPipeline that also dispatches work session turns.
type sessionPipeline struct {
	recordPipeline
	sessionTurns []string // "session/turn", in order
	sessionErr   error
	running      bool
}

func (p *sessionPipeline) ConverseSession(_ context.Context, _, sessionID, turn, _, _ string) error {
	p.sessionTurns = append(p.sessionTurns, sessionID+"/"+turn)
	return p.sessionErr
}

func (p *sessionPipeline) SessionRunning(context.Context, string, string, string) bool {
	return p.running
}

const sessionOwner = "github:7"

// sessionHarness is a radar of three items, two in kubernetes/test-infra (one titled
// with CAPZ) and one in kubernetes/kubernetes, with work sessions on.
type sessionHarness struct {
	t     *testing.T
	h     *Handler
	pipe  *sessionPipeline
	store *worklist.MemoryStore
	ws    *worksession.MemoryStore
	now   time.Time
}

func newSessionHarness(t *testing.T) *sessionHarness {
	t.Helper()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := worklist.NewMemoryStore()
	item := func(id, repo string, n int, title, author string) worklist.WorkItem {
		return worklist.WorkItem{ID: id, Type: worklist.TypePullRequest,
			GitHub:  worklist.GitHubRef{Repo: repo, Number: n, Title: title, Author: author, IssueID: int64(n), State: "open"},
			Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonReviewRequested}}}
	}
	store.Seed(sessionOwner,
		item("ti-1", "kubernetes/test-infra", 38431, "Add CAPZ jobs for 1.34", "marosset"),
		item("ti-2", "kubernetes/test-infra", 38500, "Bump prow", "someone"),
		item("k-1", "kubernetes/kubernetes", 1200, "Fix kubelet", "marosset"))
	pipe := &sessionPipeline{}
	h := New(fakeSessions{&session.User{ID: sessionOwner, Provider: "github", Login: "me"}}, store, pipe, nil, true,
		[]ModelOption{{Value: "c|m1", Label: "m1", Endpoint: "https://e", Model: "m1"}, {Value: "c|m2", Label: "m2", Endpoint: "https://e", Model: "m2", Effort: true}})
	h.now = func() time.Time { return now }
	ws := worksession.NewMemoryStore()
	h.UseWorkSessions(ws)
	return &sessionHarness{t: t, h: h, pipe: pipe, store: store, ws: ws, now: now}
}

// add puts items on the radar beside those already there.
func (s *sessionHarness) add(items ...worklist.WorkItem) {
	s.t.Helper()
	if err := s.store.Upsert(context.Background(), sessionOwner, items...); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sessionHarness) do(method, target string, form url.Values, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	s.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// key is the session key the radar's box shows for the filters and search.
func (s *sessionHarness) key(q url.Values) string {
	s.t.Helper()
	rec := s.do(http.MethodGet, "/sessions/panel?"+q.Encode(), nil, s.h.SessionPanel)
	if rec.Code != http.StatusOK {
		s.t.Fatalf("panel: status %d", rec.Code)
	}
	body := rec.Body.String()
	_, rest, ok := strings.Cut(body, `name="key" value="`)
	if !ok {
		s.t.Fatalf("panel offers no session to start:\n%s", body)
	}
	k, _, _ := strings.Cut(rest, `"`)
	return k
}

func (s *sessionHarness) sessions() []worksession.Summary {
	s.t.Helper()
	sums, err := s.ws.List(context.Background(), sessionOwner)
	if err != nil {
		s.t.Fatal(err)
	}
	return sums
}

// The radar shows the box for what it shows, with the Work Sessions link; a message
// sent from it starts a session about exactly the items the filters and the search
// select, keyed by both, and dispatches a run for it.
func TestWorkSessionStartsFromRadar(t *testing.T) {
	s := newSessionHarness(t)
	page := s.do(http.MethodGet, "/", nil, s.h.Index)
	body := page.Body.String()
	if !strings.Contains(body, `id="work-session"`) || !strings.Contains(body, `href="/sessions"`) || !strings.Contains(body, "Ask the assistant about the 3 items") {
		t.Fatalf("the radar should show the work session box for its 3 items and link Work Sessions:\n%s", body)
	}

	filters := url.Values{"scope": {encodeSelection(map[string]bool{"kubernetes/test-infra": true})}, "q": {"  CAPZ "}}
	key := s.key(filters)
	form := url.Values{"content": {"which first?"}, "choice": {"c|m2"}, "effort": {"max"}, "key": {key}}
	for k, v := range filters {
		form[k] = v
	}
	rec := s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/#work-session" {
		t.Fatalf("post: status %d to %q, want 303 to the box", rec.Code, rec.Header().Get("Location"))
	}
	sums := s.sessions()
	if len(sums) != 1 || sums[0].ID != key {
		t.Fatalf("want one session %s, got %+v", key, sums)
	}
	got, _, _ := s.ws.Get(context.Background(), sessionOwner, key)
	if len(got.Items) != 1 || got.Items[0].ID != "ti-1" || got.Filters.Search != "capz" || got.Filters.Projects.All || !got.Filters.Labels.All {
		t.Fatalf("the session covers the CAPZ item under the test-infra filter, got %+v", got)
	}
	if len(got.Thread) != 1 || got.Thread[0].Content != "which first?" || got.Thread[0].Effort != worklist.EffortMax {
		t.Fatalf("the message is stored, at max effort for a model that takes it, got %+v", got.Thread)
	}
	if len(s.pipe.sessionTurns) != 1 || s.pipe.sessionTurns[0] != key+"/"+got.Thread[0].ID {
		t.Fatalf("one run answers it, got %v", s.pipe.sessionTurns)
	}

	// The box for the same filters now shows the conversation, pending.
	panel := s.do(http.MethodGet, "/sessions/panel?"+filters.Encode(), nil, s.h.SessionPanel).Body.String()
	if !strings.Contains(panel, "which first?") || !strings.Contains(panel, `data-pending="1"`) || !strings.Contains(panel, "Open full page") {
		t.Fatalf("the box shows the session, pending:\n%s", panel)
	}
	// Another search is another session: a fresh box.
	other := s.key(url.Values{"scope": filters["scope"]})
	if other == key {
		t.Fatal("another search must be another session")
	}
	if p := s.do(http.MethodGet, "/sessions/panel?scope="+url.QueryEscape(filters.Get("scope")), nil, s.h.SessionPanel).Body.String(); strings.Contains(p, "which first?") {
		t.Fatal("another search shows a fresh box, not the earlier conversation")
	}
}

// A message whose box was about other items than the filters select now (a refresh
// landed) is not sent, and is offered back.
func TestWorkSessionRefusesChangedItems(t *testing.T) {
	s := newSessionHarness(t)
	q := url.Values{"scope": {encodeSelection(map[string]bool{"kubernetes/test-infra": true})}}
	key := s.key(q)
	// A new test-infra item lands.
	s.add(worklist.WorkItem{ID: "ti-3", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "kubernetes/test-infra", Number: 9, Title: "flake", IssueID: 9, State: "open"},
		Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonAssignee}}})
	form := url.Values{"content": {"hello"}, "key": {key}, "scope": q["scope"]}
	rec := s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("want 409 offering the message back, got %d:\n%s", rec.Code, rec.Body.String())
	}
	if len(s.sessions()) != 0 || len(s.pipe.sessionTurns) != 0 {
		t.Fatal("nothing is stored or dispatched")
	}
}

// Over worksession.MaxItems the box asks for narrower filters, and a post is refused.
func TestWorkSessionTooManyItems(t *testing.T) {
	s := newSessionHarness(t)
	for i := range worksession.MaxItems {
		s.add(worklist.WorkItem{ID: fmt.Sprintf("x-%d", i), Type: worklist.TypeIssue,
			GitHub:  worklist.GitHubRef{Repo: "o/r", Number: 100 + i, Title: "t", IssueID: int64(100 + i), State: "open"},
			Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonAssignee}}})
	}
	panel := s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel).Body.String()
	if !strings.Contains(panel, "Narrow them to 50 or fewer") || strings.Contains(panel, "<textarea") {
		t.Fatalf("over the bound the box offers no composer:\n%s", panel)
	}
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"hi"}, "key": {"0123456789abcdef0123456789abcdef"}}, s.h.SessionPost)
	if rec.Code != http.StatusConflict || len(s.sessions()) != 0 {
		t.Fatalf("a post over the bound is refused, got %d", rec.Code)
	}
}

// A run the backend certainly refused takes the message back out of the session and
// offers it to send again.
func TestWorkSessionRefusedRunDropsTurn(t *testing.T) {
	s := newSessionHarness(t)
	s.pipe.sessionErr = fmt.Errorf("full: %w", ingest.ErrNotAccepted)
	key := s.key(url.Values{})
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"anything?"}, "key": {key}}, s.h.SessionPost)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "anything?") {
		t.Fatalf("want 503 offering the message back, got %d", rec.Code)
	}
	got, found, _ := s.ws.Get(context.Background(), sessionOwner, key)
	if !found || len(got.Thread) != 0 {
		t.Fatalf("the refused turn is removed, got %+v", got.Thread)
	}
}

// A session's page shows its filters, its items and the conversation, continues it,
// says when the radar shows other items for the same filters, and offers Retry for a
// turn no run is answering. The Work Sessions page lists it; Delete removes it.
func TestWorkSessionPageListAndDelete(t *testing.T) {
	s := newSessionHarness(t)
	q := url.Values{"authors": {encodeAuthors(&authorSelection{logins: map[string]bool{"marosset": true}})}}
	key := s.key(q)
	form := url.Values{"content": {"compare these"}, "key": {key}, "authors": q["authors"]}
	s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost)

	list := s.do(http.MethodGet, "/sessions", nil, s.h.Sessions).Body.String()
	for _, want := range []string{"compare these", "authors: marosset", "kubernetes/test-infra #38431", "kubernetes/kubernetes #1200", "/sessions/view?id=" + key} {
		if !strings.Contains(list, want) {
			t.Fatalf("the Work Sessions page should show %q:\n%s", want, list)
		}
	}

	view := s.do(http.MethodGet, "/sessions/view?id="+key, nil, s.h.SessionView).Body.String()
	if !strings.Contains(view, "compare these") || !strings.Contains(view, `name="session" value="`+key+`"`) || strings.Contains(view, "now shows other items") {
		t.Fatalf("the session page shows the conversation and its composer:\n%s", view)
	}
	// Continue from the page.
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"and then?"}, "session": {key}}, s.h.SessionPost)
	if rec.Header().Get("Location") != sessionURL(key)+threadEnd {
		t.Fatalf("a post from the page returns to it, got %q", rec.Header().Get("Location"))
	}
	got, _, _ := s.ws.Get(context.Background(), sessionOwner, key)
	if len(got.Thread) != 2 || len(s.pipe.sessionTurns) != 2 {
		t.Fatalf("the follow-up is stored and dispatched, got %d turns, %v", len(got.Thread), s.pipe.sessionTurns)
	}

	// marosset opens another item: the radar now shows other items for the filters.
	s.add(worklist.WorkItem{ID: "k-2", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "kubernetes/kubernetes", Number: 1300, Title: "New", Author: "marosset", IssueID: 1300, State: "open"},
		Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonAssignee}}})
	// And the last turn has waited past the window with no run on it.
	s.h.now = func() time.Time { return s.now.Add(time.Hour) }
	view = s.do(http.MethodGet, "/sessions/view?id="+key, nil, s.h.SessionView).Body.String()
	if !strings.Contains(view, "now shows other items") || !strings.Contains(view, `action="/sessions/retry"`) {
		t.Fatalf("the page says the radar moved on and offers Retry:\n%s", view)
	}
	last := got.Thread[1].ID
	s.do(http.MethodPost, "/sessions/retry", url.Values{"session": {key}, "turn": {last}, "back": {"page"}}, s.h.SessionRetry)
	if n := len(s.pipe.sessionTurns); n != 3 || s.pipe.sessionTurns[2] != key+"/"+last {
		t.Fatalf("Retry dispatches the stalled turn again, got %v", s.pipe.sessionTurns)
	}
	// The continued session still covers its original items, and the radar's box for
	// the same filters is a new session.
	if newKey := s.key(q); newKey == key {
		t.Fatal("other items under the same filters are another session")
	}

	rec = s.do(http.MethodPost, "/sessions/delete", url.Values{"session": {key}}, s.h.SessionDelete)
	if rec.Header().Get("Location") != "/sessions" || len(s.sessions()) != 0 {
		t.Fatalf("Delete removes the session, got %q, %d left", rec.Header().Get("Location"), len(s.sessions()))
	}
}

// Without a session store, or with the conversation off, nothing is offered.
func TestWorkSessionsOff(t *testing.T) {
	s := newSessionHarness(t)
	s.h.workSessions = nil
	body := s.do(http.MethodGet, "/", nil, s.h.Index).Body.String()
	if strings.Contains(body, `id="work-session"`) || strings.Contains(body, `href="/sessions"`) {
		t.Fatal("no box and no link without work sessions")
	}
	if rec := s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel); rec.Code != http.StatusNotFound {
		t.Fatalf("the panel read answers 404, got %d", rec.Code)
	}
}

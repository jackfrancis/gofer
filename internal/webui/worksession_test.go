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
	sessionTurns  []string // "session/turn", in order
	sessionModels []string // the model each was sent to
	sessionErr    error
	running       bool
	duringSubmit  func() // runs while a dispatch is out, before it returns
	duringProbe   func() // runs while a run's status is asked, before the answer
	probes        []bool // each SessionRunning call's probe flag, in order
}

func (p *sessionPipeline) ConverseSession(_ context.Context, _, sessionID, turn, _, model string) error {
	p.sessionTurns = append(p.sessionTurns, sessionID+"/"+turn)
	p.sessionModels = append(p.sessionModels, model)
	if p.duringSubmit != nil {
		p.duringSubmit()
	}
	return p.sessionErr
}

func (p *sessionPipeline) SessionRunning(_ context.Context, _, _, _ string, probe bool) bool {
	p.probes = append(p.probes, probe)
	if p.duringProbe != nil {
		p.duringProbe()
	}
	return p.running
}

// ctxSessionStore is a session store that, like SQLite, refuses work on a done context.
type ctxSessionStore struct{ *worksession.MemoryStore }

func (c ctxSessionStore) Update(ctx context.Context, owner, id string, fn func(*worksession.Session, bool) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.MemoryStore.Update(ctx, owner, id, fn)
}

func (c ctxSessionStore) Evict(ctx context.Context, owner string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.MemoryStore.Evict(ctx, owner, now)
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
	// lastShown are the rows the page showed when key last read the box: a radar post
	// that names none sends these, as session.js sends the page's.
	lastShown []string
	failGets  bool // failingGetStore's switch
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

// shownNow are the rows the radar shows now for the filters and search q names, as
// session.js reads them from the page (their data-member tokens).
func (s *sessionHarness) shownNow(q url.Values) []string {
	s.t.Helper()
	res, err := worklist.Resolve(context.Background(), s.h.store, s.h.pipeline, s.h.now(), sessionOwner, worklist.DefaultSort, true)
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, it := range sessionItems(res, scopeFromValues(q), worksession.NormalizeSearch(q.Get("q"))) {
		out = append(out, worksession.Token(it))
	}
	if len(out) > worksession.MaxItems+1 {
		out = out[:worksession.MaxItems+1]
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

// do serves a request as the page would send it: every session form and read names
// the signed-in account unless the test names one, a radar read names the rows the
// radar shows now, and a radar post the rows key last read the box with.
func (s *sessionHarness) do(method, target string, form url.Values, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	s.t.Helper()
	if path, raw, _ := strings.Cut(target, "?"); path == "/sessions/panel" {
		q, _ := url.ParseQuery(raw)
		if !q.Has("account") {
			q.Set("account", sessionOwner)
		}
		if !q.Has("id") && !q.Has("shown") {
			q["shown"] = s.shownNow(q)
		}
		target = path + "?" + q.Encode()
	}
	if form != nil && strings.HasPrefix(target, "/sessions/") {
		if !form.Has("account") {
			form.Set("account", sessionOwner)
		}
		if target == "/sessions/message" && !form.Has("session") && !form.Has("shown") {
			if s.lastShown != nil {
				form["shown"] = s.lastShown
			} else {
				form["shown"] = s.shownNow(form)
			}
		}
	}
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
	s.lastShown = s.shownNow(q)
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
// offers it to send again; a session that send created is gone with it. At the bound,
// it costs no saved conversation: only a send whose run may have started drops the
// least recently active session.
func TestWorkSessionRefusedRunDropsTurn(t *testing.T) {
	s := newSessionHarness(t)
	ctx := context.Background()
	for i := range worksession.MaxSessions {
		id := fmt.Sprintf("%032x", i+1)
		at := s.now.Add(-time.Duration(worksession.MaxSessions-i) * time.Minute)
		if err := s.ws.Update(ctx, sessionOwner, id, func(cur *worksession.Session, _ bool) (bool, error) {
			cur.UpdatedAt = at
			return true, cur.AppendUser(worklist.Message{ID: "q", Content: "saved", At: at}, worksession.Choice{})
		}); err != nil {
			t.Fatal(err)
		}
	}
	oldest := fmt.Sprintf("%032x", 1)
	s.pipe.sessionErr = fmt.Errorf("full: %w", ingest.ErrNotAccepted)
	key := s.key(url.Values{})
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"anything?"}, "key": {key}}, s.h.SessionPost)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "anything?") {
		t.Fatalf("want 503 offering the message back, got %d", rec.Code)
	}
	if _, found, _ := s.ws.Get(ctx, sessionOwner, key); found {
		t.Fatal("a session whose only turn was refused is not kept")
	}
	if _, found, _ := s.ws.Get(ctx, sessionOwner, oldest); !found || len(s.sessions()) != worksession.MaxSessions {
		t.Fatalf("a refused send drops no saved session, %d left", len(s.sessions()))
	}
	// Accepted, the new session stays and the least recently active goes.
	s.pipe.sessionErr = nil
	if rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"anything?"}, "key": {key}}, s.h.SessionPost); rec.Code != http.StatusSeeOther {
		t.Fatalf("post: %d", rec.Code)
	}
	if got, found, _ := s.ws.Get(ctx, sessionOwner, key); !found || got.Provisional {
		t.Fatalf("the accepted session is kept, and counts toward the bound now (provisional %v)", got.Provisional)
	}
	if _, found, _ := s.ws.Get(ctx, sessionOwner, oldest); found || len(s.sessions()) != worksession.MaxSessions {
		t.Fatalf("past the bound the least recently active goes, %d left", len(s.sessions()))
	}
}

// The box is bound to the rows the page shows: a read naming rows from before a
// refresh landed says the page is behind and offers no composer, and a post naming
// them is refused, its text offered back, even though its key is still valid for the
// newer items' filters.
func TestWorkSessionFollowsTheRowsShown(t *testing.T) {
	s := newSessionHarness(t)
	q := url.Values{"scope": {encodeSelection(map[string]bool{"kubernetes/test-infra": true})}, "q": {"capz"}}
	seen := s.shownNow(q) // the page shows one CAPZ row
	s.add(worklist.WorkItem{ID: "ti-9", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "kubernetes/test-infra", Number: 38600, Title: "More CAPZ jobs", IssueID: 38600, State: "open"},
		Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonReviewRequested}}})
	stale := url.Values{"scope": q["scope"], "q": q["q"], "shown": seen}
	panel := s.do(http.MethodGet, "/sessions/panel?"+stale.Encode(), nil, s.h.SessionPanel).Body.String()
	if !strings.Contains(panel, `data-state="behind"`) || strings.Contains(panel, "<textarea") {
		t.Fatalf("rows from before the refresh: the box says the page is behind, with no composer:\n%s", panel)
	}
	key := s.key(q) // the box gofer would offer now, for both CAPZ items
	form := url.Values{"content": {"about the one I see"}, "key": {key}, "scope": q["scope"], "q": q["q"], "shown": seen}
	rec := s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "about the one I see") || !strings.Contains(rec.Body.String(), "items you have not seen") {
		t.Fatalf("a post naming other rows is refused and offered back, got %d:\n%s", rec.Code, rec.Body.String())
	}
	if len(s.sessions()) != 0 || len(s.pipe.sessionTurns) != 0 {
		t.Fatal("nothing is stored or dispatched")
	}
	// Once the page shows both rows, the same post is sent.
	form["shown"] = s.shownNow(q)
	if rec := s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost); rec.Code != http.StatusSeeOther || len(s.sessions()) != 1 {
		t.Fatalf("with the rows shown, the post is sent, got %d", rec.Code)
	}
}

// Every session form and read is bound to the account the page was rendered for: one
// from a page of another account (another tab signed in as someone else since) saves,
// sends, deletes and echoes nothing.
func TestWorkSessionRefusesAnotherAccountsPage(t *testing.T) {
	s := newSessionHarness(t)
	key := s.key(url.Values{})
	form := url.Values{"content": {"private draft"}, "key": {key}, "account": {"github:99"}}
	rec := s.do(http.MethodPost, "/sessions/message", form, s.h.SessionPost)
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "private draft") {
		t.Fatalf("another account's form: want 409 echoing nothing, got %d:\n%s", rec.Code, rec.Body.String())
	}
	if len(s.sessions()) != 0 || len(s.pipe.sessionTurns) != 0 {
		t.Fatal("nothing is stored or dispatched")
	}
	if rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"private draft"}, "key": {key}, "account": {""}}, s.h.SessionPost); rec.Code != http.StatusConflict {
		t.Fatalf("a form naming no account is refused too, got %d", rec.Code)
	}
	if rec := s.do(http.MethodGet, "/sessions/panel?account=github:99", nil, s.h.SessionPanel); rec.Code != http.StatusConflict {
		t.Fatalf("another account's read: want 409, got %d", rec.Code)
	}
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"mine"}, "key": {key}}, s.h.SessionPost)
	last := s.pipe.sessionTurns[0]
	s.h.now = func() time.Time { return s.now.Add(time.Hour) }
	_, turn, _ := strings.Cut(last, "/")
	s.do(http.MethodPost, "/sessions/retry", url.Values{"session": {key}, "turn": {turn}, "account": {"github:99"}}, s.h.SessionRetry)
	s.do(http.MethodPost, "/sessions/delete", url.Values{"session": {key}, "account": {"github:99"}}, s.h.SessionDelete)
	if len(s.pipe.sessionTurns) != 1 || len(s.sessions()) != 1 {
		t.Fatalf("another account's Retry and Delete do nothing, got %v, %d sessions", s.pipe.sessionTurns, len(s.sessions()))
	}
}

// Retry sends a stalled turn to the model it was first sent to, offered first on the
// Retry form; picking another there sends it there.
func TestWorkSessionRetryKeepsTheModel(t *testing.T) {
	s := newSessionHarness(t)
	key := s.key(url.Values{})
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"hi"}, "key": {key}, "choice": {"c|m2"}}, s.h.SessionPost)
	_, turn, _ := strings.Cut(s.pipe.sessionTurns[0], "/")
	s.h.now = func() time.Time { return s.now.Add(time.Hour) }
	view := s.do(http.MethodGet, "/sessions/view?id="+key, nil, s.h.SessionView).Body.String()
	retryForm := view[strings.Index(view, `action="/sessions/retry"`):]
	retryForm = retryForm[:strings.Index(retryForm, "</form>")]
	if !strings.Contains(retryForm, `value="c|m2" selected`) {
		t.Fatalf("Retry offers the turn's model first:\n%s", retryForm)
	}
	s.do(http.MethodPost, "/sessions/retry", url.Values{"session": {key}, "turn": {turn}}, s.h.SessionRetry)
	s.do(http.MethodPost, "/sessions/retry", url.Values{"session": {key}, "turn": {turn}, "choice": {"c|m1"}}, s.h.SessionRetry)
	if len(s.pipe.sessionModels) != 3 || s.pipe.sessionModels[1] != "m2" || s.pipe.sessionModels[2] != "m1" {
		t.Fatalf("Retry sends to the turn's model unless the form picks one, got %v", s.pipe.sessionModels)
	}
}

// A title search longer than a session records starts none: the box says so, once
// (it is not cut, so the page's search and the server's agree), and a post is refused.
func TestWorkSessionSearchTooLong(t *testing.T) {
	s := newSessionHarness(t)
	long := strings.Repeat("a", worksession.MaxSearchBytes+1)
	panel := s.do(http.MethodGet, "/sessions/panel?"+url.Values{"q": {long}}.Encode(), nil, s.h.SessionPanel).Body.String()
	if !strings.Contains(panel, `data-state="toolong"`) || strings.Contains(panel, "<textarea") {
		t.Fatalf("an overlong search starts no session:\n%s", panel)
	}
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"hi"}, "key": {"0123456789abcdef0123456789abcdef"}, "q": {long}}, s.h.SessionPost)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "too long") {
		t.Fatalf("an overlong search's post is refused, got %d", rec.Code)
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
	// A send from a page rendered before they were turned off offers the text back.
	rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"keep me"}, "key": {"x"}}, s.h.SessionPost)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "keep me") {
		t.Fatalf("the message is offered back, got %d:\n%s", rec.Code, rec.Body.String())
	}
}

// A failed session read is not a missing session: the session page's read answers
// 503 (session.js reads again), never 404 (deleted, which stops it); the radar's box
// says it could not read the conversation and polls, never an empty composer; and
// the session page is an error to retry, never "gone".
func TestWorkSessionReadFailureIsRetryable(t *testing.T) {
	s := newSessionHarness(t)
	s.h.UseWorkSessions(failingGetStore{s.ws, &s.failGets})
	key := s.key(url.Values{})
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"which first?"}, "key": {key}}, s.h.SessionPost)
	s.failGets = true
	if rec := s.do(http.MethodGet, "/sessions/panel?id="+url.QueryEscape(key), nil, s.h.SessionPanel); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("the page's read answers 503, got %d", rec.Code)
	}
	if rec := s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("the radar box's read answers 503, got %d", rec.Code)
	}
	body := s.do(http.MethodGet, "/", nil, s.h.Index).Body.String()
	if !strings.Contains(body, `data-state="unread"`) || !strings.Contains(body, "could not read this work session") ||
		strings.Contains(body, `name="content"`) || !strings.Contains(body, `data-pending="1"`) {
		t.Fatalf("the radar's box says it could not read the session, offers no composer, and reads again:\n%s", body)
	}
	rec := s.do(http.MethodGet, "/sessions/view?id="+url.QueryEscape(key), nil, s.h.SessionView)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "is gone") {
		t.Fatalf("the session page is an error to retry, got %d:\n%s", rec.Code, rec.Body.String())
	}
	s.failGets = false
	if rec := s.do(http.MethodGet, "/sessions/panel?id="+url.QueryEscape(key), nil, s.h.SessionPanel); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "which first?") {
		t.Fatalf("the next read serves the conversation, got %d", rec.Code)
	}
}

// fillSessions stores n confirmed sessions, the oldest first, and returns the oldest's ID.
func (s *sessionHarness) fillSessions(n int) string {
	s.t.Helper()
	for i := range n {
		id := fmt.Sprintf("%032x", i+1)
		at := s.now.Add(-time.Duration(n-i) * time.Minute)
		if err := s.ws.Update(context.Background(), sessionOwner, id, func(cur *worksession.Session, _ bool) (bool, error) {
			cur.UpdatedAt, cur.CreatedAt = at, at
			return true, cur.AppendUser(worklist.Message{ID: "q", Content: "saved", At: at}, worksession.Choice{})
		}); err != nil {
			s.t.Fatal(err)
		}
	}
	return fmt.Sprintf("%032x", 1)
}

// A late dispatch confirms only the session its own turn is in: when that session
// was deleted and started again under the same filters (the same key) while the
// dispatch was out, the replacement stays provisional, and nothing is evicted for it.
// Its own refusal then leaves MaxSessions.
func TestWorkSessionLateDispatchConfirmsOnlyItsTurn(t *testing.T) {
	s := newSessionHarness(t)
	ctx := context.Background()
	oldest := s.fillSessions(worksession.MaxSessions)
	key := s.key(url.Values{})
	s.pipe.duringSubmit = func() {
		s.pipe.duringSubmit = nil
		// The owner deletes the new session, and another tab starts it again.
		if err := s.ws.Delete(ctx, sessionOwner, key); err != nil {
			t.Fatal(err)
		}
		if err := s.ws.Update(ctx, sessionOwner, key, func(cur *worksession.Session, _ bool) (bool, error) {
			cur.Provisional, cur.CreatedAt, cur.UpdatedAt = true, s.now, s.now
			return true, cur.AppendUser(worklist.Message{ID: "other-tab", Content: "again", At: s.now}, worksession.Choice{})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"first"}, "key": {key}}, s.h.SessionPost); rec.Code != http.StatusSeeOther {
		t.Fatalf("post: %d", rec.Code)
	}
	got, found, _ := s.ws.Get(ctx, sessionOwner, key)
	if !found || !got.Provisional {
		t.Fatalf("the replacement is not confirmed by another send's dispatch, got %+v", got)
	}
	if _, found, _ := s.ws.Get(ctx, sessionOwner, oldest); !found {
		t.Fatal("nothing is evicted for a session this send did not confirm")
	}
	// The replacement's own dispatch is refused: its turn goes, and so does it.
	if err := s.ws.Update(ctx, sessionOwner, key, func(cur *worksession.Session, _ bool) (bool, error) {
		return cur.DropTurn("other-tab"), nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(s.sessions()); n != worksession.MaxSessions {
		t.Fatalf("want %d saved sessions, got %d", worksession.MaxSessions, n)
	}
}

// What follows a dispatch finishes after the browser has gone: a refused first send
// whose request was canceled still takes its turn back, leaving no provisional
// session.
func TestWorkSessionRefusedAfterDisconnect(t *testing.T) {
	s := newSessionHarness(t)
	s.h.UseWorkSessions(ctxSessionStore{s.ws})
	key := s.key(url.Values{})
	reqCtx, cancel := context.WithCancel(context.Background())
	s.pipe.sessionErr = fmt.Errorf("full: %w", ingest.ErrNotAccepted)
	s.pipe.duringSubmit = cancel // the browser goes while the dispatch is out
	form := url.Values{"content": {"hello"}, "key": {key}, "account": {sessionOwner}, "shown": s.lastShown}
	req := httptest.NewRequest(http.MethodPost, "/sessions/message", strings.NewReader(form.Encode())).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.h.SessionPost(httptest.NewRecorder(), req)
	if _, found, _ := s.ws.Get(context.Background(), sessionOwner, key); found {
		t.Fatal("the refused turn is taken back after the request was canceled")
	}
}

// A reply that lands while gofer asks whether the run ended is shown, with no Retry:
// the session is read again before a turn is called stalled.
func TestWorkSessionReplyDuringProbe(t *testing.T) {
	s := newSessionHarness(t)
	ctx := context.Background()
	key := s.key(url.Values{})
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"which first?"}, "key": {key}}, s.h.SessionPost)
	_, turn, _ := strings.Cut(s.pipe.sessionTurns[0], "/")
	s.h.now = func() time.Time { return s.now.Add(time.Hour) }
	s.pipe.duringProbe = func() {
		if err := s.ws.Update(ctx, sessionOwner, key, func(cur *worksession.Session, _ bool) (bool, error) {
			return cur.ApplyReply(turn, worklist.Message{Content: "Start with test-infra.", At: s.now}, s.now), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	panel := s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel).Body.String()
	if !strings.Contains(panel, "Start with test-infra.") || strings.Contains(panel, `action="/sessions/retry"`) {
		t.Fatalf("the answer that landed is shown, with no Retry:\n%s", panel)
	}
}

// The radar's first render asks the backend nothing about a session's run, however
// old the unanswered turn: the run gofer records as live is shown pending, and the
// box's own poll asks, bounded.
func TestWorkSessionRadarRenderIsLocal(t *testing.T) {
	s := newSessionHarness(t)
	key := s.key(url.Values{})
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"which first?"}, "key": {key}}, s.h.SessionPost)
	s.h.now = func() time.Time { return s.now.Add(6 * time.Minute) }
	s.pipe.running, s.pipe.probes = true, nil
	body := s.do(http.MethodGet, "/", nil, s.h.Index).Body.String()
	if !strings.Contains(body, "which first?") || !strings.Contains(body, `data-pending="1"`) {
		t.Fatalf("the radar shows the conversation pending:\n%s", body)
	}
	for _, p := range s.pipe.probes {
		if p {
			t.Fatalf("the radar's render asked the backend: %v", s.pipe.probes)
		}
	}
	page := s.do(http.MethodGet, "/sessions/view?id="+url.QueryEscape(key), nil, s.h.SessionView).Body.String()
	if !strings.Contains(page, "check=1") {
		t.Fatalf("the page's no-script refresh asks for a check:\n%s", page)
	}
	for _, p := range s.pipe.probes {
		if p {
			t.Fatalf("the session page's first render asked the backend: %v", s.pipe.probes)
		}
	}
	s.pipe.probes = nil
	s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel)
	s.do(http.MethodGet, "/sessions/view?id="+url.QueryEscape(key)+"&check=1", nil, s.h.SessionView)
	if len(s.pipe.probes) != 2 || !s.pipe.probes[0] || !s.pipe.probes[1] {
		t.Fatalf("the box's poll and the no-script check ask the backend, got %v", s.pipe.probes)
	}
}

// A follow-up accepted from the session's own page confirms a session whose first
// send's dispatch is still out: when that first send is then refused, the
// conversation stays, confirmed, and the bound holds.
func TestWorkSessionPageSendConfirms(t *testing.T) {
	s := newSessionHarness(t)
	ctx := context.Background()
	oldest := s.fillSessions(worksession.MaxSessions)
	key := s.key(url.Values{})
	s.pipe.duringSubmit = func() {
		s.pipe.duringSubmit = nil
		if rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"and then?"}, "session": {key}}, s.h.SessionPost); rec.Code != http.StatusSeeOther {
			t.Fatalf("follow-up: %d", rec.Code)
		}
		s.pipe.sessionErr = fmt.Errorf("full: %w", ingest.ErrNotAccepted) // the first send's answer
	}
	if rec := s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"first"}, "key": {key}}, s.h.SessionPost); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("the first send is refused, got %d", rec.Code)
	}
	got, found, _ := s.ws.Get(ctx, sessionOwner, key)
	if !found || got.Provisional || len(got.Thread) != 1 || got.Thread[0].Content != "and then?" {
		t.Fatalf("the accepted follow-up keeps the session, confirmed, got %+v", got)
	}
	if _, found, _ := s.ws.Get(ctx, sessionOwner, oldest); found {
		t.Fatal("confirming it drops the oldest session past the bound")
	}
	if n := len(s.sessions()); n != worksession.MaxSessions {
		t.Fatalf("want %d saved sessions, got %d", worksession.MaxSessions, n)
	}
}

// Retry sends nothing for a session deleted while gofer asked whether its run ended,
// nor when the second read fails.
func TestWorkSessionRetryNotForGoneSession(t *testing.T) {
	for name, during := range map[string]func(s *sessionHarness, key string){
		"deleted": func(s *sessionHarness, key string) {
			if err := s.ws.Delete(context.Background(), sessionOwner, key); err != nil {
				s.t.Fatal(err)
			}
		},
		"read fails": func(s *sessionHarness, key string) { s.failGets = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSessionHarness(t)
			s.h.UseWorkSessions(failingGetStore{s.ws, &s.failGets})
			key := s.key(url.Values{})
			s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"which first?"}, "key": {key}}, s.h.SessionPost)
			_, turn, _ := strings.Cut(s.pipe.sessionTurns[0], "/")
			s.h.now = func() time.Time { return s.now.Add(time.Hour) }
			s.pipe.duringProbe = func() { s.pipe.duringProbe = nil; during(s, key) }
			s.do(http.MethodPost, "/sessions/retry", url.Values{"session": {key}, "turn": {turn}}, s.h.SessionRetry)
			if len(s.pipe.sessionTurns) != 1 {
				t.Fatalf("no retry is dispatched, got %v", s.pipe.sessionTurns)
			}
		})
	}
}

// failingGetStore is a session store whose reads fail once *fail is set.
type failingGetStore struct {
	*worksession.MemoryStore
	fail *bool
}

func (f failingGetStore) Get(ctx context.Context, owner, id string) (worksession.Session, bool, error) {
	if *f.fail {
		return worksession.Session{}, false, fmt.Errorf("disk on fire")
	}
	return f.MemoryStore.Get(ctx, owner, id)
}

package webui

import (
	"context"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// Work sessions (ADR 0015): a conversation about the radar items the filters and the
// title search select, from a box atop the radar. A session is keyed by those filter
// inputs and the items they selected (worksession.Key), so another filter, or another
// set of items, shows a fresh box, while the Work Sessions page (/sessions) keeps
// every session to continue.

// SessionDispatcher dispatches a work session's turns: the Pipeline (ingest.Ingestor)
// implements it, asserted in internal/server.
type SessionDispatcher interface {
	ConverseSession(ctx context.Context, ownerID, sessionID, turn, endpoint, model string) error
	// SessionRunning reports whether a run may still answer the turn. With probe
	// false it answers from what gofer already knows, asking the backend nothing (a
	// page's first render); with probe it asks about a run that still looks live.
	SessionRunning(ctx context.Context, ownerID, sessionID, turn string, probe bool) bool
}

// sessionProbeTimeout bounds the backend status read a session's own read (the box's
// poll, a no-script check, Retry) makes, as the refresh status poll is bounded: a slow
// controller delays that read, never a page's first render, which asks it nothing.
const sessionProbeTimeout = 5 * time.Second

// UseWorkSessions turns on work sessions over store, when the Pipeline dispatches
// them (SessionDispatcher) and the conversation is enabled.
func (h *Handler) UseWorkSessions(store worksession.Store) { h.workSessions = store }

// sessions returns the session store and dispatcher, and whether work sessions are on.
func (h *Handler) sessionsOn() (worksession.Store, SessionDispatcher, bool) {
	d, ok := h.pipeline.(SessionDispatcher)
	if !ok || h.workSessions == nil || !h.convEnabled {
		return nil, nil, false
	}
	return h.workSessions, d, true
}

// sessionPanel is the work session box: atop the radar for the items it shows
// (Mode "radar"), or the conversation on a session's own page (Mode "page").
type sessionPanel struct {
	Mode string // "radar" | "page"
	// State is "ready", "empty" (no items), "toomany" (over worksession.MaxItems),
	// "toolong" (a search over worksession.MaxSearchBytes), or "behind": the rows
	// the page shows are not the items gofer selects now (a refresh landed since it
	// rendered), so the page must update before a session can start, or "unread":
	// the stored session could not be read just now (a store error), so the box
	// offers no composer, says so, and reads again (it is Pending, which the script
	// polls); its own read answers 503 then, never a missing or empty session.
	State       string
	Account     string // the account the box was rendered for, which every form posts back
	Count       int    // the items the filters select
	Limit       int    // worksession.MaxItems
	ID          string // the session for this context (its key), stored or not
	Filters     worksession.Filters
	FiltersText string
	Members     []worksession.Member
	Shown       []string             // radar: the members' row tokens, posted back as the rows shown (session.js sends the page's own)
	Session     *worksession.Session // the stored session; nil while none is
	Pending     bool                 // the newest turn awaits an answer that may still come
	Stalled     bool                 // it awaits one no run is known to be working on
	StalledTurn string
	RetryChoice string // the option the stalled turn was sent to, which Retry offers first
	Options     []ModelOption
	Effort      bool
	Stale       bool // page: the radar shows other items for these filters now
	// Links follow each turn's links to the owner's GitHub items with a link to the
	// item's gofer thread (threadlinks.go); nil links nothing.
	Links *threadLinks
	// The radar's filters, posted back so the server works out the same items.
	ProjectScope, LabelScope, AuthorScope             string
	ProjectsFiltered, LabelsFiltered, AuthorsFiltered bool
}

// Thread is the conversation shown: the stored session's.
func (p *sessionPanel) Thread() []worklist.Message {
	if p == nil || p.Session == nil {
		return nil
	}
	return p.Session.Thread
}

// scopeFromValues reads the filters a form or query names as the bulk forms post
// them (scope, labels, authors), with the same strictness as formScope: an absent
// field is no filter; a present one that is not exactly one strict encoding selects
// nothing.
func scopeFromValues(v url.Values) viewScope {
	var s viewScope
	if raws, ok := v["scope"]; ok {
		s.projects = map[string]bool{}
		if len(raws) == 1 {
			if sel := parseSelection(raws[0]); sel != nil {
				s.projects = sel
			}
		}
	}
	if raws, ok := v["labels"]; ok {
		s.labels = &labelSelection{}
		if len(raws) == 1 {
			if sel := parseLabels(raws[0]); sel != nil {
				s.labels = sel
			}
		}
	}
	if raws, ok := v["authors"]; ok {
		s.authors = &authorSelection{}
		if len(raws) == 1 {
			if sel := parseAuthors(raws[0]); sel != nil {
				s.authors = sel
			}
		}
	}
	return s
}

// sessionFilters is scope and the title search q as a session records them.
func sessionFilters(scope viewScope, q string) worksession.Filters {
	f := worksession.Filters{Search: q}
	if scope.projects == nil {
		f.Projects.All = true
	}
	for k := range scope.projects {
		f.Projects.Values = append(f.Projects.Values, k)
	}
	if scope.labels == nil {
		f.Labels.All = true
	} else {
		for k := range scope.labels.names {
			f.Labels.Values = append(f.Labels.Values, k)
		}
		f.Labels.None = scope.labels.none
	}
	if scope.authors == nil {
		f.Authors.All = true
	} else {
		for k := range scope.authors.logins {
			f.Authors.Values = append(f.Authors.Values, k)
		}
		f.Authors.None = scope.authors.none
	}
	return f.Normalized()
}

// sessionItems are the radar's rows scope and the search q select: its ranked and
// waiting items, not the hidden section, nor the references attached under rows.
func sessionItems(res worklist.Resolution, scope viewScope, q string) []worklist.WorkItem {
	var out []worklist.WorkItem
	for _, it := range slices.Concat(res.Items, res.Waiting) {
		if scope.includes(it) && worksession.MatchesSearch(it.GitHub.Title, q) {
			out = append(out, it)
		}
	}
	return out
}

// newSessionPanel builds the radar's box for the items scope and q select (items),
// with the session stored for them, if any. shown, when non-nil, are the rows the
// page shows (their tokens, worksession.Token): when they are not those items, the
// box says the page is behind and offers no composer. The radar's own render passes
// nil, since its rows are those items.
func (h *Handler) newSessionPanel(ctx context.Context, user *session.User, scope viewScope, q string, items []worklist.WorkItem, shown *[]string, probe bool) *sessionPanel {
	store, _, ok := h.sessionsOn()
	if !ok {
		return nil
	}
	f := sessionFilters(scope, q)
	p := &sessionPanel{Mode: "radar", Account: user.ID, Count: len(items), Limit: worksession.MaxItems, Filters: f, FiltersText: f.Text()}
	if scope.projects != nil {
		p.ProjectsFiltered, p.ProjectScope = true, encodeSelection(scope.projects)
	}
	if scope.labels != nil {
		p.LabelsFiltered, p.LabelScope = true, encodeLabels(scope.labels)
	}
	if scope.authors != nil {
		p.AuthorsFiltered, p.AuthorScope = true, encodeAuthors(scope.authors)
	}
	var members []worksession.Member
	if len(items) <= worksession.MaxItems {
		members = worksession.Members(items)
	}
	switch {
	case worksession.SearchTooLong(q):
		p.State = "toolong"
		return p
	case shown != nil && !worksession.TokensAgree(*shown, len(items), members):
		p.State = "behind"
		return p
	case len(items) == 0:
		p.State = "empty"
		return p
	case len(items) > worksession.MaxItems:
		p.State = "toomany"
		return p
	}
	p.State = "ready"
	p.Members = members
	for _, m := range members {
		p.Shown = append(p.Shown, m.Token())
	}
	p.ID = worksession.Key(f, p.Members)
	h.fillSession(ctx, user, store, p, probe)
	return p
}

// fillSession reads the stored session p names, with its pending state (probe: see
// sessionPending), and the composer's options.
func (h *Handler) fillSession(ctx context.Context, user *session.User, store worksession.Store, p *sessionPanel, probe bool) {
	p.Options, p.Effort = h.options, effortOffered(h.options)
	s, found, err := store.Get(ctx, user.ID, p.ID)
	if err != nil {
		// Not a missing session: an empty composer here would hide a conversation
		// that is there, so the box says it could not read it, and reads again.
		slog.WarnContext(ctx, "work session not read", "user", user.ID, "session", p.ID, "err", err)
		p.State, p.Pending = "unread", true
		return
	}
	if !found {
		return
	}
	st := h.sessionPending(ctx, store, user.ID, s, probe)
	if st.Gone {
		return // deleted while it was read: the box starts afresh
	}
	p.setTurnState(st)
	p.RetryChoice = h.turnChoice(st.Session, p.StalledTurn).Value
}

// setTurnState shows st's session and its pending state.
func (p *sessionPanel) setTurnState(st turnState) {
	s := st.Session
	p.Session, p.Pending, p.Stalled, p.StalledTurn = &s, st.Pending, st.Stalled, st.Turn
}

// turnChoice is the option a session's turn was sent to (Session.Choices), while
// one is still configured for that connection and model; else the default.
func (h *Handler) turnChoice(s worksession.Session, turn string) ModelOption {
	if c, ok := s.Choices[turn]; ok {
		for _, o := range h.options {
			if o.Endpoint == c.Endpoint && o.Model == c.Model {
				return o
			}
		}
	}
	o, _ := h.defaultOption()
	return o
}

// sessionAccountOK reports whether a session form or read names the signed-in
// account (form or query field account, which every session form carries): a page
// rendered for another account (another tab signed in as someone else since) sends,
// saves and shows nothing.
func sessionAccountOK(v url.Values, user *session.User) bool {
	return v.Get("account") != "" && v.Get("account") == user.ID
}

// otherAccount answers a session form from a page rendered for another account. It
// echoes nothing the form held.
func (h *Handler) otherAccount(w http.ResponseWriter, user *session.User) {
	h.render(w, http.StatusConflict, pageData{View: "error", User: user, RetryURL: "/",
		Failure: "This page was opened for another account than the one signed in now, so gofer saved and sent nothing from it. Reload the page."})
}

// turnState is a session's newest turn as sessionPending judges it.
type turnState struct {
	// Session is the session as last read: the caller shows it.
	Session worksession.Session
	// Pending: a reply may still come. Stalled: none will, and Turn is the turn
	// Retry may send again.
	Pending, Stalled bool
	Turn             string
	// Gone: the session was read again and is no longer stored (deleted meanwhile).
	Gone bool
}

// sessionPending says whether the session's newest turn awaits an answer: pending
// while it is younger than the thread's window (reviewStaleAfter) or a run is known to
// be answering it, else stalled, with Retry offered. With probe false (a page's first
// render) it asks the backend nothing: a run gofer still records as live is pending,
// and the box's own poll, which probes, settles it. A run found ended may have
// answered while it was asked about, so before calling the turn stalled the session
// is read again (store): it is stalled only when that read succeeds and still holds
// the same unanswered turn. A failed read leaves it pending (a later read decides),
// and a session that read finds gone is Gone, never stalled, so nothing retries a
// deleted conversation.
func (h *Handler) sessionPending(ctx context.Context, store worksession.Store, ownerID string, s worksession.Session, probe bool) turnState {
	m, ok := s.Unanswered()
	if !ok {
		return turnState{Session: s}
	}
	if h.now().Sub(m.At) < reviewStaleAfter {
		return turnState{Session: s, Pending: true}
	}
	if _, d, on := h.sessionsOn(); on {
		pctx := ctx
		if probe {
			var cancel context.CancelFunc
			pctx, cancel = context.WithTimeout(ctx, sessionProbeTimeout)
			defer cancel()
		}
		if d.SessionRunning(pctx, ownerID, s.ID, m.ID, probe) {
			return turnState{Session: s, Pending: true}
		}
	}
	again, found, err := store.Get(ctx, ownerID, s.ID)
	switch {
	case err != nil:
		return turnState{Session: s, Pending: true} // unconfirmed: the next read decides
	case !found:
		return turnState{Session: s, Gone: true}
	}
	m2, ok := again.Unanswered()
	switch {
	case !ok:
		return turnState{Session: again} // answered meanwhile
	case m2.ID != m.ID || h.now().Sub(m2.At) < reviewStaleAfter:
		return turnState{Session: again, Pending: true} // a newer turn, or one asked again since
	}
	return turnState{Session: again, Stalled: true, Turn: m2.ID}
}

// SessionPanel handles GET /sessions/panel, the box's own read (static/session.js):
// the radar's box for the filters the query names (scope, labels, authors, as the
// bulk forms post them) and the title search q, or, with id, a stored session's
// conversation (Mode "page"). It answers the box alone, as an HTML fragment.
func (h *Handler) SessionPanel(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	store, _, ok := h.sessionsOn()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	if !sessionAccountOK(q, user) {
		w.WriteHeader(http.StatusConflict) // session.js reloads the page
		return
	}
	var p *sessionPanel
	if id := q.Get("id"); id != "" {
		var found bool
		var err error
		p, found, err = h.storedPanel(r.Context(), user, store, id, true)
		switch {
		case err != nil:
			w.WriteHeader(http.StatusServiceUnavailable) // session.js reads again
			return
		case !found:
			w.WriteHeader(http.StatusNotFound) // deleted: session.js stops
			return
		}
		// The links are a courtesy: a failed read only leaves the turns unlinked. The
		// box polls this read while a reply is pending, so it reads briefs: every
		// stored item, hidden and retired included, without its conversation.
		if items, err := h.store.Briefs(r.Context(), user.ID, worklist.BriefQuery{}); err == nil {
			p.Links = newThreadLinks(nil, items)
		}
	} else {
		res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		shown, ok := worksession.ParseShown(q["shown"], q.Has("shown"))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		scope := scopeFromValues(q)
		raw := q.Get("q")
		search := worksession.NormalizeSearch(raw)
		if worksession.SearchTooLong(raw) {
			search = raw // newSessionPanel refuses it whole
		}
		p = h.newSessionPanel(r.Context(), user, scope, search, sessionItems(res, scope, search), &shown, true)
		if p != nil && p.State == "unread" {
			w.WriteHeader(http.StatusServiceUnavailable) // the box on screen stays; session.js reads again
			return
		}
		if p != nil {
			p.Links = sessionLinks(res)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.tmpl.ExecuteTemplate(w, "workSession", p); err != nil {
		slog.WarnContext(r.Context(), "work session panel not rendered", "err", err)
	}
}

// storedPanel is a stored session's conversation, as its own page shows it (probe:
// see sessionPending). found is false only for a session confirmed not stored (or
// deleted while it was read); a failed read is err, never a missing session.
func (h *Handler) storedPanel(ctx context.Context, user *session.User, store worksession.Store, id string, probe bool) (*sessionPanel, bool, error) {
	if !worksession.ValidID(id) {
		return nil, false, nil
	}
	s, found, err := store.Get(ctx, user.ID, id)
	if err != nil {
		slog.WarnContext(ctx, "work session not read", "user", user.ID, "session", id, "err", err)
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	p := &sessionPanel{Mode: "page", State: "ready", Account: user.ID, Count: len(s.Items), Limit: worksession.MaxItems, ID: s.ID, Filters: s.Filters,
		FiltersText: s.Filters.Text(), Members: s.Items, Session: &s}
	p.Options, p.Effort = h.options, effortOffered(h.options)
	st := h.sessionPending(ctx, store, user.ID, s, probe)
	if st.Gone {
		return nil, false, nil
	}
	p.setTurnState(st)
	p.RetryChoice = h.turnChoice(st.Session, p.StalledTurn).Value
	return p, true, nil
}

// maxSessionForm bounds a POST /sessions/message body: the message (URL-encoded, so up
// to three bytes per byte), the filters, the search, the rows shown and the session
// key.
const maxSessionForm = 3*maxMessageBytes + 3*maxProjectsCookie + 4*worksession.MaxSearchBytes + 8<<10

// parseSessionForm reads a URL-encoded session form, same-origin only. ok false has
// answered already.
func parseSessionForm(w http.ResponseWriter, r *http.Request) bool {
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/x-www-form-urlencoded" {
		http.Error(w, "unsupported form", http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSessionForm)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, messageTooLong, http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid form", http.StatusBadRequest)
		return false
	}
	return true
}

// sessionCleanupTimeout bounds what a send does after its dispatch (taking a refused
// turn back, confirming the session, evicting), detached from the request.
const sessionCleanupTimeout = 10 * time.Second

// sessionURL is a session's own page.
func sessionURL(id string) string { return "/sessions/view?id=" + url.QueryEscape(id) }

// sessionCheck is the query field of a session page's no-script refresh: its render
// asks the backend whether the run still answers (bounded), where a first render
// reads only local state.
const sessionCheck = "check"

// sessionAnchor is the radar's box, which a post from it returns to.
const sessionAnchor = "/#work-session"

// SessionPost handles POST /sessions/message: the owner's message in a work session,
// and a run to answer it. From a session's page the form names the session (form
// session). From the radar it names the filters (scope, labels, authors), the title
// search (q) and the session key the box was rendered for (key): the server works out
// the items those filters select now, and sends nothing when they are not the items
// the box was about (the key differs), offering the message back instead. A session
// is stored with its first message.
func (h *Handler) SessionPost(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	store, d, ok := h.sessionsOn()
	if !parseSessionForm(w, r) {
		return
	}
	form := r.PostForm
	if !sessionAccountOK(form, user) {
		h.otherAccount(w, user)
		return
	}
	content := strings.TrimSpace(form.Get("content"))
	if !ok {
		// Turned off since the page rendered: the message is offered back, never
		// dropped behind a redirect.
		h.render(w, http.StatusNotFound, pageData{View: "error", User: user, Unsent: content, RetryURL: "/",
			Failure: "Work sessions are not available now, so gofer did not send your message."})
		return
	}
	if len(content) > maxMessageBytes {
		http.Error(w, messageTooLong, http.StatusRequestEntityTooLarge)
		return
	}
	id, back := form.Get("session"), sessionAnchor
	var fresh *worksession.Session // the session to store if none is
	if id != "" {
		if !worksession.ValidID(id) {
			http.Redirect(w, r, "/sessions", http.StatusSeeOther)
			return
		}
		back = sessionURL(id) + threadEnd
	} else {
		res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true)
		if err != nil {
			h.render(w, http.StatusBadGateway, pageData{View: "error", User: user, Unsent: content, RetryURL: sessionAnchor})
			return
		}
		if worksession.SearchTooLong(form.Get("q")) {
			h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: sessionAnchor,
				Failure: "The title search is too long to start a work session, so gofer did not send your message. Shorten it, then ask."})
			return
		}
		scope := scopeFromValues(form)
		q := worksession.NormalizeSearch(form.Get("q"))
		items := sessionItems(res, scope, q)
		var members []worksession.Member
		if len(items) <= worksession.MaxItems {
			members = worksession.Members(items)
		}
		// The rows the page showed (session.js sends them from the page; a page
		// without script, the box's own): a question is about what the user saw.
		if shown, ok := worksession.ParseShown(form["shown"], form.Has("shown")); !ok || !worksession.TokensAgree(shown, len(items), members) {
			h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: "/",
				Failure: "Your page showed other items than gofer has for these filters now (a refresh from GitHub landed since it loaded), so your message would be about items you have not seen. gofer did not send it: reload the radar, look at the items, then ask."})
			return
		}
		if len(items) == 0 || len(items) > worksession.MaxItems {
			h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: sessionAnchor,
				Failure: "A work session covers between 1 and 50 items, and these filters no longer select that many, so gofer did not send your message."})
			return
		}
		s := worksession.New(sessionFilters(scope, q), members, h.now().UTC())
		if want := form.Get("key"); want != s.ID {
			h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: sessionAnchor,
				Failure: "The items these filters select changed since the page was shown (a refresh from GitHub landed), so your message would start a conversation about other items. gofer did not send it: look at the items again, then ask."})
			return
		}
		id, fresh = s.ID, &s
	}
	if content == "" {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	opt, _ := h.resolveOption(strings.TrimSpace(form.Get("choice")))
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: content, At: h.now().UTC(), Effort: turnEffort(opt, form.Get("effort"))}
	var full, missing bool
	err := store.Update(r.Context(), user.ID, id, func(s *worksession.Session, exists bool) (bool, error) {
		if !exists {
			if fresh == nil {
				missing = true
				return false, nil
			}
			*s = *fresh
			s.Provisional = true // until the dispatch below is known not refused
		}
		if err := s.AppendUser(msg, worksession.Choice{Endpoint: opt.Endpoint, Model: opt.Model}); err != nil {
			full = true
			return false, nil
		}
		return true, nil
	})
	switch {
	case err != nil:
		slog.WarnContext(r.Context(), "work session message not stored", "user", user.ID, "session", id, "err", err)
		h.render(w, http.StatusBadGateway, pageData{View: "error", User: user, Unsent: content, RetryURL: back,
			Failure: "gofer could not save your message. Try again in a moment."})
		return
	case missing:
		h.render(w, http.StatusNotFound, pageData{View: "error", User: user, Unsent: content, RetryURL: "/sessions",
			Failure: "That work session is gone (deleted, or dropped as one of the oldest), so gofer did not send your message."})
		return
	case full:
		h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: back,
			Failure: "This work session's conversation is full, so gofer did not send your message. Start a new session (change the filters) to keep going."})
		return
	}
	err = d.ConverseSession(r.Context(), user.ID, id, msg.ID, opt.Endpoint, opt.Model)
	// What follows the dispatch must finish whatever the browser does: a refused turn
	// left stored would read as a question nothing answers (and keep a provisional
	// session), so it runs detached from the request, bounded.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), sessionCleanupTimeout)
	defer cancel()
	if errors.Is(err, ingest.ErrNotAccepted) {
		// No run started: take the message back, so the conversation shows no question
		// nothing will answer, and offer it to send again. A session this send created
		// holds no turn then, and the store removes it; no other session was dropped
		// for it (Evict runs only below).
		if uerr := store.Update(cctx, user.ID, id, func(s *worksession.Session, exists bool) (bool, error) {
			return exists && s.DropTurn(msg.ID), nil
		}); uerr != nil {
			slog.WarnContext(cctx, "refused work session turn not removed", "user", user.ID, "session", id, "err", uerr)
		}
		h.render(w, http.StatusServiceUnavailable, pageData{View: "error", User: user, Unsent: content, RetryURL: back,
			Failure: "gofer could not start the assistant: the agent runtime refused the run, so nothing was sent. Try again in a moment."})
		return
	} else if err != nil {
		slog.WarnContext(cctx, "work session turn dispatch uncertain", "user", user.ID, "session", id, "err", err)
	}
	// The run may have started: the session counts now, and the oldest confirmed
	// sessions past the bound go. Another send's provisional session is neither
	// counted nor dropped, so a send refused after this one never leaves fewer. Any
	// send whose turn the session still holds confirms it, from the radar or the
	// session's own page alike: a follow-up accepted while the first send's dispatch is
	// out keeps the conversation, whatever becomes of that first send. Only the
	// session this send's turn is in is confirmed: the key alone names the session,
	// and a session deleted and started again under the same filters reuses it, so a
	// late dispatch of the deleted one must not confirm (or evict for) its
	// provisional replacement.
	confirmed := false
	if err := store.Update(cctx, user.ID, id, func(s *worksession.Session, exists bool) (bool, error) {
		if !exists || !s.HasTurn(msg.ID) || !s.Provisional {
			return false, nil
		}
		s.Provisional, confirmed = false, true
		return true, nil
	}); err != nil {
		slog.WarnContext(cctx, "work session not confirmed", "user", user.ID, "session", id, "err", err)
	} else if confirmed {
		if err := store.Evict(cctx, user.ID, h.now()); err != nil {
			slog.WarnContext(cctx, "old work sessions not dropped", "user", user.ID, "err", err)
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// SessionRetry handles POST /sessions/retry (form session, turn, back, choice): it
// dispatches the session's stalled turn again, under its own ID, to the model it was
// sent to (or the one the form picks), so the store keeps its first
// answer whichever run lands first. A turn that is no longer the stalled one is left.
func (h *Handler) SessionRetry(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	store, d, ok := h.sessionsOn()
	if !ok || !parseSessionForm(w, r) {
		if !ok {
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
		return
	}
	if !sessionAccountOK(r.PostForm, user) {
		h.otherAccount(w, user)
		return
	}
	id, turn := r.PostForm.Get("session"), r.PostForm.Get("turn")
	back := sessionAnchor
	if r.PostForm.Get("back") == "page" {
		back = sessionURL(id) + threadEnd
	}
	s, found, err := store.Get(r.Context(), user.ID, id)
	if err != nil || !found || !worksession.ValidID(id) {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	// Only a turn a fresh read confirms stalled is sent again: never one of a session
	// deleted meanwhile (Gone), nor one a failed read could not confirm.
	if st := h.sessionPending(r.Context(), store, user.ID, s, true); st.Stalled && st.Turn == turn {
		// The model the turn was sent to, unless the form picks one (the Retry form
		// offers it first).
		opt := h.turnChoice(st.Session, turn)
		if c := strings.TrimSpace(r.PostForm.Get("choice")); c != "" {
			opt, _ = h.resolveOption(c)
		}
		if err := d.ConverseSession(r.Context(), user.ID, id, turn, opt.Endpoint, opt.Model); err != nil && !errors.Is(err, ingest.ErrRunShared) {
			slog.WarnContext(r.Context(), "work session retry not started", "user", user.ID, "session", id, "err", err)
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// SessionDelete handles POST /sessions/delete (form session): it removes the session
// and its conversation, and returns to the Work Sessions page.
func (h *Handler) SessionDelete(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	store, _, ok := h.sessionsOn()
	if !ok || !parseSessionForm(w, r) {
		if !ok {
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
		return
	}
	if !sessionAccountOK(r.PostForm, user) {
		h.otherAccount(w, user)
		return
	}
	if id := r.PostForm.Get("session"); worksession.ValidID(id) {
		if err := store.Delete(r.Context(), user.ID, id); err != nil {
			slog.WarnContext(r.Context(), "work session not deleted", "user", user.ID, "session", id, "err", err)
			h.render(w, http.StatusBadGateway, pageData{View: "error", User: user, RetryURL: "/sessions", Failure: "gofer could not delete that work session. Try again in a moment."})
			return
		}
	}
	http.Redirect(w, r, "/sessions", http.StatusSeeOther)
}

// sessionRow is one session on the Work Sessions page.
type sessionRow struct {
	worksession.Summary
	FiltersText string
}

// Sessions handles GET /sessions, the Work Sessions page: every stored session, most
// recently active first, with its filters, its items and its first message, each
// linking to its conversation.
func (h *Handler) Sessions(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	store, _, ok := h.sessionsOn()
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	sums, err := store.List(r.Context(), user.ID)
	if err != nil {
		h.render(w, http.StatusBadGateway, pageData{View: "error", User: user, RetryURL: "/sessions"})
		return
	}
	rows := make([]sessionRow, 0, len(sums))
	for _, s := range sums {
		rows = append(rows, sessionRow{Summary: s, FiltersText: s.Filters.Text()})
	}
	_ = h.render(w, http.StatusOK, pageData{View: "sessions", User: user, WorkSessions: rows, ConvEnabled: true})
}

// SessionView handles GET /sessions/view?id=, one session's own page: what it is
// about (its filters and items, as they were when it started), its conversation, and
// the composer to continue it. It says when the radar now shows other items for the
// same filters: the session stays about the items it began with.
func (h *Handler) SessionView(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	store, _, ok := h.sessionsOn()
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// The first render asks the backend nothing; the no-script refresh (check=1)
	// does, bounded, as the box's poll does with script.
	p, found, err := h.storedPanel(r.Context(), user, store, r.URL.Query().Get("id"), r.URL.Query().Get(sessionCheck) == "1")
	if err != nil {
		h.render(w, http.StatusServiceUnavailable, pageData{View: "error", User: user, RetryURL: r.URL.RequestURI(),
			Failure: "gofer could not read that work session just now. Try again in a moment."})
		return
	}
	if !found {
		h.render(w, http.StatusNotFound, pageData{View: "error", User: user, RetryURL: "/sessions",
			Failure: "That work session is gone: it was deleted, or dropped as one of the oldest."})
		return
	}
	if res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true); err == nil {
		now := worksession.Members(sessionItems(res, sessionScope(p.Filters), p.Filters.Search))
		p.Stale = !worksession.SameItems(now, p.Members)
		p.Links = sessionLinks(res)
	}
	data := pageData{View: "session", User: user, WorkSession: p, ConvEnabled: true}
	if p.Pending {
		data.RefreshSecs, data.FallbackURL = 5, sessionURL(p.ID)+"&"+sessionCheck+"=1"
	}
	_ = h.render(w, http.StatusOK, data)
}

// sessionScope is the view scope a session's filters name.
func sessionScope(f worksession.Filters) viewScope {
	var s viewScope
	if !f.Projects.All {
		s.projects = map[string]bool{}
		for _, v := range f.Projects.Values {
			s.projects[v] = true
		}
	}
	if !f.Labels.All {
		s.labels = &labelSelection{names: map[string]bool{}, none: f.Labels.None}
		for _, v := range f.Labels.Values {
			s.labels.names[v] = true
		}
	}
	if !f.Authors.All {
		s.authors = &authorSelection{logins: map[string]bool{}, none: f.Authors.None}
		for _, v := range f.Authors.Values {
			s.authors.logins[v] = true
		}
	}
	return s
}

// sessionAgo words how long ago t was, for the Work Sessions page.
func sessionAgo(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return agoText(time.Since(t))
}

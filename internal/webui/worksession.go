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
	"github.com/jackfrancis/gofer/internal/llm"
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
	SessionRunning(ctx context.Context, ownerID, sessionID, turn string) bool
}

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
	Mode        string // "radar" | "page"
	State       string // "ready" | "empty" (no items) | "toomany" (over worksession.MaxItems)
	Count       int    // the items the filters select
	Limit       int    // worksession.MaxItems
	ID          string // the session for this context (its key), stored or not
	Filters     worksession.Filters
	FiltersText string
	Members     []worksession.Member
	Session     *worksession.Session // the stored session; nil while none is
	Pending     bool                 // the newest turn awaits an answer that may still come
	Stalled     bool                 // it awaits one no run is known to be working on
	StalledTurn string
	Options     []ModelOption
	Effort      bool
	Stale       bool // page: the radar shows other items for these filters now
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
// with the session stored for them, if any.
func (h *Handler) newSessionPanel(ctx context.Context, user *session.User, scope viewScope, q string, items []worklist.WorkItem) *sessionPanel {
	store, _, ok := h.sessionsOn()
	if !ok {
		return nil
	}
	f := sessionFilters(scope, q)
	p := &sessionPanel{Mode: "radar", Count: len(items), Limit: worksession.MaxItems, Filters: f, FiltersText: llm.FiltersText(f)}
	if scope.projects != nil {
		p.ProjectsFiltered, p.ProjectScope = true, encodeSelection(scope.projects)
	}
	if scope.labels != nil {
		p.LabelsFiltered, p.LabelScope = true, encodeLabels(scope.labels)
	}
	if scope.authors != nil {
		p.AuthorsFiltered, p.AuthorScope = true, encodeAuthors(scope.authors)
	}
	switch {
	case len(items) == 0:
		p.State = "empty"
		return p
	case len(items) > worksession.MaxItems:
		p.State = "toomany"
		return p
	}
	p.State = "ready"
	p.Members = worksession.Members(items)
	p.ID = worksession.Key(f, p.Members)
	h.fillSession(ctx, user, store, p)
	return p
}

// fillSession reads the stored session p names, with its pending state, and the
// composer's options.
func (h *Handler) fillSession(ctx context.Context, user *session.User, store worksession.Store, p *sessionPanel) {
	p.Options, p.Effort = h.options, effortOffered(h.options)
	s, found, err := store.Get(ctx, user.ID, p.ID)
	if err != nil {
		slog.WarnContext(ctx, "work session not read", "user", user.ID, "session", p.ID, "err", err)
		return
	}
	if !found {
		return
	}
	p.Session = &s
	p.Pending, p.Stalled, p.StalledTurn = h.sessionPending(ctx, user.ID, s)
}

// sessionPending says whether the session's newest turn awaits an answer: pending
// while it is younger than the thread's window (reviewStaleAfter) or a run is known to
// be answering it, else stalled, with Retry offered.
func (h *Handler) sessionPending(ctx context.Context, ownerID string, s worksession.Session) (pending, stalled bool, turn string) {
	m, ok := s.Unanswered()
	if !ok {
		return false, false, ""
	}
	if h.now().Sub(m.At) < reviewStaleAfter {
		return true, false, ""
	}
	if _, d, ok := h.sessionsOn(); ok && d.SessionRunning(ctx, ownerID, s.ID, m.ID) {
		return true, false, ""
	}
	return false, true, m.ID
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
	var p *sessionPanel
	if id := q.Get("id"); id != "" {
		var found bool
		p, found = h.storedPanel(r.Context(), user, store, id)
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	} else {
		res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		scope := scopeFromValues(q)
		search := worksession.NormalizeSearch(q.Get("q"))
		p = h.newSessionPanel(r.Context(), user, scope, search, sessionItems(res, scope, search))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.tmpl.ExecuteTemplate(w, "workSession", p); err != nil {
		slog.WarnContext(r.Context(), "work session panel not rendered", "err", err)
	}
}

// storedPanel is a stored session's conversation, as its own page shows it.
func (h *Handler) storedPanel(ctx context.Context, user *session.User, store worksession.Store, id string) (*sessionPanel, bool) {
	if !worksession.ValidID(id) {
		return nil, false
	}
	s, found, err := store.Get(ctx, user.ID, id)
	if err != nil || !found {
		return nil, false
	}
	p := &sessionPanel{Mode: "page", State: "ready", Count: len(s.Items), Limit: worksession.MaxItems, ID: s.ID, Filters: s.Filters,
		FiltersText: llm.FiltersText(s.Filters), Members: s.Items, Session: &s}
	p.Options, p.Effort = h.options, effortOffered(h.options)
	p.Pending, p.Stalled, p.StalledTurn = h.sessionPending(ctx, user.ID, s)
	return p, true
}

// maxSessionForm bounds a POST /sessions/message body: the message (URL-encoded, so up
// to three bytes per byte), the filters, the search and the session key.
const maxSessionForm = 3*maxMessageBytes + 3*maxProjectsCookie + 4*worksession.MaxSearchBytes + 4<<10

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

// sessionURL is a session's own page.
func sessionURL(id string) string { return "/sessions/view?id=" + url.QueryEscape(id) }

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
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !parseSessionForm(w, r) {
		return
	}
	form := r.PostForm
	content := strings.TrimSpace(form.Get("content"))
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
		scope := scopeFromValues(form)
		q := worksession.NormalizeSearch(form.Get("q"))
		items := sessionItems(res, scope, q)
		if len(items) == 0 || len(items) > worksession.MaxItems {
			h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content, RetryURL: sessionAnchor,
				Failure: "A work session covers between 1 and 50 items, and these filters no longer select that many, so gofer did not send your message."})
			return
		}
		s := worksession.New(sessionFilters(scope, q), worksession.Members(items), h.now().UTC())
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
		}
		if err := s.AppendUser(msg); err != nil {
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
	if err := d.ConverseSession(r.Context(), user.ID, id, msg.ID, opt.Endpoint, opt.Model); errors.Is(err, ingest.ErrNotAccepted) {
		// No run started: take the message back, so the conversation shows no question
		// nothing will answer, and offer it to send again.
		if uerr := store.Update(r.Context(), user.ID, id, func(s *worksession.Session, exists bool) (bool, error) {
			return exists && s.DropTurn(msg.ID), nil
		}); uerr != nil {
			slog.WarnContext(r.Context(), "refused work session turn not removed", "user", user.ID, "session", id, "err", uerr)
		}
		h.render(w, http.StatusServiceUnavailable, pageData{View: "error", User: user, Unsent: content, RetryURL: back,
			Failure: "gofer could not start the assistant: the agent runtime refused the run, so nothing was sent. Try again in a moment."})
		return
	} else if err != nil {
		slog.WarnContext(r.Context(), "work session turn dispatch uncertain", "user", user.ID, "session", id, "err", err)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// SessionRetry handles POST /sessions/retry (form session, turn, back): it dispatches
// the session's stalled turn again, under its own ID, so the store keeps its first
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
	if _, stalled, stalledTurn := h.sessionPending(r.Context(), user.ID, s); stalled && stalledTurn == turn {
		opt, _ := h.resolveOption(strings.TrimSpace(r.PostForm.Get("choice")))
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
		rows = append(rows, sessionRow{Summary: s, FiltersText: llm.FiltersText(s.Filters)})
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
	p, found := h.storedPanel(r.Context(), user, store, r.URL.Query().Get("id"))
	if !found {
		h.render(w, http.StatusNotFound, pageData{View: "error", User: user, RetryURL: "/sessions",
			Failure: "That work session is gone: it was deleted, or dropped as one of the oldest."})
		return
	}
	if res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true); err == nil {
		now := worksession.Members(sessionItems(res, sessionScope(p.Filters), p.Filters.Search))
		p.Stale = !worksession.SameItems(now, p.Members)
	}
	data := pageData{View: "session", User: user, WorkSession: p, ConvEnabled: true}
	if p.Pending {
		data.RefreshSecs, data.FallbackURL = 5, sessionURL(p.ID)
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

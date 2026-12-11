package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackfrancis/gofer/internal/principal"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// SessionHandler serves a work session run's reads and writes on the agent plane
// (ADR 0015): GET /agent/session reads the session's window and a summary of each
// member, and POST /agent/session/reply adds the run's answer. Both are scoped to the
// acting user's sessions, as the worklist routes are to their items.
type SessionHandler struct {
	sessions worksession.Store
	store    worklist.Store // the worklist, read through the run policy (RunPolicy.ClassifyReads)
	now      func() time.Time
}

// NewSessionHandler builds a SessionHandler over the owner's sessions and worklist.
func NewSessionHandler(sessions worksession.Store, store worklist.Store) *SessionHandler {
	return &SessionHandler{sessions: sessions, store: store, now: time.Now}
}

// SessionResponse is the body of GET /agent/session.
type SessionResponse struct {
	Found bool             `json:"found"`
	Read  worksession.Read `json:"read"`
}

// Read handles GET /agent/session?id=&turn=. It answers found false when the session
// is gone or the turn is no longer there to answer (gone, or answered already); else
// the session with only that turn's window as its thread (worksession.Window), and
// one bounded summary per member (worksession.ReadBriefs), never the stored items
// themselves: the response stays small however large the items are, and holds
// nothing a run must not show the model.
func (h *SessionHandler) Read(w http.ResponseWriter, r *http.Request) {
	p, ok := principal.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	q := r.URL.Query()
	id, turn := q.Get("id"), q.Get("turn")
	if !worksession.ValidID(id) || turn == "" {
		writeError(w, http.StatusBadRequest, "id and turn are required")
		return
	}
	s, found, err := h.sessions.Get(r.Context(), p.ActingUserID, id)
	if err != nil {
		writeError(w, http.StatusBadGateway, "could not load work session")
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, SessionResponse{})
		return
	}
	target, history, ok := s.Window(turn)
	if !ok {
		writeJSON(w, http.StatusOK, SessionResponse{})
		return
	}
	briefs, err := worksession.ReadBriefs(r.Context(), h.store, p.ActingUserID, s, h.now())
	if err != nil {
		writeError(w, http.StatusBadGateway, "could not load the session's items")
		return
	}
	// A bounded representation (worksession.NewRead): the response fits the plane's
	// cap however large the stored session is.
	writeJSON(w, http.StatusOK, SessionResponse{Found: true, Read: worksession.NewRead(s, target, history, briefs)})
}

// SessionReplyRequest is the body of POST /agent/session/reply.
type SessionReplyRequest struct {
	SessionID string           `json:"session_id"`
	InReplyTo string           `json:"in_reply_to"`
	Message   worklist.Message `json:"message"`
}

// Reply handles POST /agent/session/reply: the run's answer to one user turn, added
// to the session as stored now (worksession.Session.ApplyReply), at most once. A
// reply to a session or turn that is gone, or already answered, is accepted and
// dropped.
func (h *SessionHandler) Reply(w http.ResponseWriter, r *http.Request) {
	p, ok := principal.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var body SessionReplyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReplyBody)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !worksession.ValidID(body.SessionID) || body.InReplyTo == "" || body.Message.Content == "" || body.Message.At.IsZero() {
		writeError(w, http.StatusBadRequest, "session_id, in_reply_to, message.content and message.at are required")
		return
	}
	msg := worklist.Message{
		ID: body.Message.ID, Content: body.Message.Content, Model: body.Message.Model,
		Notice: body.Message.Notice, Attempt: body.Message.Attempt, At: body.Message.At.UTC(),
	}
	err := h.sessions.Update(r.Context(), p.ActingUserID, body.SessionID, func(s *worksession.Session, exists bool) (bool, error) {
		return exists && s.ApplyReply(body.InReplyTo, msg, h.now().UTC()), nil
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "could not persist reply")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

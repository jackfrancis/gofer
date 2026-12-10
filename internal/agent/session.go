package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// SessionSink is the agent plane a work session run reads and answers through (ADR
// 0015). PlaneClient implements it; a sink without it cannot answer a session.
type SessionSink interface {
	// Session reads the session id with the window of turn's history, and its
	// members' stored state; ok is false when the session is gone or the turn has
	// nothing left to answer.
	Session(ctx context.Context, id, turn string) (read worksession.Read, ok bool, err error)
	// SessionReply adds the run's answer to the user turn replyTo, at most once.
	SessionReply(ctx context.Context, id, replyTo string, reply worklist.Message) error
}

// errNoSessionSink says the run's sink cannot read or answer a work session.
var errNoSessionSink = errors.New("agent: this sink does not serve work sessions")

// runSession answers one turn of a work session (p.Session, p.Turn): a conversation
// about several radar items at once. The model is given a short summary of each item
// and the read-only GitHub tools to look up the rest; the run writes only its answer,
// never an item, a score or anything on GitHub.
func runSession(ctx context.Context, p Params, vendor Vendor, sink Sink) error {
	ss, ok := sink.(SessionSink)
	if !ok {
		return errNoSessionSink
	}
	conv, ok := p.Converser.(worksession.Conversationalist)
	if !ok || p.Converser == nil {
		return fmt.Errorf("agent: a work session needs a converser that answers sessions")
	}
	if p.Turn == "" {
		return fmt.Errorf("agent: a work session run needs a turn")
	}
	read, ok, err := ss.Session(ctx, p.Session, p.Turn)
	if err != nil {
		return fmt.Errorf("read work session: %w", err)
	}
	if !ok || len(read.Session.Thread) == 0 {
		return nil // gone, or answered already: nothing to do
	}
	thread := read.Session.Thread
	trigger := thread[len(thread)-1]
	if trigger.ID != p.Turn || trigger.Role != worklist.RoleUser {
		return nil
	}
	var history []worklist.Message
	for _, m := range thread[:len(thread)-1] {
		if !m.WithheldFromModel() && m.Notice == "" {
			history = append(history, m)
		}
	}
	turnCtx := worklist.WithEffort(ctx, trigger.EffortLevel())
	userText := trigger.Content

	var (
		viewerLogin string
		tools       worklist.ToolBox
		holder      *tokenHolder
		noGitHub    bool
	)
	provider := p.Provider
	if provider == "" {
		provider = "github"
	}
	holder, verr := newTokenHolder(ctx, vendor, provider, p.GitHubBaseURL)
	switch {
	case isSignInRequired(verr):
		return postSessionNotice(ctx, ss, p.Session, p.Turn, p.Attempt, worklist.NoticeReconnect, worklist.ReconnectNotice)
	case verr != nil:
		p.logger().Warn("session: GitHub unavailable for this turn; answering from stored context", "err", verr)
		holder, noGitHub = nil, true
	default:
		gh := github.NewClient(holder.client(p.Client), p.GitHubBaseURL)
		if login, lerr := gh.Login(ctx, holder.Token()); lerr == nil {
			viewerLogin = login
		}
		if holder.Reconnect() != nil {
			return postSessionNotice(ctx, ss, p.Session, p.Turn, p.Attempt, worklist.NoticeReconnect, worklist.ReconnectNotice)
		}
		box := newGitHubToolBox(gh, holder.Token(), sessionRepo(read.Session))
		defer box.Close()
		tools = reconnectBox{ToolBox: box, h: holder}
	}
	if noGitHub {
		userText += githubUnavailableNote
	}
	reply, err := conv.SessionReply(turnCtx, read.Session, read.Items, viewerLogin, history, userText, tools)
	if isSignInRequired(err) || (holder != nil && holder.Reconnect() != nil) {
		return postSessionNotice(ctx, ss, p.Session, p.Turn, p.Attempt, worklist.NoticeReconnect, worklist.ReconnectNotice)
	}
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	switch {
	case noGitHub:
		reply += storedContextOnlyNote
	case holder != nil && holder.Failed() != nil:
		reply += lostGitHubNote
	}
	msg := worklist.Message{
		ID:      worklist.NewMessageID(),
		ReplyTo: p.Turn,
		Role:    worklist.RoleAgent,
		Content: reply,
		Model:   p.Model,
		At:      time.Now().UTC(),
	}
	if err := ss.SessionReply(ctx, p.Session, p.Turn, msg); err != nil {
		return fmt.Errorf("session reply: %w", err)
	}
	return nil
}

// sessionRepo is the repository the GitHub tools fall back to when the model names
// none: the one every member shares, else none (the model must name it).
func sessionRepo(s worksession.Session) string {
	repo := ""
	for _, m := range s.Items {
		switch {
		case repo == "":
			repo = m.Repo
		case repo != m.Repo:
			return ""
		}
	}
	return repo
}

// postSessionNotice saves a system notice in reply to the session's turn: the run
// ended without answering it.
func postSessionNotice(ctx context.Context, ss SessionSink, id, turn, attempt, notice, text string) error {
	msg := worklist.Message{
		ID:      worklist.NewMessageID(),
		ReplyTo: turn,
		Role:    worklist.RoleAgent,
		Notice:  notice,
		Attempt: attempt,
		Content: text,
		At:      time.Now().UTC(),
	}
	if err := ss.SessionReply(ctx, id, turn, msg); err != nil {
		return fmt.Errorf("session reply: %w", err)
	}
	return nil
}

// Session reads a work session run's window and items from the agent plane (GET
// /agent/session).
func (c *PlaneClient) Session(ctx context.Context, id, turn string) (worksession.Read, bool, error) {
	var out struct {
		Found bool             `json:"found"`
		Read  worksession.Read `json:"read"`
	}
	if err := c.getJSON(ctx, "/agent/session?"+url.Values{"id": {id}, "turn": {turn}}.Encode(), "read work session", &out); err != nil {
		return worksession.Read{}, false, err
	}
	return out.Read, out.Found, nil
}

// SessionReply posts a work session run's answer to the agent plane (POST
// /agent/session/reply).
func (c *PlaneClient) SessionReply(ctx context.Context, id, replyTo string, reply worklist.Message) error {
	return c.post(ctx, "/agent/session/reply", "session reply", struct {
		SessionID string           `json:"session_id"`
		InReplyTo string           `json:"in_reply_to"`
		Message   worklist.Message `json:"message"`
	}{id, replyTo, reply})
}

var _ SessionSink = (*PlaneClient)(nil)

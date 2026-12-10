// Package worksession holds work sessions (ADR 0015): a conversation with the
// assistant about a set of radar items, the ones a filter shows. A session is
// identified by what it is about: the radar's filter inputs (the project, label and
// author filters, and the title search) and the items they selected when it started
// (Key). Another filter, or another set of items under the same filter, is another
// session; a session never follows its filter to new items, so its conversation always
// describes the items it began with.
//
// The model is handed a short summary of each item (llm.Converser.SessionReply) and
// fetches anything more with its read-only GitHub tools. A session is read-only: it
// changes no item, no score and nothing on GitHub.
package worksession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

const (
	// MaxItems bounds the items one session covers. Every turn hands the model a
	// summary of each, so a session over the whole radar would cost every turn a
	// large prompt; the radar asks the user to narrow the filters past it.
	MaxItems = 50
	// MaxSessions bounds the sessions kept per owner. Starting one past it drops the
	// least recently active (Store.Update).
	MaxSessions = 200
	// MaxTurns bounds one session's thread. A run reads only a window of it
	// (Window), but the page shows it whole.
	MaxTurns = 200
	// MaxSearchBytes bounds the title search a session records.
	MaxSearchBytes = 256
	// maxHistoryBytes bounds the earlier turns a run is given (Window).
	maxHistoryBytes = 512 << 10
)

// Facet is one filter's selection: All for no filter, else the selected values (the
// filter's keys: repository names, label keys, author logins, sorted) and None for
// the "No label" / "Unknown author" option.
type Facet struct {
	All    bool     `json:"all"`
	Values []string `json:"values,omitempty"`
	None   bool     `json:"none,omitempty"`
}

// normalized sorts and de-duplicates the values; All drops them.
func (f Facet) normalized() Facet {
	if f.All {
		return Facet{All: true}
	}
	v := slices.Clone(f.Values)
	sort.Strings(v)
	return Facet{Values: slices.Compact(v), None: f.None}
}

// Filters are a session's filter inputs: the radar's project, label and author
// filters, and its title search (NormalizeSearch).
type Filters struct {
	Projects Facet  `json:"projects"`
	Labels   Facet  `json:"labels"`
	Authors  Facet  `json:"authors"`
	Search   string `json:"search,omitempty"`
}

// Normalized is f in the one form Key reads.
func (f Filters) Normalized() Filters {
	return Filters{Projects: f.Projects.normalized(), Labels: f.Labels.normalized(), Authors: f.Authors.normalized(), Search: NormalizeSearch(f.Search)}
}

// Unfiltered reports whether f narrows nothing.
func (f Filters) Unfiltered() bool {
	return f.Projects.All && f.Labels.All && f.Authors.All && f.Search == ""
}

// NormalizeSearch is the title search as a session records and matches it: trimmed
// and lowercased, as the radar's search (static/search.js) compares, cut to
// MaxSearchBytes on a rune boundary.
func NormalizeSearch(q string) string {
	q = strings.ToLower(strings.TrimSpace(q))
	if len(q) <= MaxSearchBytes {
		return q
	}
	cut := MaxSearchBytes
	for cut > 0 && !utf8Start(q[cut]) {
		cut--
	}
	return q[:cut]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// MatchesSearch reports whether title matches the normalized search q, as the radar's
// title search does: a case-insensitive substring; an empty search matches every title.
func MatchesSearch(title, q string) bool {
	return q == "" || strings.Contains(strings.ToLower(title), q)
}

// Member is one item a session covers, as it was when the session started. ID and
// Identity together name it: the same path holding another GitHub item later is not
// this member (worklist.Identity).
type Member struct {
	ID       string            `json:"id"`
	Identity string            `json:"identity"`
	Repo     string            `json:"repo"`
	Number   int               `json:"number"`
	Type     worklist.ItemType `json:"type"`
	Title    string            `json:"title"`
}

// MemberOf is it as a session member.
func MemberOf(it worklist.WorkItem) Member {
	return Member{ID: it.ID, Identity: worklist.Identity(it), Repo: it.GitHub.Repo, Number: it.GitHub.Number, Type: it.Type, Title: it.GitHub.Title}
}

// Is reports whether it is this member: the same ID, holding the same GitHub item.
func (m Member) Is(it worklist.WorkItem) bool {
	return it.ID == m.ID && worklist.Identity(it) == m.Identity
}

// URL is the member's page on GitHub, built from its repository and number.
func (m Member) URL() string {
	if m.Repo == "" || m.Number == 0 {
		return ""
	}
	kind := "issues"
	if m.Type == worklist.TypePullRequest {
		kind = "pull"
	}
	return "https://github.com/" + m.Repo + "/" + kind + "/" + strconv.Itoa(m.Number)
}

func (m Member) key() string { return m.ID + "\x00" + m.Identity }

// Members are items as session members, in the order Key reads them (by ID).
func Members(items []worklist.WorkItem) []Member {
	out := make([]Member, 0, len(items))
	for _, it := range items {
		out = append(out, MemberOf(it))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out
}

// SameItems reports whether a and b name the same items, in any order.
func SameItems(a, b []Member) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make(map[string]bool, len(a))
	for _, m := range a {
		keys[m.key()] = true
	}
	for _, m := range b {
		if !keys[m.key()] {
			return false
		}
	}
	return true
}

// Key identifies the session about the items members under filters: a digest of the
// normalized filters and the members' identities, in no particular order. A title,
// rank or CI change leaves it alone; an item joining or leaving changes it.
func Key(f Filters, members []Member) string {
	keys := make([]string, 0, len(members))
	for _, m := range members {
		keys = append(keys, m.key())
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	doc, _ := json.Marshal(struct {
		Filters Filters  `json:"f"`
		Items   []string `json:"i"`
	}{f.Normalized(), keys})
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:16])
}

// ValidID reports whether id has the shape Key gives.
func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Session is one work session: what it is about and its conversation.
type Session struct {
	ID        string             `json:"id"`
	Filters   Filters            `json:"filters"`
	Items     []Member           `json:"items"`
	Thread    []worklist.Message `json:"thread,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
	UpdatedAt time.Time          `json:"updated_at"`
}

// New is a session about members under f, with no conversation yet.
func New(f Filters, members []Member, now time.Time) Session {
	f = f.Normalized()
	ms := slices.Clone(members)
	sort.Slice(ms, func(i, j int) bool { return ms[i].key() < ms[j].key() })
	return Session{ID: Key(f, ms), Filters: f, Items: ms, CreatedAt: now, UpdatedAt: now}
}

// Summary is what the Work Sessions page lists of a session, without its thread.
type Summary struct {
	ID        string    `json:"id"`
	Filters   Filters   `json:"filters"`
	Items     []Member  `json:"items"`
	First     string    `json:"first,omitempty"` // the session's first message
	Turns     int       `json:"turns"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// maxFirstBytes bounds the first message a Summary carries.
const maxFirstBytes = 600

// Summary is s as the Work Sessions page lists it.
func (s Session) Summary() Summary {
	sum := Summary{ID: s.ID, Filters: s.Filters, Items: s.Items, Turns: len(s.Thread), CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
	for _, m := range s.Thread {
		if m.Role == worklist.RoleUser {
			sum.First = clip(m.Content, maxFirstBytes)
			break
		}
	}
	return sum
}

// clip cuts s to at most n bytes on a rune boundary, marking the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// ErrFull says the session's thread holds MaxTurns turns: nothing more is added.
var ErrFull = errors.New("worksession: the conversation is full")

// AppendUser adds the owner's message to the thread.
func (s *Session) AppendUser(msg worklist.Message) error {
	if len(s.Thread) >= MaxTurns {
		return ErrFull
	}
	msg.Role = worklist.RoleUser
	if msg.ID == "" {
		msg.ID = worklist.NewMessageID()
	}
	s.Thread = append(s.Thread, msg)
	if msg.At.After(s.UpdatedAt) {
		s.UpdatedAt = msg.At
	}
	return nil
}

// turn is the index of the turn with id, or -1.
func (s Session) turn(id string) int {
	if id == "" {
		return -1
	}
	for i, m := range s.Thread {
		if m.ID == id {
			return i
		}
	}
	return -1
}

// Answered reports whether the user turn id has an answer: an agent turn replying
// to it that is not a system notice.
func (s Session) Answered(id string) bool {
	for _, m := range s.Thread {
		if m.Role == worklist.RoleAgent && m.ReplyTo == id && m.Notice == "" {
			return true
		}
	}
	return false
}

// noticed reports whether a notice answered the user turn id (a run ended without
// answering it): nothing is on its way.
func (s Session) noticed(id string) bool {
	for _, m := range s.Thread {
		if m.Role == worklist.RoleAgent && m.ReplyTo == id && m.Notice != "" {
			return true
		}
	}
	return false
}

// ApplyReply adds a run's reply to the user turn replyTo. It reports false, adding
// nothing, when that turn is gone or already answered (the first answer stored wins,
// so a retry is safe), or the thread is full.
func (s *Session) ApplyReply(replyTo string, msg worklist.Message, now time.Time) bool {
	i := s.turn(replyTo)
	if i < 0 || s.Thread[i].Role != worklist.RoleUser || s.Answered(replyTo) || len(s.Thread) >= MaxTurns+MaxTurns/2 {
		return false
	}
	msg.Role = worklist.RoleAgent
	msg.ReplyTo = replyTo
	msg.Effort = ""
	if msg.ID == "" {
		msg.ID = worklist.NewMessageID()
	}
	s.Thread = append(s.Thread, msg)
	s.UpdatedAt = now
	return true
}

// DropTurn removes the user turn id when nothing answered it: the run that would have
// was certainly not started.
func (s *Session) DropTurn(id string) bool {
	i := s.turn(id)
	if i < 0 || s.Thread[i].Role != worklist.RoleUser || s.Answered(id) || s.noticed(id) {
		return false
	}
	s.Thread = slices.Delete(s.Thread, i, i+1)
	return true
}

// Unanswered is the newest user turn nothing has replied to yet, if any.
func (s Session) Unanswered() (worklist.Message, bool) {
	for i := len(s.Thread) - 1; i >= 0; i-- {
		m := s.Thread[i]
		if m.Role != worklist.RoleUser {
			continue
		}
		if s.Answered(m.ID) || s.noticed(m.ID) {
			return worklist.Message{}, false
		}
		return m, true
	}
	return worklist.Message{}, false
}

// Window is what a run answering the user turn id reads: that turn and the turns
// before it, newest first up to maxHistoryBytes, oldest first in the result. ok is
// false when the turn is gone, not the user's, or already answered.
func (s Session) Window(id string) (target worklist.Message, history []worklist.Message, ok bool) {
	i := s.turn(id)
	if i < 0 || s.Thread[i].Role != worklist.RoleUser || s.Answered(id) {
		return worklist.Message{}, nil, false
	}
	budget := maxHistoryBytes
	start := i
	for start > 0 {
		n := len(s.Thread[start-1].Content)
		if n > budget {
			break
		}
		budget -= n
		start--
	}
	return s.Thread[i], slices.Clone(s.Thread[start:i]), true
}

// Store keeps each owner's work sessions.
type Store interface {
	// Get reads the owner's session id.
	Get(ctx context.Context, ownerID, id string) (Session, bool, error)
	// List summarizes the owner's sessions, most recently active first.
	List(ctx context.Context, ownerID string) ([]Summary, error)
	// Update reads the owner's session id (exists false and a zero Session when there
	// is none) and calls fn with it, in one atomic step. When fn reports a change,
	// the session it left is written (its ID kept), and if that adds a session past
	// MaxSessions, the least recently active others are dropped.
	Update(ctx context.Context, ownerID, id string, fn func(s *Session, exists bool) (bool, error)) error
	// Delete removes the owner's session id; a missing one is not an error.
	Delete(ctx context.Context, ownerID, id string) error
}

// Read is what a session run reads: the session with only its window (Window) as
// the thread, and the stored state of each member still stored as that member.
type Read struct {
	Session Session             `json:"session"`
	Items   []worklist.WorkItem `json:"items"`
}

// Conversationalist answers a session's turn: llm.Converser.SessionReply. items are
// the members' stored state (a member missing is no longer stored); tools, when
// non-nil, look up live GitHub data.
type Conversationalist interface {
	SessionReply(ctx context.Context, s Session, items []worklist.WorkItem, viewerLogin string, history []worklist.Message, userText string, tools worklist.ToolBox) (string, error)
}

// ReadItems reads the stored state of s's members from store, without threads (a
// bounded selection, worklist.SelectFrom), keeping only the items still stored as
// those members: a member whose ID now holds another GitHub item, or that is gone,
// is left out.
func ReadItems(ctx context.Context, store worklist.Store, ownerID string, s Session, now time.Time) ([]worklist.WorkItem, error) {
	if len(s.Items) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(s.Items))
	byID := make(map[string]Member, len(s.Items))
	for _, m := range s.Items {
		ids = append(ids, m.ID)
		byID[m.ID] = m
	}
	sel := worklist.Selection{IDs: ids, Limit: len(ids)}
	var out []worklist.WorkItem
	for {
		page, next, err := worklist.SelectFrom(ctx, store, ownerID, sel, now)
		if err != nil {
			return nil, err
		}
		for _, it := range page {
			if m, ok := byID[it.ID]; ok && m.Is(it) {
				out = append(out, it)
				delete(byID, it.ID)
			}
		}
		if next == "" || next == sel.After || len(page) == 0 {
			return out, nil
		}
		sel.After = next
	}
}

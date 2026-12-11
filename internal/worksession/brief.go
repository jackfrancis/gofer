package worksession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// Token is an item's mark as a session member on the radar: an opaque digest of its
// ID and identity (worklist.Identity), which each radar row carries (data-member) so
// the page can say which rows it shows. A send is refused unless the rows the page
// showed are the items gofer selects now (TokensAgree).
func Token(it worklist.WorkItem) string { return MemberOf(it).Token() }

// Token is the member's mark (worksession.Token).
func (m Member) Token() string {
	sum := sha256.Sum256([]byte(m.key()))
	return hex.EncodeToString(sum[:12])
}

// maxShown bounds the tokens a page sends: one past MaxItems says "too many" as well
// as any number more would.
const maxShown = MaxItems + 1

// ParseShown reads the tokens a form or query names (repeated field shown), as the
// page sends them: present reports whether the field was sent at all; tokens past
// maxShown, or of another shape, make it unusable (ok false).
func ParseShown(vals []string, present bool) (tokens []string, ok bool) {
	if !present {
		return nil, false
	}
	if len(vals) > maxShown {
		return nil, false
	}
	for _, v := range vals {
		if v == "" {
			continue // the field sent empty: no rows shown
		}
		if len(v) != 24 || strings.Trim(v, "0123456789abcdef") != "" {
			return nil, false
		}
		tokens = append(tokens, v)
	}
	return tokens, true
}

// TokensAgree reports whether the rows a page showed (tokens) are the items gofer
// selects now (count of them, members when there are at most MaxItems): the same
// set, or more than MaxItems on both sides (a session covers neither).
func TokensAgree(tokens []string, count int, members []Member) bool {
	if count > MaxItems || len(tokens) > MaxItems {
		return count > MaxItems && len(tokens) > MaxItems
	}
	if len(tokens) != len(members) {
		return false
	}
	want := make(map[string]bool, len(members))
	for _, m := range members {
		want[m.Token()] = true
	}
	seen := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		if !want[t] || seen[t] {
			return false
		}
		seen[t] = true
	}
	return true
}

// MaxBriefBytes bounds one member's summary (Brief), so a session read stays small
// whatever the items hold: MaxItems of them, the session's members and its history
// window (maxHistoryBytes) fit well inside the agent plane's response cap.
const MaxBriefBytes = 2 << 10

// Read is what a session run reads: the session with only its window (Window) as
// the thread, and one summary per member (Briefs, aligned with Session.Items),
// worked out by the web tier from the stored items, so the read is bounded and
// carries nothing the run must not show the model.
type Read struct {
	Session Session  `json:"session"`
	Briefs  []string `json:"briefs"`
}

// Conversationalist answers a session's turn: llm.Converser.SessionReply. briefs
// are the members' summaries (Read.Briefs); tools, when non-nil, look up live GitHub
// data.
type Conversationalist interface {
	SessionReply(ctx context.Context, s Session, briefs []string, viewerLogin string, history []worklist.Message, userText string, tools worklist.ToolBox) (string, error)
}

// ReadBriefs summarizes s's members from their stored state in store, without
// threads (a bounded selection, worklist.SelectFrom), aligned with s.Items. A member
// gofer no longer stores as that GitHub item (its ID gone, or now holding another
// item) is marked unavailable (Unavailable): its address may name another item now,
// so the model is not sent to look it up.
func ReadBriefs(ctx context.Context, store worklist.Store, ownerID string, s Session, now time.Time) ([]string, error) {
	out := make([]string, len(s.Items))
	if len(s.Items) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(s.Items))
	at := make(map[string]int, len(s.Items))
	for i, m := range s.Items {
		ids = append(ids, m.ID)
		at[m.ID] = i
	}
	sel := worklist.Selection{IDs: ids, Limit: len(ids)}
	for {
		page, next, err := worklist.SelectFrom(ctx, store, ownerID, sel, now)
		if err != nil {
			return nil, err
		}
		for _, it := range page {
			if i, ok := at[it.ID]; ok && out[i] == "" && s.Items[i].Is(it) {
				out[i] = Brief(it, now)
			}
		}
		if next == "" || next == sel.After || len(page) == 0 {
			break
		}
		sel.After = next
	}
	for i, m := range s.Items {
		if out[i] == "" {
			out[i] = Unavailable(m)
		}
	}
	return out, nil
}

// Unavailable is the summary of a member gofer no longer stores as that GitHub item:
// what the session recorded of it, and that its address may now name another item.
func Unavailable(m Member) string {
	return clip(fmt.Sprintf("%s#%d (%s) %q — unavailable: gofer no longer tracks this item, and that address may now belong to a different item, so do not look it up or describe it beyond what this line says.",
		oneLine(m.Repo), m.Number, typeName(m.Type), oneLine(m.Title)), MaxBriefBytes-len("…"))
}

// typeName is an item type in words.
func typeName(t worklist.ItemType) string {
	if t == worklist.TypePullRequest {
		return "pull request"
	}
	return "issue"
}

// oneLine is v as one line of data inside the session's <<< >>> block: whitespace
// collapsed, and no ">>" that could close it.
func oneLine(v string) string {
	v = strings.Join(strings.Fields(v), " ")
	for strings.Contains(v, ">>") {
		v = strings.ReplaceAll(v, ">>", "> >")
	}
	return v
}

// Brief is one line about it, at most MaxBriefBytes: what the radar row shows,
// scored as the radar scores it now (worklist.Rescore). Its research adjustment is
// left out first: research is derived from Discuss turns, which a session read
// cannot check are still visible (worklist.ResearchReflectsVisibleThread), so a
// rationale summarizing a turn the owner hid never reaches the model.
func Brief(it worklist.WorkItem, now time.Time) string {
	it.Signals.Research = nil
	g := it.GitHub
	var parts []string
	state := g.State
	switch {
	case g.Merged:
		state = "merged"
	case g.Draft && state == "open":
		state = "draft"
	}
	head := fmt.Sprintf("%s#%d (%s", oneLine(g.Repo), g.Number, typeName(it.Type))
	if state != "" {
		head += ", " + oneLine(state)
	}
	head += fmt.Sprintf(") %q", oneLine(g.Title))
	if g.Author != "" {
		head += " by @" + oneLine(g.Author)
	}
	parts = append(parts, head)
	switch {
	case it.IsHidden():
		parts = append(parts, "hidden by the user")
	case !it.Meta.CompletedAt.IsZero():
		parts = append(parts, "off the radar (closed, merged or no longer involving the user)")
	case it.Meta.AwaitingRefresh:
		parts = append(parts, "not ranked until the next refresh")
	default:
		m := worklist.Rescore(it, now)
		pri := string(m.Priority)
		if m.Priority == worklist.PriorityNone {
			pri = "unranked"
		}
		parts = append(parts, fmt.Sprintf("priority %s, rank %.2f (relevance %.2f, impact %.2f, engagement %.2f, urgency %.2f)", pri, m.Rank, m.Relevance, m.Impact, m.Engagement, m.Urgency))
		if m.Rationale != "" {
			parts = append(parts, "why: "+oneLine(m.Rationale))
		}
	}
	if len(it.Signals.Reasons) > 0 {
		rs := make([]string, len(it.Signals.Reasons))
		for i, r := range it.Signals.Reasons {
			rs[i] = string(r)
		}
		parts = append(parts, "on the radar because: "+oneLine(strings.Join(rs, ", ")))
	}
	if w, ok := it.Waiting(); ok {
		who := "others"
		if w.On != "" {
			who = "@" + w.On
		}
		parts = append(parts, "waiting on "+oneLine(who))
	}
	if labels := it.Signals.Labels; len(labels) > 0 {
		parts = append(parts, "labels: "+oneLine(strings.Join(labels, ", ")))
	}
	if ci := g.CI; ci != nil {
		c := fmt.Sprintf("CI: %d passed, %d running", ci.Passed, ci.Pending)
		if len(ci.Failed) > 0 {
			c += ", failed: " + oneLine(strings.Join(ci.Failed, ", "))
		}
		parts = append(parts, c)
	}
	switch it.ReviewState() {
	case worklist.ReviewCurrent:
		parts = append(parts, "the user reviewed the current head")
	case worklist.ReviewStale:
		parts = append(parts, "the user reviewed an earlier commit")
	}
	return clip(strings.Join(parts, "; "), MaxBriefBytes-len("…"))
}

// Text says in words which filters chose a session's items.
func (f Filters) Text() string {
	parts := []string{
		"projects: " + f.Projects.text("no project"),
		"labels: " + f.Labels.text("no label"),
		"authors: " + f.Authors.text("unknown author"),
	}
	if f.Search != "" {
		parts = append(parts, fmt.Sprintf("title contains %q", f.Search))
	}
	return strings.Join(parts, "; ")
}

func (f Facet) text(none string) string {
	if f.All {
		return "all"
	}
	v := append([]string(nil), f.Values...)
	if f.None {
		v = append(v, none)
	}
	if len(v) == 0 {
		return "none"
	}
	return strings.Join(v, ", ")
}

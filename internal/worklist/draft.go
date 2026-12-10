package worklist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// This file is the draft review (ADR 0010): a converse run, asked by a
// KindDraftReviewRequest turn, reads the review conversation and the pull request's
// diff and answers with the comments the conversation agrees on, anchored to diff
// lines. The reply carries them as a DraftReview. Nothing is posted by the run: the
// web tier shows the draft under the reply, and only the owner's confirmation creates
// a PENDING review on GitHub, with the write grant, which never leaves the web tier.

// Bounds on a stored draft review. AppendReply enforces them, so whatever a run
// sends, a stored draft is at most about MaxDraftComments*(MaxDraftCommentBytes +
// MaxDraftPathBytes) + MaxDraftBodyBytes.
const (
	MaxDraftComments     = 30
	MaxDraftCommentBytes = 4 << 10
	MaxDraftPathBytes    = 1 << 10
	MaxDraftBodyBytes    = 8 << 10
	maxDraftRefBytes     = 255
)

// Diff sides a draft comment anchors to, as GitHub names them: RIGHT is the pull
// request's version of the file (an added or unchanged line), LEFT the base's (a
// deleted line).
const (
	SideRight = "RIGHT"
	SideLeft  = "LEFT"
)

// ApprovalCommands is the review text an approving draft adds (DraftReview.Approve):
// Prow's approval commands, each on its own line, as Prow's lgtm and approve plugins
// read them from a submitted review's body.
const ApprovalCommands = "/lgtm\n/approve"

// The parts of a draft reply's text that describe its approval. The draft run
// (internal/agent) writes them, and the store removes them when it withholds the
// approval (AppendReply), so a reply never claims an approval its stored draft does
// not carry.
const (
	// ApprovalLead starts the line that opens a reply whose draft is an approval and
	// nothing else.
	ApprovalLead = "**Drafted an approval**"
	// ApprovalAlso is the sentence a reply with comments adds for an approval.
	ApprovalAlso = " The conversation also agrees the pull request is ready to approve."
	// ApprovalBlock shows the approval's commands.
	ApprovalBlock = "\n**Approval** (a general comment, on lines of its own)\n\n```\n" + ApprovalCommands + "\n```\n"
)

// Why an approval the conversation agreed on was withheld, as a draft reply's text
// says it. The run writes NoApprovalUnread too; the store writes them all when it
// withholds an approval the run sent (AppendReply).
const (
	NoApprovalUnread  = "\n**No approval drafted.** The conversation agrees on approving, but it is longer than gofer reads at once, so some of it was not read, and a message there (a hold you placed, say) could disagree. Hide the turns you no longer need, then draft again.\n"
	noApprovalToggled = "\n**No approval drafted.** The conversation agrees on approving, but a turn before the request was hidden or unhidden after this draft was asked for, so gofer cannot confirm the conversation the draft read. Draft again.\n"
	noApprovalStale   = "\n**No approval drafted.** The conversation agrees on approving, but its latest review did not read the revision this draft is anchored to, so no approval can be drafted from it. Review the current revision, then draft again.\n"
	// NoApprovalUnnamed: the drafter named no answer an approval may rest on (a
	// visible review no older than the latest one, or a later Discuss answer that read
	// the whole revision).
	NoApprovalUnnamed = "\n**No approval drafted.** The conversation agrees on approving, but gofer could not tie the approval to the review, or the Discuss answer that recorded the diff it read, that recommends it, so it cannot check what the approval rests on. Ask in Discuss whether the current revision is ready, or have it reviewed, then draft again.\n"
)

// withholdApproval drops the approval from reply's draft (the whole draft, when that
// was all of it) and rewrites the text to match: the approval's parts go, and why
// is added, so the thread never describes an approval the stored draft does not
// carry. The comments and everything else the text says stand.
func withholdApproval(reply *Message, why string) {
	if d := reply.Draft; d != nil {
		d.Approve, d.Diff = false, "" // as BoundDraft stores a draft that does not approve, so it stays Current
		if d.Empty() {
			reply.Draft = nil
		}
	}
	c := reply.Content
	if strings.HasPrefix(c, ApprovalLead) {
		_, c, _ = strings.Cut(c, "\n") // the approval was the whole draft: its line goes
	}
	c = strings.Replace(c, ApprovalAlso, "", 1)
	c = strings.Replace(c, ApprovalBlock, "", 1)
	reply.Content = strings.TrimLeft(strings.TrimLeft(c, "\n")+why, "\n")
}

// DraftReview is the structured result of a draft-review run: inline comments
// anchored to lines of one pull request's diff, a summary Body for the agreed points
// no diff line carries, and Approve when the conversation agrees the pull request is
// ready to approve. It rides on the agent reply (Message.Draft).
//
// Repo, Number, Commit and BaseRef pin what the comments were anchored to. They are
// part of the draft, so its Digest binds them: the web tier creates the review only
// on that pull request (still the item's), while its head is still Commit and its
// base branch still BaseRef, since a push or a retarget changes what the lines mean.
type DraftReview struct {
	Repo     string         `json:"repo"`
	Number   int            `json:"number"`
	Commit   string         `json:"commit"`
	BaseRef  string         `json:"base_ref"`
	Body     string         `json:"body,omitempty"`
	Comments []DraftComment `json:"comments,omitempty"`
	// Approve marks a draft whose conversation agrees the pull request is ready to
	// approve: the review then carries ApprovalCommands as a general comment (in its
	// body, after the summary; ReviewBody), which the owner may leave out like any
	// other part. It is kept apart from Body so the summary's bound never cuts it.
	Approve bool `json:"approve,omitempty"`
	// Diff is, on an approving draft, the digest of the whole diff it approves
	// (github.DiffDigest), the one the latest review read: the web tier creates the
	// review only while the pull request still shows exactly that diff. Empty on a
	// draft that does not approve; an approving draft without a valid one approves
	// nothing (BoundDraft).
	Diff string `json:"diff,omitempty"`
	// Patches maps every commented file to the PatchDigest of the patch its comments
	// were anchored to. The web tier re-reads those patches before it creates the
	// review and refuses if one changed: a related change merged into the base can
	// move the merge base, and with it the lines, without moving the head or the base
	// branch.
	Patches map[string]string `json:"patches,omitempty"`
	// Edited counts the owner's saved edits of the draft's text (EditDraft), 0 for the
	// text as drafted. Only the web tier sets it (AppendReply clears whatever a run
	// sends); it is part of the Digest, so every saved edit retires a page rendered
	// before it, and of two copies of one turn the more edited is the newer
	// (reconcileTurn).
	Edited int `json:"edited,omitempty"`
}

// PatchDigest identifies one file's patch as GitHub lists it on the pull request's
// files: hex SHA-256 of the patch text (ghcomment.PatchDigest computes the same).
func PatchDigest(patch string) string {
	sum := sha256.Sum256([]byte(patch))
	return hex.EncodeToString(sum[:])
}

// DraftComment is one inline comment: a single line of one file's diff.
type DraftComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// DraftReceipt records the owner's confirmation of a draft (Message.DraftReceipt),
// written by the web tier only. It is claimed (DraftCreating) in the store before
// gofer asks GitHub for anything, so a replayed confirmation finds it and writes
// nothing, across a restart too; then settled to what happened, or removed when
// GitHub certainly created nothing, so the owner can try again.
type DraftReceipt struct {
	State string `json:"state"` // DraftCreating | DraftCreated | DraftUnknown
	URL   string `json:"url,omitempty"`
	// Body is the review body sent (ReviewBody of what the owner kept), recorded in
	// the claim, before gofer contacts GitHub, so a confirmation interrupted after
	// GitHub created the review still shows it. GitHub's dialog for submitting a
	// pending review can open with an empty summary that replaces it, so the thread
	// shows it to copy into that dialog.
	Body string    `json:"body,omitempty"`
	At   time.Time `json:"at"`
	// Form is the Digest the confirming page named, when the confirmation first saved
	// that page's edit (so the draft it claimed has another Digest): a retry of the
	// same request, whose answer was lost, names it again and is shown this receipt,
	// sending nothing. Empty when the page named the draft as claimed.
	Form string `json:"form,omitempty"`
	// Submitted records what became of a created review, once gofer knows it is no
	// longer pending: gofer submitted it on the owner's click (SubmittedApproved,
	// SubmittedCommented), or found it already submitted on GitHub
	// (SubmittedElsewhere). Empty while it is, as far as gofer knows, pending.
	Submitted string `json:"submitted,omitempty"`
	// Seen holds, on a receipt still being created (DraftCreating), the GitHub IDs
	// of the owner's reviews refreshes saw submitted meanwhile (GitHubRef.
	// SubmittedReview, as each write-back sent or kept it), ascending, at most
	// MaxSeenSubmitted, the newest kept. The review's own ID is unknown until
	// GitHub answers, and the owner may submit it on GitHub, and a later review
	// besides, before SettleDraft records it: the item keeps only the newest ID,
	// so SettleDraft matches the created review against these too.
	Seen []int64 `json:"seen_submitted,omitempty"`
}

// MaxSeenSubmitted bounds DraftReceipt.Seen. A creation is in flight for at most
// draftReviewTimeout, and refreshes of one owner never overlap, so a handful is
// the most a receipt sees.
const MaxSeenSubmitted = 32

// DraftReceipt states.
const (
	DraftCreating = "creating" // claimed; the request to GitHub may be under way, or was cut off
	DraftCreated  = "created"
	DraftUnknown  = "unknown" // the request reached GitHub, but its answer was lost
)

// DraftReceipt.Submitted values.
const (
	SubmittedApproved  = "approved"  // gofer submitted it as an approval
	SubmittedCommented = "commented" // gofer submitted it as a comment
	SubmittedElsewhere = "elsewhere" // GitHub shows it already submitted
)

// ReviewID is the GitHub ID of the review the receipt's confirmation created, read
// from its link (…#pullrequestreview-<id>, as GitHub's html_url names it), or 0 when
// gofer has none.
func (r *DraftReceipt) ReviewID() int64 {
	if r == nil || r.State != DraftCreated {
		return 0
	}
	u, err := url.Parse(r.URL)
	if err != nil {
		return 0
	}
	digits, ok := strings.CutPrefix(u.Fragment, "pullrequestreview-")
	if !ok {
		return 0
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != digits {
		return 0
	}
	return id
}

// Submittable reports whether gofer can offer to submit the review the receipt's
// confirmation created: created, with a known ID, a summary to send (GitHub's own
// dialog can drop only a summary, and a comment review needs one), and not known to
// be submitted.
func (r *DraftReceipt) Submittable() bool {
	return r != nil && r.State == DraftCreated && r.Submitted == "" && strings.TrimSpace(r.Body) != "" && r.ReviewID() > 0
}

// SettleSubmittedReceipts returns thread with the receipts the review GitHub IDs
// ids name settled: a created review gofer still records as pending, which enrich
// saw submitted (GitHubRef.SubmittedReview), is marked submitted elsewhere
// (SubmittedElsewhere), and a receipt still being created records the IDs (Seen)
// for SettleDraft to match once GitHub names its review. Only that review's own ID
// proves it: a review submitted after the confirmation's claim may be another one
// (submitted while gofer created this one, or after the owner discarded it), and
// a review ID names one review on all of GitHub, so it never matches another pull
// request's receipt. The mark is stored on the receipt, so it stands whatever the
// item's evidence says later. thread is never changed in place: a changed one is a
// copy, and IDs of 0 change nothing. The merge applies it to every write-back, and
// SettleDraft to the receipt it stores.
func SettleSubmittedReceipts(thread []Message, ids ...int64) []Message {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return id <= 0 })
	if len(ids) == 0 {
		return thread
	}
	var out []Message
	for i, m := range thread {
		rec := m.DraftReceipt
		if rec == nil || rec.Submitted != "" {
			continue
		}
		var v DraftReceipt
		switch {
		case rec.State == DraftCreated && slices.Contains(ids, rec.ReviewID()):
			v = *rec
			v.Submitted = SubmittedElsewhere
		case rec.State == DraftCreating:
			seen := addSeen(rec.Seen, ids...)
			if slices.Equal(seen, rec.Seen) {
				continue
			}
			v = *rec
			v.Seen = seen
		default:
			continue
		}
		if out == nil {
			out = slices.Clone(thread)
		}
		out[i].DraftReceipt = &v
	}
	if out == nil {
		return thread
	}
	return out
}

// addSeen returns seen (a DraftReceipt.Seen) with ids added: a new slice,
// ascending, without repeats or IDs of 0, at most MaxSeenSubmitted, the newest
// (largest) kept.
func addSeen(seen []int64, ids ...int64) []int64 {
	out := slices.Clone(seen)
	for _, id := range ids {
		if id > 0 && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	if len(out) > MaxSeenSubmitted {
		out = out[len(out)-MaxSeenSubmitted:]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// KeepSubmittedReview settles a write-back's GitHubRef.SubmittedReview in the
// merge, inside the store's update: the larger of the stored and the sent, since
// review IDs grow and each is a review seen submitted, so a run that read an older
// copy, or sends none, lowers nothing. An item that is not a pull request keeps
// none.
func KeepSubmittedReview(incoming *WorkItem, stored WorkItem) {
	if incoming.Type != TypePullRequest {
		incoming.GitHub.SubmittedReview = 0
		return
	}
	incoming.GitHub.SubmittedReview = max(incoming.GitHub.SubmittedReview, stored.GitHub.SubmittedReview, 0)
}

// SubmitsApproval reports whether submitting the review the receipt's confirmation
// created approves it: the draft approves, and the body sent carries its approval
// commands (the owner kept them).
func (r *DraftReceipt) SubmitsApproval(d *DraftReview) bool {
	return r != nil && d != nil && d.Approve && strings.HasSuffix(r.Body, ApprovalCommands)
}

// Empty reports whether the draft has nothing to post.
func (d *DraftReview) Empty() bool {
	return d == nil || (strings.TrimSpace(d.Body) == "" && len(d.Comments) == 0 && !d.Approve)
}

// ReviewBody is the body of the review created from a draft: the summary, if kept,
// then ApprovalCommands, if kept, on lines of their own.
func ReviewBody(summary string, approve bool) string {
	switch {
	case !approve:
		return summary
	case summary == "":
		return ApprovalCommands
	}
	return summary + "\n\n" + ApprovalCommands
}

// Digest identifies the draft: its content and the pull request, commit and base it
// is pinned to. The thread page posts it back with the owner's selection, and the
// web tier refuses a confirmation whose stored draft no longer matches.
func (d *DraftReview) Digest() string {
	if d == nil {
		return ""
	}
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// For reports whether the draft is pinned to the item's pull request as it stands now.
func (d *DraftReview) For(it WorkItem) bool {
	return d != nil && it.Type == TypePullRequest && strings.EqualFold(d.Repo, it.GitHub.Repo) && d.Number == it.GitHub.Number
}

var draftRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// BoundDraft returns d normalized to what may be stored: nil when its pin (repo,
// number, full commit id, base branch) is invalid or nothing is left to post;
// comments with an empty body, an invalid path, a line below 1, an unknown side, or
// no valid patch digest for their file dropped; command lines in the text
// neutralized (NeutralizeCommands); text cut to its bound; at most MaxDraftComments
// comments; patch digests kept for commented files only. A side left empty is RIGHT.
func BoundDraft(d *DraftReview) *DraftReview {
	if d == nil || !validCommit(d.Commit) || !draftRepo.MatchString(d.Repo) || d.Number <= 0 || !validRef(d.BaseRef) {
		return nil
	}
	out := &DraftReview{
		Repo: d.Repo, Number: d.Number, Commit: strings.ToLower(d.Commit), BaseRef: d.BaseRef,
		Body:    boundDraftText(d.Body, MaxDraftBodyBytes),
		Approve: d.Approve && validDigest(d.Diff),
		Edited:  max(d.Edited, 0),
	}
	if out.Approve {
		out.Diff = strings.ToLower(d.Diff)
	}
	for _, c := range d.Comments {
		if len(out.Comments) == MaxDraftComments {
			break
		}
		side := strings.ToUpper(strings.TrimSpace(c.Side))
		if side == "" {
			side = SideRight
		}
		body := trimDraftText(c.Body)
		digest := d.Patches[c.Path]
		if body == "" || c.Line < 1 || (side != SideRight && side != SideLeft) || !ValidDraftPath(c.Path) || !validDigest(digest) {
			continue
		}
		out.Comments = append(out.Comments, DraftComment{Path: c.Path, Line: c.Line, Side: side, Body: boundDraftText(body, MaxDraftCommentBytes)})
		if out.Patches == nil {
			out.Patches = map[string]string{}
		}
		out.Patches[c.Path] = strings.ToLower(digest)
	}
	if out.Empty() {
		return nil
	}
	return out
}

// boundDraftText is a draft text as BoundDraft stores it: trimmed (trimDraftText),
// its command lines neutralized (with its line endings LF), and cut to max bytes.
func boundDraftText(s string, max int) string {
	return cutText(NeutralizeCommands(trimDraftText(s)), max)
}

// trimDraftText drops the blank lines a draft text starts with, which mean nothing
// in Markdown: blank as Markdown counts it, empty or of spaces and tabs alone (a
// line holding a nonbreaking space is not blank, and it keeps the indented line
// after it a paragraph rather than a code block). Everything after them is kept:
// four spaces of indentation make a code block, and a fence left open runs to the
// end of the text, its trailing blank lines and spaces included (an example's empty
// last records or fields). A text of space alone is empty. Its line endings are left
// as they are.
func trimDraftText(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	for {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 || strings.Trim(s[:i], " \t") != "" {
			return s
		}
		if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
			i++
		}
		s = s[i+1:]
	}
}

// validDigest reports whether s is a hex SHA-256.
func validDigest(s string) bool {
	return len(s) == 64 && isHex(s)
}

// validRef reports whether s can be a stored branch name: non-empty, bounded, UTF-8.
func validRef(s string) bool {
	return s != "" && len(s) <= maxDraftRefBytes && utf8.ValidString(s)
}

// Current reports whether d is what BoundDraft would store today. A draft stored
// under older rules (before command lines were neutralized, say) is not: the thread
// does not offer it and a confirmation of it is refused (OfferedDraft), so it can
// never send text today's rules would change. Drafting again replaces it.
func (d *DraftReview) Current() bool {
	b := BoundDraft(d)
	return b != nil && b.Digest() == d.Digest()
}

// commandLine matches a line a bot such as Prow reads as a command: a slash and a
// command word at the start of the line (after any indentation), then the end of
// the line or a space. A path such as /usr/bin/x is not one: its word runs into
// another slash.
var commandLine = regexp.MustCompile(`^([ \t]*)(/[A-Za-z][A-Za-z0-9_-]*)([ \t\r].*)?$`)

// SuggestionNote follows a suggestion block NeutralizeCommands turned into a plain
// code block.
const SuggestionNote = "_(gofer did not offer this as a suggested change: a line in it would act as a bot command on GitHub, so it is shown as plain code.)_"

// NeutralizeCommands returns model-written review text with its line endings
// normalized to LF and every command line (commandLine: /lgtm, /approve, /hold, ...)
// made inert by wrapping its command in backticks, so it reads the same but no
// longer starts with a slash. A drafted review acts on a pull request only through
// what the owner selects: its approval commands come from DraftReview.Approve alone,
// never from the text.
//
// Line endings come first: a bot splits lines at LF, and a browser turns a bare CR
// into LF before the page's copy button reads the text, so a CR could otherwise hide
// a command from this check and reveal it in the pasted text. The text stored, shown
// and copied is this one.
//
// A GitHub suggestion block is applied verbatim, so it is never altered and left a
// suggestion: one holding a command line (a .gitignore's /dist, say) becomes a plain
// code block, with SuggestionNote after it, so the author cannot apply the altered
// text. Blocks are found as Markdown parses them (goldmark), so a suggestion nested
// in a list, with its fence indented past three spaces, is one too. Lines outside
// any suggestion are judged as a bot reads them, raw. The result is a fixed point.
func NeutralizeCommands(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	hit := make([]bool, len(lines))
	found := false
	for i, l := range lines {
		hit[i] = commandLine.MatchString(l)
		found = found || hit[i]
	}
	if !found {
		return s
	}
	starts := make([]int, len(lines)) // each line's byte offset in s
	for i, off := 1, 0; i < len(lines); i++ {
		off += len(lines[i-1]) + 1
		starts[i] = off
	}
	lineOf := func(off int) int { return sort.Search(len(starts), func(i int) bool { return starts[i] > off }) - 1 }

	// Suggestion blocks holding a command line: the language to replace on the
	// opening line, and where the note goes.
	type demotion struct{ col, n int }
	opener := map[int]demotion{}  // opening line -> the language's column and length
	noteAfter := map[int]string{} // line -> the note, indented to the block's fence
	src := []byte(s)
	doc := goldmark.New().Parser().Parse(text.NewReader(src))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		fc, ok := n.(*ast.FencedCodeBlock)
		if !entering || !ok || fc.Info == nil || fc.Lines().Len() == 0 {
			return ast.WalkContinue, nil
		}
		lang := fc.Language(src)
		if !strings.EqualFold(string(lang), "suggestion") {
			return ast.WalkContinue, nil
		}
		first, last := lineOf(fc.Lines().At(0).Start), lineOf(fc.Lines().At(fc.Lines().Len()-1).Start)
		if !slices.Contains(hit[first:last+1], true) {
			return ast.WalkContinue, nil
		}
		info := fc.Info.Segment.Start
		open := lineOf(info)
		opener[open] = demotion{col: info - starts[open], n: len(lang)}
		fence := strings.IndexAny(lines[open], "`~")
		indent := strings.Map(func(r rune) rune {
			if r == '\t' {
				return r
			}
			return ' '
		}, lines[open][:max(fence, 0)])
		end := len(lines) - 1 // the closing fence, or the last line of a block left open
		for k := last + 1; k < len(lines); k++ {
			if t := strings.TrimSpace(lines[k]); len(t) >= 3 && (strings.Trim(t, "`") == "" || strings.Trim(t, "~") == "") {
				end = k
				break
			}
		}
		noteAfter[end] = indent + SuggestionNote
		return ast.WalkContinue, nil
	})

	out := make([]string, 0, len(lines)+len(noteAfter))
	for i, l := range lines {
		switch d, ok := opener[i]; {
		case ok:
			l = l[:d.col] + "text" + l[d.col+d.n:]
		case hit[i]:
			l = commandLine.ReplaceAllString(l, "$1`$2`$3")
		}
		out = append(out, l)
		if note, ok := noteAfter[i]; ok {
			out = append(out, note)
		}
	}
	return strings.Join(out, "\n")
}

// ValidDraftPath reports whether p can name a file in a diff: a relative path
// within MaxDraftPathBytes, valid UTF-8, with no control characters.
func ValidDraftPath(p string) bool {
	if p == "" || len(p) > MaxDraftPathBytes || !utf8.ValidString(p) || strings.HasPrefix(p, "/") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validCommit reports whether s is a full commit id (SHA-1 or SHA-256, hex).
func validCommit(s string) bool {
	return (len(s) == 40 || len(s) == 64) && isHex(s)
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// cutText cuts s to at most max bytes without splitting a rune.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const mark = "…"
	s = s[:max-len(mark)]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + mark
}

// IsDraftReviewRequest reports whether turn i is a draft-review request.
func (w WorkItem) IsDraftReviewRequest(i int) bool {
	return i >= 0 && i < len(w.Thread) && w.Thread[i].Role == RoleUser && w.Thread[i].Kind == KindDraftReviewRequest
}

// LatestDraft returns the position of the reply carrying the draft the thread
// offers, or -1. Only the newest draft request counts: its reply, if it has one, is
// not hidden, and carries a draft. So a redraft that found nothing to draft retires
// the draft before it, and a late reply to an older request never supersedes a newer
// result. A hidden request or reply offers nothing.
func (w WorkItem) LatestDraft() int {
	_, j := w.latestDraft()
	return j
}

// latestDraft returns the positions of the newest draft request and of the reply
// carrying the draft the thread offers (LatestDraft), or -1, -1.
func (w WorkItem) latestDraft() (req, reply int) {
	for i := len(w.Thread) - 1; i >= 0; i-- {
		if !w.IsDraftReviewRequest(i) {
			continue
		}
		if w.Thread[i].Hidden {
			return -1, -1
		}
		j, ok := w.replies()[w.TurnKey(i)]
		if !ok || w.Thread[j].Hidden || w.Thread[j].Draft == nil {
			return -1, -1
		}
		return i, j
	}
	return -1, -1
}

// RedraftRedundant reports whether drafting again would only repeat the draft the
// thread offers (LatestDraft), because the conversation the drafter reads is the one
// it read: the draft is unconfirmed and still pinned to the item's pull request
// (DraftReview.For); no turn after its request but the draft itself is visible (the
// drafter read only the turns before its request, so a correction posted while it
// worked, even one answered before the draft landed, is new to it); and no turn
// before the request was hidden or unhidden since the request was saved (a HiddenRev
// above the request's ReadRev), so hiding or unhiding an earlier instruction opens
// drafting again. Revisions, not times, order the two: each is assigned inside the
// store update that saved it, and a retry of the request keeps its ReadRev, so a
// slow first run's draft is still judged by what it could have read. A request
// saved before revisions were recorded (no ReadRevKnown) cannot be judged so, and
// its draft never counts as redundant: the thread keeps the button, as it did then.
// A toggle after
// the request but before its run read the thread counts too, which errs toward
// offering the button. An edited draft (DraftReview.Edited) is no longer what the
// drafter would repeat: an edit can remove a comment but never put one back, so
// drafting again is how the owner recovers what they removed. A confirmed draft (any
// receipt) is used up: the thread says to draft again to start over. A retired draft (an empty redraft, a hidden request or
// reply, another pull request) leaves drafting open.
//
// The head the draft is anchored to is not compared with the item's: gofer has no
// observation of the head it can order against the drafter's own read. A draft that
// GitHub finds out of date is refused when confirmed (comment.ReviewResult.Stale),
// and that result offers drafting again.
func (w WorkItem) RedraftRedundant() bool {
	req, i := w.latestDraft()
	if i < 0 {
		return false
	}
	if d := w.Thread[i].Draft; !d.For(w) || !d.Current() || d.Edited > 0 || w.Thread[i].DraftReceipt != nil {
		return false
	}
	if w.toggledSince(req) {
		return false
	}
	for j := req + 1; j < len(w.Thread); j++ {
		if j != i && !w.Thread[j].WithheldFromModel() { // a pending comment: a draft would read nothing new
			return false
		}
	}
	return true
}

// toggledSince reports whether a turn before the draft-review request at req was
// hidden or unhidden since the request was saved (a HiddenRev above its ReadRev), or
// whether that cannot be told (a request saved before revisions, no ReadRevKnown):
// either way, the conversation its run read may not be the one the thread shows now.
func (w WorkItem) toggledSince(req int) bool {
	if !w.Thread[req].ReadRevKnown {
		return true
	}
	for j := range req {
		if w.Thread[j].HiddenRev > w.Thread[req].ReadRev {
			return true
		}
	}
	return false
}

// VisibilityRev is the thread's visibility revision: the highest HiddenRev in it, or
// 0. Turns are only appended (clearing removes them all), so it only grows while the
// thread stands. Read it inside the store update whose result depends on it.
func (w WorkItem) VisibilityRev() int {
	rev := 0
	for _, m := range w.Thread {
		rev = max(rev, m.HiddenRev)
	}
	return rev
}

// SetHidden hides (or unhides) turn i, reporting whether its visibility changed. A
// change takes the thread's next visibility revision (HiddenRev), so a draft whose
// request was saved before it no longer counts as reading the conversation as it
// stands (RedraftRedundant). Call it inside the store update that saves the change,
// so the revision follows the order of the saved writes.
func (w *WorkItem) SetHidden(i int, hidden bool) bool {
	if i < 0 || i >= len(w.Thread) || w.Thread[i].Hidden == hidden {
		return false
	}
	rev := w.VisibilityRev() + 1
	w.Thread[i].Hidden = hidden
	w.Thread[i].HiddenRev = rev
	w.Thread[i].HiddenByAll = false // the owner's decision about this turn alone
	return true
}

// HideAll hides every visible turn of the thread ("Hide all" on the Discuss page),
// so the conversation that follows starts with a clean context: a hidden turn is
// withheld from every model read (Message.WithheldFromModel). It skips a comment whose
// post may still be running (CommentInFlight, with now and window), as the owner
// cannot hide one turn by turn either. Every turn it hides takes one new visibility
// revision, the thread's next (SetHidden): one change, saved by one store update.
// Every hidden turn, those it hides and those already hidden (their revisions kept),
// is marked HiddenByAll, so no run answers it from now on (agent.turnToAnswer) and a
// reply already underway lands hidden (AppendReply). It reports whether it changed
// any stored field, a mark alone included (another tab may have hidden the last
// visible turn meanwhile): the caller saves the item whenever it did. Call it inside
// the store update that saves it.
func (w *WorkItem) HideAll(now time.Time, window time.Duration) bool {
	rev := w.VisibilityRev() + 1
	changed := false
	for i := range w.Thread {
		if w.CommentInFlight(i, now, window) {
			continue
		}
		if !w.Thread[i].Hidden {
			w.Thread[i].Hidden = true
			w.Thread[i].HiddenRev = rev
			changed = true
		}
		if !w.Thread[i].HiddenByAll {
			w.Thread[i].HiddenByAll = true
			changed = true
		}
	}
	return changed
}

// CanHideAll reports whether HideAll would hide anything: some turn is visible and
// not a comment still being posted.
func (w WorkItem) CanHideAll(now time.Time, window time.Duration) bool {
	for i := range w.Thread {
		if !w.Thread[i].Hidden && !w.CommentInFlight(i, now, window) {
			return true
		}
	}
	return false
}

// OfferedDraft returns the position of the draft turn key names if it is the draft
// the thread offers now (LatestDraft), its digest is digest, and it is pinned to the
// item's pull request as it stands (DraftReview.For), and it is what today's rules
// would store (DraftReview.Current). A receipt on it does not matter here: the
// caller decides what a confirmed draft means.
func (w WorkItem) OfferedDraft(key, digest string) (int, bool) {
	i := w.LatestDraft()
	if i < 0 || w.TurnKey(i) != key || w.Thread[i].Draft.Digest() != digest || !w.Thread[i].Draft.For(w) || !w.Thread[i].Draft.Current() {
		return 0, false
	}
	return i, true
}

// ErrDraftNotOffered is a confirmation of a draft the thread no longer offers: the
// item is gone or off the radar, the draft was replaced, hidden or cleared, or the
// item's pull request is no longer the one the draft is pinned to.
var ErrDraftNotOffered = errors.New("the draft is no longer offered")

// ClaimDraft claims ownerID's draft (item itemID, turn key, digest) for creation at
// at, in one Store.Update: it records a DraftCreating receipt carrying body (the
// review body about to be sent, so an interrupted confirmation can still show it)
// unless the draft already has a receipt, which it returns instead (prior), with
// nothing written. form, when not empty, is the Digest the confirming page named
// (DraftReceipt.Form: the confirmation saved that page's edit first). It
// returns the item as stored (with the claim when claimed) so the caller creates the
// review from the stored draft. ErrDraftNotOffered when the draft is not offered or
// the item is off the radar.
func ClaimDraft(ctx context.Context, store Store, ownerID, itemID, key, digest, form, body string, at time.Time) (item WorkItem, prior *DraftReceipt, err error) {
	err = store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		item, prior = WorkItem{}, nil
		for n := range current {
			if current[n].ID != itemID {
				continue
			}
			if !current[n].OnRadar() {
				return nil, ErrDraftNotOffered
			}
			i, ok := current[n].OfferedDraft(key, digest)
			if !ok {
				return nil, ErrDraftNotOffered
			}
			if r := current[n].Thread[i].DraftReceipt; r != nil {
				cp := *r
				prior, item = &cp, current[n]
				return nil, nil
			}
			if form == digest {
				form = ""
			}
			current[n].Thread[i].DraftReceipt = &DraftReceipt{State: DraftCreating, Body: body, At: at, Form: form}
			item = current[n]
			return current[n : n+1], nil
		}
		return nil, ErrDraftNotOffered
	})
	return item, prior, err
}

// ErrDraftConfirmed is an edit of a draft the owner already confirmed (it carries a
// receipt): what was sent is recorded, and drafting again starts over.
var ErrDraftConfirmed = errors.New("the draft was already confirmed")

// ErrDraftEditEmpty is an edit that would leave the draft nothing to post: every
// comment emptied and no summary or approval left.
var ErrDraftEditEmpty = errors.New("the edit leaves nothing to post")

// DraftEdit is the owner's edit of a draft's text: Comments maps a comment's
// position to its new body (a position it does not name keeps its text; an empty
// body removes the comment), and Summary, when set, replaces the summary (empty
// removes it). Nothing else of a draft is editable: where each comment is anchored,
// the pull request and revision it is pinned to, and the approval, which the owner
// only keeps or leaves out with its checkbox.
type DraftEdit struct {
	Comments map[int]string
	Summary  *string
}

// EditResult is what EditDraft did: the draft's Digest now (the one the thread
// offers), whether it changed anything, and whether gofer stored any text other than
// what the owner typed (Adjusted: a command line neutralized, or text past its bound
// cut; line endings and surrounding space do not count).
//
// Kept maps each comment of the draft now to its position before the edit (an
// emptied comment is gone, so later ones move up; empty when none is left, nil only
// when the positions are unknown), and HadSummary says whether the
// draft had a summary before it, so the caller can carry the owner's selection
// across the edit.
type EditResult struct {
	Digest     string
	Changed    bool
	Adjusted   bool
	Kept       []int
	HadSummary bool
}

// EditDraft saves the owner's edit of their draft (item itemID, turn key, digest),
// in one Store.Update, as the draft's new text. The draft must be the one the thread
// offers (OfferedDraft) on an item on the radar, and unconfirmed: confirming reads
// the stored draft, so the edited text is what a confirmation sends, and the new
// Digest retires every page rendered before the edit. The edited text is bounded as
// any draft is (BoundDraft: neutralized commands, cut to its bounds), so the edit can
// never put a bot command in the review: the approval commands still come from
// DraftReview.Approve alone. ErrDraftNotOffered, ErrDraftConfirmed or
// ErrDraftEditEmpty when it cannot be saved; an edit that changes nothing writes
// nothing.
func EditDraft(ctx context.Context, store Store, ownerID, itemID, key, digest string, edit DraftEdit) (EditResult, error) {
	res, _, _, err := EditAndClaimDraft(ctx, store, ownerID, itemID, key, digest, edit, time.Time{}, nil)
	return res, err
}

// EditAndClaimDraft saves edit as EditDraft does and, in the same Store.Update,
// claims the draft as edited as ClaimDraft does, when claim (called with that draft
// and the edit's result) returns the review body about to be sent and true. The
// claim's Form records digest, the revision the confirming page named, when the edit
// changed it. One update, so no request can see the edited draft unclaimed: a retry
// of the confirmation, overlapping it, finds the receipt. It returns the item as
// stored when claimed; a nil claim, or one returning false, only saves the edit.
func EditAndClaimDraft(ctx context.Context, store Store, ownerID, itemID, key, digest string, edit DraftEdit, at time.Time, claim func(*DraftReview, EditResult) (string, bool)) (res EditResult, item WorkItem, claimed bool, err error) {
	err = store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		res, item, claimed = EditResult{}, WorkItem{}, false
		for n := range current {
			if current[n].ID != itemID {
				continue
			}
			if !current[n].OnRadar() {
				return nil, ErrDraftNotOffered
			}
			i, ok := current[n].OfferedDraft(key, digest)
			if !ok {
				return nil, ErrDraftNotOffered
			}
			if current[n].Thread[i].DraftReceipt != nil {
				return nil, ErrDraftConfirmed
			}
			d := current[n].Thread[i].Draft
			bounded, r, err := editedDraft(d, edit)
			if err != nil {
				return nil, err
			}
			res = r
			write := false
			if bounded.Digest() == d.Digest() {
				res.Digest, bounded = digest, d
			} else {
				bounded.Edited = d.Edited + 1
				current[n].Thread[i].Draft = bounded
				res.Digest, res.Changed, write = bounded.Digest(), true, true
			}
			if claim != nil {
				if body, ok := claim(bounded, res); ok {
					form := digest
					if form == res.Digest {
						form = ""
					}
					current[n].Thread[i].DraftReceipt = &DraftReceipt{State: DraftCreating, Body: body, At: at, Form: form}
					item, claimed, write = current[n], true, true
				}
			}
			if !write {
				return nil, nil
			}
			return current[n : n+1], nil
		}
		return nil, ErrDraftNotOffered
	})
	if err != nil {
		return EditResult{}, WorkItem{}, false, err
	}
	return res, item, claimed, nil
}

// editedDraft is draft d with edit applied and bounded (BoundDraft), and what the
// edit did but for its digest (EditResult: Adjusted, Kept, HadSummary).
// ErrDraftEditEmpty when nothing would be left to post.
func editedDraft(d *DraftReview, edit DraftEdit) (*DraftReview, EditResult, error) {
	var res EditResult
	next := *d
	next.Comments = slices.Clone(d.Comments)
	next.Patches = nil // BoundDraft keeps the digests of the files still commented
	if len(d.Patches) > 0 {
		next.Patches = make(map[string]string, len(d.Patches))
		for p, v := range d.Patches {
			next.Patches[p] = v
		}
	}
	typed := func(s string) string { // what the owner typed, but for what means nothing in Markdown (line endings, trimDraftText)
		return trimDraftText(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"))
	}
	for j, body := range edit.Comments {
		if j < 0 || j >= len(next.Comments) {
			continue
		}
		next.Comments[j].Body = body
		res.Adjusted = res.Adjusted || boundDraftText(body, MaxDraftCommentBytes) != typed(body)
	}
	if edit.Summary != nil {
		next.Body = *edit.Summary
		res.Adjusted = res.Adjusted || boundDraftText(next.Body, MaxDraftBodyBytes) != typed(next.Body)
	}
	bounded := BoundDraft(&next)
	if bounded == nil {
		return nil, EditResult{}, ErrDraftEditEmpty
	}
	res.HadSummary = d.Body != ""
	res.Kept = []int{} // non-nil: nil means the positions are unknown
	for j, c := range next.Comments {
		if strings.TrimSpace(c.Body) != "" { // as BoundDraft drops an emptied comment; a stored one is otherwise valid
			res.Kept = append(res.Kept, j)
		}
	}
	if len(res.Kept) != len(bounded.Comments) {
		res.Kept = nil // not expected; the caller then knows no positions
	}
	return bounded, res, nil
}

// SettleDraft records what happened to a claim ClaimDraft made at claimedAt:
// receipt (DraftCreated or DraftUnknown), or nil to release the claim when GitHub
// certainly created nothing. It changes nothing unless the turn still carries that
// very claim, so it never overwrites another confirmation's receipt. It reports
// whether it wrote: false, with no error, when the claim is gone (the conversation
// was reset or the turn removed meanwhile), so the caller knows the store holds no
// record of the outcome and must show it itself.
func SettleDraft(ctx context.Context, store Store, ownerID, itemID, key string, claimedAt time.Time, receipt *DraftReceipt) (settled bool, err error) {
	err = store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		settled = false
		for n := range current {
			if current[n].ID != itemID {
				continue
			}
			i, ok := current[n].TurnIndex(key)
			if !ok {
				return nil, nil
			}
			r := current[n].Thread[i].DraftReceipt
			if r == nil || r.State != DraftCreating || !r.At.Equal(claimedAt) {
				return nil, nil
			}
			current[n].Thread[i].DraftReceipt = receipt // nil releases the claim
			if receipt != nil {
				stored := *receipt
				stored.Seen = nil    // only a receipt being created keeps them
				stored.Form = r.Form // the claim's: a retry of its request finds this receipt
				current[n].Thread[i].DraftReceipt = &stored
			}
			// The owner may have submitted the review on GitHub, and a refresh seen
			// it, before this receipt recorded the review's ID to match: the item's
			// newest ID, and every ID the claim saw while it was in flight.
			current[n].Thread = SettleSubmittedReceipts(current[n].Thread, append([]int64{current[n].GitHub.SubmittedReview}, r.Seen...)...)
			settled = true
			return current[n : n+1], nil
		}
		return nil, nil
	})
	return settled && err == nil, err
}

// MarkDraftSubmitted records on the receipt of the confirmation ClaimDraft made at
// claimedAt (turn key) what became of the review it created (DraftReceipt.Submitted:
// one of the Submitted values). It changes nothing unless the turn still carries
// that receipt, created and not yet marked, and reports whether it wrote. A
// confirmed submission (SubmittedApproved, SubmittedCommented) also replaces
// SubmittedElsewhere: when two tabs race, the one GitHub refused can see the review
// submitted and record that first, and the one GitHub accepted knows more.
func MarkDraftSubmitted(ctx context.Context, store Store, ownerID, itemID, key string, claimedAt time.Time, submitted string) (marked bool, err error) {
	switch submitted {
	case SubmittedApproved, SubmittedCommented, SubmittedElsewhere:
	default:
		return false, fmt.Errorf("worklist: unknown submission %q", submitted)
	}
	err = store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		marked = false
		for n := range current {
			if current[n].ID != itemID {
				continue
			}
			i, ok := current[n].TurnIndex(key)
			if !ok {
				return nil, nil
			}
			r := current[n].Thread[i].DraftReceipt
			open := r != nil && (r.Submitted == "" || (r.Submitted == SubmittedElsewhere && submitted != SubmittedElsewhere))
			if !open || r.State != DraftCreated || !r.At.Equal(claimedAt) {
				return nil, nil
			}
			cp := *r
			cp.Submitted = submitted
			current[n].Thread[i].DraftReceipt = &cp
			marked = true
			return current[n : n+1], nil
		}
		return nil, nil
	})
	return marked && err == nil, err
}

// RedactDrafts returns items with every turn's draft and receipt removed, for a
// run's read: a run reads a draft's summary (its Content), never the structured
// draft. The items' threads are copied, never changed in place.
func RedactDrafts(items []WorkItem) []WorkItem {
	out := make([]WorkItem, len(items))
	for n, it := range items {
		if hasDraftData(it.Thread) {
			th := make([]Message, len(it.Thread))
			copy(th, it.Thread)
			for i := range th {
				th[i].Draft, th[i].DraftReceipt = nil, nil
			}
			it.Thread = th
		}
		out[n] = it
	}
	return out
}

func hasDraftData(th []Message) bool {
	for _, m := range th {
		if m.Draft != nil || m.DraftReceipt != nil {
			return true
		}
	}
	return false
}

// DraftInput is what a ReviewDrafter reads: the pull request, the review
// conversation (the visible turns before the request), and the pull request's diff,
// rendered with the line numbers a comment may anchor to. Diff is UNTRUSTED,
// attacker-influenceable data; so are the parts of the conversation that quote the
// pull request.
type DraftInput struct {
	Item        WorkItem
	ViewerLogin string
	History     []Message
	// Partial is true when History is the newest part of a conversation too long to
	// read whole: earlier turns were left out.
	Partial bool
	Diff    string
	// Head and Base are the pull request's head commit and base branch the diff
	// shows, which the draft is anchored to; a history turn's Head and Base are the
	// revision it read.
	Head, Base string
	// Current holds the keys of the assistant turns an approval of this draft may
	// rest on (WorkItem.ApprovalBases): eligible, and recorded exactly the diff the
	// draft is anchored to. The drafter is shown which they are, so a recommendation
	// it may cite is never refused for a reason it could not see.
	Current map[string]bool
}

// DraftProposal is a ReviewDrafter's answer, before the run checks it against the
// diff: inline comments, agreed points that belong to no diff line (General), the
// points it left out because the conversation does not agree on them (Excluded),
// one short line each, which the reply shows so the owner sees what was held back,
// and Approve when the conversation agrees the pull request is ready to approve.
type DraftProposal struct {
	Comments []DraftComment
	General  []string
	Excluded []string
	Approve  bool
	// ApproveBasis is the key of the assistant turn whose own assessment recommends
	// approving (a review, or a Discuss answer about whether it is ready), named
	// whether or not Approve is set: an approval rests on that answer's revision
	// alone (WorkItem.ApprovalBasis), and a decline names it too, so a
	// recommendation of an older revision tells the owner to review this one
	// (WorkItem.ReviewOutdated). Empty means no turn recommends approving: the run
	// then approves nothing.
	ApproveBasis string
}

// ReviewDrafter drafts the review comments a conversation agrees on. It is
// read-only: the run stores its answer as a draft, and only the owner's confirmation
// posts anything, as a pending review (ADR 0010).
type ReviewDrafter interface {
	DraftReview(ctx context.Context, in DraftInput) (DraftProposal, error)
}

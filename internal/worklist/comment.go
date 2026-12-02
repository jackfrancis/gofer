package worklist

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file is the thread's record of a comment the owner posted on GitHub from the
// thread page (the composer's comment mode, ADR 0013). The turn is neither a question
// nor an answer: its role is RoleComment, which every rule about pending, stalled,
// retried or answered turns leaves out (they all read RoleUser and RoleAgent), so no
// run answers it and nothing waits for it. A model reads it as the owner's own words,
// said publicly on the GitHub item it names (PostedCommentText).
//
// A pending turn is written BEFORE the comment goes to GitHub (AppendComment), so a
// web pod that exits mid-post leaves a record that the comment may have posted
// rather than nothing. When the post returns, the pending turn is replaced by a new
// turn appended at the end of the thread, with a new ID (SettleComment), or, when
// GitHub certainly took nothing, removed (DropPendingComment). A pending turn is
// withheld from every model read (WithheldFromModel), so what a model reads never
// changes under a turn ID it already read: research and drafts that read the
// thread before the outcome see a new turn after it (ResearchStale,
// RedraftRedundant), and nothing that read the thread ever read the pending turn.
//
// The pending turn is written only while the item is on the radar and still names
// the repository and number the comment goes to, and the outcome only while it still
// names them (a write-back can change them under the same ID). The turn records
// that destination (PostedComment.Repo, Number), so it is shown and read against it
// even after the item names another one.

// PostedComment records, on a RoleComment turn, what became of the owner's comment
// on GitHub, and of the approval that followed it when they chose Approve PR. Only
// the web tier writes it (AppendComment, SettleComment); a run never does:
// AppendReply makes every reply an agent turn and clears this field, and a run's
// write-back carries no thread.
type PostedComment struct {
	// Repo and Number are the GitHub item the comment went to: what it is shown and
	// read against, whatever the item names later.
	Repo   string `json:"repo,omitempty"`
	Number int    `json:"number,omitempty"`
	// Pending marks a comment being posted: written before the request went out, and
	// replaced once it returns. One that stays pending past the post's deadline was
	// interrupted (a restart): it may or may not have posted. A pending turn is
	// withheld from models (WithheldFromModel).
	Pending bool `json:"pending,omitempty"`
	// URL is the comment on GitHub, when GitHub gave a link.
	URL string `json:"url,omitempty"`
	// Unknown marks a comment whose answer was lost after the request went out: it
	// may or may not have been posted.
	Unknown bool `json:"unknown,omitempty"`
	// Approve marks Approve PR: an approving review was due once the comment
	// certainly posted. Approved and ApproveUnknown say what became of it, and
	// ApproveNote why it was not approved.
	Approve        bool   `json:"approve,omitempty"`
	Approved       bool   `json:"approved,omitempty"`
	ApproveUnknown bool   `json:"approve_unknown,omitempty"`
	ApproveNote    string `json:"approve_note,omitempty"`
	// ReviewURL is the approving review, when GitHub gave a link.
	ReviewURL string `json:"review_url,omitempty"`
	// Commit and Base are the head commit and base branch the approval was pinned to
	// (the revision the page showed): what was approved, even after a push or a
	// retarget.
	Commit string `json:"commit,omitempty"`
	Base   string `json:"base,omitempty"`
}

// Destination is the GitHub item the comment went to, or the zero value when the
// turn does not record one.
func (c PostedComment) Destination() CommentDestination {
	return CommentDestination{Repo: c.Repo, Number: c.Number}
}

// IsPostedComment reports whether m records a comment the owner posted on GitHub.
func (m Message) IsPostedComment() bool { return m.Role == RoleComment }

// IsPendingComment reports whether m is a comment still being posted (or whose post
// was interrupted): its outcome is not known.
func (m Message) IsPendingComment() bool {
	return m.IsPostedComment() && m.Comment != nil && m.Comment.Pending
}

// WithheldFromModel reports whether no model may read m: a turn the owner hid, or a
// comment whose outcome is not known (IsPendingComment), which is replaced by a new
// turn once it is.
func (m Message) WithheldFromModel() bool { return m.Hidden || m.IsPendingComment() }

// PostedCommentText is how a RoleComment turn reads to a model, in the conversation
// about the GitHub item repo#number: the owner's words, framed as a comment they
// posted publicly, naming the item it went to (and saying so when that is not this
// item), which asks nothing of the assistant, followed by what became of the
// approval, if one was due.
func PostedCommentText(m Message, repo string, number int) string {
	var c PostedComment
	if m.Comment != nil {
		c = *m.Comment
	}
	dest := c.Destination()
	where, approved := "the item", "the pull request"
	if dest.Repo != "" {
		where = dest.label()
		approved = where
		if !dest.names(WorkItem{GitHub: GitHubRef{Repo: repo, Number: number}}) {
			where += ", a different GitHub item from the one this conversation is now about"
		}
	}
	var b strings.Builder
	b.WriteString("[I posted this comment on GitHub, on " + where)
	switch {
	case c.Pending:
		b.WriteString(" (gofer was interrupted while posting it, so it may not have posted)")
	case c.Unknown:
		b.WriteString(" (gofer lost GitHub's answer, so it may not have posted)")
	}
	b.WriteString(". It is a record of what I said there, not a question for you.]\n\n")
	b.WriteString(m.Content)
	if c.Approve && !c.Pending {
		switch {
		case c.Approved:
			b.WriteString("\n\n[I then approved " + approved)
		case c.ApproveUnknown:
			b.WriteString("\n\n[I then tried to approve " + approved + "; gofer lost GitHub's answer, so it may or may not be approved")
		default:
			b.WriteString("\n\n[I asked to approve " + approved + " too, but it was not approved")
		}
		if c.Commit != "" {
			b.WriteString(" at commit " + c.Commit)
		}
		if c.Base != "" {
			b.WriteString(" against base branch " + c.Base)
		}
		b.WriteString(".]")
	}
	return b.String()
}

// CommentDestination is the GitHub item a comment went to: the item must still name
// it for the comment to be recorded on its thread.
type CommentDestination struct {
	Repo   string
	Number int
}

// names reports whether it still names d.
func (d CommentDestination) names(it WorkItem) bool {
	return d.Repo != "" && strings.EqualFold(it.GitHub.Repo, d.Repo) && it.GitHub.Number == d.Number
}

// Names reports whether it names d (and d names something).
func (d CommentDestination) Names(it WorkItem) bool { return d.names(it) }

// label is d as a page or a model reads it: owner/name#number.
func (d CommentDestination) label() string { return d.Repo + "#" + strconv.Itoa(d.Number) }

// AppendComment appends msg, a pending RoleComment turn with an ID, to the owner's
// item id in one Store.Update, before its comment goes to GitHub, and reports
// whether it was stored: false when the item is gone, off the radar (hidden or
// closed since the post was checked), or no longer names dest, or msg is not such a
// turn. The turn records dest (PostedComment.Repo, Number).
func AppendComment(ctx context.Context, store Store, ownerID, id string, dest CommentDestination, msg Message) (bool, error) {
	if !msg.IsPendingComment() || msg.ID == "" {
		return false, nil
	}
	c := *msg.Comment
	c.Repo, c.Number = dest.Repo, dest.Number
	msg.Comment = &c
	stored := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		stored = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			if !current[i].OnRadar() || !dest.names(current[i]) {
				return nil, nil
			}
			current[i].Thread = append(current[i].Thread, msg)
			stored = true
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && stored, err
}

// pendingComment is the position of the pending comment turn key on it, or -1.
func (w WorkItem) pendingComment(key string) int {
	for i, m := range w.Thread {
		if m.ID == key && m.IsPendingComment() {
			return i
		}
	}
	return -1
}

// CommentInFlight reports whether turn i is a pending comment whose post may still
// be running: written less than window ago. The owner cannot hide it until then
// (the post removes it, and a turn they toggled cannot be removed without moving the
// thread's visibility revision back).
func (w WorkItem) CommentInFlight(i int, now time.Time, window time.Duration) bool {
	if i < 0 || i >= len(w.Thread) {
		return false
	}
	m := w.Thread[i]
	return m.IsPendingComment() && now.Sub(m.At) < window
}

// SettleComment records what became of the pending comment turn key on the owner's
// item id (pc, no longer pending, with the destination the pending turn recorded),
// and reports whether it was recorded. The pending turn is removed and the outcome
// appended at the end of the thread as a new turn (a new ID, at), so a model read
// made before it, which never held the pending turn, sees a turn it has not read.
// If the item no longer names the destination, the pending turn is removed and
// nothing is recorded: the comment went to another item than the one it now names.
// It stays on a hidden item: the comment was on its way before the hide.
func SettleComment(ctx context.Context, store Store, ownerID, id, key string, pc PostedComment, at time.Time) (bool, error) {
	stored := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		stored = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			j := current[i].pendingComment(key)
			if j < 0 {
				return nil, nil
			}
			pending := current[i].Thread[j]
			dest := pending.Comment.Destination()
			if !current[i].dropPending(j) {
				return nil, nil // toggled: cannot be removed (CommentInFlight forbids it)
			}
			if dest.names(current[i]) {
				settled := pc
				settled.Pending = false
				settled.Repo, settled.Number = dest.Repo, dest.Number
				current[i].Thread = append(current[i].Thread, Message{
					ID: NewMessageID(), Role: RoleComment, Content: pending.Content, Comment: &settled, At: at,
				})
				stored = true
			}
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && stored, err
}

// DropPendingComment removes the pending comment turn key from the owner's item id,
// for a comment GitHub certainly did not take. It reports whether the turn is gone
// now: true when it was removed or was already absent (the thread was cleared, or
// another request settled it), false with the store's error when the write failed,
// and false with no error when the turn is there but cannot be removed (the owner
// toggled it, after its post's window).
func DropPendingComment(ctx context.Context, store Store, ownerID, id, key string) (bool, error) {
	gone := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		gone = true
		for i := range current {
			if current[i].ID != id {
				continue
			}
			j := current[i].pendingComment(key)
			if j < 0 {
				return nil, nil
			}
			if !current[i].dropPending(j) {
				gone = false
				return nil, nil
			}
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && gone, err
}

// dropPending removes the pending comment turn at j, reporting whether it did. It
// is the one turn ever removed from a thread alone, and only one the owner never
// hid or unhid (HiddenRev 0): removing a toggled turn could move the thread's
// visibility revision back (VisibilityRev). It was withheld from every model read,
// so no read named it. New turns all have IDs, so no turn's key (TurnKey) depends on
// its position after it.
func (w *WorkItem) dropPending(j int) bool {
	if w.Thread[j].HiddenRev != 0 {
		return false
	}
	w.Thread = slices.Delete(slices.Clone(w.Thread), j, j+1)
	return true
}

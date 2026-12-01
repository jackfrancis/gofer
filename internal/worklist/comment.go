package worklist

import (
	"context"
	"slices"
	"strings"
	"time"
)

// This file is the thread's record of a comment the owner posted on GitHub from the
// thread page (the composer's comment mode, ADR 0009, ADR 0012). The turn is neither
// a question nor an answer: its role is RoleComment, which every rule about pending,
// stalled, retried or answered turns leaves out (they all read RoleUser and
// RoleAgent), so no run answers it and nothing waits for it. A model reads it as the
// owner's own words, said publicly on the item (PostedCommentText).
//
// The turn is written BEFORE the comment goes to GitHub, marked Pending
// (AppendComment), so a web pod that exits mid-post leaves a record that the comment
// may have posted rather than nothing. The post then settles it (SettleComment), or,
// when GitHub certainly took nothing, removes it (DropPendingComment). Every write
// checks that the item still names the repository and number the comment went to: a
// write-back can change them under the same ID, and the comment must never appear in
// another pull request's conversation as the owner's words.

// PostedComment records, on a RoleComment turn, what became of the owner's comment
// on GitHub, and of the approval that followed it when they chose Approve PR. Only
// the web tier writes it (AppendComment); a run never does: AppendReply makes every
// reply an agent turn, and a run's write-back carries no thread.
type PostedComment struct {
	// Pending marks a comment being posted: written before the request went out, and
	// replaced once it returns. One that stays pending past the post's deadline was
	// interrupted (a restart): it may or may not have posted.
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
	// Commit is the head commit the approval was pinned to (the one the page showed).
	Commit string `json:"commit,omitempty"`
}

// IsPostedComment reports whether m records a comment the owner posted on GitHub.
func (m Message) IsPostedComment() bool { return m.Role == RoleComment }

// PostedCommentText is how a RoleComment turn reads to a model: the owner's words,
// framed as a comment they posted publicly on the item, which asks nothing of the
// assistant, followed by what became of the approval, if one was due.
func PostedCommentText(m Message) string {
	var b strings.Builder
	b.WriteString("[I posted this comment on the item on GitHub")
	switch c := m.Comment; {
	case c != nil && c.Pending:
		b.WriteString(" (gofer is posting it, or was interrupted while posting it, so it may not have posted)")
	case c != nil && c.Unknown:
		b.WriteString(" (gofer lost GitHub's answer, so it may not have posted)")
	}
	b.WriteString(". It is a record of what I said there, not a question for you.]\n\n")
	b.WriteString(m.Content)
	if c := m.Comment; c != nil && c.Approve && !c.Pending {
		switch {
		case c.Approved:
			b.WriteString("\n\n[I then approved the pull request")
		case c.ApproveUnknown:
			b.WriteString("\n\n[I then tried to approve the pull request; gofer lost GitHub's answer, so it may or may not be approved")
		default:
			b.WriteString("\n\n[I asked to approve the pull request too, but it was not approved")
		}
		if c.Commit != "" {
			b.WriteString(" at commit " + c.Commit)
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

// AppendComment appends msg, a RoleComment turn with an ID, to the owner's item id
// in one Store.Update, and reports whether it was stored: false when the item is
// gone, no longer names dest, or msg is not such a turn. Unlike a new question, it
// is recorded on a hidden item too: the comment is on GitHub whatever the radar
// shows, and the turn asks the model nothing.
func AppendComment(ctx context.Context, store Store, ownerID, id string, dest CommentDestination, msg Message) (bool, error) {
	if !msg.IsPostedComment() || msg.ID == "" {
		return false, nil
	}
	stored := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		stored = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			if !dest.names(current[i]) {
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
		if m.ID == key && m.IsPostedComment() && m.Comment != nil && m.Comment.Pending {
			return i
		}
	}
	return -1
}

// CommentInFlight reports whether turn i is a pending comment whose post may still
// be running: written less than window ago. The owner cannot hide it until then
// (the post removes it if GitHub took nothing, and a turn they toggled cannot be
// removed without moving the thread's visibility revision back).
func (w WorkItem) CommentInFlight(i int, now time.Time, window time.Duration) bool {
	if i < 0 || i >= len(w.Thread) {
		return false
	}
	m := w.Thread[i]
	return m.IsPostedComment() && m.Comment != nil && m.Comment.Pending && now.Sub(m.At) < window
}

// SettleComment replaces the pending comment turn key on the owner's item id with
// what became of the comment (pc, no longer pending), keeping the rest of the turn
// (the owner may have written after it), and reports whether it was recorded. If the
// item no longer names dest, the pending turn is removed instead (dropPending) and
// nothing is recorded: the comment went to another item than the one it now names.
func SettleComment(ctx context.Context, store Store, ownerID, id, key string, dest CommentDestination, pc PostedComment) (bool, error) {
	pc.Pending = false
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
			if !dest.names(current[i]) {
				if !current[i].dropPending(j) {
					return nil, nil
				}
				return current[i : i+1], nil
			}
			current[i].Thread = slices.Clone(current[i].Thread)
			settled := pc
			current[i].Thread[j].Comment = &settled
			stored = true
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && stored, err
}

// DropPendingComment removes the pending comment turn key from the owner's item id,
// for a comment GitHub certainly did not take, and reports whether it is gone.
func DropPendingComment(ctx context.Context, store Store, ownerID, id, key string) (bool, error) {
	dropped := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		dropped = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			j := current[i].pendingComment(key)
			if j < 0 || !current[i].dropPending(j) {
				return nil, nil
			}
			dropped = true
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && dropped, err
}

// dropPending removes the pending comment turn at j, reporting whether it did. It
// is the one turn ever removed from a thread alone, and only one the owner never
// hid or unhid (HiddenRev 0): removing a toggled turn could move the thread's
// visibility revision back (VisibilityRev). New turns all have IDs, so no turn's
// key (TurnKey) depends on its position after it.
func (w *WorkItem) dropPending(j int) bool {
	if w.Thread[j].HiddenRev != 0 {
		return false
	}
	w.Thread = slices.Delete(slices.Clone(w.Thread), j, j+1)
	return true
}

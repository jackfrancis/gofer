package worklist

import (
	"context"
	"strings"
)

// This file is the thread's record of a comment the owner posted on GitHub from the
// thread page (the composer's comment mode, ADR 0009, ADR 0012). The turn is neither
// a question nor an answer: its role is RoleComment, which every rule about pending,
// stalled, retried or answered turns leaves out (they all read RoleUser and
// RoleAgent), so no run answers it and nothing waits for it. A model reads it as the
// owner's own words, said publicly on the item (PostedCommentText).

// PostedComment records, on a RoleComment turn, what became of the owner's comment
// on GitHub, and of the approval that followed it when they chose Approve PR. Only
// the web tier writes it (AppendComment); a run never does: AppendReply makes every
// reply an agent turn, and a run's write-back carries no thread.
type PostedComment struct {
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
	if c := m.Comment; c != nil && c.Unknown {
		b.WriteString(" (gofer lost GitHub's answer, so it may not have posted)")
	}
	b.WriteString(". It is a record of what I said there, not a question for you.]\n\n")
	b.WriteString(m.Content)
	if c := m.Comment; c != nil && c.Approve {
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

// AppendComment appends msg, a RoleComment turn, to the owner's item id in one
// Store.Update, and reports whether it was stored: false when the item is gone or
// msg is not a RoleComment turn. Unlike a new question, it is recorded on a hidden
// item too: the comment is on GitHub whatever the radar shows, and the turn asks the
// model nothing.
func AppendComment(ctx context.Context, store Store, ownerID, id string, msg Message) (bool, error) {
	if !msg.IsPostedComment() {
		return false, nil
	}
	stored := false
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		stored = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			current[i].Thread = append(current[i].Thread, msg)
			stored = true
			return current[i : i+1], nil
		}
		return nil, nil
	})
	return err == nil && stored, err
}

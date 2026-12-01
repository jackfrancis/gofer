package webui

import (
	"context"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// This file is the thread composer's comment mode: the composer's mode picker turns
// Send from a question for the assistant (review, the default) into a comment the
// owner posts on GitHub on the thread's item, exactly as the radar's bulk comment
// posts it (ADR 0009), and, when the comment asks for an approval
// (comment.ApprovalWords), offers Approve PR beside it (ADR 0012): the comment, then
// an approving review pinned to the revision the page shows. A comment that reached
// GitHub, or may have, is recorded in the thread as a RoleComment turn
// (worklist.AppendComment), which every later model reads as the owner's own words
// and no run answers.

// The composer's modes (form "mode").
const (
	composeReview  = "review"
	composeComment = "comment"
)

// threadCommentData is what the thread page shows of comment mode.
type threadCommentData struct {
	// Offered: the composer offers comment mode (commenting connected, the item on
	// the radar). Without it the page still shows Outcome.
	Offered bool
	Key     string // the form's one-time key (newCommentKey)
	Item    string // the item's selection (selectionValue): its destination and revision
	Repo    string // the repository, for the @ suggestions
	// Approve: Approve PR is offered (a pull request whose revision gofer can vouch
	// for, and a GitHub account to tell the owner's own pull requests by). Revision is
	// that revision, which the page shows beside it.
	Approve  bool
	Revision *shownRevision
	// Outcome is the comment this page was sent back from (?comment=<key>), when it
	// was posted from this thread. Body and Mode refill the composer when it posted
	// nothing; RevisionChanged says an Approve PR's revision has moved since.
	Outcome         *commentView
	Body            string
	Mode            string
	RevisionChanged bool
}

// threadComment handles a POST /items/thread in comment mode: the owner's comment
// on the thread's item, posted as the bulk comment posts (postComment), from a
// URL-encoded form only, as the bulk comment reads.
func (h *Handler) threadComment(w http.ResponseWriter, r *http.Request, user *session.User) {
	id := r.PostFormValue("id")
	if h.commenter == nil || id == "" {
		http.Redirect(w, r, commentHome(id), http.StatusSeeOther)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		h.commentFailure(w, user, http.StatusBadRequest, "gofer could not read that form. Go back and try again.")
		return
	}
	h.postComment(w, r, user, id)
}

// threadCommentView is the thread page's comment mode for it, or nil when commenting
// is not configured. convEnabled is whether the page shows the composer.
func (h *Handler) threadCommentView(ctx context.Context, r *http.Request, user *session.User, it worklist.WorkItem, convEnabled bool, now time.Time) *threadCommentData {
	if h.commenter == nil {
		return nil
	}
	enabled, connected := h.commentState(ctx, user)
	if !enabled {
		return nil
	}
	d := &threadCommentData{Mode: composeReview, Outcome: h.commentOutcome(r, user, it.ID)}
	d.Offered = connected && convEnabled && it.OnRadar() && !it.IsHidden()
	if !d.Offered {
		return d
	}
	d.Key = h.newCommentKey(user.ID, now)
	d.Item = selectionValue(it)
	d.Repo = it.GitHub.Repo
	if _, ok := h.approver(); ok && it.Type == worklist.TypePullRequest {
		if _, accountOK := githubAccount(user); accountOK {
			d.Revision = revision(it)
			d.Approve = d.Revision != nil
		}
	}
	if o := d.Outcome; o.Retry() {
		d.Body, d.Mode = o.Body, composeComment
		if o.Approve && len(o.Selected) == 1 && d.Revision != nil {
			pin := o.Selected[0]
			d.RevisionChanged = pin.Head != "" && (!strings.EqualFold(pin.Head, d.Revision.Head) || pin.Base != d.Revision.Base)
		}
	}
	return d
}

// ThreadNote reports whether a thread's comment outcome has anything to say beyond
// the turn it recorded: it is still posting, the form was resubmitted, the comment
// could not be recorded, or it posted nothing (and why).
func (v *commentView) ThreadNote() bool {
	return v != nil && (v.Running || v.Repeat || v.Unrecorded || v.Error != "" || v.Retry())
}

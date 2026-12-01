package comment

import (
	"context"
	"errors"
	"strings"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
)

// This file is the bulk comment's Approve PR (ADR 0012): when the comment asks for an
// approval (ApprovalWords), the user may choose Approve PR instead of Post. gofer
// then checks every selected pull request can take their approval, posts nothing if
// one cannot, and otherwise, for each in turn, posts the comment exactly as written
// and, once it has certainly posted, submits an APPROVE review with no body.

// Approver is the GitHub client's approval side (ghcomment.Client).
type Approver interface {
	Approvable(ctx context.Context, token, repo string, number int, login string) (string, error)
	Approve(ctx context.Context, token, repo string, number int, commit string) (string, error)
}

// ErrNoApproval means the comment does not ask for an approval (ApprovalWords), so
// Approve PR is refused and nothing is attempted.
var ErrNoApproval = errors.New("the comment does not ask for an approval")

// ErrApprovalUnsupported means the GitHub client cannot approve.
var ErrApprovalUnsupported = errors.New("comment: the GitHub client cannot approve pull requests")

// ApprovalWords reports whether body asks for an approval, which offers Approve PR:
// it holds "lgtm" or "approve" in any case, and no line cancels one (a line that is
// /lgtm cancel, /approve cancel, /remove-lgtm or /remove-approve, as Prow reads
// them). static/comment.js mirrors it to show the button as the user types.
func ApprovalWords(body string) bool {
	low := strings.ToLower(body)
	if !strings.Contains(low, "lgtm") && !strings.Contains(low, "approve") {
		return false
	}
	for _, line := range strings.Split(low, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case (f[0] == "/lgtm" || f[0] == "/approve") && len(f) > 1 && f[1] == "cancel":
			return false
		case f[0] == "/remove-lgtm" || f[0] == "/remove-approve":
			return false
		}
	}
	return true
}

// CanApprove reports whether the service's GitHub client can approve.
func (s *Service) CanApprove() bool {
	_, ok := s.gh.(Approver)
	return ok
}

// PostAndApprove is Approve PR: body must ask for an approval (ErrNoApproval
// otherwise). First every target is checked on GitHub (Approvable: open, not opened
// by login, no pending review of the user's, and the write grant's scopes); if any
// fails, nothing is posted, each such target says why and the others say that
// another could not be approved. Otherwise each target in turn gets the comment, as
// Post posts it, and then, only if it certainly posted, an APPROVE review pinned to
// the head the check read. Every write is spaced and preceded by the grant check Post
// makes; a stop (401, rate limit, scopes, time) leaves the rest unattempted. An
// approval whose answer was lost is ApproveUnknown, never reported as not approved.
func (s *Service) PostAndApprove(ctx context.Context, userID, login string, targets []Target, body string) ([]Result, error) {
	ap, ok := s.gh.(Approver)
	if !ok {
		return nil, ErrApprovalUnsupported
	}
	if !ApprovalWords(body) {
		return nil, ErrNoApproval
	}
	cred, err := s.creds.WriteCredential(ctx, userID)
	if errors.Is(err, vault.ErrSignInRequired) || errors.Is(err, vault.ErrNotFound) {
		return nil, ErrNotConnected
	}
	if err != nil {
		return nil, err
	}
	heads := make([]string, len(targets))
	out := make([]Result, len(targets))
	refused, stopped := false, ""
	for i, t := range targets {
		out[i].Target, out[i].Approve = t, true
		if stopped == "" && ctx.Err() != nil {
			stopped = "gofer ran out of time."
		}
		if stopped != "" {
			out[i].Error = "Not attempted: " + stopped
			continue
		}
		head, err := ap.Approvable(ctx, cred.AccessToken, t.Repo, t.Number, login)
		if err == nil {
			heads[i] = head
			continue
		}
		refused = true
		switch {
		case errors.Is(err, ghcomment.ErrOwnPullRequest):
			out[i].Error = "Not posted: this is your own pull request, which GitHub does not let you approve."
		case errors.Is(err, ghcomment.ErrNotPullRequest):
			out[i].Error = "Not posted: this is not a pull request, so it cannot be approved."
		case errors.Is(err, ghcomment.ErrNotOpen):
			out[i].Error = "Not posted: the pull request is no longer open."
		case errors.Is(err, ghcomment.ErrPendingExists):
			out[i].Error = "Not posted: you have a pending review on this pull request, and GitHub takes no other review from you until you submit or discard it there."
		default:
			msg, stop := s.failure(ctx, userID, cred, "Not posted", err)
			out[i].Error, stopped = msg, stop
		}
	}
	if refused || stopped != "" {
		for i := range out {
			if out[i].Error == "" {
				out[i].Error = "Not posted: another selected pull request cannot be approved, so gofer posted nothing."
			}
			out[i].ApproveError = "Not approved: nothing was posted."
		}
		return out, nil
	}
	return s.run(ctx, userID, cred, targets, body, heads), nil
}

package comment

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
)

// This file is the bulk comment's Approve PR (ADR 0012): when the comment asks for an
// approval (ApprovalWords), the user may choose Approve PR instead of Post. gofer
// then checks every selected pull request can take their approval of the head commit
// the radar showed them, posts nothing if one cannot, and otherwise, for each in turn,
// checks it again, posts the comment exactly as written and, once it has certainly
// posted, submits an APPROVE review with no body, pinned to that commit.

// Approver is the GitHub client's approval side (ghcomment.Client).
type Approver interface {
	Approvable(ctx context.Context, token, repo string, number int, want ghcomment.Expect, account int64, head, base string) (node string, err error)
	Approve(ctx context.Context, token, repo, node, commit string) (string, error)
}

// The GitHub client must stay an Approver: CanApprove finds it by type assertion, so
// a signature drift would silently withdraw Approve PR.
var _ Approver = (*ghcomment.Client)(nil)

// ErrNoApproval means the comment does not ask for an approval (ApprovalWords), so
// Approve PR is refused and nothing is attempted.
var ErrNoApproval = errors.New("the comment does not ask for an approval")

// ErrApprovalUnsupported means the GitHub client cannot approve.
var ErrApprovalUnsupported = errors.New("comment: the GitHub client cannot approve pull requests")

// ApprovalWords reports whether body asks for an approval, which offers Approve PR:
// it holds "lgtm", "approve" or "/hold cancel" in any case (lifting a hold is often
// the last step before an approval), and no line cancels one. A line cancels
// as Prow's approve plugin reads it: the command /lgtm or /approve (any case) with
// "cancel" anywhere in its arguments (so /approve no-issue cancel cancels), or
// /remove-lgtm or /remove-approve. Unlike Prow, a line may start with spaces: reading
// more lines as cancels only withholds the button. static/comment.js mirrors it to
// show the button as the user types.
func ApprovalWords(body string) bool {
	low := strings.ToLower(body)
	if !strings.Contains(low, "lgtm") && !strings.Contains(low, "approve") && !strings.Contains(low, "/hold cancel") {
		return false
	}
	for _, line := range strings.Split(low, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case f[0] == "/lgtm" || f[0] == "/approve":
			if strings.Contains(strings.Join(f[1:], " "), "cancel") {
				return false
			}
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
// otherwise), and each target names the head commit and base branch the radar showed
// (Target.Head, Target.Base), which is what the user confirmed. First every target is checked on GitHub
// (Approvable: open, head and base unmoved, not opened by the GitHub account account,
// no pending review of the user's, and the write grant's scopes); if any fails, nothing
// is posted, each such target says why and the others say that another could not be
// approved. Otherwise each target in turn is checked again (its comment, a Prow
// command, carries no commit), gets the comment as Post posts it, and then, only if
// it certainly posted, is checked once more (the approval's commit_id pins the head,
// not the base branch) and gets an APPROVE review pinned to that head. Every write is spaced
// and preceded by the grant check Post makes, made after that target's check (which
// takes time), the first write included; a stop (401, rate limit, scopes, time) leaves the rest unattempted. An
// approval whose answer was lost is ApproveUnknown, never reported as not approved.
func (s *Service) PostAndApprove(ctx context.Context, userID string, account int64, targets []Target, body string) ([]Result, error) {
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
	out := make([]Result, len(targets))
	refused, stopped := false, ""
	targets = slices.Clone(targets) // each gets the node its first check verified
	for i, t := range targets {
		out[i].Target, out[i].Approve = t, true
		if stopped == "" && ctx.Err() != nil {
			stopped = "gofer ran out of time."
		}
		if stopped != "" {
			out[i].Error = "Not attempted: " + stopped
			continue
		}
		node, err := ap.Approvable(ctx, cred.AccessToken, t.Repo, t.Number, expect(t), account, t.Head, t.Base)
		if err == nil {
			// Every later check, the comment and the approval are held to this node:
			// a row identified only by its creation time could otherwise match a
			// replacement created in the same second.
			targets[i].node = node
			continue
		}
		refused = true
		if msg := refusal(err); msg != "" {
			out[i].Error = "Not posted: " + msg
			continue
		}
		msg, stop := s.failure(ctx, userID, cred, "Not posted", err)
		out[i].Error, stopped = msg, stop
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
	return s.run(ctx, userID, cred, targets, body, func(t Target) (string, error) {
		return ap.Approvable(ctx, cred.AccessToken, t.Repo, t.Number, expect(t), account, t.Head, t.Base)
	}), nil
}

// refusal words an Approvable refusal the user can act on, or "" for any other error.
func refusal(err error) string {
	switch {
	case errors.Is(err, ghcomment.ErrOwnPullRequest):
		return "this is your own pull request, which GitHub does not let you approve."
	case errors.Is(err, ghcomment.ErrNotPullRequest):
		return "this is not a pull request, so it cannot be approved."
	case errors.Is(err, ghcomment.ErrNotOpen):
		return "the pull request is no longer open."
	case errors.Is(err, ghcomment.ErrHeadMoved):
		return "the pull request has new commits, or a new base branch, since the radar showed it, so gofer did not approve a change you have not seen. Refresh, look at it again, and try again."
	case errors.Is(err, ghcomment.ErrPendingExists):
		return "you have a pending review on this pull request, and GitHub takes no other review from you until you submit or discard it there."
	case errors.Is(err, ghcomment.ErrItemChanged):
		return "GitHub now has a different item at this number, not the pull request you checked."
	case errors.Is(err, ghcomment.ErrItemUnknown):
		return "gofer cannot confirm which pull request this is. Refresh the radar and select it again."
	}
	return ""
}

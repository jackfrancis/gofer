package comment

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
)

// Reviewer is the GitHub client's pending-review call (ghcomment.Client).
type Reviewer interface {
	PendingReview(ctx context.Context, token, repo string, number int, rv ghcomment.Review) (string, error)
}

// Review is a pending review the owner confirmed from a draft (ADR 0010): the pull
// request, and the review (its anchors, summary, comments and the commented files'
// patch digests).
type Review struct {
	Repo   string
	Number int
	ghcomment.Review
}

// ReviewResult is what happened: Created, Unknown (the request reached GitHub but
// its answer was lost, so it may have been created), or neither, with Error saying
// why, for the user.
type ReviewResult struct {
	Created bool
	Unknown bool
	Stale   bool // nothing created: the pull request moved since the draft was anchored, so it must be drafted again
	URL     string
	Error   string
}

// PendingReview creates rv as a PENDING review with the user's write grant. It never
// submits the review: on GitHub it stays a draft only the user sees until they
// submit it there. ErrNotConnected means nothing was attempted. The review is one
// request, so unlike a bulk comment there is nothing to space out or stop midway;
// GitHub's one-pending-review rule, checked first, keeps a resubmit from creating a
// second.
func (s *Service) PendingReview(ctx context.Context, userID string, rv Review) (ReviewResult, error) {
	gh, ok := s.gh.(Reviewer)
	if !ok {
		return ReviewResult{}, errors.New("comment: the GitHub client cannot create reviews")
	}
	cred, err := s.creds.WriteCredential(ctx, userID)
	if errors.Is(err, vault.ErrSignInRequired) || errors.Is(err, vault.ErrNotFound) {
		return ReviewResult{}, ErrNotConnected
	}
	if err != nil {
		return ReviewResult{}, err
	}
	link, err := gh.PendingReview(ctx, cred.AccessToken, rv.Repo, rv.Number, rv.Review)
	var rl *ghcomment.RateLimitError
	var se *ghcomment.StatusError
	switch {
	case err == nil:
		return ReviewResult{Created: true, URL: link}, nil
	case errors.Is(err, ghcomment.ErrOutcomeUnknown):
		return ReviewResult{Unknown: true, Error: "GitHub's answer was lost, so the pending review may have been created. Check the pull request on GitHub before trying again."}, nil
	case errors.Is(err, ghcomment.ErrUnauthorized):
		s.creds.WriteRejected(context.WithoutCancel(ctx), userID, cred.Version)
		return ReviewResult{Error: "GitHub rejected gofer's access. Connect commenting again, then try again."}, nil
	case errors.Is(err, ghcomment.ErrTokenScopes):
		return ReviewResult{Error: "Not created: " + scopesChanged(s.creds.WriteScopesChanged(context.WithoutCancel(ctx), userID, cred.Version))}, nil
	case errors.Is(err, ghcomment.ErrScopesUnknown):
		return ReviewResult{Error: "Not created: " + scopesUnknown}, nil
	case errors.Is(err, ghcomment.ErrPendingExists):
		return ReviewResult{Error: "You already have a pending review on this pull request, and GitHub allows one. Submit or discard it on GitHub, then try again."}, nil
	case errors.Is(err, ghcomment.ErrHeadMoved):
		return ReviewResult{Stale: true, Error: "The pull request changed since these comments were drafted (new commits, a new base branch, or a change merged into its base that touched these files), so their lines may mean something else now. Nothing was created; draft the review comments again."}, nil
	case errors.Is(err, ghcomment.ErrNotOpen):
		return ReviewResult{Error: "The pull request is no longer open."}, nil
	case errors.As(err, &rl):
		wait := "a while"
		if rl.RetryAfter > 0 {
			wait = rl.RetryAfter.Round(time.Minute).String()
			if rl.RetryAfter < time.Minute {
				wait = "a minute"
			}
		}
		return ReviewResult{Error: "GitHub is rate-limiting gofer. Try again in " + wait + "."}, nil
	case errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity:
		msg := "GitHub refused the review"
		if se.Message != "" {
			msg += ": " + se.Message
		}
		return ReviewResult{Error: msg + ". Nothing was created."}, nil
	}
	return ReviewResult{Error: describeAs("Not created", err)}, nil
}

// Submitter is the GitHub client's call submitting a pending review
// (ghcomment.Client).
type Submitter interface {
	SubmitReview(ctx context.Context, token, repo string, number int, s ghcomment.Submission) (string, error)
}

// Submission is the owner's click to submit a pending review gofer created from a
// draft (ADR 0010): the pull request, and the review (its ID, the body it was
// created with, and for an approval the revision approved).
type Submission struct {
	Repo   string
	Number int
	ghcomment.Submission
}

// SubmitResult is what happened: Submitted, Unknown (the request reached GitHub but
// its answer was lost, so it may have been submitted), Gone (GitHub shows it
// already submitted), or none of them, with Error saying why, for the user. A review
// GitHub did not show at all is none of them: discarded, or unreadable with this
// access, gofer cannot tell.
type SubmitResult struct {
	Submitted bool
	Unknown   bool
	Gone      bool
	URL       string
	Error     string
}

// SubmitReview submits the pending review sub names with the user's write grant,
// with the body it was created with, which GitHub's own submit dialog can replace
// with an empty one. ErrNotConnected means nothing was attempted. A resubmit is
// harmless: GitHub submits a review once, and the review is read first.
func (s *Service) SubmitReview(ctx context.Context, userID string, sub Submission) (SubmitResult, error) {
	gh, ok := s.gh.(Submitter)
	if !ok {
		return SubmitResult{}, errors.New("comment: the GitHub client cannot submit reviews")
	}
	cred, err := s.creds.WriteCredential(ctx, userID)
	if errors.Is(err, vault.ErrSignInRequired) || errors.Is(err, vault.ErrNotFound) {
		return SubmitResult{}, ErrNotConnected
	}
	if err != nil {
		return SubmitResult{}, err
	}
	link, err := gh.SubmitReview(ctx, cred.AccessToken, sub.Repo, sub.Number, sub.Submission)
	var rl *ghcomment.RateLimitError
	var se *ghcomment.StatusError
	switch {
	case err == nil:
		return SubmitResult{Submitted: true, URL: link}, nil
	case errors.Is(err, ghcomment.ErrOutcomeUnknown):
		return SubmitResult{Unknown: true, Error: "GitHub's answer was lost, so the review may have been submitted. Check the pull request on GitHub."}, nil
	case errors.Is(err, ghcomment.ErrReviewGone):
		return SubmitResult{Gone: true, Error: "This review was already submitted on GitHub, so gofer submitted nothing."}, nil
	case errors.Is(err, ghcomment.ErrReviewUnseen):
		// Not Gone: a 404 may be only this access failing to see it.
		return SubmitResult{Error: "GitHub did not show gofer this pending review: it was discarded on GitHub, or gofer's commenting access cannot read it. Nothing was submitted; check the pull request on GitHub."}, nil
	case errors.Is(err, ghcomment.ErrReviewEdited):
		return SubmitResult{Error: "The pending review's summary was changed on GitHub, so gofer submitted nothing: it sends only the text you confirmed here. Submit it on GitHub instead."}, nil
	case errors.Is(err, ghcomment.ErrUnauthorized):
		s.creds.WriteRejected(context.WithoutCancel(ctx), userID, cred.Version)
		return SubmitResult{Error: "GitHub rejected gofer's access. Connect commenting again, then try again."}, nil
	case errors.Is(err, ghcomment.ErrTokenScopes):
		return SubmitResult{Error: "Not submitted: " + scopesChanged(s.creds.WriteScopesChanged(context.WithoutCancel(ctx), userID, cred.Version))}, nil
	case errors.Is(err, ghcomment.ErrScopesUnknown):
		return SubmitResult{Error: "Not submitted: " + scopesUnknown}, nil
	case errors.Is(err, ghcomment.ErrHeadMoved):
		return SubmitResult{Error: "The pull request changed since the review its approval commands are of (new commits, a new base branch, or a change merged into its base), so gofer submitted nothing. The review is still pending on GitHub: submit or discard it there, or draft the review comments again."}, nil
	case errors.Is(err, ghcomment.ErrNotOpen):
		return SubmitResult{Error: "The pull request is no longer open, so gofer did not submit its approval commands."}, nil
	case errors.As(err, &rl):
		wait := "a while"
		if rl.RetryAfter > 0 {
			wait = rl.RetryAfter.Round(time.Minute).String()
			if rl.RetryAfter < time.Minute {
				wait = "a minute"
			}
		}
		return SubmitResult{Error: "GitHub is rate-limiting gofer. Try again in " + wait + "."}, nil
	case errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity:
		msg := "GitHub refused to submit the review"
		if se.Message != "" {
			msg += ": " + se.Message
		}
		return SubmitResult{Error: msg + ". Nothing was submitted; check the pull request on GitHub."}, nil
	}
	return SubmitResult{Error: describeAs("Not submitted", err)}, nil
}

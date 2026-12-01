package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// shaPattern is a full commit SHA (SHA-1 or SHA-256), as GitHub names a head.
var shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

// This file is the bulk comment's Approve PR (ADR 0012): after the user's comment is
// posted on a pull request, gofer submits an APPROVE review of it, with no body, as
// the user. It adds two calls to the client, on a public repository only:
//
//   - Approvable reads the user's reviews (GET .../reviews) and then, last, the pull
//     request (GET /repos/{repo}/pulls/{n}), before any comment of the batch is posted
//     and again right before each, and confirms the head and base branch are still
//     the ones the user saw;
//   - Approve submits the review (POST .../reviews with event APPROVE and that
//     commit_id).

// ErrOwnPullRequest means the pull request was opened by the user, whom GitHub does
// not let approve their own pull request.
var ErrOwnPullRequest = errors.New("the pull request is the user's own")

// ErrNotPullRequest means the item is an issue, or GitHub has no pull request there.
var ErrNotPullRequest = errors.New("not a pull request")

// approvalState is what Approvable checks on the pull request.
type approvalState struct {
	State string `json:"state"`
	Head  struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	User struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

// Approvable checks that repo's pull request number can take the user's approval of
// head against base, the commit and base branch they saw when they confirmed: the
// repository is public and the token's scopes are still exactly public_repo (the
// check every write makes, done here so a batch is refused before anything posts),
// the user has no pending review there (GitHub refuses a new review while one is
// pending), and then, read last so a push or retarget during the review pages is
// seen, the pull request is open, its head is still head and its base branch still
// base (ErrHeadMoved), and it was not opened by the GitHub account account (the
// numeric id, which a rename does not change: ErrOwnPullRequest).
func (c *Client) Approvable(ctx context.Context, token, repo string, number int, account int64, head, base string) error {
	if number <= 0 {
		return errors.New("github: no pull request number")
	}
	if account <= 0 {
		return errors.New("github: the user's GitHub account is unknown")
	}
	if !shaPattern.MatchString(head) || base == "" {
		return errors.New("github: no commit and base branch to approve")
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return err
	}
	pull := "/repos/" + canon + "/pulls/" + strconv.Itoa(number)
	notPull := func(err error) error {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return ErrNotPullRequest
		}
		return err
	}
	pending, err := c.hasPendingReview(ctx, token, pull)
	if err != nil {
		return notPull(err)
	}
	if pending {
		return ErrPendingExists
	}
	raw, err := c.do(ctx, token, http.MethodGet, pull, nil, http.StatusOK)
	if err != nil {
		return notPull(err)
	}
	var pr approvalState
	if err := json.Unmarshal(raw, &pr); err != nil || !shaPattern.MatchString(pr.Head.SHA) || pr.Base.Ref == "" || pr.User.ID <= 0 {
		return errors.New("github: unreadable pull request")
	}
	switch {
	case !strings.EqualFold(pr.State, "open"):
		return ErrNotOpen
	case pr.User.ID == account:
		return ErrOwnPullRequest
	case !strings.EqualFold(pr.Head.SHA, head) || pr.Base.Ref != base:
		return ErrHeadMoved
	}
	return nil
}

// Approve submits an APPROVE review with no body on repo's pull request number,
// pinned to commit (the head Approvable read), after checking the repository is
// public and the token's scopes. It returns the review's web URL when GitHub gave
// one. A POST whose answer was lost, that got a server error, or whose answer does
// not say the review is APPROVED (unreadable, or with no state) is
// ErrOutcomeUnknown: only an explicit APPROVED is reported as approved.
func (c *Client) Approve(ctx context.Context, token, repo string, number int, commit string) (string, error) {
	if number <= 0 {
		return "", errors.New("github: no pull request number")
	}
	if !shaPattern.MatchString(commit) {
		return "", errors.New("github: no commit to approve")
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(struct {
		CommitID string `json:"commit_id"`
		Event    string `json:"event"`
	}{commit, "APPROVE"})
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, token, http.MethodPost, "/repos/"+canon+"/pulls/"+strconv.Itoa(number)+"/reviews", payload, http.StatusOK)
	if err != nil && !errors.Is(err, errBodyLost) {
		return "", err
	}
	type answer struct {
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	var out answer
	if json.Unmarshal(resp, &out) != nil {
		out = answer{} // a partly decoded answer says nothing
	}
	if u, perr := url.Parse(out.HTMLURL); perr != nil || u.Scheme != "https" {
		out.HTMLURL = ""
	}
	switch {
	case strings.EqualFold(out.State, "APPROVED"):
		return out.HTMLURL, nil
	case out.State == "":
		// A 200 whose body was lost or cannot be read: a review was created, but
		// gofer cannot tell it is an approval.
		return out.HTMLURL, ErrOutcomeUnknown
	}
	return out.HTMLURL, fmt.Errorf("github: the review was created %s, not approved", strings.ToLower(out.State))
}

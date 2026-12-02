package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// shaPattern is a full commit SHA (SHA-1 or SHA-256), as GitHub names a head.
var shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

// This file is the bulk comment's Approve PR (ADR 0012): after the user's comment is
// posted on a pull request, gofer submits an APPROVE review of it, with no body, as
// the user. It adds two calls to the client, on a public repository only:
//
//   - Approvable reads the user's reviews (GET .../reviews), the issue (GET
//     .../issues/{n}, the identity check every comment makes, checkItem) and then,
//     last, the pull request (GET /repos/{repo}/pulls/{n}), before any comment of the
//     batch is posted and again right before each, and confirms it is the item the
//     user checked (the pull request's node ID is the issue's), with the head and base
//     branch they saw; it returns that node ID;
//   - Approve submits the review to that node ID (GraphQL addPullRequestReview with
//     event APPROVE and that commit), never by repository and number, which a reuse
//     in between could point at another pull request with the same revision.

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
	NodeID string `json:"node_id"`
}

// Approvable checks that repo's pull request number is the item want names and can
// take the user's approval of head against base, the commit and base branch they saw
// when they confirmed: the repository is public and the token's scopes are still
// exactly public_repo (the check every write makes, done here so a batch is refused
// before anything posts), the user has no pending review there (GitHub refuses a new
// review while one is pending), the issue at that number is the one want names
// (checkItem: ErrItemChanged, ErrItemUnknown), and then, read last so a push or
// retarget during the earlier reads is seen, the pull request is that same item (its
// node ID is the issue's: ErrItemChanged), open, its head is still head and its base
// branch still base (ErrHeadMoved), and it was not opened by the GitHub account
// account (the numeric id, which a rename does not change: ErrOwnPullRequest). It
// returns the pull request's node ID, which Approve addresses.
func (c *Client) Approvable(ctx context.Context, token, repo string, number int, want Expect, account int64, head, base string) (string, error) {
	if number <= 0 {
		return "", errors.New("github: no pull request number")
	}
	if account <= 0 {
		return "", errors.New("github: the user's GitHub account is unknown")
	}
	if !shaPattern.MatchString(head) || base == "" {
		return "", errors.New("github: no commit and base branch to approve")
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return "", err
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
		return "", notPull(err)
	}
	if pending {
		return "", ErrPendingExists
	}
	node, err := c.checkItem(ctx, token, canon, number, want)
	if err != nil {
		return "", err
	}
	raw, err := c.do(ctx, token, http.MethodGet, pull, nil, http.StatusOK)
	if err != nil {
		return "", notPull(err)
	}
	var pr approvalState
	if err := json.Unmarshal(raw, &pr); err != nil || !shaPattern.MatchString(pr.Head.SHA) || pr.Base.Ref == "" || pr.User.ID <= 0 || pr.NodeID == "" {
		return "", errors.New("github: unreadable pull request")
	}
	switch {
	case pr.NodeID != node:
		// Another item took the number between the reads.
		return "", ErrItemChanged
	case !strings.EqualFold(pr.State, "open"):
		return "", ErrNotOpen
	case pr.User.ID == account:
		return "", ErrOwnPullRequest
	case !strings.EqualFold(pr.Head.SHA, head) || pr.Base.Ref != base:
		return "", ErrHeadMoved
	}
	return node, nil
}

// approveMutation submits an APPROVE review with no body, pinned to $commit, on the
// pull request with node ID $id.
const approveMutation = `mutation($id: ID!, $commit: GitObjectID!) { addPullRequestReview(input: {pullRequestId: $id, commitOID: $commit, event: APPROVE}) { pullRequestReview { url state } } }`

// Approve submits an APPROVE review with no body on the pull request with node ID
// node (the one Approvable verified), pinned to commit (the head Approvable read),
// after checking repo, which holds it, is public and the token's scopes. It returns
// the review's web URL when GitHub gave one. GraphQL answers with a 200 whatever
// happened, so the outcome is read from the body as a comment's is (graphQLOutcome):
// approved only when the answer names the review as APPROVED; a review in another
// state is an error; not approved only on a definite refusal; anything else (a lost
// or unreadable answer, a review with no state, an execution error) is
// ErrOutcomeUnknown, never reported as not approved.
func (c *Client) Approve(ctx context.Context, token, repo, node, commit string) (string, error) {
	if node == "" {
		return "", errors.New("github: no pull request to approve")
	}
	if !shaPattern.MatchString(commit) {
		return "", errors.New("github: no commit to approve")
	}
	if _, err := c.writeRepo(ctx, token, repo); err != nil {
		return "", err
	}
	payload, err := json.Marshal(map[string]any{"query": approveMutation, "variables": map[string]string{"id": node, "commit": commit}})
	if err != nil {
		return "", err
	}
	resp, hdr, err := c.doHeader(ctx, token, http.MethodPost, "/graphql", payload, http.StatusOK, maxResponseBytes)
	if errors.Is(err, errBodyLost) {
		return "", ErrOutcomeUnknown
	}
	if err != nil {
		return "", err
	}
	return graphQLOutcome(resp, hdr, time.Now(), "addPullRequestReview", approvedReview)
}

// approvedReview reads an addPullRequestReview payload: done when it names the review
// as APPROVED, unknown when it names no review or no state, and an error for a
// review created in another state.
func approvedReview(payload json.RawMessage) (link string, done bool, err error) {
	var p struct {
		PullRequestReview *struct {
			URL   string `json:"url"`
			State string `json:"state"`
		} `json:"pullRequestReview"`
	}
	if json.Unmarshal(payload, &p) != nil || p.PullRequestReview == nil {
		return "", false, nil
	}
	r := p.PullRequestReview
	switch {
	case strings.EqualFold(r.State, "APPROVED"):
		return r.URL, true, nil
	case r.State == "":
		return "", false, nil
	}
	return "", false, fmt.Errorf("github: the review was created %s, not approved", strings.ToLower(r.State))
}

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ReviewEvidence is what one timeline read showed of login's own latest submitted
// review of a pull request, for the review button (worklist.ReviewMark). The
// timeline pass gathers ranking signals, so it makes no request for the button: the
// head the review is judged against, and the review list when the timeline was not
// read whole (LatestReview), are read by enrich's later display pass, beside CI.
type ReviewEvidence struct {
	// Applies says the item is a pull request login did not author: its button is
	// wanted. Replying inline on one's own pull request makes a review, which is
	// not one.
	Applies bool
	// Complete says the timeline was read whole, so Commit is login's latest
	// submitted review's ("" when they submitted none). Otherwise the latest may be
	// among the unread events, and the pull request's reviews must be read instead.
	Complete bool
	// Commit is the head commit the latest submitted review seen was made on, and At
	// when it was submitted. A pending review (gofer creates them, ADR 0010) is not
	// submitted, and only its author sees it.
	Commit string
	At     time.Time
	// ID is the GitHub ID of login's newest review seen submitted (submitted), or 0,
	// for draft receipts (worklist.GitHubRef.SubmittedReview): it names the pending
	// review a confirmation created once it is submitted. It is judged apart from
	// Commit and At, which the review button reads, and needs no head.
	ID int64
	// Head is the pull request's head commit when the timeline pass happened to read
	// it (to tell whether a push answered login's last word); "" when it did not. No
	// request is made for it here. It was read after the timeline, so it stands as
	// an observation that can invalidate a stored mark when the display pass's own
	// head read fails.
	Head string
}

// LatestReview returns the commit and submission time of login's latest submitted
// review of the pull request that names a commit (commit is "" when there is none),
// and the GitHub ID of login's newest review submitted (submitted) on any page it
// read, or 0. The reviews are listed oldest first, so it reads the first page (for
// the number of the last), then the pages from the last backwards, stopping at the
// first that holds one of login's: at most timelineMaxPages requests. ok is false
// when that budget ran out first, or a page could not be read: the latest review is
// then unknown, but id still holds what the pages read showed, since a review seen
// submitted settles a draft's receipt whether or not it is the latest.
func (c *Client) LatestReview(ctx context.Context, token, repo string, number int, login string) (commit string, at time.Time, id int64, ok bool) {
	first, header, err := c.reviewPage(ctx, token, repo, number, 1)
	if err != nil {
		return "", time.Time{}, 0, false
	}
	_, _, id = latestBy(first, login)
	last := 1
	if hasNextPage(header) {
		if last = lastPage(header); last < 2 {
			return "", time.Time{}, id, false // more pages, but how many is unknown
		}
	}
	for page, reads := last, 1; page > 1; page-- {
		if reads == timelineMaxPages {
			return "", time.Time{}, id, false // none of the newest pages read is login's
		}
		reviews, _, err := c.reviewPage(ctx, token, repo, number, page)
		reads++
		if err != nil {
			return "", time.Time{}, id, false
		}
		var pageID int64
		commit, at, pageID = latestBy(reviews, login)
		id = max(id, pageID)
		if commit != "" {
			return commit, at, id, true
		}
	}
	commit, at, _ = latestBy(first, login)
	return commit, at, id, true
}

type pullReview struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
	State       string    `json:"state"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
}

func (c *Client) reviewPage(ctx context.Context, token, repo string, number, page int) ([]pullReview, http.Header, error) {
	path := fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=%d&page=%d", repo, number, timelinePerPage, page)
	body, header, err := c.getHeader(ctx, token, path)
	if err != nil {
		return nil, nil, err
	}
	var reviews []pullReview
	if err := json.Unmarshal(body, &reviews); err != nil {
		return nil, nil, err
	}
	return reviews, header, nil
}

// latestBy returns login's latest submitted review in reviews that names a commit
// (its commit and submission time), and the ID of login's newest review there that
// submitted recognizes, or 0.
func latestBy(reviews []pullReview, login string) (commit string, at time.Time, id int64) {
	for _, r := range reviews {
		if r.User == nil || r.User.Login != login {
			continue
		}
		if submitted(r.State, r.SubmittedAt) {
			id = max(id, r.ID)
		}
		if r.CommitID == "" || strings.EqualFold(r.State, "pending") {
			continue
		}
		if commit == "" || !r.SubmittedAt.Before(at) {
			commit, at = r.CommitID, r.SubmittedAt
		}
	}
	return commit, at, id
}

// submitted reports whether a review GitHub answered with is known submitted: a
// state GitHub gives a submitted review, the ones the web tier's Submit button
// recognizes (ghcomment), and a submission time. Anything less (no state, an
// unknown one, no time) proves nothing, so a draft's receipt stays retryable.
// GitHub's review IDs grow over time, so the newest is the largest.
func submitted(state string, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	switch strings.ToUpper(state) {
	case "APPROVED", "COMMENTED", "CHANGES_REQUESTED", "DISMISSED":
		return true
	}
	return false
}

// lastPage returns the page number of the Link header's rel="last" entry, or 0.
func lastPage(h http.Header) int {
	for _, link := range h.Values("Link") {
		for _, part := range strings.Split(link, ",") {
			if !strings.Contains(part, `rel="last"`) {
				continue
			}
			start, end := strings.Index(part, "<"), strings.Index(part, ">")
			if start < 0 || end <= start {
				return 0
			}
			u, err := url.Parse(part[start+1 : end])
			if err != nil {
				return 0
			}
			n, err := strconv.Atoi(u.Query().Get("page"))
			if err != nil || n < 1 {
				return 0
			}
			return n
		}
	}
	return 0
}

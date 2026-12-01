package webui

import (
	"strconv"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// reviewView is the "Reviewed" button beside a pull request's title, on the radar
// and on the Discuss page: green with a check while the user's latest review was
// made on the pull request's current head (worklist.ReviewCurrent), yellow with an
// empty box once the author has pushed since (worklist.ReviewStale). It links to
// the pull request's changes on GitHub: all of them, or, for a stale review, the
// repository's two-dot comparison of the reviewed commit with the head. The pull
// request's own commit-range view cannot show a range whose first commit an amend
// or rebase left out of the pull request; the comparison shows it either way.
type reviewView struct {
	Stale bool
	Label string // the button's words
	Title string // its tooltip and accessible description
	URL   string // where it links on GitHub, or "" for no link
}

// githubOrigin is where every review button links. The link is built from it, the
// item's repository and number, and the mark's commit SHAs, never from the stored
// GitHubRef.URL, which a run writes back.
const githubOrigin = "https://github.com/"

// reviewBadge returns the item's review button, or nil when there is none to draw
// (worklist.ReviewNone: no review by the user, an issue, or an item off the radar).
// A repository that is not a plain owner/name, or a number that is not positive,
// leaves the button without a link.
func reviewBadge(it worklist.WorkItem) *reviewView {
	m := it.GitHub.MyReview
	repo := ""
	if ghcomment.ValidRepo(it.GitHub.Repo) && it.GitHub.Number > 0 {
		repo = githubOrigin + it.GitHub.Repo
	}
	switch it.ReviewState() {
	case worklist.ReviewCurrent:
		v := &reviewView{Label: "Reviewed", Title: "You reviewed this pull request at its current commit (" + shortCommit(m.Head) + ")"}
		if repo != "" {
			v.URL = repo + "/pull/" + strconv.Itoa(it.GitHub.Number) + "/files"
		}
		return v
	case worklist.ReviewStale:
		// ReviewState admits only a mark naming two commit SHAs (hex), so they
		// need no escaping.
		v := &reviewView{Stale: true, Label: "Stale review",
			Title: "Your latest review was of commit " + shortCommit(m.Commit) + "; the pull request is now at " + shortCommit(m.Head) + ". Open the changes since your review"}
		if repo != "" {
			v.URL = repo + "/compare/" + m.Commit + ".." + m.Head
		}
		return v
	}
	return nil
}

func shortCommit(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

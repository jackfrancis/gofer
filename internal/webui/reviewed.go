package webui

import (
	"net/url"
	"strings"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// reviewView is the "Reviewed" button beside a pull request's title, on the radar
// and on the Discuss page: green with a check while the user's latest review was
// made on the pull request's current head (worklist.ReviewCurrent), yellow with an
// empty box once the author has pushed since (worklist.ReviewStale). It links to
// the pull request's changes on GitHub: all of them, or, for a stale review, only
// those since the reviewed commit.
type reviewView struct {
	Stale bool
	Label string // the button's words
	Title string // its tooltip and accessible description
	URL   string // where it links on GitHub, or "" for no link
}

// reviewBadge returns the item's review button, or nil when there is none to draw
// (worklist.ReviewNone: no review by the user, an issue, or an item off the radar).
func reviewBadge(it worklist.WorkItem) *reviewView {
	m := it.GitHub.MyReview
	base := pullURL(it.GitHub.URL)
	switch it.ReviewState() {
	case worklist.ReviewCurrent:
		v := &reviewView{Label: "Reviewed", Title: "You reviewed this pull request at its current commit (" + shortCommit(m.Head) + ")"}
		if base != "" {
			v.URL = base + "/files"
		}
		return v
	case worklist.ReviewStale:
		v := &reviewView{Stale: true, Label: "Stale review",
			Title: "Your latest review was of commit " + shortCommit(m.Commit) + "; the pull request is now at " + shortCommit(m.Head) + ". Open the changes since your review"}
		if base != "" {
			// GitHub's own "changes since your last review" view.
			v.URL = base + "/files/" + m.Commit + ".." + m.Head
		}
		return v
	}
	return nil
}

// pullURL returns the pull request's GitHub page with no trailing slash, query or
// fragment, or "" when the stored URL is not an absolute https link to a pull
// request page.
func pullURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || !strings.Contains(u.Path, "/pull/") {
		return ""
	}
	return "https://" + u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
}

func shortCommit(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

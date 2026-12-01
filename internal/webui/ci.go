package webui

import (
	"fmt"
	"strings"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// ciView is a pull request's CI summary as the page draws it (under the labels on
// the radar, in the header of the Discuss page): a line for the jobs that
// succeeded, one for the jobs still running, and one per failed job, naming it and
// linking it where GitHub's pull request does. A count of zero draws no line.
type ciView struct {
	Passed  string           // "N CI jobs successful", or ""
	Pending string           // "N CI jobs in progress", or ""
	Failed  []worklist.CIJob // each failed job's full name and link
	More    string           // failed jobs past the stored bound, or ""
	Partial bool             // part of the CI could not be read
	// Historical marks an item off the open radar (closed, merged, no longer
	// involving the user, or hidden by the owner): enrich no longer reads its CI, so
	// the summary is the last one read and is labeled so.
	Historical bool
	// Stale marks a summary from before the owner hid the item, not yet read again
	// since it was unhidden (CISummary.Stale), on an item back on the radar.
	Stale bool
	// Contested marks a summary kept while overlapping refreshes disagree about the
	// head commit (CISummary.Contested): the results may be for an older commit, so
	// the page labels them as last known, naming Commit (its short SHA, or "").
	Contested bool
	Commit    string
}

// ciSummary returns the item's CI view, or nil when there is nothing to show: no
// summary stored (an issue, a pull request enrich has not read), or a whole read
// that counted no jobs.
func ciSummary(it worklist.WorkItem) *ciView {
	c := it.GitHub.CI
	if c == nil {
		return nil
	}
	v := &ciView{
		Passed:  ciCount(c.Passed, "successful"),
		Pending: ciCount(c.Pending, "in progress"),
		Failed:  c.FailedJobs(),
		Partial: c.Partial,

		Historical: !it.OnRadar(),
	}
	v.Stale = c.Stale && !v.Historical
	if c.Contested && !v.Historical && !v.Stale {
		v.Contested = true
		v.Commit = ciCommit(c.SHA)
	}
	if c.FailedOmitted > 0 {
		v.More = fmt.Sprintf("and %d more failed", c.FailedOmitted)
	}
	// No jobs counted is "nothing to show" only when the read was whole: a partial
	// read with no counts (statuses empty, check runs refused) still says so.
	if v.Passed == "" && v.Pending == "" && len(v.Failed) == 0 && v.More == "" && !v.Partial {
		return nil
	}
	return v
}

func ciCount(n int, what string) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 CI job " + what
	default:
		return fmt.Sprintf("%d CI jobs %s", n, what)
	}
}

// ciCommit returns sha's short form for the page, or "" when it is not a commit ID.
func ciCommit(sha string) string {
	if len(sha) < 7 || strings.Trim(strings.ToLower(sha), "0123456789abcdef") != "" {
		return ""
	}
	return shortCommit(strings.ToLower(sha))
}

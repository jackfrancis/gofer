package worklist

import (
	"strconv"
	"strings"
	"time"
)

// An item's ID is its GitHub path and number ("github:owner/name#N"), and a path can
// be reused: a repository deleted and recreated numbers its items afresh, and another
// repository renamed onto a vacated path brings its own items, created before or after
// the ones that left. So the ID does not name a GitHub item; its identity does
// (Identity): GitHub's own immutable ID for the issue (GitHubRef.IssueID, a pull
// request's issue), or, for a copy stored before that was recorded, its type and
// creation time (Signals.OpenedAt, GitHub's created_at). Both are GitHub facts that
// hiding keeps (StripScoring). These rules apply wherever a fetched copy meets the
// stored one: the run's reconciliation, the merge that stores its write-back
// (MergeRunItems), and a bulk comment's checked rows, which name the identity they
// were checked for.

// Identity is the item's GitHub identity as a string: "gh-<issue id>" when GitHub's
// ID is recorded, else "<type>-<creation time>", else "<type>", else "" (unknown).
func Identity(it WorkItem) string {
	switch {
	case it.GitHub.IssueID != 0:
		return "gh-" + strconv.FormatInt(it.GitHub.IssueID, 10)
	case !it.Signals.OpenedAt.IsZero():
		return string(it.Type) + "-" + it.Signals.OpenedAt.UTC().Format(time.RFC3339)
	}
	return string(it.Type)
}

// SameGitHubItem reports whether a and b, stored under one ID, are copies of the same
// GitHub item: the same GitHub ID when both record one, else the same type, created at
// the same time. What a copy does not record (stored before it was) is taken to match.
func SameGitHubItem(a, b WorkItem) bool {
	if a.GitHub.IssueID != 0 && b.GitHub.IssueID != 0 {
		return a.GitHub.IssueID == b.GitHub.IssueID
	}
	if a.Type != "" && b.Type != "" && a.Type != b.Type {
		return false
	}
	ao, bo := a.Signals.OpenedAt, b.Signals.OpenedAt
	return ao.IsZero() || bo.IsZero() || ao.Equal(bo)
}

// KnownSameGitHubItem reports a positive match: both copies record GitHub's issue ID
// and it is the same, or, when either lacks it, both record the same creation time
// and their types agree. Unlike SameGitHubItem, what a copy does not record never
// counts as a match: moving owner state between rows (an archive, FindArchive)
// needs proof, not the absence of a difference.
func KnownSameGitHubItem(a, b WorkItem) bool {
	if a.GitHub.IssueID != 0 && b.GitHub.IssueID != 0 {
		return a.GitHub.IssueID == b.GitHub.IssueID
	}
	if a.Type != "" && b.Type != "" && a.Type != b.Type {
		return false
	}
	return !a.Signals.OpenedAt.IsZero() && a.Signals.OpenedAt.Equal(b.Signals.OpenedAt)
}

// FindArchive returns the item archived from it's ID that is positively the GitHub
// item it is (KnownSameGitHubItem, so an archive keyed before GitHub's issue ID was
// recorded still matches a copy that records it, and one that records no identity
// matches nothing): the newest such, by GitHub update time.
func FindArchive(items []WorkItem, it WorkItem) (WorkItem, bool) {
	return findArchive(items, it, false)
}

// FindOwnerArchive returns the item archived from it's ID that is positively the
// GitHub item it is, as FindArchive does, preferring one that holds owner state
// (HoldsOwnerState), then the newest: the row an item returning to its path takes
// its conversation from. One item can have archives under two keys (one made before
// GitHub's issue ID was recorded, keyed by type and creation time, and a later one
// by the ID) with equal update times, and only one of them holds the conversation;
// choosing by snapshot alone could restore the empty one, and a later archiving
// would then overwrite the only copy.
func FindOwnerArchive(items []WorkItem, it WorkItem) (WorkItem, bool) {
	return findArchive(items, it, true)
}

func findArchive(items []WorkItem, it WorkItem, owner bool) (WorkItem, bool) {
	var found WorkItem
	ok := false
	for _, a := range items {
		if !strings.HasPrefix(a.ID, it.ID+"@") || !KnownSameGitHubItem(a, it) {
			continue
		}
		better := !ok || a.GitHub.UpdatedAt.After(found.GitHub.UpdatedAt)
		if owner && ok && HoldsOwnerState(a) != HoldsOwnerState(found) {
			better = HoldsOwnerState(a)
		}
		if better {
			found, ok = a, true
		}
	}
	return found, ok
}

// ArchivedID is the ID an item replaced at its ID by another GitHub item is kept
// under (MergeRunItems): its own ID with its identity, so it is the same whichever
// write archives it, and a later write about that item finds it.
func ArchivedID(it WorkItem) string {
	return it.ID + "@" + Identity(it)
}

// IsArchivedID reports whether id is an archive's (ArchivedID): a retired copy of an
// item kept under the path another GitHub item took. Its path is not the item's
// address, so nothing reads GitHub on its behalf (ReadItem).
func IsArchivedID(id string) bool {
	return strings.Contains(id, "@")
}

// ParseIdentity reads back what Identity wrote: GitHub's issue ID, or the type and
// creation time, or the type alone. Whatever a key does not carry is zero.
func ParseIdentity(key string) (issueID int64, typ ItemType, created time.Time) {
	if n, ok := strings.CutPrefix(key, "gh-"); ok {
		id, _ := strconv.ParseInt(n, 10, 64)
		return id, "", time.Time{}
	}
	t, at, _ := strings.Cut(key, "-")
	created, _ = time.Parse(time.RFC3339, at)
	return 0, ItemType(t), created
}

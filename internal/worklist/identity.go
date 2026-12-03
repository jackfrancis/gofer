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
	return findArchive(items, it)
}

// OwnerArchives returns what an item returning to its path takes back from its
// archives: every item archived from it's ID that is positively the GitHub item it is
// (archives, as FindArchive matches them), and restored, the newest of them with the
// owner state of all of them gathered piece by piece (OwnerStateOf). One item can
// have archives under two keys (one made before GitHub's issue ID was recorded, keyed
// by type and creation time, and a later one by the ID), often at one GitHub version,
// and each piece of owner state may sit on either: the conversation on one, a hidden
// flag the owner set on the other's read-only page. Choosing one archive whole could
// restore one without the conversation, and a later archiving would then overwrite
// the only copy. The caller empties every archive (emptyArchive) as the item takes
// restored home, so no piece is ever in two places.
func OwnerArchives(items []WorkItem, it WorkItem) (restored WorkItem, archives []WorkItem, ok bool) {
	for _, a := range items {
		if strings.HasPrefix(a.ID, it.ID+"@") && KnownSameGitHubItem(a, it) {
			archives = append(archives, a)
		}
	}
	if len(archives) == 0 {
		return WorkItem{}, nil, false
	}
	restored, _ = findArchive(archives, it)
	if restored.GitHub.IssueID == 0 {
		// An archive stored before GitHub's issue ID was recorded: the returning item,
		// positively matched to it, supplies the ID, which names the conversation's
		// item when its legacy turns are keyed (turnNamespace).
		restored.GitHub.IssueID = it.GitHub.IssueID
	}
	return OwnerStateOf(restored, archives), archives, true
}

// OwnerStateOf returns base with the owner state of rows, all copies of one GitHub
// item, gathered piece by piece, each from the row that holds it: the conversation
// is every turn any row holds, merged with what refers to its turns
// (mergeConversations), so a turn posted on either copy is never lost and still
// answers, and is answered by, the turns it did; the hidden flag set when any row
// carries it, at its latest time (hiding lasts until the owner unhides, and no row's
// lack of the flag unhides another's); the owner's add, the latest; the creation
// time, the earliest. base's own owner state counts as one of the rows.
func OwnerStateOf(base WorkItem, rows []WorkItem) WorkItem {
	out := base
	out.Thread, out.ThreadReadThrough, out.ThreadReadAt = mergeConversations(append([]WorkItem{base}, rows...))
	for _, r := range rows {
		if r.Meta.HiddenAt.After(out.Meta.HiddenAt) {
			out.Meta.HiddenAt = r.Meta.HiddenAt
		}
		if r.AddedAt.After(out.AddedAt) {
			out.AddedAt, out.AddedSeen = r.AddedAt, r.AddedSeen
		}
		if !r.CreatedAt.IsZero() && (out.CreatedAt.IsZero() || r.CreatedAt.Before(out.CreatedAt)) {
			out.CreatedAt = r.CreatedAt
		}
	}
	SyncAddedReason(&out)
	return out
}

func findArchive(items []WorkItem, it WorkItem) (WorkItem, bool) {
	var found WorkItem
	ok := false
	for _, a := range items {
		if !strings.HasPrefix(a.ID, it.ID+"@") || !KnownSameGitHubItem(a, it) {
			continue
		}
		if !ok || a.GitHub.UpdatedAt.After(found.GitHub.UpdatedAt) {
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

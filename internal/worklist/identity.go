package worklist

import "time"

// An item's ID is its GitHub path and number ("github:owner/name#N"), and a path can
// be reused: a repository deleted and recreated, or another one renamed onto it,
// numbers its items afresh. GitHub's creation time (Signals.OpenedAt, created_at,
// which never changes for an item) tells the copies apart. These rules are applied
// wherever a fetched copy meets the stored one: the run's reconciliation, and the
// merge that stores its write-back (MergeRunItems).

// SameGitHubItem reports whether a and b, stored under one ID, are copies of the same
// GitHub item: the same type, created at the same time. A copy that does not record
// its creation time (stored before it was, or stripped by a hide) is taken to be the
// same item.
func SameGitHubItem(a, b WorkItem) bool {
	if a.Type != "" && b.Type != "" && a.Type != b.Type {
		return false
	}
	ao, bo := a.Signals.OpenedAt, b.Signals.OpenedAt
	return ao.IsZero() || bo.IsZero() || ao.Equal(bo)
}

// Replaces reports whether incoming is a later GitHub item at stored's ID: both record
// their creation times, and incoming was created after stored. The stored item, its
// conversation with it, is then archived under ArchivedID, and incoming stored as new
// (MergeRunItems).
func Replaces(incoming, stored WorkItem) bool {
	return !stored.Signals.OpenedAt.IsZero() && incoming.Signals.OpenedAt.After(stored.Signals.OpenedAt)
}

// Predates reports whether incoming is an earlier GitHub item than the one at stored's
// ID: a write-back about the item the ID held before a replacement (a run that read
// it before the replacement landed). MergeRunItems drops it.
func Predates(incoming, stored WorkItem) bool {
	return !incoming.Signals.OpenedAt.IsZero() && incoming.Signals.OpenedAt.Before(stored.Signals.OpenedAt)
}

// ArchivedID is the ID a replaced item is kept under (MergeRunItems): its own ID with
// its creation time, so it is the same whichever write archives it.
func ArchivedID(it WorkItem) string {
	return it.ID + "@" + it.Signals.OpenedAt.UTC().Format(time.RFC3339)
}

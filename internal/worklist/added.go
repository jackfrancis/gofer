package worklist

import (
	"slices"
	"strconv"
	"time"
)

// Add Work: the owner names any open issue or pull request on a public repository,
// and gofer keeps it on the radar while it stays open, whether or not the searches
// that fill the radar return it. The web tier confirms the item on GitHub, then
// stores it with AddItem, flagged AwaitingRefresh like an unhidden item, and asks
// for a refresh, which fills in its signals and score. From then on ingest reads
// every open added item the searches did not return directly, by repository and
// number, and retires it only once GitHub says it is closed or gone, never for
// being absent from a search. AddedAt is the owner's state (MergeRunItems keeps the
// stored one), so no run can add an item or stop tracking one.

// MaxAddedItems bounds the open items an owner may have added: ingest reads each
// one the searches did not return with a request of its own on every refresh.
const MaxAddedItems = 100

// IsAdded reports whether the owner added the item by hand (AddedAt).
func (w WorkItem) IsAdded() bool { return !w.AddedAt.IsZero() }

// GitHubItemID is the work item ID of issue or pull request number in repo
// ("owner/name", as GitHub spells it), the form ingest gives every search hit.
func GitHubItemID(repo string, number int) string {
	return "github:" + repo + "#" + strconv.Itoa(number)
}

// AddOutcome says what AddItem did.
type AddOutcome int

const (
	// AddNew stored the item as new, awaiting its first refresh.
	AddNew AddOutcome = iota
	// AddReturned brought back an item gofer had retired (it left the searches, or
	// closed and has since reopened), awaiting a refresh.
	AddReturned
	// AddKept marked an item already on the radar as added, so it stays there while
	// open whatever the searches return. Its signals and score are untouched.
	AddKept
	// AddAlready changed nothing: the item is already added and on the radar.
	AddAlready
	// AddHidden changed nothing: the owner hid the item, and only Unhide brings it
	// back.
	AddHidden
	// AddHiddenReopened recorded that a hidden item gofer had retired is open
	// again, so it is back in the hidden section, still hidden, where Unhide brings
	// it back, and tracked as added. It carries no score, as a hidden item never does.
	AddHiddenReopened
	// AddFull changed nothing: the owner already has MaxAddedItems open added items.
	AddFull
)

// Changed reports whether the outcome wrote the item.
func (o AddOutcome) Changed() bool {
	return o == AddNew || o == AddReturned || o == AddKept || o == AddHiddenReopened
}

// AddItem applies the owner's Add Work to their current items, for Store.Update:
// fresh is the item as GitHub showed it a moment ago (open, on a public repository,
// with its ID from GitHubItemID), carrying its GitHub fields and the reasons and
// labels its payload proves, and in AddedSeen GitHub's update time of that open
// snapshot, which the add records beside AddedAt. It returns the items to write (none when nothing
// changed) and what it did.
//
// A new item, or a retired one coming back, is stored with no score, flagged
// AwaitingRefresh until the refresh the caller asks for writes it back. A stored item
// keeps its thread, read cursor and creation time; a retired one's CI summary is
// kept marked Stale, as unhiding keeps it, and its review mark is dropped until
// enrich reads it again. An item on the radar keeps everything but gains the mark.
// A hidden item stays hidden: one in the hidden section is left alone, and one gofer
// retired is put back there, open, since GitHub just showed it open.
//
// A path names where an item is, not which item: when the stored row at fresh's ID is
// another GitHub item (SameGitHubItem: the issue ID, else type and creation time),
// or a retired row not positively the same item (otherItem), the path was reused.
// Nothing of fresh is written onto it: the stored item is archived (archiveOver:
// retired under ArchivedID, its conversation with it, never over another's). Fresh is
// stored as a new item, unless it was archived from this path itself
// (OwnerArchives: a positive identity match), as MergeRunItems brings a returning
// item back: its owner state (thread, read cursor, hidden flag, creation time) comes
// home, gathered piece by piece from every archive of it, which keep none of it, so
// one conversation is never in two places nor lost to a later archiving; it is then
// added as a retired item coming back.
func AddItem(current []WorkItem, fresh WorkItem, at time.Time) ([]WorkItem, AddOutcome) {
	open := 0
	idx := -1
	for i, it := range current {
		if it.ID == fresh.ID {
			idx = i
		}
		if it.IsAdded() && it.Meta.CompletedAt.IsZero() {
			open++
		}
	}
	// pre is what must be written first: a stored row that is another GitHub item (a
	// path reused) is archived with its conversation (archiveOver), never handed to the
	// item added now; and if that item has its own archives at this path, it comes back
	// from them, its owner state gathered from every one (OwnerArchives), which keep
	// none of it, as a write-back read at its path brings it (MergeRunItems). A retired
	// row hands its conversation over only on positive evidence that it is the same
	// item (KnownSameGitHubItem): one stored before its identity was recorded is
	// archived too, its thread kept apart. A live row, which refreshes keep reading at
	// its path, is the item unless shown otherwise.
	var pre []WorkItem
	if idx >= 0 && otherItem(current[idx], fresh) {
		old := current[idx]
		if old.IsAdded() && old.Meta.CompletedAt.IsZero() {
			open-- // the archive is retired: its slot is free
		}
		pre = append(pre, archiveOver(current, old))
		idx = -1
		if a, archives, was := OwnerArchives(current, fresh); was {
			pre = append(pre, emptied(archives)...)
			a.ID = fresh.ID
			out, outcome := addExisting(a, fresh, at, open)
			switch {
			case outcome == AddFull:
				return nil, AddFull // nothing written: the stored rows stay as they are
			case out == nil:
				// Hidden: it takes its path back as stored, still hidden, so the row
				// archived above is not overwritten.
				out = []WorkItem{a}
			}
			return append(pre, out...), outcome
		}
	}
	if idx >= 0 {
		return addExisting(current[idx], fresh, at, open)
	}
	if open >= MaxAddedItems {
		return nil, AddFull // nothing written: a stored row stays as it is
	}
	it := fresh
	it.Thread, it.ThreadReadAt, it.ThreadReadThrough, it.Projected = nil, time.Time{}, "", nil
	it.GitHub.CI, it.GitHub.MyReview = nil, nil
	it.Signals = addedSignals(fresh.Signals)
	it.Meta = Metadata{AwaitingRefresh: true}
	it.AddedAt = at
	it.CreatedAt, it.UpdatedAt = at, at
	return append(pre, it), AddNew
}

// otherItem reports whether the stored row old at fresh's path must not be taken for
// it: shown to be another GitHub item, or retired with no positive match.
func otherItem(old, fresh WorkItem) bool {
	if !SameGitHubItem(old, fresh) {
		return true
	}
	return !old.Meta.CompletedAt.IsZero() && !KnownSameGitHubItem(old, fresh)
}

// addExisting is AddItem for it, the stored row of the item added (the same GitHub
// item), given open, the owner's open added items.
func addExisting(it, fresh WorkItem, at time.Time, open int) ([]WorkItem, AddOutcome) {
	switch {
	case it.InHiddenList():
		return nil, AddHidden
	case it.OnRadar() && it.IsAdded():
		return nil, AddAlready
	}
	if !(it.IsAdded() && it.Meta.CompletedAt.IsZero()) && open >= MaxAddedItems {
		return nil, AddFull
	}
	it.AddedAt, it.AddedSeen = at, fresh.AddedSeen
	if it.IsHidden() {
		// Hidden and retired, now confirmed open: back in the hidden section, so
		// the Unhide the notice points to is there. Hiding stays the owner's.
		it.Type = fresh.Type
		ci := it.GitHub.CI
		it.GitHub = fresh.GitHub
		if it.Type == TypePullRequest {
			// The hidden row shows the last known result, and enrich reads no hidden
			// item; Unhide marks it Stale. The review mark may name an old head.
			it.GitHub.CI = cloneCI(ci)
		}
		it.GitHub.MyReview = nil
		it.Signals = Signals{Labels: slices.Clone(fresh.Signals.Labels)}
		it.Meta = Metadata{HiddenAt: it.Meta.HiddenAt}
		it.UpdatedAt = at
		return []WorkItem{it}, AddHiddenReopened
	}
	if it.OnRadar() {
		if !slices.Contains(it.Signals.Reasons, ReasonAdded) {
			it.Signals.Reasons = append(slices.Clone(it.Signals.Reasons), ReasonAdded)
		}
		if fresh.AddedSeen.After(it.GitHub.UpdatedAt) && !it.GitHub.Merged {
			// The add read a newer version than the one stored: its state, title and
			// version are recorded together, so no stored field is ever dated by a
			// version that did not supply it. An older read changes nothing.
			it.GitHub.State, it.GitHub.StateReason = fresh.GitHub.State, fresh.GitHub.StateReason
			it.GitHub.Draft, it.GitHub.Title = fresh.GitHub.Draft, fresh.GitHub.Title
			it.GitHub.UpdatedAt = fresh.AddedSeen
		}
		return []WorkItem{it}, AddKept
	}
	// Retired: back on the radar with GitHub's current fields and no judgment
	// until the refresh writes it back.
	ci := it.GitHub.CI
	it.Type = fresh.Type
	it.GitHub = fresh.GitHub
	if ci != nil && it.Type == TypePullRequest {
		c := cloneCI(ci)
		c.Stale = true
		it.GitHub.CI = c
	}
	it.GitHub.MyReview = nil // enrich reads it again; the old one may name an old head
	it.Signals = addedSignals(fresh.Signals)
	it.Meta = Metadata{AwaitingRefresh: true}
	it.UpdatedAt = at
	return []WorkItem{it}, AddReturned
}

// addedSignals keeps of s what an item awaiting its refresh carries: the reasons,
// with ReasonAdded among them, the labels (display data), and its creation time,
// part of its identity (SameGitHubItem).
func addedSignals(s Signals) Signals {
	reasons := slices.Clone(s.Reasons)
	if !slices.Contains(reasons, ReasonAdded) {
		reasons = append(reasons, ReasonAdded)
	}
	return Signals{Reasons: reasons, Labels: slices.Clone(s.Labels), OpenedAt: s.OpenedAt}
}

// SyncAddedReason makes ReasonAdded match the item's AddedAt: present on an item
// the owner added, absent otherwise. The reason follows the owner's state, never a
// run's word, so a search hit of an added item keeps it and a run cannot claim it.
func SyncAddedReason(w *WorkItem) {
	has := slices.Contains(w.Signals.Reasons, ReasonAdded)
	switch {
	case w.IsAdded() && !has:
		w.Signals.Reasons = append(slices.Clone(w.Signals.Reasons), ReasonAdded)
	case !w.IsAdded() && has:
		w.Signals.Reasons = slices.DeleteFunc(slices.Clone(w.Signals.Reasons), func(r Reason) bool { return r == ReasonAdded })
	}
}

// StaleRetirement reports whether a run's write-back incoming would retire the
// added item stored now, although the run did not read the add stored (its copy
// carries the AddedAt it read: none, or an earlier add's). That run decided before
// the owner added the item, by an absence from the searches or a draft seen there,
// which says nothing about an item the owner asked for by name, so the write is
// dropped and the item stays on the radar. A runtime that does not know AddedAt
// sends none, so it can never retire an added item.
func StaleRetirement(incoming, stored WorkItem) bool {
	return stored.IsAdded() && stored.Meta.CompletedAt.IsZero() &&
		!incoming.Meta.CompletedAt.IsZero() && !incoming.AddedAt.Equal(stored.AddedAt)
}

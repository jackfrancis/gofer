package agent

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

const (
	// addedConcurrency bounds the added items read at once.
	addedConcurrency = 8
	// addedReserve is the slice of the run's remaining time the reads of added items
	// leave for writing the fetch back, as the visibility checks do.
	addedReserve = 30 * time.Second
)

// withMovedReads weighs each read of an added item at its new path (moved,
// readAdded) against the search's observation of that item there, matched by ID and
// GitHub item: a hit, or another contributor's draft (drafts), which the owner's add
// makes open work like any other. Whichever is newer by the one order (newerState:
// a merge is final; the read, current, keeps a same-second tie) is kept, with the
// observation's review-request membership; a draft observation joins the hits either
// way, and leaves drafts. A lagging hit then neither retires an item GitHub showed
// open at its new address nor reopens one it showed merged. A read with no
// observation there is not written: the stored row is retired, as for any added item
// that answers under another repository. Neither input is changed.
func withMovedReads(items []worklist.WorkItem, drafts map[string]worklist.WorkItem, moved []worklist.WorkItem) ([]worklist.WorkItem, map[string]worklist.WorkItem) {
	if len(moved) == 0 {
		return items, drafts
	}
	byID := make(map[string]worklist.WorkItem, len(moved))
	for _, r := range moved {
		byID[r.ID] = r
	}
	weigh := func(obs worklist.WorkItem) worklist.WorkItem {
		r := byID[obs.ID]
		if newerState(r, obs) {
			return withHitMembership(r, obs)
		}
		obs.GitHub.SeenAt = r.GitHub.SeenAt // the read still saw the item at its new path
		return obs
	}
	items = slices.Clone(items)
	for i, hit := range items {
		if r, ok := byID[hit.ID]; ok && sameItem(r, hit) {
			items[i] = weigh(hit)
		}
	}
	var left map[string]worklist.WorkItem
	for _, id := range slices.Sorted(maps.Keys(drafts)) {
		d := drafts[id]
		if r, ok := byID[id]; !ok || !sameItem(r, d) {
			continue
		}
		if left == nil {
			left = maps.Clone(drafts)
		}
		delete(left, id)
		w := weigh(d)
		if !slices.Contains(w.Signals.Reasons, worklist.ReasonAdded) {
			w.Signals.Reasons = append(slices.Clone(w.Signals.Reasons), worklist.ReasonAdded)
		}
		items = append(items, w)
	}
	if left != nil {
		drafts = left
	}
	return items, drafts
}

// itemReader reads one issue or pull request directly (github.Client.Item).
type itemReader interface {
	Item(ctx context.Context, token, repo string, number int, viewer string) (worklist.WorkItem, error)
}

// addedReads is what reading the owner's added items found.
type addedReads struct {
	// open holds the items GitHub showed open, mapped as search hits, for ingest to
	// reconcile with the rest of the fetch.
	open []worklist.WorkItem
	// retired holds the write-backs retiring the items GitHub showed closed (with
	// the state it showed) or definitely gone (github.ErrItemGone).
	retired []worklist.WorkItem
	// unread counts the items left as stored: the read failed for another reason,
	// or the run ran out of time.
	unread int
	// moved holds the reads of items that answered under another path (a
	// repository renamed) than the stored row, which is retired, naming the same
	// immutable issue ID: a verified snapshot, open or closed, at the new path, for
	// ingest to weigh against a search hit or draft observation there
	// (withMovedReads).
	moved []worklist.WorkItem
	// seen holds every read that named the stored item at its path, whatever it
	// writes (an open answer may be dropped later as older than the store's state, a
	// stale close writes nothing): the evidence of which item holds the path, kept for
	// oneWritePerItem apart from any state change.
	seen []worklist.WorkItem
	// others holds the reads that found another GitHub item at an added item's path
	// (the number reused): nothing of them is recorded on the added item, but where
	// the fetch independently settled that path to the same other item (a contested
	// path's read, github.Fetch.Closed), the read is a later copy of it
	// (withOtherReads).
	others []worklist.WorkItem
}

// readAdded reads, one request each, every open item the owner added by hand
// (worklist.WorkItem.AddedAt) that the fetch did not return (fetched is every hit,
// stale copies included). An added item the searches saw as another contributor's
// draft (drafts, github.Fetch.OthersDrafts) needs no read: that observation passed
// the public-only gate, and it keeps what the searches showed, a review request
// included, which a direct read cannot tell, so it joins the hits as it is, even for
// an added item gofer retired (it reopened, as any hit of it shows). The searches
// cannot be trusted to find an added item (it
// may not involve the owner at all), so it is never retired for being absent from
// them (retireMissing and retireDrafts skip it): only GitHub's own answer that it is
// closed or gone retires it, whether or not the fetch was complete. A read that
// fails otherwise leaves the item as stored until the next refresh. Hidden added
// items are read too, so one that closes leaves the hidden section.
func readAdded(ctx context.Context, gh itemReader, token, viewer string, fetched []worklist.WorkItem, drafts map[string]worklist.WorkItem, existing []worklist.WorkItem, now time.Time) addedReads {
	seen := make(map[string]bool, len(fetched))
	for _, it := range fetched {
		seen[it.ID] = true
	}
	var todo []worklist.WorkItem
	var out addedReads
	for _, it := range existing {
		if it.Source != "github" || !it.IsAdded() || seen[it.ID] {
			continue
		}
		if d, ok := drafts[it.ID]; ok {
			// Retired or not: the search saw it open, as any hit reopens an added item.
			if !slices.Contains(d.Signals.Reasons, worklist.ReasonAdded) {
				d.Signals.Reasons = append(slices.Clone(d.Signals.Reasons), worklist.ReasonAdded)
			}
			out.open = append(out.open, d)
			continue
		}
		if !it.Meta.CompletedAt.IsZero() {
			continue // a retired added item is no longer read
		}
		todo = append(todo, it)
	}
	if len(todo) == 0 {
		slices.SortFunc(out.open, func(a, b worklist.WorkItem) int { return strings.Compare(a.ID, b.ID) })
		return out
	}
	rctx, cancel := reserveContext(ctx, addedReserve)
	defer cancel()
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, addedConcurrency)
	)
	for _, stored := range todo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var (
				got worklist.WorkItem
				err = rctx.Err()
			)
			if err == nil {
				got, err = gh.Item(rctx, token, stored.GitHub.Repo, stored.GitHub.Number, viewer)
			}
			mu.Lock()
			defer mu.Unlock()
			if err == nil && got.ID == stored.ID && sameItem(got, stored) {
				// The read saw this item at its path, whatever its state: evidence of the
				// path's occupant for oneWritePerItem, recorded before deciding whether
				// the read writes anything, since a later stage may drop the write (an
				// open answer older than the store's state, held by keepNewerState).
				out.seen = append(out.seen, got)
			}
			switch {
			case errors.Is(err, github.ErrItemGone):
				out.retired = append(out.retired, retire(stored, now))
			case err != nil:
				out.unread++
			case got.ID != stored.ID:
				// The item now answers under another repository (renamed, or the issue
				// transferred): the stored row no longer names it.
				out.retired = append(out.retired, retire(stored, now))
				// What it answers is the added item at its new path only when it names the
				// same immutable issue ID (another item may hold the path the read was
				// redirected to); then the answer, open or closed, is a verified snapshot.
				// It proves where the item is now even when its state is older than the
				// store's: withMovedReads weighs it against the search there, and relocation
				// against the stored row (the owner's add read as an observation,
				// withAddedViews), so a rename never makes an older close authoritative.
				if got.GitHub.IssueID != 0 && got.GitHub.IssueID == stored.GitHub.IssueID &&
					(isClosed(got) || got.GitHub.State == "open") {
					out.moved = append(out.moved, got)
				}
			case !sameItem(got, stored):
				// Another GitHub item answers at the path (the number was reused): the
				// stored item is displaced, retired as stored; nothing of the other item's
				// state, title or read is recorded on it. Identity is the issue ID, else
				// the type and creation time a row stored before IDs were recorded keeps.
				out.retired = append(out.retired, retire(stored, now))
				out.others = append(out.others, got)
			case !isClosed(got) && got.GitHub.State == "open":
				out.open = append(out.open, got) // a merge is closed whatever state says
			case !isClosed(got):
				out.unread++ // no state GitHub would retire it for
			case newerState(stored, got) && isClosed(stored):
				// The store already records a newer close or merge it was never retired
				// for: retired as stored, its time not rolled back. The read still saw
				// the item at its path.
				w := retire(stored, now)
				w.GitHub.SeenAt = got.GitHub.SeenAt
				out.retired = append(out.retired, w)
			case newerState(stored, got):
				// The store records a newer state (a reopen GitHub updated later than
				// this close, or the open version the owner saw at the add,
				// withAddedViews): the answer lagged it, and the item stays as stored.
				out.unread++
			case !worklist.KnownSameGitHubItem(stored, got):
				// A newer close of an item gofer cannot tell is the stored one (a row
				// stored with no identity): nothing it says, its body references
				// included, is copied onto the stored item, which is retired as if gone.
				out.retired = append(out.retired, retire(stored, now))
			default:
				it := stored
				it.GitHub.State = got.GitHub.State
				it.GitHub.StateReason = got.GitHub.StateReason
				it.GitHub.Merged = got.GitHub.Merged
				it.GitHub.Title = got.GitHub.Title
				if got.GitHub.UpdatedAt.After(it.GitHub.UpdatedAt) {
					it.GitHub.UpdatedAt = got.GitHub.UpdatedAt
				}
				if !got.GitHub.UpdatedAt.Before(stored.GitHub.UpdatedAt) {
					it.GitHub.BodyRefs = got.GitHub.BodyRefs // the body as read now
				} else {
					it.GitHub.BodyRefs = nil // an older answer: the stored list stands
				}
				// The read saw the item at its path, whichever fields the write keeps
				// from the stored row (oneWritePerItem decides the path's occupant by it).
				it.GitHub.SeenAt = got.GitHub.SeenAt
				out.retired = append(out.retired, retireRead(it, now))
			}
		}()
	}
	wg.Wait()
	// The reads finish in any order; keep the write-back's order stable.
	byID := func(a, b worklist.WorkItem) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(out.open, byID)
	slices.SortFunc(out.retired, byID)
	slices.SortFunc(out.moved, byID)
	slices.SortFunc(out.seen, byID)
	slices.SortFunc(out.others, byID)
	return out
}

// withOtherReads weighs others (readAdded's reads that found another item at an added
// item's path) against closed, the paths a direct read of the fetch settled to a
// closed item (github.Fetch.Closed) after a search returned it: a read naming the same
// GitHub item there that is newer by the one order (newerState) is a later direct
// read of it. Closed or merged, it replaces the settled close (a merge confirmed
// after the close, which a stale open hit could otherwise undo); open, the item was
// reopened since, and it leaves closed for the hits (reopened), carrying the
// relationships both copies prove, as an open hit of that item, since the search
// that matched it is the evidence it is the owner's work. A read naming an item the
// fetch did not settle there is no such evidence, and changes nothing. Nothing of the
// added item is carried to it (its reason is dropped; ingest reconciles the item by
// its own issue ID). The input map is not changed.
func withOtherReads(closed map[string]worklist.WorkItem, others []worklist.WorkItem) (map[string]worklist.WorkItem, []worklist.WorkItem) {
	out, cloned := closed, false
	var reopened []worklist.WorkItem
	for _, o := range others {
		c, ok := closed[o.ID]
		if !ok || !sameItem(o, c) || !newerState(o, c) || !isClosed(o) && o.GitHub.State != "open" {
			continue
		}
		if !cloned {
			out, cloned = maps.Clone(closed), true
		}
		reasons := slices.DeleteFunc(slices.Clone(o.Signals.Reasons), func(r worklist.Reason) bool { return r == worklist.ReasonAdded })
		for _, r := range c.Signals.Reasons {
			if r != worklist.ReasonAdded && !slices.Contains(reasons, r) {
				reasons = append(reasons, r)
			}
		}
		o.Signals.Reasons = reasons
		if isClosed(o) {
			out[o.ID] = o
			continue
		}
		delete(out, o.ID)
		reopened = append(reopened, o)
	}
	return out, reopened
}

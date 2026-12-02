package agent

import (
	"context"
	"errors"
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

// withMovedReads weighs each open read of an added item at its new path (moved,
// readAdded) against the search hit of that item there, matched by ID and GitHub
// item: the read is current, so it replaces the hit (with the hit's review-request
// membership) unless the hit holds a newer state (overRead: a merge, a strictly
// later time). A lagging closed hit then cannot retire an item GitHub just showed
// open at its new address. A read with no hit there is not written: the stored row
// is retired, as for any added item that answers under another repository.
func withMovedReads(items, moved []worklist.WorkItem) []worklist.WorkItem {
	if len(moved) == 0 {
		return items
	}
	byID := make(map[string]worklist.WorkItem, len(moved))
	for _, r := range moved {
		byID[r.ID] = r
	}
	for i, hit := range items {
		if r, ok := byID[hit.ID]; ok && sameItem(r, hit) && !overRead(hit, r) {
			items[i] = withHitMembership(r, hit)
		}
	}
	return items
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
	// moved holds the open reads of items that answered under another path (a
	// repository renamed) than the stored row, which is retired: a verified open
	// snapshot at the new path, for ingest to weigh against a search hit there
	// (withMovedReads).
	moved []worklist.WorkItem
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
			switch {
			case errors.Is(err, github.ErrItemGone):
				out.retired = append(out.retired, retire(stored, now))
			case err != nil:
				out.unread++
			case got.ID != stored.ID:
				// The item now answers under another repository (renamed, or the issue
				// transferred): the stored row no longer names it.
				out.retired = append(out.retired, retire(stored, now))
				if !isClosed(got) && got.GitHub.State == "open" {
					out.moved = append(out.moved, got)
				}
			case !isClosed(got) && got.GitHub.State == "open":
				out.open = append(out.open, got) // a merge is closed whatever state says
			case !isClosed(got):
				out.unread++ // no state GitHub would retire it for
			case newerState(stored, got) && isClosed(stored):
				// The store already records a newer close or merge it was never retired
				// for: retired as stored, its time not rolled back.
				out.retired = append(out.retired, retire(stored, now))
			case newerState(stored, got):
				// The store records a newer state (a reopen GitHub updated later than
				// this close): the answer lagged it, and the item stays as stored.
				out.unread++
			default:
				it := stored
				it.GitHub.State = got.GitHub.State
				it.GitHub.StateReason = got.GitHub.StateReason
				it.GitHub.Merged = got.GitHub.Merged
				it.GitHub.Title = got.GitHub.Title
				if got.GitHub.UpdatedAt.After(it.GitHub.UpdatedAt) {
					it.GitHub.UpdatedAt = got.GitHub.UpdatedAt
				}
				out.retired = append(out.retired, retire(it, now))
			}
		}()
	}
	wg.Wait()
	// The reads finish in any order; keep the write-back's order stable.
	byID := func(a, b worklist.WorkItem) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(out.open, byID)
	slices.SortFunc(out.retired, byID)
	slices.SortFunc(out.moved, byID)
	return out
}

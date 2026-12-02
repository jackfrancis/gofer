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
			case got.GitHub.State == "open":
				out.open = append(out.open, got)
			case got.GitHub.State != "closed":
				out.unread++ // no state GitHub would retire it for
			case !worklist.KnownSameGitHubItem(stored, got):
				// Another GitHub issue at the path now (a number reused), or one gofer
				// cannot tell is the same (a row stored with no identity): nothing it
				// says, its body references included, is copied onto the stored item,
				// which is retired as if gone.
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
				out.retired = append(out.retired, retireRead(it, now))
			}
		}()
	}
	wg.Wait()
	// The reads finish in any order; keep the write-back's order stable.
	byID := func(a, b worklist.WorkItem) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(out.open, byID)
	slices.SortFunc(out.retired, byID)
	return out
}

package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// runIngestItems is a github-ingest run for a few items (p.Items, or the one
// p.ItemID): the per-item refresh, and the refresh owed after gofer posts to some
// items (ingest.RefreshFollowUpItems). It reads each issue or pull request directly
// from GitHub (github.Client.FetchItem) instead of walking the searches, reconciles
// it with the stored item as a full refresh reconciles a hit, writes it back, and
// continues into enrich, the turn reading and rank for the items still open, alone
// (readTargets), so one click (or one post) re-reads their state, timeline and CI and
// rescores them.
//
// Only an item on the radar is refreshed: a hidden one carries no signals to refresh,
// and a retired one may have left the radar because it no longer involves the user,
// which one read cannot tell, so resurfacing it is left to a full refresh.
//
// What one read can and cannot show decides the rest, in this order:
//   - another GitHub item at the path (a reused number), or a path that redirects
//     to another repository: nothing is written, and the full refresh's searches
//     decide;
//   - older than the stored state (newerState): a stale answer. It closes nothing,
//     and changes nothing about the item; enrich and rank go on;
//   - closed or merged: the item is retired, with the state read (retireItem), a
//     draft another contributor closed included, so its closure is recorded;
//   - another contributor's open draft: retired as a full refresh retires one
//     (retireDrafts), unless the store holds a ready state GitHub updated later, or
//     the owner added it (Add Work), when it is reconciled as an open item;
//   - open: reconciled as a hit of a refresh whose review-request search was partial
//     (none ran), so a stored request is kept and the chained enrich drops it only
//     if the timeline shows it ended (carryPendingRequest), and no team request is
//     attributed to the user (reviewSearch's zero value). A read can never confirm
//     the item stopped involving the user, so this run never retires it for that.
//
// The stored items are read in one bounded selection, without their threads
// (readScoped), as a full refresh reads what it reconciles with, and what the reads
// show is written back in as few store updates as possible (writeRefreshed). Each
// item still stands alone: one whose GitHub read or write-back fails is left as
// stored and not enriched, and the others go on; the run then reports the failures.
// The reads end itemFetchReserve before the run's deadline, so a slow read cannot
// cost the items already read their write-back. A sign-in that GitHub refuses ends
// the run.
// itemFetchReserve is the slice of the run's remaining time an item refresh's GitHub
// reads leave for writing back what they found, as the reads of added items leave
// addedReserve.
const itemFetchReserve = 30 * time.Second

func runIngestItems(ctx context.Context, p Params, vendor Vendor, sink Sink) error {
	log := p.logger()
	scope := p.refreshScope()
	read, err := readScoped(ctx, p, sink, worklist.Selection{Open: true}, scope)
	if err != nil {
		return fmt.Errorf("ingest item: read the stored items: %w", err)
	}
	var targets []worklist.WorkItem
	for _, id := range scope {
		i := slices.IndexFunc(read, func(it worklist.WorkItem) bool { return it.ID == id })
		if i < 0 || read[i].Source != "github" || read[i].GitHub.Repo == "" || read[i].GitHub.Number <= 0 {
			log.Info("ingest item: not a GitHub item on the radar; nothing to refresh", "item", id)
			continue
		}
		targets = append(targets, read[i])
	}
	if len(targets) == 0 {
		return nil
	}
	provider := p.Provider
	if provider == "" {
		provider = "github"
	}
	holder, err := newTokenHolder(ctx, vendor, provider, p.GitHubBaseURL)
	if err != nil {
		return fmt.Errorf("vend credential: %w", err)
	}
	gh := github.NewClient(holder.client(p.Client), p.GitHubBaseURL)
	// The reads stop itemFetchReserve before the run's deadline, so what they found
	// is still written back under the run's own context.
	fctx, cancel := reserveContext(ctx, itemFetchReserve)
	defer cancel()
	login, err := gh.Login(fctx, holder.Token())
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("fetch github item: %w", rerr)
	}
	if err != nil {
		return fmt.Errorf("fetch github item: %w", err)
	}
	var (
		errs []error
		done []refreshed
	)
	for _, stored := range targets {
		if fctx.Err() != nil {
			errs = append(errs, fmt.Errorf("fetch github item %s: %w", stored.ID, fctx.Err()))
			break
		}
		read, err := gh.FetchItem(fctx, holder.Token(), stored.GitHub.Repo, stored.GitHub.Number, login)
		if rerr := holder.Reconnect(); rerr != nil {
			return fmt.Errorf("fetch github item: %w", rerr)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("fetch github item %s: %w", stored.ID, err))
			continue
		}
		done = append(done, refreshItem(p, stored, read))
	}
	failed, werrs := writeRefreshed(ctx, sink, done)
	errs = append(errs, werrs...)
	var (
		open    []string
		carried map[string]bool
	)
	for _, r := range done {
		if !r.open || failed[r.id] {
			continue // retired, left to a full refresh, or not written: nothing to enrich or rank
		}
		open = append(open, r.id)
		for id := range r.carried {
			if carried == nil {
				carried = map[string]bool{}
			}
			carried[id] = true
		}
	}
	if len(open) == 0 {
		return errors.Join(errs...)
	}
	// Go on as a full refresh does, for the items still open alone. Each pass is
	// best-effort.
	p.Items, p.ItemID = open, ""
	if err := runEnrich(ctx, p, vendor, sink, carried, reviewSearch{}); err != nil {
		if isSignInRequired(err) {
			return fmt.Errorf("item enrich: %w", err)
		}
		log.Warn("item enrich failed", "err", err)
	}
	if err := runReadTurns(ctx, p, sink); err != nil {
		log.Warn("item turn reading failed", "err", err)
	}
	if err := runRank(ctx, p, sink); err != nil {
		log.Warn("item rank failed", "err", err)
	}
	log.Info("ingest item: refresh complete", "items", len(open), "failed", len(errs))
	return errors.Join(errs...)
}

// refreshed is what one item's direct read decided (refreshItem): the writes it needs
// (none for a stale answer, or a path left to a full refresh), whether it stays open,
// and the item named in carried if its review request was kept from the store.
type refreshed struct {
	id      string
	writes  []worklist.WorkItem
	open    bool
	carried map[string]bool
}

// refreshItem decides what read shows of the stored item, retirement included, as
// runIngestItems describes. It writes nothing: writeRefreshed does.
func refreshItem(p Params, stored worklist.WorkItem, read github.ItemRead) refreshed {
	log := p.logger().With("item", stored.ID)
	out := refreshed{id: stored.ID}
	fresh := read.Item
	if !strings.EqualFold(fresh.GitHub.Repo, stored.GitHub.Repo) {
		// The path redirects (the repository was renamed or transferred): the item
		// lives under another ID now, which the full refresh's searches find. Nothing
		// is written under the old name.
		log.Info("ingest item: the path redirects to another repository; leaving it to a full refresh")
		return out
	}
	// A one-item write must land on the item it was asked for.
	fresh.ID, fresh.GitHub.Repo = stored.ID, stored.GitHub.Repo
	// One read cannot disprove the involvement a search recorded on a Dependabot
	// pull request (withInvolvement): it stands until the next full refresh.
	fresh.Signals.Reasons = withInvolvement(fresh.Signals.Reasons, stored.Signals.Reasons)
	if !sameItem(stored, fresh) {
		// GitHub serves another item at this path now (a repository recreated or
		// renamed onto it). One read cannot say whether that item is the user's work
		// at all: the direct read labels anything "involved". Only the full refresh's
		// searches can, so this run writes nothing.
		log.Info("ingest item: another GitHub item at this path now; leaving it to a full refresh")
		return out
	}
	// The owner's add weighs here as in a full refresh: the item open at the version
	// Add Work read (withAddedViews), so both entry points judge one observation alike.
	stored = withAddedViews([]worklist.WorkItem{stored})[0]
	existing := []worklist.WorkItem{stored}
	now := time.Now().UTC()
	closed := !strings.EqualFold(fresh.GitHub.State, "open")
	switch {
	case closed && newerState(stored, fresh):
		// The store saw a later state (reopened since, say): this closed answer is
		// stale, and must not take the item off the radar. Nothing is written; enrich
		// reads its timeline and CI afresh.
		log.Info("ingest item: closed answer older than the stored state; keeping the item")
		out.open = true
	case closed:
		out.writes = []worklist.WorkItem{retireItem(fresh, stored, now)}
		log.Info("ingest item: closed on GitHub; retiring it")
	case read.OthersDraft && !stored.IsAdded():
		out.writes = retireDrafts(map[string]worklist.WorkItem{fresh.ID: fresh}, existing, now)
		// Nothing to write only when the store holds a ready state GitHub updated
		// later (readyAfterDraft): the item stays on the radar.
		out.open = len(out.writes) == 0
		log.Info("ingest item: another contributor's draft", "retired", !out.open)
	default:
		// Open, or another contributor's draft the owner added (Add Work), which stays
		// on the radar with its fresh fields, as a full refresh keeps one (retireDrafts
		// skips it). No review search ran: reconcile as after a partial one, which
		// keeps a stored request (carried) for the timeline to confirm.
		kept, pinned := keepNewerState([]worklist.WorkItem{fresh}, existing, nil, nil)
		kept, out.carried = reconcileFetched(kept, existing, false)
		out.writes = settlePins(kept, existing, pinned)
		out.open = true
	}
	return out
}

// writeRefreshed writes back what an item refresh decided, in as few write-backs as
// writeBackChunk allows, since each is one store update that reads the owner's whole
// worklist. An item's writes stay in one write-back, and retirements go first, so one
// frees its Add Work slot before a later write-back counts it, as a full refresh
// orders them. A write-back the agent plane certainly refused (writeRefused: it
// stored nothing) is sent again an item at a time, so one item's refusal is its own
// and the others still land. One whose outcome is unknown (a lost answer, a 5xx) is
// never sent again: it may have landed, and a resend would put back GitHub fields
// older than whatever was written since (an add, a refresh); its items count as
// failed. It returns the items not known written, with the errors.
func writeRefreshed(ctx context.Context, sink Sink, done []refreshed) (failed map[string]bool, errs []error) {
	order := slices.Clone(done)
	slices.SortStableFunc(order, func(a, b refreshed) int {
		return cmp.Compare(retires(a), retires(b))
	})
	var batch []refreshed
	size := 0
	fail := func(rs []refreshed, err error) {
		ids := make([]string, len(rs))
		for i, r := range rs {
			ids[i] = r.id
			failed = markFailed(failed, r.id)
		}
		errs = append(errs, fmt.Errorf("ingest items %s: %w", strings.Join(ids, ", "), err))
	}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		var items []worklist.WorkItem
		for _, r := range batch {
			items = append(items, r.writes...)
		}
		switch err := sink.Ingest(ctx, items); {
		case err == nil:
		case len(batch) > 1 && writeRefused(err):
			for _, r := range batch {
				if err := sink.Ingest(ctx, r.writes); err != nil {
					fail([]refreshed{r}, err)
				}
			}
		default:
			fail(batch, err)
		}
		batch, size = nil, 0
	}
	for _, r := range order {
		if len(r.writes) == 0 {
			continue
		}
		if size > 0 && size+len(r.writes) > writeBackChunk {
			flush()
		}
		batch = append(batch, r)
		size += len(r.writes)
	}
	flush()
	return failed, errs
}

// retires orders a write-back that retires its item (it leaves the radar) before one
// that keeps it: 0 for a retirement, 1 otherwise.
func retires(r refreshed) int {
	if r.open {
		return 1
	}
	return 0
}

func markFailed(failed map[string]bool, id string) map[string]bool {
	if failed == nil {
		failed = map[string]bool{}
	}
	failed[id] = true
	return failed
}

// retireItem returns the write-back retiring stored, which a direct read found closed
// or merged (fresh), no older than the stored state (the caller checks newerState).
// The state read is recorded with it: unlike an absence from the searches, the read
// says what happened, so the thread page's state icon shows it.
func retireItem(fresh, stored worklist.WorkItem, now time.Time) worklist.WorkItem {
	// A closed item awaits no review: nothing pending is carried over.
	items, _ := reconcileFetched([]worklist.WorkItem{fresh}, []worklist.WorkItem{stored}, true)
	return retireRead(items[0], now) // the read's body references stand
}

// readTargets reads the items sel names, a bounded page at a time (readAll), or, for
// an item refresh (p.refreshScope), those items alone (readScoped).
func readTargets(ctx context.Context, p Params, sink Sink, sel worklist.Selection) ([]worklist.WorkItem, error) {
	scope := p.refreshScope()
	if scope == nil {
		return readAll(ctx, p, sink, sel)
	}
	return readScoped(ctx, p, sink, sel, scope)
}

// readScoped reads the items scope names that sel admits, in one bounded selection
// naming them (Selection.IDs), so no item's thread is read: on the radar for an Open
// selection, and for a ranking (Top) the store's own top-N ranking of them
// (worklist.Select: neither awaiting its post-unhide refresh nor waiting on someone
// else, highest baseline score first, ties in first-insertion order, as a full
// refresh ranks), at most Top of them. The order matters even when every item fits:
// ranking stops starting model calls near its deadline, so the items that matter most
// go first.
//
// A web tier too old to know IDs ignores them: it answers a paged read with every
// item, which the filter here narrows, and ranks the whole worklist, where a named
// item could fall past the cutoff. So a ranking asks for as many items as scope names
// and, if any answer is an item scope does not name, ranks the named items here
// instead (rankHere).
func readScoped(ctx context.Context, p Params, sink Sink, sel worklist.Selection, scope []string) ([]worklist.WorkItem, error) {
	if sel.Top <= 0 {
		all, err := readAll(ctx, p, sink, worklist.Selection{Open: sel.Open, IDs: scope})
		if err != nil {
			return nil, err
		}
		return onlyItems(all, scope), nil
	}
	ranked, err := readAll(ctx, p, sink, worklist.Selection{Open: sel.Open, Top: len(scope), IDs: scope})
	if err != nil {
		return nil, err
	}
	if len(onlyItems(slices.Clone(ranked), scope)) < len(ranked) {
		return rankHere(ctx, p, sink, sel, scope)
	}
	return ranked[:min(len(ranked), sel.Top)], nil
}

// rankHere is readScoped's ranking for a web tier that ignored the selection's IDs: a
// paged read, narrowed to scope and ranked as worklist.Select ranks, except that
// equal scores keep the read's ID order, since first-insertion order is the store's.
func rankHere(ctx context.Context, p Params, sink Sink, sel worklist.Selection, scope []string) ([]worklist.WorkItem, error) {
	all, err := readAll(ctx, p, sink, worklist.Selection{Open: sel.Open, IDs: scope})
	if err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(onlyItems(all, scope), func(it worklist.WorkItem) bool {
		_, waiting := it.Waiting()
		return waiting || it.Meta.AwaitingRefresh
	})
	now := time.Now()
	rank := make(map[string]float64, len(out))
	for _, it := range out {
		rank[it.ID] = worklist.BaselineScore(it, now).Rank
	}
	slices.SortStableFunc(out, func(a, b worklist.WorkItem) int { return cmp.Compare(rank[b.ID], rank[a.ID]) })
	return out[:min(len(out), sel.Top)], nil
}

// refreshScope names the items an item refresh covers (p.Items, else the one
// p.ItemID), to which its passes are scoped (readTargets), or nil for the whole
// worklist.
func (p Params) refreshScope() []string {
	if len(p.Items) > 0 {
		return p.Items
	}
	if p.ItemID != "" {
		return []string{p.ItemID}
	}
	return nil
}

package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// runIngestItem is a github-ingest run for one item (p.ItemID): the per-item refresh.
// It reads that issue or pull request directly from GitHub (github.Client.FetchItem)
// instead of walking the searches, reconciles it with the stored item as a full
// refresh reconciles a hit, writes it back, and continues into enrich, the turn
// reading and rank for that item alone (readTargets), so one click re-reads its
// state, timeline and CI and rescores it.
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
//     (retireDrafts), unless the store holds a ready state GitHub updated later;
//   - open: reconciled as a hit of a refresh whose review-request search was partial
//     (none ran), so a stored request is kept and the chained enrich drops it only
//     if the timeline shows it ended (carryPendingRequest), and no team request is
//     attributed to the user (reviewSearch's zero value). A read can never confirm
//     the item stopped involving the user, so this run never retires it for that.
func runIngestItem(ctx context.Context, p Params, vendor Vendor, sink Sink) error {
	log := p.logger().With("item", p.ItemID)
	stored, ok, err := sink.Item(ctx, p.ItemID, "")
	if err != nil {
		return fmt.Errorf("ingest item: read the stored item: %w", err)
	}
	if !ok || stored.Source != "github" || !stored.OnRadar() || stored.GitHub.Repo == "" || stored.GitHub.Number <= 0 {
		log.Info("ingest item: not a GitHub item on the radar; nothing to refresh")
		return nil
	}
	// The write-back keeps the stored thread (worklist.MergeRunItems); the run needs
	// none of it.
	stored.Thread = nil
	provider := p.Provider
	if provider == "" {
		provider = "github"
	}
	holder, err := newTokenHolder(ctx, vendor, provider, p.GitHubBaseURL)
	if err != nil {
		return fmt.Errorf("vend credential: %w", err)
	}
	gh := github.NewClient(holder.client(p.Client), p.GitHubBaseURL)
	login, err := gh.Login(ctx, holder.Token())
	var read github.ItemRead
	if err == nil {
		read, err = gh.FetchItem(ctx, holder.Token(), stored.GitHub.Repo, stored.GitHub.Number, login)
	}
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("fetch github item: %w", rerr)
	}
	if err != nil {
		return fmt.Errorf("fetch github item: %w", err)
	}
	open, carried, err := refreshItem(ctx, p, sink, stored, read)
	if err != nil || !open {
		return err // retired: nothing on the radar left to enrich or rank
	}
	// Go on as a full refresh does, for this item alone. Each pass is best-effort.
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
	log.Info("ingest item: refresh complete")
	return nil
}

// refreshItem writes back what read shows of the stored item, deciding retirement as
// runIngestItem describes, and reports whether the item stays open, with the item
// named in carried if its review request was kept from the store.
func refreshItem(ctx context.Context, p Params, sink Sink, stored worklist.WorkItem, read github.ItemRead) (open bool, carried map[string]bool, err error) {
	log := p.logger().With("item", stored.ID)
	fresh := read.Item
	if !strings.EqualFold(fresh.GitHub.Repo, stored.GitHub.Repo) {
		// The path redirects (the repository was renamed or transferred): the item
		// lives under another ID now, which the full refresh's searches find. Nothing
		// is written under the old name.
		log.Info("ingest item: the path redirects to another repository; leaving it to a full refresh")
		return false, nil, nil
	}
	// A one-item write must land on the item it was asked for.
	fresh.ID, fresh.GitHub.Repo = stored.ID, stored.GitHub.Repo
	if !sameItem(stored, fresh) {
		// GitHub serves another item at this path now (a repository recreated or
		// renamed onto it). One read cannot say whether that item is the user's work
		// at all: the direct read labels anything "involved". Only the full refresh's
		// searches can, so this run writes nothing.
		log.Info("ingest item: another GitHub item at this path now; leaving it to a full refresh")
		return false, nil, nil
	}
	// The owner's add weighs here as in a full refresh: the item open at the version
	// Add Work read (withAddedViews), so both entry points judge one observation alike.
	stored = withAddedViews([]worklist.WorkItem{stored})[0]
	existing := []worklist.WorkItem{stored}
	now := time.Now().UTC()
	var items []worklist.WorkItem
	closed := !strings.EqualFold(fresh.GitHub.State, "open")
	switch {
	case closed && newerState(stored, fresh):
		// The store saw a later state (reopened since, say): this closed answer is
		// stale, and must not take the item off the radar. Nothing is written; enrich
		// reads its timeline and CI afresh.
		log.Info("ingest item: closed answer older than the stored state; keeping the item")
		open = true
	case closed:
		items = []worklist.WorkItem{retireItem(fresh, stored, now)}
		log.Info("ingest item: closed on GitHub; retiring it")
	case read.OthersDraft:
		items = retireDrafts(map[string]worklist.WorkItem{fresh.ID: fresh}, existing, now)
		// Nothing to write only when the store holds a ready state GitHub updated
		// later (readyAfterDraft): the item stays on the radar.
		open = len(items) == 0
		log.Info("ingest item: another contributor's draft", "retired", !open)
	default:
		// No review search ran: reconcile as after a partial one, which keeps a stored
		// request (carried) for the timeline to confirm.
		kept, pinned := keepNewerState([]worklist.WorkItem{fresh}, existing, nil, nil)
		kept, carried = reconcileFetched(kept, existing, false)
		items = settlePins(kept, existing, pinned)
		open = true
	}
	if len(items) > 0 {
		if err := writeBack(ctx, sink, items); err != nil {
			return false, nil, fmt.Errorf("ingest item: %w", err)
		}
	}
	return open, carried, nil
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
// a one-item refresh (p.ItemID), that item alone, when sel admits it: on the radar
// for an Open selection, and for a ranking (Top) neither awaiting its post-unhide
// refresh nor waiting on someone else (worklist.Select). The item comes without its
// thread, as a selection's do.
func readTargets(ctx context.Context, p Params, sink Sink, sel worklist.Selection) ([]worklist.WorkItem, error) {
	if p.ItemID == "" {
		return readAll(ctx, p, sink, sel)
	}
	it, ok, err := sink.Item(ctx, p.ItemID, "")
	if err != nil || !ok {
		return nil, err
	}
	it.Thread = nil
	if sel.Open && !it.OnRadar() {
		return nil, nil
	}
	if sel.Top > 0 {
		if _, waiting := it.Waiting(); waiting || it.Meta.AwaitingRefresh {
			return nil, nil
		}
	}
	return []worklist.WorkItem{it}, nil
}

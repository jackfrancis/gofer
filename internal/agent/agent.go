// Package agent is the agent-runtime WORKLOAD: the work an agent runtime executes on
// gofer's behalf. Its entrypoint Run dispatches on job type (github-ingest,
// github-enrich, llm-rank, github-converse, github-research) and works against small
// seams (Vendor, Sink), so it behaves identically no matter what substrate runs it —
// an agent-runtime backend calls Run behind its Dispatcher (see internal/runtime).
//
// It is deliberately provider-direct: gofer is a credential broker, not a data broker,
// so the workload vends the user's credential and connects to GitHub directly, then
// writes results back through the Sink — it never sees the user's raw token until it
// is vended, and never writes anywhere but gofer.
package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/httpretry"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Runtime job types — the contract between dispatch (the run's TaskRef) and the
// runtime.
const (
	JobIngest   = "github-ingest"
	JobEnrich   = "github-enrich"
	JobRank     = "llm-rank"
	JobConverse = "github-converse"
	JobResearch = "github-research"
)

// Vendor exchanges a run's authorization for the acting user's delegated provider
// credential. In-process it reads the vault; out-of-process it calls gofer's
// credential broker (GET /agent/credential). The runtime never holds a standing secret.
// A Vendor that is also a CredentialVendor lets a run re-vend once when GitHub
// rejects the token (tokenHolder).
type Vendor interface {
	Vend(ctx context.Context, provider string) (accessToken string, err error)
}

// Sink is the runtime's view of gofer's worklist store: read the acting user's
// persisted work, and write results back. In-process it is the store directly;
// out-of-process it is an HTTP client to gofer's agent sink.
//
// Every read is bounded, so a run completes however large the worklist grows: Item
// reads one item with a window of its thread, and Select reads a page of a
// selection without threads (worklist.Selection; readAll pages through it).
//
// A write-back is merged into the item as stored when it lands (see
// worklist.MergeRunItems): Ingest updates what a run derives — GitHub fields,
// signals, scoring — and never the conversation thread, so work the owner did
// while the run was busy survives. Reply is the only way a run adds to a thread,
// and Research writes a research adjustment without the rest of the item.
type Sink interface {
	// Item reads the acting user's item with id and a window of its thread that
	// keeps the turn named by turn (worklist.ThreadWindow); ok is false if it is gone
	// (or is not the acting user's).
	Item(ctx context.Context, id, turn string) (item worklist.WorkItem, ok bool, err error)
	// Select reads one page of the items sel names, without threads, and the cursor
	// of the next page (sel.After), empty on the last. A page may hold fewer items
	// than sel.Limit asks for (worklist.Select).
	Select(ctx context.Context, sel worklist.Selection) (items []worklist.WorkItem, next string, err error)
	Ingest(ctx context.Context, items []worklist.WorkItem) error
	// Reply appends an agent turn to itemID's thread, answering the user turn whose
	// Key is replyTo (see worklist.AppendReply). It is dropped, without error, if
	// that turn is gone or the item is.
	Reply(ctx context.Context, itemID, replyTo string, reply worklist.Message) error
	// Research sets itemID's research adjustment and nothing else (see
	// worklist.ApplyResearch), so a pass that read the item before a refresh never
	// writes back its older GitHub fields. It is dropped, without error, if the item
	// is gone.
	Research(ctx context.Context, itemID string, adj worklist.ResearchAdjustment) error
	// Turns sets items' turn readings and nothing else, in one write (see
	// worklist.ApplyTurns), so a reading the model took a while over never writes back
	// the item it read. A reading is dropped, without error, if its item is gone,
	// hidden, or its last word is no longer the one the reading names.
	Turns(ctx context.Context, turns []worklist.ItemTurn) error
	// Refs sets items' referenced-item details and nothing else, in one write (see
	// worklist.ApplyRefInfo), so a pass's results and the supersessions they call for
	// land together or not at all. An update for an item that is gone, or is now
	// another GitHub item, is dropped without error. ErrRefsTooLarge says the updates
	// do not fit one write, and nothing was written.
	Refs(ctx context.Context, updates []worklist.ItemRefInfo) error
}

// ErrRefsTooLarge is Sink.Refs refusing updates that do not fit one write: none was
// written, and the next pass tries again.
var ErrRefsTooLarge = errors.New("referenced-item details do not fit one write")

// Params configures a single runtime invocation.
type Params struct {
	JobType       string
	Provider      string                     // e.g. "github"
	GitHubBaseURL string                     // GitHub API base; empty uses the public API
	Client        *http.Client               // shared HTTP client
	Ranker        worklist.AxisRanker        // llm-rank ranker; nil uses the stub
	RankLimit     int                        // max items to rank; 0 uses the default
	FocusItems    []string                   // ingest/rank/enrich: spend model calls (turn reading, ranking) only on these items (run parameter focus_items); nil covers the worklist
	ItemID        string                     // target item for a per-item job (github-converse/research), or the one item a github-ingest refreshes (runIngestItems), to which its enrich, turn reading and rank are then scoped (readTargets)
	Items         []string                   // github-ingest: the items it refreshes alone (run parameter items), as ItemID names one; its enrich, turn reading and rank are then scoped to them (readTargets). Takes precedence over ItemID
	Turn          string                     // converse: Key of the user turn to answer; empty answers the latest unanswered one
	Session       string                     // converse: the work session whose turn Turn is (run parameter session, ADR 0015); empty for an item's turn
	Model         string                     // chat-model identifier stamped on agent replies (converse)
	Converser     worklist.Conversationalist // github-converse assistant; required for that job
	Independent   bool                       // converse: answer blind — omit prior thread turns (independent review)
	Attempt       string                     // converse: the attempt this run is (worklist.Message.Attempt); its notices name it, whatever the stored turn says by then
	Researcher    worklist.ResearchRanker    // github-research re-ranker; required for that job
	Drafter       worklist.ReviewDrafter     // converse: drafts a draft-review request's comments; nil answers that drafting is unavailable
	TurnReader    worklist.TurnReader        // reads the user's last word on waiting items; nil leaves the timeline to decide
	Bots          []string                   // logins whose comments are automated (BOT_REVIEWERS): never the last word
	EnrichLimit   int                        // optional cap on items to enrich; 0 enriches every item
	ReadPageSize  int                        // items per worklist page read (readAll); 0 uses the default
	Logger        *slog.Logger               // phase logger; nil uses slog.Default()
}

// logger returns p.Logger, or the process default when unset.
func (p Params) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

const (
	// defaultRankLimit is a SPEND ceiling, not a correctness bound: ranking costs one
	// model call per item, so a very large worklist stops short rather than running up
	// an unbounded bill. Unlike enrich it can afford to — it refines axes the
	// deterministic baseline already computed for every item.
	defaultRankLimit = 200
	rankConcurrency  = 8
	// rankReserve is the slice of the run's remaining time ranking leaves for writing
	// its proposals back.
	rankReserve = 30 * time.Second
	// writeBackChunk bounds how many items one write-back carries. The agent sink caps
	// a request body at 8 MiB and every item carries its whole conversation thread, so
	// a large worklist is written in batches: no single request approaches the limit,
	// and a failure part-way still lands the earlier batches.
	writeBackChunk = 25
	// defaultReadPageSize is how many items one worklist page read asks for. Items
	// are read without their threads, and the server also ends a page by size
	// (worklist.MaxSelectBytes), so a page is far under the response limit.
	defaultReadPageSize = 500
)

// hasBudget reports whether the run has more than reserve left before its deadline; a
// context without a deadline always has budget. Every stage that fans out inside a
// deadline-bounded run consults it, because an expired run persists NOTHING — a
// partial pass that lands always beats a complete one that never returns.
func hasBudget(ctx context.Context, reserve time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) > reserve
}

// readAll reads every item sel names, a bounded page at a time, so no single read
// grows with the worklist: a paged read (p.ReadPageSize items a page) or the top N.
// An item a later page repeats (a top-N ranking can shift between pages) is dropped.
func readAll(ctx context.Context, p Params, sink Sink, sel worklist.Selection) ([]worklist.WorkItem, error) {
	sel.After = ""
	if sel.Top == 0 {
		sel.Limit = p.ReadPageSize
		if sel.Limit <= 0 {
			sel.Limit = defaultReadPageSize
		}
	}
	var all []worklist.WorkItem
	seen := map[string]bool{}
	for {
		page, next, err := sink.Select(ctx, sel)
		if err != nil {
			return nil, err
		}
		for _, it := range page {
			if !seen[it.ID] {
				seen[it.ID] = true
				all = append(all, it)
			}
		}
		if next == "" || (sel.Top > 0 && len(all) >= sel.Top) {
			return all, nil
		}
		if len(page) == 0 || next == sel.After {
			return nil, fmt.Errorf("list worklist: page cursor %q does not advance", next)
		}
		sel.After = next
	}
}

// reserveContext returns a context that ends reserve before ctx's deadline, so work
// started under it cannot eat the time kept for what follows (writing results back,
// ranking). A context without a deadline is returned as is.
func reserveContext(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

// writeBack persists items through the sink in bounded batches (writeBackChunk).
// retiredFirst orders a retirement (0) before every other write (1).
func retiredFirst(it worklist.WorkItem) int {
	if !it.Meta.CompletedAt.IsZero() {
		return 0
	}
	return 1
}

func writeBack(ctx context.Context, sink Sink, items []worklist.WorkItem) error {
	for start := 0; start < len(items); start += writeBackChunk {
		if err := sink.Ingest(ctx, items[start:min(start+writeBackChunk, len(items))]); err != nil {
			return err
		}
	}
	return nil
}

// Run executes the job selected by p.JobType against the given seams. The
// in-process launcher and the standalone runtime both call it, so the runtime
// behaves identically regardless of substrate.
func Run(ctx context.Context, p Params, vendor Vendor, sink Sink) error {
	// The run's own deadline, against which every model call keeps the time to post
	// its result, however much earlier a stage's context ends (llm.callContext).
	ctx = worklist.WithRunDeadline(ctx)
	// Make the runtime's outbound HTTP resilient to transient connectivity blips
	// (flaky cluster DNS, a provider hiccup) with a bounded, conservative retry.
	if p.Client == nil {
		p.Client = &http.Client{Timeout: 30 * time.Second}
	}
	p.Client = httpretry.Wrap(p.Client)

	switch p.JobType {
	case JobIngest:
		return runIngest(ctx, p, vendor, sink)
	case JobEnrich:
		if err := runEnrich(ctx, p, vendor, sink, nil, reviewSearch{}); err != nil {
			return err
		}
		if err := runReadTurns(ctx, p, sink); err != nil {
			p.logger().Warn("turn reading failed", "err", err)
		}
		return nil
	case JobRank:
		return runRank(ctx, p, sink)
	case JobConverse:
		if p.Session != "" {
			return runSession(ctx, p, vendor, sink)
		}
		return runConverse(ctx, p, vendor, sink)
	case JobResearch:
		return runResearch(ctx, p, sink)
	default:
		return fmt.Errorf("agent: unknown job type %q", p.JobType)
	}
}

// runIngest vends the provider credential, fetches the user's work directly from
// GitHub, and writes it to the sink. An empty result is a successful no-op.
func runIngest(ctx context.Context, p Params, vendor Vendor, sink Sink) error {
	if p.refreshScope() != nil {
		return runIngestItems(ctx, p, vendor, sink)
	}
	log := p.logger()
	provider := p.Provider
	if provider == "" {
		provider = "github"
	}
	// The holder re-vends once if GitHub rejects the token (ADR 0007), and turns the
	// broker's "sign-in required" into a ReconnectError.
	holder, err := newTokenHolder(ctx, vendor, provider, p.GitHubBaseURL)
	if err != nil {
		return fmt.Errorf("vend credential: %w", err)
	}
	gh := github.NewClient(holder.client(p.Client), p.GitHubBaseURL)
	fetch, err := gh.FetchWorklistDetail(ctx, holder.Token())
	items, complete := fetch.Items, fetch.Complete
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("fetch github: %w", rerr)
	}
	if err != nil {
		return fmt.Errorf("fetch github: %w", err)
	}
	log.Info("ingest: fetched work items", "count", len(items), "complete", complete)
	// Reconcile with what gofer already persists so a re-ingest (a Refresh, or an
	// empty-worklist backfill) never clobbers per-item state GitHub cannot supply —
	// the conversation thread and its read cursor, and the user/agent metadata
	// overrides. The fresh GitHub fields and base signals come from the fetch; the
	// chained enrich+rank re-derive the score. If the existing items cannot be read,
	// the run fails before it writes anything: proceeding without them would skip
	// retirement and report success (and a web tier without the bounded reads answers
	// 404, which must not pass for an empty worklist).
	// Only IDs, completion and the per-item state above are needed, so the read omits
	// thread bodies (the agent plane keeps the stored thread on every write-back).
	existing, lerr := readAll(ctx, p, sink, worklist.Selection{})
	if lerr != nil {
		return fmt.Errorf("ingest: read existing items: %w", lerr)
	}
	// The owner's add is a GitHub observation: the item open at the version Add Work
	// read (AddedSeen). Every comparison below weighs it as the stored state
	// (withAddedViews), on GitHub's clock.
	existing = withAddedViews(existing)
	// The items the owner added by hand that the searches did not return are read
	// directly: an open one joins the hits, and one GitHub shows closed or gone is
	// retired, partial fetch or not (readAdded). Retirement by absence skips them.
	now := time.Now().UTC()
	added := readAdded(ctx, gh, holder.Token(), fetch.Viewer, fetch.Items, fetch.OthersDrafts, existing, now)
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("read added items: %w", rerr)
	}
	if n := len(added.open) + len(added.retired) + added.unread; n > 0 {
		log.Info("ingest: read added items", "open", len(added.open), "retired", len(added.retired), "unread", added.unread)
	}
	// An added item read at its repository's new path settles the search's
	// observation there (withMovedReads). Every direct read carries
	// GitHubRef.DirectAt with its fields, so whichever stage keeps or replaces a
	// snapshot keeps or replaces its source with it (newerState).
	// A later read of a settled path's item, made reading an added item there, is a
	// copy of that item like the settling read: a newer close replaces it, a reopen
	// joins the hits (withOtherReads).
	var reopened []worklist.WorkItem
	fetch.Closed, reopened = withOtherReads(fetch.Closed, added.others)
	items, drafts := withMovedReads(slices.Concat(items, added.open, reopened), fetch.OthersDrafts, added.moved)
	// A reopened replacement was a search hit (withOtherReads accepts only an item a
	// search returned), so it joins the fetch's observations: the review search's
	// membership (reviewHits) and relocation read the same set.
	if len(reopened) > 0 {
		fetch.Items = slices.Concat(fetch.Items, reopened)
	}
	// A hit older than the stored state does not write its GitHub fields
	// (keepNewerState), only its review-request membership, and it still proves its
	// item open, so retirement counts every hit.
	// A close the store recorded ties with an open hit when GitHub closed and reopened
	// the item in one second, or when the search lags: only a direct read can tell,
	// and what it reads is what is written (resolveTies).
	// Which items the review search itself returned, read before any direct read
	// (resolveTies, confirmReturns) or reconciliation adds a request to an item's
	// reasons: only these are evidence of a fresh request (freshRequests).
	searched := reviewHits(fetch.Items, fetch.OthersDrafts)
	// The opposite tie, a closed hit no newer than a stored open state (the owner's
	// add included, which Add Work read open), is read the same way before it removes
	// open work; a close it cannot confirm leaves the item as stored (held).
	items, settled, held := resolveTies(ctx, gh, holder.Token(), items, existing, now)
	// An observation of an item archived from its ID, while another item holds it, is
	// settled by a direct read of the path, whatever its timestamp says (a lagging
	// search, or a repository moved back that updated nothing): confirmReturns
	// writes what the read says, or nothing.
	rr := confirmReturns(ctx, gh, holder.Token(), items, drafts, existing, fetch.ReviewRequestsComplete, now)
	items, othersDrafts, occupantRetired := rr.items, rr.drafts, rr.retired
	items, pinned := keepNewerState(items, existing, settled, held)
	items, carried := reconcileFetched(items, existing, fetch.ReviewRequestsComplete, fetch.InvolvesComplete)
	// A returned item's request kept from its archive is carried like any other
	// (confirmReturns).
	maps.Copy(carried, rr.carried)
	reviews := reviewSearch{hits: freshRequests(items, carried, searched), complete: fetch.ReviewRequestsComplete} // before retired items join the write
	// A hit that came out of the reconciliation closed or merged (the index lagged the
	// close, or the store's newer snapshot records a merge) is retired, partial fetch
	// or not: the payload is positive evidence (retireClosed).
	items = retireClosed(items, existing, now)
	// settlePins may leave a stale hit out of the write, after the search it showed is
	// recorded in reviews.
	items = settlePins(items, existing, pinned)
	// Retire what left the open set. Only a COMPLETE fetch proves an item is gone: a
	// partial walk (time budget, rate limit, result ceiling) simply may not have
	// reached it, and retiring it then would hide open work.
	// Another contributor's draft is different: the fetch SAW it, so it is retired
	// (and its draft state recorded, even with no stored row) by a partial fetch too,
	// unless the store holds a newer ready state (retireDrafts).
	var missing map[string]bool // retired for being absent from a complete fetch
	if complete {
		// An observation a direct read proved is not at its path (the path redirects)
		// is no evidence the path is in use; the item displaced there is retired by
		// confirmReturns, complete fetch or not.
		// A path a direct read found closed (fetch.Closed) is recorded with that
		// state below (confirmedClosures), not retired as merely missing.
		gone := make(map[string]bool, len(rr.redirected)+len(fetch.Closed))
		maps.Copy(gone, rr.redirected)
		for id := range fetch.Closed {
			gone[id] = true
		}
		retired := retireMissing(withoutIDs(fetch.Items, rr.redirected), withoutIDs(existing, gone), withoutKeys(fetch.OthersDrafts, rr.redirected), now)
		for _, r := range retired {
			if missing == nil {
				missing = make(map[string]bool)
			}
			missing[r.ID] = true
		}
		if len(retired) > 0 {
			log.Info("ingest: retired items no longer open on GitHub", "count", len(retired))
			items = append(items, retired...)
		}
	} else if len(existing) > 0 {
		log.Info("ingest: fetch was partial; not retiring items missing from it")
	}
	// retireMissing above takes the drafts as observed (each proves its path in
	// use); retireDrafts takes them as confirmReturns left them.
	if drafts := retireDrafts(othersDrafts, existing, now); len(drafts) > 0 {
		log.Info("ingest: retired other contributors' drafts", "count", len(drafts))
		items = append(items, drafts...)
	}
	items = append(items, occupantRetired...)
	items = append(items, confirmedClosures(fetch.Closed, existing, now)...)
	items = append(items, added.retired...)
	// Several stages can each produce a write for one item (a contested path's read
	// and an added item's own read, say): one winner per item by the one order,
	// before anything else reads the batch, so write order never decides GitHub state
	// (oneWritePerItem). The sort below only frees add slots first.
	items = oneWritePerItem(items, added.seen)
	// An item now kept under another path than the rows that hold it (its repository
	// renamed) takes its owner state from whichever holds it, and never an older
	// state; a row a rename left holding another item's former address is retired
	// (relocate), which names the retirements it made for each move (moves).
	items, moves := relocate(items, existing, fetch, carried, now)
	// A project author's update (Dependabot's, the cherry-pick robot's) is on the
	// radar for its project, which only the final state
	// of the user's own work says still is one: settled last, once every stage above
	// (tie reads, the store's newer states, drafts, renames) has decided it.
	items = settleProjects(items, existing, fetch, complete, missing, moves, now, log)
	// An empty write-back does not mean there is nothing to enrich: a live item the
	// search found as an older copy is left out when nothing about it changed
	// (settlePins), yet its CI may have moved on the same commit, and a request kept
	// only because the review-request search was partial (carried) still needs the
	// timeline read to confirm it. Every pinned ID is such a live item.
	if len(items) == 0 && len(pinned) == 0 {
		return nil
	}
	if len(items) > 0 {
		// Retirements first: one freeing an added item's slot then lands no later than
		// a reopening claiming one, even when they fall in different chunks.
		slices.SortStableFunc(items, func(a, b worklist.WorkItem) int {
			return cmp.Compare(retiredFirst(a), retiredFirst(b))
		})
		if err := writeBack(ctx, sink, items); err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
	}
	// The backfill continues into enrich (per-item timeline signals), the turn
	// reading (whether the user's last word leaves the next step to someone else),
	// then rank (the model proposal), so one pass yields a fully scored radar. Each
	// is best-effort: a failure leaves the baseline-scored items in place. The
	// separate JobEnrich / JobRank exist for an independent scheduled refresh.
	if err := runEnrich(ctx, p, vendor, sink, carried, reviews); err != nil {
		// The user's access is gone: stop here, and say so, rather than rank and
		// report success. The items already written keep their baseline scores.
		if isSignInRequired(err) {
			return fmt.Errorf("backfill enrich: %w", err)
		}
		log.Warn("backfill enrich failed", "err", err)
	}
	if err := runReadTurns(ctx, p, sink); err != nil {
		log.Warn("backfill turn reading failed", "err", err)
	}
	if err := runRank(ctx, p, sink); err != nil {
		log.Warn("backfill rank failed", "err", err)
	}
	log.Info("ingest: backfill complete", "items", len(items))
	return nil
}

// reconcileFetched carries gofer-owned per-item state that GitHub cannot supply — the
// conversation thread and its read cursor, the hidden flag, and the original
// creation time — from the persisted items onto the
// freshly fetched ones, keyed by ID. Fetched items with no persisted counterpart (new
// work) pass through unchanged. The agent plane also keeps the stored thread, read
// cursor, hidden flag, creation time and, when a write-back carries none, the model
// proposal and research adjustment on every write-back (worklist.MergeRunItems),
// which is what protects a change made after this run read the items; carrying them
// here keeps the run's own view of each item whole.
//
// reviewsComplete reports whether the review-request search was walked whole
// (github.Fetch.ReviewRequestsComplete); see carryPendingRequest. carried names the
// items whose review request was kept from the store although this fetch did not
// show it, so the chained enrich can drop it if the timeline shows it ended.
//
// involvesComplete reports whether the involves: searches were walked whole
// (github.Fetch.InvolvesComplete). Only then does a fetched project author's pull request
// without the involvement the store recorded on it prove that involvement ended;
// otherwise it is kept (withInvolvement), as for any direct read.
func reconcileFetched(fetched, existing []worklist.WorkItem, reviewsComplete, involvesComplete bool) (_ []worklist.WorkItem, carried map[string]bool) {
	carried = make(map[string]bool)
	prior := make(map[string]worklist.WorkItem, len(existing))
	live := make(map[int64]worklist.WorkItem)   // issue ID -> its newest live row
	active := make(map[int64]worklist.WorkItem) // issue ID -> its newest live row not retired
	for _, it := range existing {
		prior[it.ID] = it
		id := it.GitHub.IssueID
		if id == 0 || strings.Contains(it.ID, "@") {
			continue
		}
		if live[id].ID == "" || it.GitHub.UpdatedAt.After(live[id].GitHub.UpdatedAt) {
			live[id] = it
		}
		if it.Meta.CompletedAt.IsZero() && (active[id].ID == "" || it.GitHub.UpdatedAt.After(active[id].GitHub.UpdatedAt)) {
			active[id] = it
		}
	}
	for i := range fetched {
		old, ok := prior[fetched[i].ID]
		if ok && sameItem(old, fetched[i]) && !old.Meta.CompletedAt.IsZero() && fetched[i].GitHub.IssueID != 0 {
			// The row at its ID is this item, retired there when it moved away (a
			// rename and back): the item's current evidence (a pending review request,
			// the last word) is on its active row under the other name, never the
			// retired copy's, whose request ended with its retirement.
			if a, has := active[fetched[i].GitHub.IssueID]; has && a.ID != fetched[i].ID {
				old = a
			}
		}
		if !ok || !sameItem(old, fetched[i]) {
			// No row of this item at its ID: one under another (its former path, a
			// repository renamed) is the same item, and what a refresh carries (a
			// pending review request, the last word) is carried from it, by issue ID,
			// whichever snapshot supplies the title and state. Otherwise new work, or
			// a different GitHub item at a reused ID: nothing of the stored item's
			// carries over (the merge archives it).
			// The item's active row, when it has one, holds its current evidence: a
			// retired copy under a former name (left behind by an earlier move) may
			// sort as recent, a rename leaving updated_at unchanged.
			old, ok = active[fetched[i].GitHub.IssueID]
			if !ok {
				old, ok = live[fetched[i].GitHub.IssueID]
			}
			if !ok || fetched[i].GitHub.IssueID == 0 || old.ID == fetched[i].ID {
				continue
			}
		}
		fetched[i].Thread = old.Thread
		fetched[i].ThreadReadAt = old.ThreadReadAt
		fetched[i].ThreadReadThrough = old.ThreadReadThrough
		// The owner's add as this run read it: the merge keeps the stored one on every
		// write, but a write that retires an added item stands only if it carries the
		// add stored now (worklist.StaleRetirement), so a closed hit's retirement does.
		fetched[i].AddedAt = old.AddedAt
		// The fresh signals are sent even for an item hidden when this run read it: the
		// owner may unhide it before the write lands, and only the plane's merge
		// (worklist.MergeRunItems), inside the store's atomic update, knows whether the
		// item is hidden then and must be stripped. The flag is carried for the run's
		// own view; the merge takes the stored one.
		fetched[i].Meta.HiddenAt = old.Meta.HiddenAt
		// A fetch derives no model proposal or research adjustment, so it sends none:
		// the plane's merge then keeps whatever is stored when this write lands, not
		// the copy read above, which a discussion may have replaced since. The
		// chained enrich and rank read the store again.
		clearModelSignals(&fetched[i].Signals)
		carryTurnSignals(&fetched[i], old)
		if old.Meta.CompletedAt.IsZero() {
			// A retired item's request ended with it; a resurfaced item's request is new.
			if carryPendingRequest(&fetched[i].Signals, old.Signals, reviewsComplete) {
				carried[fetched[i].ID] = true
			}
			if !involvesComplete {
				fetched[i].Signals.Reasons = withInvolvement(fetched[i].Signals.Reasons, old.Signals.Reasons)
			}
		}
		// AwaitingMeSince dates the user's review request (github.Activity). With no
		// request left, shown or kept, the reconciliation confirmed it removed, so a
		// date carried from the store (carryTurnSignals, or a stale hit's stored copy,
		// keepNewerState) goes too: it would otherwise score as a request still waiting
		// on the user until enrich reads the timeline, which it may not manage.
		if !slices.Contains(fetched[i].Signals.Reasons, worklist.ReasonReviewRequested) {
			fetched[i].Signals.AwaitingMeSince = time.Time{}
		}
		// A search hit carries no CI summary, and none is copied from the read above,
		// which may be a projection: the plane's merge keeps the stored one
		// (worklist.KeepCI) until the chained enrich reads the head commit again.
		// CompletedAt is deliberately NOT carried over: the item was just fetched from
		// the open set, so it is open, and a reopened item resurfaces (see Metadata). A
		// hit whose payload says closed is retired after this (retireClosed).
		if !old.CreatedAt.IsZero() {
			fetched[i].CreatedAt = old.CreatedAt
		}
	}
	return fetched, carried
}

// reviewSearch is what a refresh's review-requested:@me search showed: the items it
// returned, and whether it was walked whole, so an item it did not return has no
// request. The zero value is a search that did not run.
type reviewSearch struct {
	hits     map[string]bool
	complete bool
}

// reviewHits names the items this refresh's review-requested search returned, hits
// and other contributors' drafts alike, from the fetch as the searches gave it: only
// that search sets ReasonReviewRequested on a fetched copy. A direct read that names
// the user among the requested reviewers (resolveTies, confirmReturns) is not a hit:
// it says nothing about a team request.
func reviewHits(fetched []worklist.WorkItem, drafts map[string]worklist.WorkItem) map[string]bool {
	hits := make(map[string]bool)
	for _, it := range fetched {
		if slices.Contains(it.Signals.Reasons, worklist.ReasonReviewRequested) {
			hits[it.ID] = true
		}
	}
	for id, d := range drafts {
		if slices.Contains(d.Signals.Reasons, worklist.ReasonReviewRequested) {
			hits[id] = true
		}
	}
	return hits
}

// freshRequests names the items whose request is fresh evidence from this refresh's
// review-requested search: the search returned them (searched, reviewHits), they
// still carry ReasonReviewRequested, and reconcileFetched (or confirmReturns) did not
// carry the request over from the store.
func freshRequests(fetched []worklist.WorkItem, carried, searched map[string]bool) map[string]bool {
	fresh := make(map[string]bool)
	for _, it := range fetched {
		if searched[it.ID] && !carried[it.ID] && slices.Contains(it.Signals.Reasons, worklist.ReasonReviewRequested) {
			fresh[it.ID] = true
		}
	}
	return fresh
}

// retireMissing returns the persisted GitHub items that are absent from a complete
// fetch and not yet marked completed, each stamped with CompletedAt = now. The fetch
// covers every open item that involves the user or awaits their review, so absence
// means the item was merged or closed, or no longer involves them. Retiring rather
// than deleting keeps the thread: resolve drops completed items from the radar, an
// agent can still see them, and a reopened item is fetched again and resurfaces.
//
// fetched is every hit the fetch returned, stale copies (keepNewerState) included: a
// stale copy still proves the item is open. drafts is github.Fetch.OthersDrafts: an
// item absent because the fetch saw it as another contributor's draft is left to
// retireDrafts, which records that state.
func retireMissing(fetched, existing []worklist.WorkItem, drafts map[string]worklist.WorkItem, now time.Time) []worklist.WorkItem {
	open := make(map[string]bool, len(fetched))
	for _, it := range fetched {
		open[it.ID] = true
	}
	var retired []worklist.WorkItem
	for _, it := range existing {
		_, draft := drafts[it.ID]
		// An added item is never retired for being absent: readAdded reads it.
		if it.Source != "github" || open[it.ID] || draft || it.IsAdded() || !it.Meta.CompletedAt.IsZero() {
			continue
		}
		retired = append(retired, retire(it, now))
	}
	return retired
}

// retireDrafts returns the write-backs for the items the fetch saw as another
// contributor's draft (drafts, github.Fetch.OthersDrafts), from a complete fetch or a
// partial one: an observation, unlike an absence, is evidence. A live stored item is
// retired as retireMissing does. Either way the confirmed state is recorded on the
// item, Draft set and GitHub.UpdatedAt advanced to the draft result's, so a later
// refresh that returns an older ready copy cannot reopen it (keepNewerState), while a
// genuinely newer one still does. A draft with no stored row is remembered the same
// way, as a new row already retired: never on the radar, but there to outrank an
// older ready copy on a later refresh. An item already recorded at least that new is
// not written again. A stored ready PR GitHub updated strictly later than the draft
// result stands (readyAfterDraft), but only if it is the same GitHub item: a draft
// of another item at the path is recorded retired, displacing the stored one.
func retireDrafts(drafts map[string]worklist.WorkItem, existing []worklist.WorkItem, now time.Time) []worklist.WorkItem {
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	ids := slices.Sorted(maps.Keys(drafts))
	var out []worklist.WorkItem
	for _, id := range ids {
		d := drafts[id]
		it, ok := stored[id]
		if !ok {
			out = append(out, retireRead(d, now))
			continue
		}
		// The owner asked for an added item by name, another contributor's draft or
		// not; readAdded reads it like any other added item.
		if it.Source != "github" || it.IsAdded() {
			continue
		}
		if !sameItem(it, d) {
			// Another GitHub item at the path (a reused number), not an older copy of
			// the stored one: it is the item there now, recorded retired (never on the
			// radar), and the merge archives the stored item (worklist.MergeRunItems).
			out = append(out, retireRead(d, now))
			continue
		}
		if readyAfterDraft(it, d) {
			continue
		}
		seen := d.GitHub.UpdatedAt
		if it.Meta.CompletedAt.IsZero() {
			it = retire(it, now)
		} else if it.GitHub.Draft && !seen.After(it.GitHub.UpdatedAt) {
			continue // already retired with this draft state, or a newer one
		} else {
			// Retired already (an earlier draft, or closed and since reopened as a
			// draft): only the recorded state changes, CompletedAt stands.
			clearModelSignals(&it.Signals)
			it.GitHub.CI = nil
			it.GitHub.MyReview = nil
			clearRefs(&it.GitHub)
		}
		it.GitHub.Draft = true
		if !seen.Before(it.GitHub.UpdatedAt) {
			// The same item's draft state, read now: its body references are the
			// read's (an empty list included), never the stored copy's.
			it.GitHub.BodyRefs = d.GitHub.BodyRefs
		}
		if seen.After(it.GitHub.UpdatedAt) {
			it.GitHub.UpdatedAt = seen
		}
		out = append(out, it)
	}
	return out
}

// keepNewerState returns the hits of a fetch with the stored GitHub state kept
// wherever it is newer. The searches are separate snapshots, and one can lag another
// or an earlier run, so the stored GitHub state never moves back in time: for a hit
// whose state is older (newerState), the stored GitHub fields stand. That covers a
// ready copy of a draft retireDrafts recorded (it must not reopen it) and an older
// ready copy of a ready item (it must not roll back the timestamp a later draft
// result is judged against).
//
// Which searches matched is current even when the payload is not, so for a live
// item the stale hit is replaced by the stored item carrying the hit's review-request
// membership (withReviewMembership); reconcileFetched then treats it as any hit, so a
// complete review-request search without it clears the request and a match adds it.
// Those IDs are returned in pinned, for settlePins. A stale hit of a retired item
// is dropped: it must not reopen it, and a retired item carries no request. Either
// way the hit still proves its item open, so the caller counts it for
// retireMissing. A hit whose ID is in settled (resolveTies, which replaced it with
// what a direct read showed) is current whatever newerState says; one whose ID is in held (a
// close resolveTies could not confirm over a stored open state) is treated as older
// whatever newerState says. A new slice is returned; fetched is unchanged.
func keepNewerState(fetched, existing []worklist.WorkItem, settled, held map[string]bool) (_ []worklist.WorkItem, pinned map[string]bool) {
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	pinned = map[string]bool{}
	kept := make([]worklist.WorkItem, 0, len(fetched))
	for _, it := range fetched {
		old, ok := stored[it.ID]
		if !ok || old.Source != "github" || settled[it.ID] || !held[it.ID] && !newerState(old, it) {
			kept = append(kept, it)
			continue
		}
		if !old.Meta.CompletedAt.IsZero() {
			continue
		}
		w := withReviewMembership(old, it)
		// This refresh visited the item: one awaiting its refresh (an add, an
		// unhide) is no longer, though the stored state stands.
		w.Meta.AwaitingRefresh = false
		kept = append(kept, w)
		pinned[it.ID] = true
	}
	return kept, pinned
}

// withReviewMembership returns the stored item old with the review-request
// membership of the search hit, which is older than it. The hit carries
// ReasonReviewRequested exactly when the review-request search matched it
// (github.reasonsFor); the other reasons are read from the payload (author,
// assignee), so the newer stored ones stand. The requester is cleared as on a fresh
// hit, for reconcileFetched to carry back while a request is shown. The CI summary
// is dropped as a hit carries none (worklist.KeepCI keeps the stored one).
func withReviewMembership(old, hit worklist.WorkItem) worklist.WorkItem {
	it := old
	it.Signals.Reasons = slices.DeleteFunc(slices.Clone(old.Signals.Reasons), func(r worklist.Reason) bool {
		return r == worklist.ReasonReviewRequested
	})
	if slices.Contains(hit.Signals.Reasons, worklist.ReasonReviewRequested) {
		it.Signals.Reasons = append(it.Signals.Reasons, worklist.ReasonReviewRequested)
	}
	if len(it.Signals.Reasons) == 0 {
		it.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved}
	}
	it.Signals.ReviewRequestedBy = ""
	it.Signals.ReviewRequestedByBot = false
	it.GitHub.CI = nil
	it.GitHub.MyReview = nil
	clearRefs(&it.GitHub)
	return it
}

// settleProjects decides, from the final state of the user's own work, which
// repositories are still projects, and applies that to the project authors' updates
// (worklist.ProjectAuthors: Dependabot's, the cherry-pick robot's) in
// the write-back items (which stores nothing yet):
//
//   - A project is a repository where an item a relationship search returned (one
//     of fetch.Items or fetch.OthersDrafts that fetch.ProjectOnly does not name)
//     qualifies in its final state (open and not another contributor's draft),
//     matched by issue ID or same-path legacy identity: its write here when it has
//     one (open if any write of it is), else its stored live rows (a stale hit or a
//     superseded draft left out of the write), under whatever path they hold it.
//     Repositories are compared by canonical name (fetch.Renamed).
//   - An open update only a project author search returned whose repository is not a
//     project leaves the radar: after a complete fetch it is retired from its stored
//     row, as an item missing from it would be, and after a partial one its write is
//     dropped, leaving it as stored, with the retirements relocate made for that
//     move (moves, by index in items) and no other. A closed or merged update is
//     positive evidence and stays retired with its state; an update the owner added
//     stays, when the stored row is that same GitHub item.
//   - An update a direct read found at a path a stored row holds for another item
//     (a reused path) displaces that row: recorded retired, or after a partial fetch
//     written as observed when it is on the radar under another address, since the
//     read proves where it is, not that the user's involvement ended. The same
//     applies when the direct read confirms the former address was reused.
//   - A project the fetch did not search for updates (fetch.ProjectSearched)
//     has its updates missing from the fetch: a stored update (a pull request)
//     there that a complete fetch retired for its absence (missing) is left as
//     stored, unless the batch observes that item elsewhere or writes an
//     occupant at the row's canonical path.
func settleProjects(items, existing []worklist.WorkItem, fetch github.Fetch, complete bool, missing map[string]bool, moves map[int]string, now time.Time, log *slog.Logger) []worklist.WorkItem {
	if fetch.ProjectSearched == nil {
		return items // a fetch that searched for no updates (a test's)
	}
	// Use the relationship hit's ID as the key for all copies of that item.
	// Only an immutable issue ID can match across a rename. At the same path,
	// apply the same type/creation-time fallback as keepNewerState and retireDrafts.
	byIssue := make(map[int64]string)
	byPath := make(map[string]*worklist.WorkItem)
	record := func(hit *worklist.WorkItem) {
		if fetch.ProjectOnly[hit.ID] {
			return
		}
		byPath[hit.ID] = hit
		if id := hit.GitHub.IssueID; id != 0 {
			byIssue[id] = hit.ID
		}
	}
	for i := range fetch.Items {
		record(&fetch.Items[i])
	}
	for _, d := range fetch.OthersDrafts {
		record(&d)
	}
	relatedID := func(it worklist.WorkItem) (string, bool) {
		if path, ok := byIssue[it.GitHub.IssueID]; ok {
			return path, true
		}
		hit := byPath[it.ID]
		return it.ID, hit != nil && sameItem(it, *hit)
	}
	open := func(it worklist.WorkItem) bool { return it.Meta.CompletedAt.IsZero() && !isClosed(it) }
	// A project is named canonically: a row still under a repository's former name
	// (fetch.Renamed) belongs to the project under its current one.
	canon := func(repo string) string {
		repo = strings.ToLower(repo)
		if c, ok := fetch.Renamed[repo]; ok {
			return strings.ToLower(c)
		}
		return repo
	}
	// Add Work can keep somebody else's draft open, but that exception
	// applies to the draft alone, not to the rest of the repository.
	qualifies := func(it worklist.WorkItem) bool {
		return open(it) && (it.Type != worklist.TypePullRequest || !it.GitHub.Draft ||
			(it.GitHub.Author != "" && strings.EqualFold(it.GitHub.Author, fetch.Viewer)))
	}
	written := make(map[string]bool)
	projects := make(map[string]bool)
	for _, it := range items {
		k, ok := relatedID(it)
		if !ok {
			continue
		}
		written[k] = true
		if qualifies(it) {
			projects[canon(it.GitHub.Repo)] = true
		}
	}
	stored := make(map[string]worklist.WorkItem, len(existing))
	tracked := make(map[int64]bool)
	for _, it := range existing {
		if worklist.IsArchivedID(it.ID) {
			continue
		}
		stored[it.ID] = it
		if !complete && it.GitHub.IssueID != 0 && open(it) {
			tracked[it.GitHub.IssueID] = true
		}
		if k, ok := relatedID(it); ok && !written[k] && qualifies(it) {
			projects[canon(it.GitHub.Repo)] = true
		}
	}
	unsearched := make(map[string]bool)
	for repo := range projects {
		if !fetch.ProjectSearched[repo] {
			unsearched[repo] = true
		}
	}
	// Only a pull request is an update: no project search returns an issue, so an
	// issue's absence is never one of a search that did not run.
	update := func(it worklist.WorkItem) bool {
		if it.Type != worklist.TypePullRequest {
			return false
		}
		_, byAuthor := worklist.ProjectAuthorReason(it.GitHub.Author)
		return byAuthor || slices.ContainsFunc(it.Signals.Reasons, worklist.IsProjectReason)
	}
	// A missing row may still name an observed item (a move) or an observed
	// address (a legacy row or another occupant). Neither an absence nor a
	// move's cleanup is itself evidence of which item holds a path.
	observedID := make(map[int64]bool)
	observedPath := make(map[string]bool)
	reused := make(map[int64]bool)
	for i, it := range items {
		if _, cleanup := moves[i]; cleanup || missing[it.ID] {
			continue
		}
		if complete && len(unsearched) > 0 {
			observedPath[strings.ToLower(it.ID)] = true
			if it.GitHub.IssueID != 0 {
				observedID[it.GitHub.IssueID] = true
			}
		}
		// A direct read that confirms a change of occupant affects both
		// items: the incoming one takes the path, the old one cannot stay.
		if !complete && it.GitHub.AtPath {
			if old, ok := stored[it.ID]; ok && !sameItem(old, it) {
				reused[old.GitHub.IssueID] = true
				reused[it.GitHub.IssueID] = true
			}
		}
	}
	type entry struct {
		w   worklist.WorkItem
		src int // the index in items it comes from
	}
	var kept []entry
	asStored := make(map[string]bool) // the writes a partial fetch leaves as stored
	for i, it := range items {
		repo := canon(it.GitHub.Repo)
		switch {
		case missing[it.ID] && unsearched[repo] && update(it) && !open(it):
			// Protect only PRs neither found elsewhere nor superseded at
			// their canonical address. Path equality never moves owner state.
			if observedID[it.GitHub.IssueID] || observedPath[worklist.GitHubItemID(repo, it.GitHub.Number)] {
				break
			}
			log.Info("ingest: project not searched for updates; keeping its update", "item", it.ID)
			continue
		case fetch.ProjectOnly[it.ID] && open(it) && !it.IsAdded() && !projects[repo]:
			old, ok := stored[it.ID]
			same := ok && sameItem(old, it)
			if same && old.IsAdded() {
				break // the owner's add keeps it while it is open
			}
			switch {
			case !complete && tracked[it.GitHub.IssueID] && reused[it.GitHub.IssueID]:
				// The source or destination changed hands. Keep this known
				// item at its observed path; it cannot stay at the old one.
				kept = append(kept, entry{it, i})
			case ok && !same && it.GitHub.AtPath:
				// A direct read found this update where a stored row holds another item
				// (a reused path): recorded retired, it displaces that row as any write
				// of another item does, and the other item's add is not its own.
				kept = append(kept, entry{retireRead(it, now), i})
			case complete && same && open(old):
				kept = append(kept, entry{retire(old, now), i})
			case !complete:
				// A partial fetch proves nothing gone: no write, and the update stays
				// where it is stored, with every row its move would have retired.
				asStored[it.ID] = true
			}
			// Otherwise nothing stored to retire (new work).
			continue
		}
		kept = append(kept, entry{it, i})
	}
	// Only the retirements relocate made for a move left as stored go with it
	// (moves): any other retirement of the same row, a direct read's, say, stands.
	out := make([]worklist.WorkItem, 0, len(kept))
	for _, e := range kept {
		if dest, ok := moves[e.src]; ok && asStored[dest] {
			continue
		}
		out = append(out, e.w)
	}
	// A stale update (the store's newer state kept it out of the write) of a project
	// that is gone is retired too, as one missing from a complete fetch would be.
	if complete {
		writes := make(map[string]bool, len(out))
		for _, it := range out {
			writes[it.ID] = true
		}
		for _, f := range fetch.Items {
			old, ok := stored[f.ID]
			if !fetch.ProjectOnly[f.ID] || writes[f.ID] || !ok || !sameItem(old, f) || !open(old) || old.IsAdded() || projects[canon(old.GitHub.Repo)] {
				continue
			}
			out = append(out, retire(old, now))
		}
	}
	return out
}

// settlePins leaves out of the write-back each item keepNewerState pinned to the
// stored state that came out of reconcileFetched as stored: the write would change
// nothing. One whose review request was confirmed removed (reconcileFetched clears
// its AwaitingMeSince with it) or newly shown is written.
func settlePins(items, existing []worklist.WorkItem, pinned map[string]bool) []worklist.WorkItem {
	if len(pinned) == 0 {
		return items
	}
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	kept := items[:0]
	for _, it := range items {
		if pinned[it.ID] && !pinChanged(it, stored[it.ID]) {
			continue
		}
		kept = append(kept, it)
	}
	return kept
}

// retireClosed retires each write the reconciliation left closed or merged and not
// yet retired: a search hit whose payload says closed though GitHub's index matched
// it as open, or the stored snapshot keepNewerState kept because it is newer, when
// that records a close or merge it was never retired for. Every rule a hit goes
// through applies first (a newer stored reopen keeps the item open, with the hit's
// review-request membership; a contested path is settled by a direct read; a rename
// moves the owner state), so only the state they leave decides. A copy retired
// already keeps its retirement time. The write carries the owner's add as the run
// read it (reconcileFetched), so an added item is retired too, unless the owner
// added it again since (worklist.StaleRetirement).
func retireClosed(items, existing []worklist.WorkItem, now time.Time) []worklist.WorkItem {
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	for i, it := range items {
		if !isClosed(it) || !it.Meta.CompletedAt.IsZero() {
			continue
		}
		completed := now
		if old, ok := stored[it.ID]; ok && sameItem(old, it) && !old.Meta.CompletedAt.IsZero() {
			completed = old.Meta.CompletedAt
		}
		items[i] = retireRead(it, completed) // its body references are the read's
	}
	return items
}

// pinChanged reports whether a pinned item's review request, retirement or refresh
// flag differs from the stored item old's.
func pinChanged(it, old worklist.WorkItem) bool {
	return !it.Meta.CompletedAt.Equal(old.Meta.CompletedAt) || it.Meta.AwaitingRefresh != old.Meta.AwaitingRefresh ||
		!sameReasons(it.Signals.Reasons, old.Signals.Reasons) ||
		it.Signals.ReviewRequestedBy != old.Signals.ReviewRequestedBy ||
		!it.Signals.AwaitingMeSince.Equal(old.Signals.AwaitingMeSince)
}

// sameReasons reports whether a and b hold the same reasons, in any order.
func sameReasons(a, b []worklist.Reason) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// newerState reports whether a holds a newer GitHub state of an item than b. Only
// copies of the same GitHub item are compared (sameItem): of two different items at
// one ID (a repository recreated or renamed onto the path, its numbers reused),
// neither is newer, so the copy the caller fetched is taken as the item now.
//
// This is the one order every stage applies, to every copy of an item: a search hit,
// a direct read, a stored row (an owner's add read as its own observation,
// withAddedViews), an archive. For the same item, a merge is final (a merged pull
// request never reopens), so a merged copy is newer than any unmerged one, whatever
// the times say. Otherwise the later GitHub update time wins. On a tie (GitHub
// reports timestamps to the second) a direct read this run made (GitHubRef.DirectAt,
// which travels with the snapshot) beats any other copy, since it is current: it
// tells a close the search lagged from a reopen within the second. Between copies of
// one kind, a closed state beats an open one and a draft beats a ready copy: the
// closing, or the conversion, happened in that second, which an open or ready copy
// from the same second may predate. A close and a reopen can share a second too, so
// a full refresh asks GitHub directly before such a tie decides (resolveTies). The
// fetch's own reconciliation is the same order (github.newerState). Equal states are
// not newer, so a refresh of the same version is written as usual.
func newerState(a, b worklist.WorkItem) bool {
	if !sameItem(a, b) {
		return false
	}
	if a.GitHub.Merged != b.GitHub.Merged {
		return a.GitHub.Merged
	}
	if c := a.GitHub.UpdatedAt.Compare(b.GitHub.UpdatedAt); c != 0 {
		return c > 0
	}
	if ad, bd := !a.GitHub.DirectAt.IsZero(), !b.GitHub.DirectAt.IsZero(); ad != bd {
		return ad
	}
	if ac, bc := isClosed(a), isClosed(b); ac != bc {
		return ac
	}
	return a.GitHub.Draft && !b.GitHub.Draft
}

// maxTieReads bounds the direct reads one refresh spends on tied closes
// (resolveTies); any beyond it stay closed until a later refresh.
const maxTieReads = 20

// tieReserve is the slice of the run's remaining time the tie reads (resolveTies)
// leave for the rest of the refresh: its first write, then enrich and rank. The reads
// are optional (an unresolved tie stays closed until a later refresh), so they never
// spend the time that writes every other hit.
const tieReserve = enrichReserve

// resolveTies settles, by a direct read (github.Client.FetchItem), each search hit
// whose state the times cannot decide against the stored copy of the same item. A
// merged hit is final and needs no read; a merged read is final too, whatever its
// time. Every outcome is one write per item: the hit, replaced by what the read
// showed (named in settled, which keepNewerState takes as it is), or the stored state
// (named in held), never a second write beside the hit, so the rest of the
// reconciliation (the owner state, the add, the thread) applies to the one that
// lands. Another contributor's draft is off the radar unless the owner added the item
// by name: then the draft read is open work like any other. Two cases:
//
// A recorded close ties with an open hit: equal update times, so newerState keeps
// the close. GitHub can close and reopen an item within one second, and a search can
// lag a close by less than one, so the tie alone cannot decide, and what the read
// shows is what is written, never the hit (with the hit's review-request membership,
// which only the search knows):
//   - merged: the merge, retired (retireClosed);
//   - open, no older than the recorded close: a genuine reopen, or for another
//     contributor's draft the owner did not add, retired with the draft state read,
//     keeping the retirement time;
//   - closed with a newer state (a later close): that state, retired;
//   - anything else (closed no newer, older than the recorded close, another item,
//     unreadable): the close stands (a stale hit must never undo a real close), and
//     the next refresh asks again.
//
// An unmerged closed hit meets a stored open state it does not postdate: equal
// update times (newerState's tie goes to the close), or, for an item the owner
// added, a close no later than the add, which Add Work made only after reading the
// item open (it records no update time). The close must not remove work GitHub may
// still show open:
//   - merged: the merge stands;
//   - older than the evidence in dispute (an open answer older than the close, or a
//     close older than the add, which contradicts what Add Work read): it settles
//     nothing, and the item stays as stored (held);
//   - closed: the close stands, the read's state written when newer;
//   - open (no older than the hit): the hit lagged a reopen, and the read is written,
//     or for another contributor's draft the owner did not add, retired as
//     retireDrafts retires one;
//   - another GitHub item at the path: the hit is not a copy of it. A stored row
//     positively known to be the hit's item is displaced, retired with its
//     conversation kept; one of unknown identity stays, and the hit is dropped;
//   - unreadable or not reached: held, and the next refresh asks again.
//
// The reads run inside the run's time less tieReserve, at most maxTieReads of them.
// fetched is not changed.
func resolveTies(ctx context.Context, gh *github.Client, token string, fetched, existing []worklist.WorkItem, now time.Time) (items []worklist.WorkItem, settled, held map[string]bool) {
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	var tied []int
	closing := map[int]bool{}
	for i, it := range fetched {
		old, ok := stored[it.ID]
		if !ok || old.Source != "github" || old.GitHub.Merged || !sameItem(old, it) {
			continue
		}
		switch {
		case isClosed(old) && !isClosed(it) && old.GitHub.UpdatedAt.Equal(it.GitHub.UpdatedAt):
			tied = append(tied, i)
		case !isClosed(old) && old.Meta.CompletedAt.IsZero() && isClosed(it) && !it.GitHub.Merged &&
			old.GitHub.UpdatedAt.Equal(it.GitHub.UpdatedAt):
			tied = append(tied, i)
			closing[i] = true
		}
	}
	if len(tied) == 0 {
		return fetched, nil, nil
	}
	items = slices.Clone(fetched)
	settled, held = map[string]bool{}, map[string]bool{}
	for i := range closing {
		held[fetched[i].ID] = true // until a read confirms the close
	}
	if !hasBudget(ctx, tieReserve) {
		return items, settled, held
	}
	tctx, cancel := reserveContext(ctx, tieReserve)
	defer cancel()
	login, err := gh.Login(tctx, token)
	if err != nil {
		return items, settled, held
	}
	drop := map[int]bool{}
	settle := func(i int, w worklist.WorkItem) {
		items[i] = w
		settled[w.ID] = true
		delete(held, w.ID)
	}
	for _, i := range tied[:min(len(tied), maxTieReads)] {
		if tctx.Err() != nil {
			break
		}
		hit := fetched[i]
		old := stored[hit.ID]
		read, err := gh.FetchItem(tctx, token, old.GitHub.Repo, old.GitHub.Number, login)
		if err != nil {
			continue
		}
		if !strings.EqualFold(read.Item.GitHub.Repo, old.GitHub.Repo) {
			continue // the path redirects: the item moved, and its new path is its own
		}
		it := read.Item
		it.ID, it.GitHub.Repo = old.ID, old.GitHub.Repo
		if hit.GitHub.IssueID != 0 && it.GitHub.IssueID != 0 && hit.GitHub.IssueID != it.GitHub.IssueID {
			// Another GitHub item holds the path: the hit is not a copy of it. A stored
			// row positively known to be the hit's item is displaced from the path, and
			// retired (its conversation kept); one of unknown identity stays as stored.
			if closing[i] {
				if old.GitHub.IssueID == hit.GitHub.IssueID {
					settle(i, retire(old, now))
				} else {
					drop[i] = true
					delete(held, hit.ID)
				}
			}
			continue
		}
		if !sameItem(old, it) {
			continue
		}
		it = withHitMembership(it, hit)
		// Another contributor's draft is off the radar, unless the owner added it by
		// name: then the draft read is open work like any other.
		othersDraft := read.OthersDraft && !old.IsAdded()
		// Every case is the one order (newerState): a merge is final; a read older than
		// a copy in dispute (the stored state, the owner's add read as one) settles
		// nothing against it; a same-second read is current and decides.
		if closing[i] {
			switch {
			case it.GitHub.Merged:
				settle(i, it)
			case newerState(old, it):
				// The stored open state (or what the owner saw open at the add) is newer
				// than this answer: it lagged, and the item stays as stored.
			case isClosed(it):
				if newerState(it, hit) {
					settle(i, it)
				} else {
					delete(held, hit.ID) // the hit's close stands
				}
			case newerState(hit, it):
				// An open answer older than the close confirms neither it nor a reopen.
			case othersDraft:
				if d := retireDrafts(map[string]worklist.WorkItem{it.ID: it}, []worklist.WorkItem{old}, now); len(d) == 1 {
					d[0].GitHub.SeenAt = it.GitHub.SeenAt // the read saw it at the path
					settle(i, d[0])
				}
			default:
				settle(i, it)
			}
			continue
		}
		switch {
		case it.GitHub.Merged:
			settle(i, it) // a merge is final, whatever its time
		case newerState(old, it):
		case isClosed(it):
			// Recorded only if the read holds a newer state than the store; retired
			// below (retireClosed), keeping the retirement time.
			if newerState(it, old) {
				settle(i, it)
			}
		case othersDraft:
			// Still retired, as retireDrafts keeps one: the retirement time stands.
			settle(i, retireRead(it, retiredSince(old, now)))
		default:
			settle(i, it)
		}
	}
	if len(drop) > 0 {
		kept := items[:0]
		for i, it := range items {
			if !drop[i] {
				kept = append(kept, it)
			}
		}
		items = kept
	}
	return items, settled, held
}

// withHitMembership returns the direct read it with the review-request membership
// of search hit hit, which only the search knows, and the involvement it records
// (withInvolvement).
func withHitMembership(it, hit worklist.WorkItem) worklist.WorkItem {
	it.Signals.Reasons = withInvolvement(it.Signals.Reasons, hit.Signals.Reasons)
	if slices.Contains(hit.Signals.Reasons, worklist.ReasonReviewRequested) {
		it.Signals.Reasons = slices.DeleteFunc(slices.Clone(it.Signals.Reasons), func(r worklist.Reason) bool { return r == worklist.ReasonInvolved })
		if !slices.Contains(it.Signals.Reasons, worklist.ReasonReviewRequested) {
			it.Signals.Reasons = append(it.Signals.Reasons, worklist.ReasonReviewRequested)
		}
	}
	return it
}

// involvement are the reasons only a search (involves:) or the timeline proves, which
// a direct read never reports.
var involvement = []worklist.Reason{
	worklist.ReasonInvolved, worklist.ReasonCommented, worklist.ReasonMentioned,
	worklist.ReasonTeamMentioned, worklist.ReasonCodeowner,
}

// withInvolvement returns the reasons of a direct read of a project author's pull
// request (worklist.IsProjectReason: Dependabot's, the cherry-pick robot's), read,
// with the involvement an earlier copy of the item recorded (from: a search hit's,
// or the stored item's). A direct read of one starts from its project reason
// (github.readFrom), since it proves no involvement, but it cannot disprove an
// involves: match either: that stands until a relationship search replaces the
// reasons. Any other read is returned as it is (its ReasonInvolved fallback is
// already there). ReasonInvolved is only the residue of what is not known more
// specifically: beside a specific involvement (a comment the timeline proved, say)
// it goes, so one involvement never counts twice. A new slice when anything changes.
func withInvolvement(read, from []worklist.Reason) []worklist.Reason {
	if !slices.ContainsFunc(read, worklist.IsProjectReason) {
		return read
	}
	var add []worklist.Reason
	for _, r := range from {
		if slices.Contains(involvement, r) && !slices.Contains(read, r) && !slices.Contains(add, r) {
			add = append(add, r)
		}
	}
	if len(add) == 0 {
		return read
	}
	// Before the project reason, where a search hit lists it.
	var project []worklist.Reason
	out := slices.DeleteFunc(slices.Clone(read), func(r worklist.Reason) bool {
		if worklist.IsProjectReason(r) {
			project = append(project, r)
			return true
		}
		return false
	})
	out = append(out, add...)
	if slices.ContainsFunc(out, specificInvolvement) {
		out = slices.DeleteFunc(out, func(r worklist.Reason) bool { return r == worklist.ReasonInvolved })
	}
	return append(out, project...)
}

// specificInvolvement reports an involvement reason more specific than
// ReasonInvolved, which it replaces.
func specificInvolvement(r worklist.Reason) bool {
	return r != worklist.ReasonInvolved && slices.Contains(involvement, r)
}

// retiredSince is the retirement time a write retiring stored item old keeps: the
// one it records, or now for a copy never retired (a close stored as open work by an
// earlier version), so the write never restores a zero CompletedAt.
func retiredSince(old worklist.WorkItem, now time.Time) time.Time {
	if !old.Meta.CompletedAt.IsZero() {
		return old.Meta.CompletedAt
	}
	return now
}

// relocate settles what a move left behind (a repository renamed, an item seen at
// another path than the rows the store holds for it), given the write batch, the
// stored items (read without threads) and the fetch:
//   - each item the fetch observed (a hit, another contributor's draft, a confirmed
//     close) whose GitHub issue ID a stored row under another ID records is written
//     with Relocate: the merge (worklist.MergeRunItems) moves the item's owner state
//     to it from whichever stored row holds it, chosen inside the store's
//     transaction, where threads and archives are visible (not from this threadless
//     read, and whatever write-back chunk archived the row).
//   - the move never rolls the state back: when such a row records a newer state of
//     the item than the observation (newerState: a confirmed merge, then an older
//     open hit under the new name; a direct read keeps a same-second tie), the write is that row's snapshot at the new path,
//     with what the payload proves (labels, author, assignee) and its radar
//     eligibility (closed, or another contributor's draft, retires it) from that same
//     snapshot, as a confirmed return is written (returning); a review request it
//     carries over is named in carried.
//   - a stored row, not yet retired, under a repository's former name, whose
//     canonical path the batch writes for another GitHub item, is retired: that
//     address now names the other item, partial fetch or not.
//   - a stored live row of an observed item under another ID (its former address)
//     is retired too, partial fetch or not, whether or not it holds a conversation
//     to move: the fetch saw the item at its path, and one GitHub item is one row.
//     A row the batch already writes (retired, or replaced by another item) is left
//     to that write.
//
// It returns the items and, for each retirement it appended (by its index in the
// items), the ID of the write it was made for: the observed item's at its path, or
// the other item's at a former name's canonical path. A later stage that drops that
// write drops those retirements with it, and nothing else (settleProjects).
func relocate(items, existing []worklist.WorkItem, fetch github.Fetch, carried map[string]bool, now time.Time) ([]worklist.WorkItem, map[int]string) {
	made := make(map[int]string)
	observed := make(map[string]bool, len(fetch.Items)+len(fetch.OthersDrafts)+len(fetch.Closed))
	for _, it := range fetch.Items {
		observed[it.ID] = true
	}
	for id := range fetch.OthersDrafts {
		observed[id] = true
	}
	for id := range fetch.Closed {
		observed[id] = true
	}
	byIssue := make(map[int64][]worklist.WorkItem)
	for _, it := range existing {
		if it.GitHub.IssueID != 0 {
			byIssue[it.GitHub.IssueID] = append(byIssue[it.GitHub.IssueID], it)
		}
	}
	wanted := addedIssues(existing)
	writes := make(map[string][]worklist.WorkItem, len(items))
	for _, it := range items {
		writes[it.ID] = append(writes[it.ID], it)
	}
	for i, it := range items {
		if it.GitHub.IssueID == 0 || !observed[it.ID] {
			continue
		}
		var newest worklist.WorkItem
		others := false
		for _, r := range byIssue[it.GitHub.IssueID] {
			if r.ID == it.ID {
				continue
			}
			if !others || newerState(r, newest) {
				newest = r
			}
			others = true
		}
		if !others {
			continue
		}
		// The one order (newerState): a write whose state is a direct read (Direct, which
		// travels with the snapshot, never AtPath, which proves only which item holds
		// the path) keeps a same-second tie.
		if newerState(newest, it) {
			w, why := returning(it, newest, it, false, wanted[it.GitHub.IssueID], fetch.Viewer, fetch.ReviewRequestsComplete, now)
			w.GitHub.Repo, w.GitHub.URL, w.GitHub.AtPath = it.GitHub.Repo, it.GitHub.URL, it.GitHub.AtPath
			if why.carried {
				carried[it.ID] = true
			}
			items[i] = w
		}
		items[i].GitHub.Relocate = true
	}
	observedAt := make(map[int64]string) // issue ID -> the path the fetch saw it at
	for _, it := range items {
		if it.GitHub.IssueID != 0 && observed[it.ID] {
			observedAt[it.GitHub.IssueID] = it.ID
		}
	}
	for _, r := range existing {
		at, ok := observedAt[r.GitHub.IssueID]
		if !ok || r.GitHub.IssueID == 0 || at == r.ID || !r.Meta.CompletedAt.IsZero() || strings.Contains(r.ID, "@") || len(writes[r.ID]) > 0 {
			continue
		}
		items = append(items, retire(r, now))
		made[len(items)-1] = at
		writes[r.ID] = append(writes[r.ID], items[len(items)-1])
	}
	for _, r := range existing {
		canon, ok := fetch.Renamed[strings.ToLower(r.GitHub.Repo)]
		if !ok || !r.Meta.CompletedAt.IsZero() || strings.Contains(r.ID, "@") {
			continue
		}
		path := "github:" + canon + "#" + strconv.Itoa(r.GitHub.Number)
		displaced := false
		for _, w := range writes[path] {
			displaced = displaced || !sameItem(w, r)
		}
		if !displaced {
			continue
		}
		retiredAlready := false
		for _, w := range writes[r.ID] {
			retiredAlready = retiredAlready || (sameItem(w, r) && !w.Meta.CompletedAt.IsZero())
		}
		if !retiredAlready {
			items = append(items, retire(r, now))
			made[len(items)-1] = path
		}
	}
	return items, made
}

// confirmedClosures is the write for each close a direct read confirmed at a
// contested path (github.Fetch.Closed): the item retired with the state and time the
// read showed, over a stored copy of the same item unless that records a newer state
// (newerState), and stored retired when the path held no row or another item (which
// the merge archives), so a later, older open hit cannot put it back. A stored copy
// that already records a close at least as new, but was never retired (stored as
// open work by an earlier version), is retired as stored.
func confirmedClosures(closed map[string]worklist.WorkItem, existing []worklist.WorkItem, now time.Time) []worklist.WorkItem {
	if len(closed) == 0 {
		return nil
	}
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	var out []worklist.WorkItem
	for _, c := range closed {
		// Read directly at its path just now: the proof a write about an item
		// archived from this ID needs (MergeRunItems), so a confirmed return that is
		// closed is recorded, displacing the other item held there.
		c.GitHub.AtPath = true
		cur, ok := stored[c.ID]
		switch {
		case !ok || !sameItem(cur, c):
			// The item's owner state (its add, its thread) may be on a row under another
			// path (a rename): reconciled by issue ID as a hit is, so the retirement
			// carries the add the merge checks (StaleRetirement) when it moves there.
			fresh, _ := reconcileFetched([]worklist.WorkItem{c}, existing, true, true)
			out = append(out, retireRead(fresh[0], now))
		case newerState(c, cur):
			out = append(out, retireItem(c, cur, retiredSince(cur, now)))
		case cur.Meta.CompletedAt.IsZero() && isClosed(cur):
			w := retire(cur, now)
			w.GitHub.SeenAt = c.GitHub.SeenAt // the read saw it at the path
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b worklist.WorkItem) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// returnsResult is what confirmReturns settled: the hits and drafts to go on with,
// the current items to retire, and, by ID: observations a direct read proved are not
// at their path (redirected: it redirects to another repository, so they are no
// evidence the path is in use, retireMissing); and returned items whose review
// request was kept from their archive (carried, for enrich to drop if the timeline
// shows it ended). Whether a request is fresh evidence is decided by the review
// search alone (reviewHits).
type returnsResult struct {
	items      []worklist.WorkItem
	drafts     map[string]worklist.WorkItem
	retired    []worklist.WorkItem
	redirected map[string]bool
	carried    map[string]bool
}

// confirmReturns settles each observation, a search hit (fetched) or another
// contributor's draft (drafts), of an item archived from its ID while another GitHub
// item holds that ID (worklist.FindArchive). Neither a later update time (activity
// proves nothing about the path) nor an unchanged one (a repository moved back onto
// its path updates none of its items) says which item is at the path now; a direct
// read of the path does. The read is matched by GitHub's issue ID to the history of
// the item it names, and the usual state rules then apply (newerState: a merge is
// final, and an older answer never rolls a recorded state back):
//   - the read names the archived item (the observation's): the observation is
//     replaced by that item (returning), marked GitHubRef.AtPath (write-only) so the
//     merge brings it back with its owner state;
//   - the read names the current item (the observation lagged): the observation is
//     dropped, and a newer closed or draft state the read shows for the current item
//     is recorded, even if it is retired already (returned in retired, to write);
//   - the read comes from another repository: the path redirects, so the item moved
//     and nothing is restored under the old name; the observation is dropped and
//     named in redirected, and the item stored at that path, displaced, is retired
//     (proven gone, whether or not the fetch was complete);
//   - the read names another item, cannot be made, or is past the reads' budget
//     (tieReserve, maxTieReads): the observation is dropped, and the next refresh
//     asks again. The merge accepts no archived item's return without AtPath anyway.
//
// reviewsComplete is github.Fetch.ReviewRequestsComplete (see returning). Neither
// input is changed.
func confirmReturns(ctx context.Context, gh *github.Client, token string, fetched []worklist.WorkItem, drafts map[string]worklist.WorkItem, existing []worklist.WorkItem, reviewsComplete bool, now time.Time) returnsResult {
	stored := make(map[string]worklist.WorkItem, len(existing))
	for _, it := range existing {
		stored[it.ID] = it
	}
	// Every observation of another GitHub item than the one stored at its path is
	// settled by a read of the path, the first conflict there included, not only an
	// item archived from it: a lagging search names an item no longer there. An
	// observation recording no issue ID (from before GitHub's ID was read) cannot be
	// matched by a read, so only an archived one is contested (and dropped).
	contested := func(obs worklist.WorkItem) bool {
		cur, ok := stored[obs.ID]
		if !ok || sameItem(cur, obs) {
			return false
		}
		_, archived := worklist.FindArchive(existing, obs)
		return archived || obs.GitHub.IssueID != 0
	}
	type candidate struct {
		obs   worklist.WorkItem
		index int // in fetched; -1 for a draft
	}
	var candidates []candidate
	for i, hit := range fetched {
		if contested(hit) {
			candidates = append(candidates, candidate{hit, i})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(drafts)) {
		if d := drafts[id]; contested(d) {
			candidates = append(candidates, candidate{d, -1})
		}
	}
	res := returnsResult{items: fetched, drafts: drafts}
	if len(candidates) == 0 {
		return res
	}
	wanted := addedIssues(existing)
	// Each candidate is settled here: replaced by what the read says, or dropped.
	settled := make(map[int]worklist.WorkItem) // fetched index -> its replacement
	dropped := make(map[int]bool)              // fetched indices dropped
	res.drafts = maps.Clone(drafts)
	res.redirected, res.carried = map[string]bool{}, map[string]bool{}
	var returned []worklist.WorkItem // drafts confirmed by a read, written as items
	var login string
	rctx, cancel := reserveContext(ctx, tieReserve)
	defer cancel()
	if hasBudget(ctx, tieReserve) {
		login, _ = gh.Login(rctx, token)
	}
	for n, c := range candidates {
		if c.index < 0 {
			delete(res.drafts, c.obs.ID)
		}
		replaced, ok := worklist.WorkItem{}, false
		if login != "" && n < maxTieReads && rctx.Err() == nil && c.obs.GitHub.IssueID != 0 {
			read, err := gh.FetchItem(rctx, token, c.obs.GitHub.Repo, c.obs.GitHub.Number, login)
			switch {
			case err != nil:
			case !strings.EqualFold(read.Item.GitHub.Repo, c.obs.GitHub.Repo):
				if !res.redirected[c.obs.ID] {
					res.redirected[c.obs.ID] = true
					// Retired whether or not it shows: a hidden row too, which keeps
					// its hidden flag (the store's, MergeRunItems), so it can never be
					// unhidden at the address it left.
					if cur, ok := stored[c.obs.ID]; ok && cur.Meta.CompletedAt.IsZero() {
						res.retired = append(res.retired, retire(cur, now))
					}
				}
			default:
				it := read.Item
				it.ID, it.GitHub.Repo = c.obs.ID, c.obs.GitHub.Repo
				cur := stored[c.obs.ID]
				arch, _ := worklist.FindArchive(existing, c.obs)
				switch {
				case it.GitHub.IssueID == c.obs.GitHub.IssueID && worklist.KnownSameGitHubItem(arch, it):
					var why requestEvidence
					replaced, why = returning(it, arch, c.obs, read.OthersDraft, wanted[it.GitHub.IssueID], login, reviewsComplete, now)
					ok = true
					if why.carried {
						res.carried[c.obs.ID] = true
					}
				case worklist.KnownSameGitHubItem(cur, it):
					if r, rok := occupantState(it, cur, read.OthersDraft, now); rok {
						res.retired = append(res.retired, r)
					}
				case it.GitHub.IssueID != 0 && it.GitHub.IssueID == c.obs.GitHub.IssueID:
					// The observed item is at the path now, displacing the stored one
					// (archived by the merge): written as the read shows it, with the
					// search's membership kept apart (returning, with no archive). The read
					// proves which item holds the path, not its newest state: a newer one
					// the observation records (a merge the read lags) is written instead.
					replaced, _ = returning(it, worklist.WorkItem{}, c.obs, read.OthersDraft, wanted[it.GitHub.IssueID], login, reviewsComplete, now)
					ok = true
				}
			}
		}
		switch {
		case !ok && c.index >= 0:
			dropped[c.index] = true
		case !ok:
		case c.index >= 0:
			settled[c.index] = replaced
		default:
			returned = append(returned, replaced)
		}
	}
	items := make([]worklist.WorkItem, 0, len(fetched)+len(returned))
	for i, hit := range fetched {
		switch {
		case dropped[i]:
		case settled[i].ID != "":
			items = append(items, settled[i])
		default:
			items = append(items, hit)
		}
	}
	res.items = append(items, returned...)
	return res
}

// requestEvidence says where a returned item's review request came from: the review
// search returned it (searched), or it was kept from the archive after a partial
// review search (carried). One the pull named is neither.
type requestEvidence struct {
	searched, carried bool
}

// returning is the write bringing archived item arch back to its path, marked AtPath.
// Its GitHub state, and what its payload proves of the user's relationship (author,
// assignee), come from one snapshot, the newest of it (a direct read, or a hit for
// relocate), the search's observation obs and the archive by the one order
// (newerState: a merge is final, so an open answer older than a merge never reopens
// it; otherwise the later time, a direct read keeping a same-second tie). Whether it
// is retired is decided from the version written: closed, merged, or another
// contributor's draft (its author is not login; from the read, read's own verdict,
// othersDraft), unless the owner added the item by name (wanted), which makes a
// draft open work like any other. Its review request is decided apart, from
// current evidence: the search's membership on obs, or the pull's requested
// reviewers when the read is the winning snapshot (an older read's list is as stale
// as the rest of it); the archive's request is kept only after a partial review
// search (reviewsComplete false), carried as a refresh carries any
// (carryPendingRequest), requester and team confirmation with it. Without a request,
// its requester, team confirmation and waiting time go.
func returning(it, arch, obs worklist.WorkItem, othersDraft, wanted bool, login string, reviewsComplete bool, now time.Time) (worklist.WorkItem, requestEvidence) {
	readNamed := slices.Contains(it.Signals.Reasons, worklist.ReasonReviewRequested)
	completed := now
	othersDraft = othersDraft && !wanted
	snap, replaced, fromArch := it, false, false
	if newerState(obs, snap) {
		snap, replaced = obs, true
	}
	if newerState(arch, snap) {
		snap, replaced, fromArch = arch, true, true
	}
	if replaced {
		// Another snapshot's state stands. Every archived row is marked retired
		// (worklist.MergeRunItems), so only its closed or draft state retires it here,
		// and the row's run-owned leftovers (scoring, model signals, CI) are not
		// written back.
		id, seen := it.ID, it.GitHub.SeenAt
		it = snap
		it.ID = id
		it.GitHub.SeenAt = seen // the read still saw this item at the path
		readNamed = false
		othersDraft = !wanted && it.Type == worklist.TypePullRequest && it.GitHub.Draft && !strings.EqualFold(it.GitHub.Author, login)
		if fromArch && !arch.Meta.CompletedAt.IsZero() {
			completed = arch.Meta.CompletedAt
		}
		it.Meta = worklist.Metadata{Origin: worklist.OriginAgent}
		clearModelSignals(&it.Signals)
		it.GitHub.CI, it.GitHub.MyReview = nil, nil
	}
	why := requestEvidence{searched: slices.Contains(obs.Signals.Reasons, worklist.ReasonReviewRequested)}
	why.carried = !why.searched && !readNamed && !reviewsComplete && slices.Contains(arch.Signals.Reasons, worklist.ReasonReviewRequested)
	requested := why.searched || readNamed || why.carried
	reasons := slices.DeleteFunc(slices.Clone(it.Signals.Reasons), func(r worklist.Reason) bool {
		return r == worklist.ReasonReviewRequested || r == worklist.ReasonInvolved
	})
	switch {
	case requested:
		reasons = append(reasons, worklist.ReasonReviewRequested)
		// The archive's requester and team confirmation stand while a request does,
		// whatever supports it: enrich keeps a confirmation only while each request it
		// covers is still outstanding, and the timeline replaces the requester.
		if slices.Contains(arch.Signals.Reasons, worklist.ReasonReviewRequested) {
			if it.Signals.ReviewRequestedBy == "" {
				it.Signals.ReviewRequestedBy, it.Signals.ReviewRequestedByBot = arch.Signals.ReviewRequestedBy, arch.Signals.ReviewRequestedByBot
			}
			if it.Signals.TeamConfirmed == nil {
				it.Signals.TeamConfirmed = arch.Signals.TeamConfirmed
			}
		}
	default:
		it.Signals.ReviewRequestedBy, it.Signals.ReviewRequestedByBot = "", false
		it.Signals.TeamConfirmed = nil
		it.Signals.AwaitingMeSince = time.Time{}
	}
	if len(reasons) == 0 {
		reasons = []worklist.Reason{worklist.ReasonInvolved}
	}
	// A project author's pull request's read proves no involvement; the observation's
	// search may have (withInvolvement).
	it.Signals.Reasons = withInvolvement(reasons, obs.Signals.Reasons)
	it.GitHub.AtPath = true
	if isClosed(it) || othersDraft {
		return retireRead(it, completed), why
	}
	return it, why
}

// occupantState is the write recording what a direct read found of cur, the item at
// the path now, when that is a closed, merged or draft state newer than the stored
// one: cur retired with it (retireItem, retireDrafts), keeping the time it was first
// retired if it was. ok is false for anything else (open, or not newer), which the
// refresh's own hits decide.
func occupantState(it, cur worklist.WorkItem, othersDraft bool, now time.Time) (worklist.WorkItem, bool) {
	if newerState(cur, it) || !newerState(it, cur) {
		return worklist.WorkItem{}, false
	}
	completed := now
	if !cur.Meta.CompletedAt.IsZero() {
		completed = cur.Meta.CompletedAt
	}
	switch {
	case isClosed(it):
		return retireItem(it, cur, completed), true
	case othersDraft:
		if d := retireDrafts(map[string]worklist.WorkItem{it.ID: it}, []worklist.WorkItem{cur}, completed); len(d) == 1 {
			return d[0], true
		}
	}
	return worklist.WorkItem{}, false
}

// withoutIDs returns items without those whose ID is in ids (a new slice when any is).
func withoutIDs(items []worklist.WorkItem, ids map[string]bool) []worklist.WorkItem {
	if len(ids) == 0 {
		return items
	}
	return slices.DeleteFunc(slices.Clone(items), func(it worklist.WorkItem) bool { return ids[it.ID] })
}

// withoutKeys returns m without the keys in ids (a copy when any is).
func withoutKeys(m map[string]worklist.WorkItem, ids map[string]bool) map[string]worklist.WorkItem {
	if len(ids) == 0 {
		return m
	}
	out := maps.Clone(m)
	for id := range ids {
		delete(out, id)
	}
	return out
}

// oneWritePerItem keeps one write per ID. A path says where an item is, not which
// item is there, so the occupant is decided first, from the reads: when any write
// at the ID records a direct read of the path naming its item (GitHubRef.SeenAt,
// whichever snapshot supplies the write's state), the item the latest one names
// holds the path, and writes of any other item there are dropped (a displaced item's
// retirement included: the merge archives the stored row when the occupant is
// written, its conversation with it). Only then are versions compared, within that
// item: the newer state wins (newerState: a merge is final, then the later time, a
// direct read keeping a tie), and of equal states the later in the batch, as the
// store would apply them. With no direct read at the ID, writes of different items
// keep that batch order (the merge archives the stored one). The kept writes stay in
// batch order. seen holds reads that named an item at its path but write nothing
// (their state is older than the store's): they count as evidence of the occupant
// like any write's SeenAt, so the latest read decides even when it changes no state.
func oneWritePerItem(items, seen []worklist.WorkItem) []worklist.WorkItem {
	occupant := make(map[string]worklist.WorkItem, len(items))
	for _, it := range slices.Concat(items, seen) {
		if it.GitHub.SeenAt.IsZero() {
			continue
		}
		if o, ok := occupant[it.ID]; !ok || it.GitHub.SeenAt.After(o.GitHub.SeenAt) {
			occupant[it.ID] = it
		}
	}
	best := make(map[string]int, len(items))
	for i, it := range items {
		if o, ok := occupant[it.ID]; ok && !sameItem(it, o) {
			continue // another item holds the path
		}
		if j, ok := best[it.ID]; !ok || !newerState(items[j], it) {
			best[it.ID] = i
		}
	}
	if len(best) == len(items) {
		return items
	}
	out := make([]worklist.WorkItem, 0, len(best))
	for i, it := range items {
		if j, ok := best[it.ID]; ok && j == i {
			out = append(out, it)
		}
	}
	return out
}

// addedIssues names the GitHub issue IDs of the items the owner added by hand and
// still tracks (an open, live row with AddedAt): their drafts are open work, and the
// draft exclusion applies only to items the owner did not add. Matched by immutable
// issue ID, so an added row never lends its add to another item at its path.
func addedIssues(existing []worklist.WorkItem) map[int64]bool {
	out := map[int64]bool{}
	for _, it := range existing {
		if it.IsAdded() && it.Meta.CompletedAt.IsZero() && it.GitHub.IssueID != 0 && !worklist.IsArchivedID(it.ID) {
			out[it.GitHub.IssueID] = true
		}
	}
	return out
}

// withAddedViews returns existing with each open added item's stored GitHub state
// read as the owner's add: Add Work read the item open at GitHub version AddedSeen
// (worklist.AddItem), a direct observation on GitHub's clock. Where that is newer
// than the stored state, the item is weighed as open at AddedSeen, so a close dated
// before what the owner saw open never retires it, and one dated after does. A
// merged copy is final and left alone; so is an add recorded before AddedSeen was
// (zero). The view is what a write from the stored copy carries, a true GitHub
// observation. The input is not changed.
func withAddedViews(existing []worklist.WorkItem) []worklist.WorkItem {
	var out []worklist.WorkItem
	for i, it := range existing {
		if !it.IsAdded() || !it.Meta.CompletedAt.IsZero() || it.GitHub.Merged || !it.AddedSeen.After(it.GitHub.UpdatedAt) {
			continue
		}
		if out == nil {
			out = slices.Clone(existing)
		}
		out[i].GitHub.UpdatedAt = it.AddedSeen
		out[i].GitHub.State = "open"
	}
	if out == nil {
		return existing
	}
	return out
}

// sameItem reports whether a and b, stored under one ID, are copies of the same
// GitHub item (worklist.SameGitHubItem).
func sameItem(a, b worklist.WorkItem) bool { return worklist.SameGitHubItem(a, b) }

// isClosed reports whether it records a closed (or merged) GitHub state.
func isClosed(it worklist.WorkItem) bool {
	return it.GitHub.Merged || strings.EqualFold(it.GitHub.State, "closed")
}

// readyAfterDraft reports that the store holds the item the fetch saw as another
// contributor's draft d as a ready pull request GitHub updated strictly later than
// d: the search index lagged the item, so d is stale and must neither retire it nor
// record a draft state on it (retireDrafts). The item is left as stored until a
// fresh read decides. On a tie the draft wins.
func readyAfterDraft(it, d worklist.WorkItem) bool {
	return !it.GitHub.Draft && it.GitHub.UpdatedAt.After(d.GitHub.UpdatedAt)
}

// retire stamps a stored item completed for write-back.
func retire(it worklist.WorkItem, now time.Time) worklist.WorkItem {
	it.Meta.CompletedAt = now
	// Retiring derives no model signals, and reads no CI; leave both to the store
	// (see reconcileFetched and worklist.KeepCI).
	clearModelSignals(&it.Signals)
	it.GitHub.CI = nil
	it.GitHub.MyReview = nil
	clearRefs(&it.GitHub)
	return it
}

// retireRead is retire for an item this run read from GitHub (a closed or draft
// hit, a direct read), whose body references were parsed from that read: they are
// kept (an empty list included, which removes the stored ones), since the body may
// have changed since the store's copy. A retirement inferred from absence reads no
// body, so it uses retire, which sends none and lets the merge keep the stored list.
func retireRead(it worklist.WorkItem, now time.Time) worklist.WorkItem {
	body := it.GitHub.BodyRefs
	it = retire(it, now)
	it.GitHub.BodyRefs = body
	return it
}

// carryPendingRequest keeps what a refresh cannot re-establish about a review the
// user was asked for. GitHub's search says a review is requested but not by whom;
// only enrich's timeline read names the requester. Without this a refresh would blank
// the requester, the bot flag would read "human", and a stored proposal the bot
// policy had set aside (Signals.CurrentProposal) would apply again until enrich ran.
// So whenever the fetch shows a request, the stored requester is kept (whether the
// store learned it with the request or from an earlier timeline read); enrich
// replaces it whenever it reads the whole timeline.
//
// Only a complete review-request search confirms that a request was removed: when
// that search was partial (reviewsComplete false), an item may arrive through
// involves: alone, so a request the store recorded is kept, and carryPendingRequest
// reports that it inferred it. The caller skips retired items, whose request ended
// with them.
func carryPendingRequest(fetched *worklist.Signals, stored worklist.Signals, reviewsComplete bool) (inferred bool) {
	if !slices.Contains(fetched.Reasons, worklist.ReasonReviewRequested) {
		if reviewsComplete || !slices.Contains(stored.Reasons, worklist.ReasonReviewRequested) {
			return false // no request is shown, and none may be inferred
		}
		fetched.Reasons = append(slices.Clone(fetched.Reasons), worklist.ReasonReviewRequested)
		inferred = true
	}
	if fetched.ReviewRequestedBy == "" && stored.ReviewRequestedBy != "" {
		fetched.ReviewRequestedBy = stored.ReviewRequestedBy
		fetched.ReviewRequestedByBot = stored.ReviewRequestedByBot
	}
	// So is an earlier search's confirmation that a team request names the user:
	// enrich honours it only after a partial search, and only while the same team
	// requests are outstanding (github.ActivityOptions.Confirmed).
	if fetched.TeamConfirmed == nil {
		fetched.TeamConfirmed = stored.TeamConfirmed
	}
	return inferred
}

// clearRefs drops an item's references (GitHubRef.BodyRefs, CommentRefs, RefInfo)
// from a write-back that did not derive them: one that carries none keeps the stored
// ones (worklist.KeepReferences), so a pass never restores the copy it read. Only a
// fresh search hit carries BodyRefs, and only enrich the other two.
func clearRefs(g *worklist.GitHubRef) {
	g.BodyRefs, g.CommentRefs, g.RefInfo = nil, nil, nil
}

// clearModelSignals drops the model proposal, research adjustment and turn reading
// from a write-back that did not derive them. A write-back that carries none leaves
// the stored values in place (worklist.MergeRunItems), so a pass never restores the
// copy it read over a newer one written meanwhile.
func clearModelSignals(s *worklist.Signals) {
	s.Proposed = nil
	s.Research = nil
	s.Turn = nil
}

// carryTurnSignals keeps what a refresh cannot re-derive about whose turn it is. The
// stored last word always carries over: it holds the head first seen with it
// (LastWord.Head), which the chained enrich compares with the head now to tell
// whether the author pushed since, and which a push (it updates the item) must not
// erase. The waiting timestamps carry over only for an item GitHub has not updated
// since: its timeline is unchanged, so the item keeps its place on the radar
// (worklist.WorkItem.Waiting) until enrich reads the timeline again. An item GitHub
// updated (a comment, a push, a review request) is not shown as waiting until then.
func carryTurnSignals(fetched *worklist.WorkItem, stored worklist.WorkItem) {
	fetched.Signals.LastWord = stored.Signals.LastWord
	if fetched.GitHub.UpdatedAt.IsZero() || !fetched.GitHub.UpdatedAt.Equal(stored.GitHub.UpdatedAt) {
		return
	}
	fetched.Signals.AwaitingMeSince = stored.Signals.AwaitingMeSince
	fetched.Signals.AwaitingOthersSince = stored.Signals.AwaitingOthersSince
}

// onlyItems keeps the items whose ID ids names, in their order.
func onlyItems(items []worklist.WorkItem, ids []string) []worklist.WorkItem {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := items[:0]
	for _, it := range items {
		if want[it.ID] {
			out = append(out, it)
		}
	}
	return out
}

// runRank reads the user's persisted work, asks the AxisRanker to propose the
// four axes per item (bounded concurrency), and writes back the items that
// received a proposal. gofer blends the proposal into Rank at read time. With the
// stub ranker this is a no-op over ordering; a real model is swapped in behind the
// AxisRanker seam. Per-item ranking is best-effort.
func runRank(ctx context.Context, p Params, sink Sink) error {
	log := p.logger()
	ranker := p.Ranker
	stub := ranker == nil
	if ranker == nil {
		ranker = worklist.NewStubRanker()
	}
	limit := p.RankLimit
	if limit <= 0 {
		limit = defaultRankLimit
	}
	// Spend the model budget on the open items the cheap, deterministic scorer already
	// rates highest rather than on an arbitrary slice: the agent plane selects them
	// (worklist.Select), so the read is the top N, not the worklist. Retired items are
	// off the radar; a model proposal for one is wasted spend. enrich has just run, so
	// those baselines are computed from complete signals. The baseline ignores the
	// item's model signals (worklist.BaselineScore): the previous proposal is what this
	// pass replaces, and it may rest on a classification since changed (e.g. a
	// requester removed from BOT_REVIEWERS), so neither it nor an old research
	// adjustment may keep the item out of the pass.
	items, err := readTargets(ctx, p, sink, worklist.Selection{Open: true, Top: limit})
	if err != nil {
		return fmt.Errorf("list worklist: %w", err)
	}
	// The selection leaves out items waiting on someone else (WorkItem.Waiting) before
	// its cutoff: they are listed apart from the ranking, so their slots go to items
	// that are the user's turn.
	if p.FocusItems != nil {
		// A refresh owed to a change on a few items (gofer posted to them) ranks only
		// those, among the same selection, so it spends no model call on the rest:
		// their inputs did not change. The rest keep their stored proposals.
		items = onlyItems(items, p.FocusItems)
	}
	log.Info("rank: proposing axes", "items", len(items), "stub", stub, "named", p.FocusItems != nil)

	var (
		mu      sync.Mutex
		changed []worklist.WorkItem
		wg      sync.WaitGroup
		sem     = make(chan struct{}, rankConcurrency)
		skipped int
	)
	for i := range items {
		if !hasBudget(ctx, rankReserve) {
			skipped = len(items) - i
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			prop, err := ranker.Propose(ctx, items[i])
			if err != nil {
				return // best-effort: leave the item unchanged
			}
			// Record the classification the ranker saw, so the proposal is dropped if
			// it changes (worklist.Signals.CurrentProposal).
			prop.ReviewRequestedByBot = items[i].Signals.ReviewRequestedByBot
			items[i].Signals.Proposed = &prop
			// Rank derives only the proposal; the stored research adjustment and turn
			// reading stay.
			items[i].Signals.Research = nil
			items[i].Signals.Turn = nil
			// Nor does it read CI: the summary it read may have been replaced by an
			// enrich that landed while the model worked (worklist.KeepCI keeps the
			// stored one).
			items[i].GitHub.CI = nil
			items[i].GitHub.MyReview = nil
			clearRefs(&items[i].GitHub)
			mu.Lock()
			changed = append(changed, items[i])
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	log.Info("rank: applied proposals", "changed", len(changed), "skipped_out_of_time", skipped)
	if len(changed) == 0 {
		return nil
	}
	if err := writeBack(ctx, sink, changed); err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	return nil
}

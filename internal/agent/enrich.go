package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

const (
	enrichConcurrency = 8
	// enrichReserve is the slice of the run's remaining time enrich leaves for the rest
	// of the backfill: writing its results back, then ranking them.
	enrichReserve = 60 * time.Second
)

// runEnrich reads the user's persisted work and augments each item with per-item
// timeline signals (AwaitingMeSince, AwaitingOthersSince and the user's last word,
// participants, inbound refs, other reviewers, review-requested-by), and each pull
// request with a summary of its head commit's CI (GitHubRef.CI) and whether the
// user's latest review covers that head (GitHubRef.MyReview), fetched directly
// from GitHub with the vended credential.
// It writes back only the items it changed, so a read-time rescore reflects the
// fresher signals. Per-item enrichment is best-effort and bounded in concurrency
// so the fan-out does not blow the run deadline.
//
// It deliberately covers EVERY item. Enrich feeds the deterministic baseline score,
// so an item it skips is scored from missing signals and can never rise — a cap here
// would decide the ranking instead of the ranking deciding the cap. The fan-out is
// cheap (one timeline read per item, and a few CI reads per pull request: a small
// share of the hourly core budget even for a large worklist); it is bounded by
// concurrency and by the run clock instead of by an arbitrary count. Params.EnrichLimit still caps it when a caller wants that.
//
// The read pages through the open items without their threads (readAll), so it
// stays bounded however large the worklist grows without dropping any item.
//
// carried (optional) names the items whose review request the refresh that chains
// into this pass kept although its search did not show it (see carryPendingRequest):
// for those, a timeline that shows the user's request ended removes the request
// (Activity.RequestEnded: no personal or team request still outstanding, since the
// user may be on any requested team). A request the search itself showed is never
// removed here: the timeline cannot tell whether a team request includes the user.
//
// reviews is what this refresh's review-requested:@me search showed (the zero value
// for a standalone enrich, which ran none). Only a fresh hit is new evidence that a
// team request names the user (github.ActivityOptions.ReviewRequested); a request
// carried over is none. What an earlier search confirmed (Signals.TeamConfirmed)
// stands, on a fresh hit too, unless this one was walked whole without returning
// the item.
func runEnrich(ctx context.Context, p Params, vendor Vendor, sink Sink, carried map[string]bool, reviews reviewSearch) error {
	provider := p.Provider
	if provider == "" {
		provider = "github"
	}
	holder, err := newTokenHolder(ctx, vendor, provider, p.GitHubBaseURL)
	if err != nil {
		return fmt.Errorf("vend credential: %w", err)
	}
	token := holder.Token()
	gh := github.NewClient(holder.client(p.Client), p.GitHubBaseURL)
	login, err := gh.Login(ctx, token)
	if err != nil {
		if rerr := holder.Reconnect(); rerr != nil {
			return fmt.Errorf("github login: %w", rerr)
		}
		return fmt.Errorf("github login: %w", err)
	}
	items, err := readTargets(ctx, p, sink, worklist.Selection{Open: true})
	if err != nil {
		return fmt.Errorf("list worklist: %w", err)
	}
	if p.EnrichLimit > 0 && len(items) > p.EnrichLimit {
		items = items[:p.EnrichLimit]
	}
	p.logger().Info("enrich: augmenting work items", "items", len(items))

	// Two passes, timeline first: the timeline feeds the score, the CI summary and
	// the review button are display-only, so slow or failing reads for them must
	// never cost an item its ranking signals. The display pass spends only the time
	// the timeline pass left, and the timeline pass makes no request for the button:
	// it keeps what the timeline showed of the user's review (evidence), and the
	// display pass reads the head for CI (display). Once both have run, every item's
	// review mark is resolved from what they read (resolveReviewMark), preferring the
	// display pass's head, so a mark is judged against the head the CI was, and a
	// skipped or failed display read still leaves no mark contradicting a review and
	// head this refresh already read.
	// changed marks an item either pass changed; ciChanged one whose CI the CI pass
	// read and found changed. Only those carry CI in the write-back: any other
	// carries the summary this run read, which an overlapping enrich may have
	// replaced since, so it sends none and worklist.KeepCI keeps the stored one.
	// reviewChanged marks the same for the user's review mark (GitHubRef.MyReview),
	// kept by worklist.KeepReviewMark.
	changed := make([]bool, len(items))
	ciChanged := make([]bool, len(items))
	reviewChanged := make([]bool, len(items))
	evidence := make([]github.ReviewEvidence, len(items))
	display := make([]displayRead, len(items))
	// ciRead records the commit of the CI summary each item had as read, sent with a
	// CI write so the merge can tell another run stored CI for another head meanwhile
	// (worklist.SettleCI).
	// Its contest revision goes with it, so a contest recorded since is not cleared
	// by a run that never saw it.
	// Its base branch goes with it too, so a retarget seen by another run is a
	// conflict like a push.
	ciRead := make([]string, len(items))
	ciReadRev := make([]uint64, len(items))
	ciReadBase := make([]string, len(items))
	// commentRefs holds the references each item's comments make, as its timeline
	// read found them (nil when it was not read): only those are written back, and
	// a timeline read in part is marked so the merge keeps the stored ones too.
	commentRefs := make([]*worklist.RefList, len(items))
	for i := range items {
		if c := items[i].GitHub.CI; c != nil {
			ciRead[i], ciReadRev[i], ciReadBase[i] = c.SHA, c.ContestRev, c.Base
		}
	}
	open := func(it worklist.WorkItem) bool {
		// Retired items (closed, merged, no longer involving the user) are off the radar:
		// spending a call on each would grow with every item ever seen. Hidden items
		// carry no signals to enrich, and their CI is the last one read (the selection
		// leaves both out already).
		return it.Source == "github" && it.OnRadar()
	}
	skipped := fanOut(ctx, items, open, func(i int) {
		// The timeline can take several page reads; they must finish inside the
		// reserve-adjusted deadline too, not just start before it, or one slow item
		// holds the batch past the time kept for writing every result back.
		actx, cancel := reserveContext(ctx, enrichReserve)
		opts := github.ActivityOptions{Author: items[i].GitHub.Author, Bots: p.Bots,
			// This refresh's review-requested:@me search returned the item: a team
			// request may be ours. A carried request is no such evidence.
			ReviewRequested: reviews.hits[items[i].ID],
			PullRequest:     items[i].Type == worklist.TypePullRequest,
			Prior:           items[i].Signals.LastWord}
		if reviews.hits[items[i].ID] || !reviews.complete {
			// No complete search says the request is gone: what an earlier one confirmed
			// stands while those team requests are outstanding, and a fresh hit does not
			// replace it with a vaguer confirmation of every team asked.
			opts.Confirmed = items[i].Signals.TeamConfirmed
		}
		if slices.Contains(items[i].Signals.Reasons, worklist.ReasonAuthor) {
			opts.Author = login // an item stored before its author was recorded
		}
		act, err := gh.ItemActivityFor(actx, token, items[i].GitHub.Repo, items[i].GitHub.Number, login, opts)
		cancel()
		// best-effort: an unreadable timeline leaves the item's signals unchanged
		if err == nil {
			evidence[i] = act.MyReview
			commentRefs[i] = &worklist.RefList{Refs: act.References, Partial: !act.TimelineComplete}
			if applyActivity(&items[i].Signals, act, carried[items[i].ID]) {
				changed[i] = true
			}
		}
	})
	// A worker that found the user's access gone stops the pass: its results are
	// partial, and the run should say why rather than write them.
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("enrich: %w", rerr)
	}
	ciSkipped := fanOut(ctx, items, func(it worklist.WorkItem) bool {
		return open(it) && it.Type == worklist.TypePullRequest
	}, func(i int) {
		ci, d := readDisplay(ctx, gh, token, login, items[i].GitHub, evidence[i])
		display[i] = d
		if ci == nil {
			return // best-effort: the stored summary stands
		}
		// A projected read holds a cut summary, so an equal fresh one may still differ
		// from what is stored: write it whenever the read was cut.
		if items[i].CIProjected() || !ci.Equal(items[i].GitHub.CI) {
			items[i].SetCI(ci)
			changed[i], ciChanged[i] = true, true
		}
	})
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("enrich: %w", rerr)
	}
	for i := range items {
		// A submitted review cannot be withdrawn, so only a newer reading replaces
		// the stored mark; none read leaves it standing.
		if mark := resolveReviewMark(items[i].GitHub.MyReview, evidence[i], display[i]); mark != nil && !mark.Equal(items[i].GitHub.MyReview) {
			items[i].GitHub.MyReview = mark
			changed[i], reviewChanged[i] = true, true
		}
		// The newest review either read saw submitted settles a draft's receipt
		// (worklist.SettleSubmittedReceipts), whether or not a head was read for the
		// button. Sent only when newer than the stored one; the merge keeps the
		// larger, so the copy read never lowers it.
		if id := max(evidence[i].ID, display[i].ID); id > items[i].GitHub.SubmittedReview {
			items[i].GitHub.SubmittedReview = id
			changed[i] = true
		}
	}
	refsChanged := make([]bool, len(items))
	for i := range items {
		if l := commentRefs[i]; l != nil && !sameRefs(l, items[i].GitHub.CommentRefs) {
			changed[i], refsChanged[i] = true, true
		}
	}
	// The referenced items not on the radar are read last, display-only like CI, with
	// whatever time the passes above left.
	// References are judged owner-wide even when this pass enriches only a few items
	// (an item refresh): which referenced items are on the radar, and every other
	// item's copy of what this pass reads, which it settles too (others), though
	// only the targets' references are looked up.
	// If that radar cannot be read, within the time kept for writing back, the stage
	// is left to a later pass: a result recorded on these items alone would leave
	// every other parent's copy unsettled.
	all, allRefs, judge := items, commentRefs, true
	if p.refreshScope() != nil {
		rctx, cancel := reserveContext(ctx, enrichReserve)
		radar, err := readAll(rctx, p, sink, worklist.Selection{Open: true})
		cancel()
		if err != nil {
			p.logger().Warn("enrich: could not read the radar for references; leaving them to a later pass", "err", err)
			judge = false
		}
		all, allRefs = withRadar(items, commentRefs, radar)
	}
	var (
		fresh      map[string]refRead
		refSkipped int
		resolver   *worklist.RefResolver
	)
	upd := make([][]worklist.RefSummary, len(all))
	if judge {
		fresh, refSkipped = readRefInfo(ctx, gh, token, all, allRefs, len(items))
		for i := range all {
			upd[i] = refInfoUpdate(all[i], allRefs[i], fresh)
		}
		// Details another item's later check contradicts are superseded.
		resolver = settleRefInfo(all, allRefs, upd)
	}
	// The referenced items' details go in writes of their own, after the rest
	// (refBatches, below), each issue's whole in one, so a partial write can never
	// leave one item holding a result while another still shows the details it
	// contradicts.
	refWrites := refBatches(all, upd, resolver)
	if rerr := holder.Reconnect(); rerr != nil {
		return fmt.Errorf("enrich: %w", rerr)
	}
	var out []worklist.WorkItem
	for i := range items {
		if changed[i] {
			// Enrich derives no model signals; leave them to the store.
			clearModelSignals(&items[i].Signals)
			// Nor the body's references (the refresh's), and it sends the comments'
			// references and the referenced items' details only as it read them: the
			// copies it read may have been replaced since (worklist.KeepReferences).
			items[i].GitHub.BodyRefs = nil
			if refsChanged[i] {
				items[i].GitHub.CommentRefs = commentRefs[i]
			} else {
				items[i].GitHub.CommentRefs = nil
			}
			items[i].GitHub.RefInfo = nil // written alone, below
			if !ciChanged[i] {
				items[i].GitHub.CI = nil
			}
			if !reviewChanged[i] {
				items[i].GitHub.MyReview = nil
			}
			if ciChanged[i] {
				items[i].GitHub.CIRead, items[i].GitHub.CIReadRev, items[i].GitHub.CIReadBase = &ciRead[i], ciReadRev[i], ciReadBase[i]
			}
			out = append(out, items[i])
		}
	}
	p.logger().Info("enrich: updated work items", "changed", len(out),
		"skipped_out_of_time", skipped, "ci_skipped_out_of_time", ciSkipped, "refs_skipped", refSkipped)
	if len(out) > 0 {
		if err := writeBack(ctx, sink, out); err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
	}
	// After the items' own write, which may carry new comment references the details
	// must not be pruned against. An issue whose details do not fit one write alone
	// is left to a later pass; every other write still lands.
	for _, w := range refWrites {
		if err := sink.Refs(ctx, w); errors.Is(err, ErrRefsTooLarge) {
			p.logger().Warn("enrich: one issue's referenced-item details do not fit one write; leaving them to a later pass", "items", len(w))
		} else if err != nil {
			return fmt.Errorf("enrich: write referenced-item details: %w", err)
		}
	}
	return nil
}

// fanOut runs work(i) for every item want accepts, enrichConcurrency at a time, and
// returns how many accepted items it did not start because the run clock reached
// the time kept for writing the results back and ranking them. Each work call
// writes only items[i] (and its own index elsewhere), so calls never share state.
func fanOut(ctx context.Context, items []worklist.WorkItem, want func(worklist.WorkItem) bool, work func(i int)) (skipped int) {
	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, enrichConcurrency)
	)
	for i := range items {
		if !want(items[i]) {
			continue
		}
		// Yield to the run clock: stop starting new lookups once what remains must be
		// kept for writing these results back and ranking them.
		if !hasBudget(ctx, enrichReserve) {
			for _, it := range items[i:] {
				if want(it) {
					skipped++
				}
			}
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			work(i)
		}(i)
	}
	wg.Wait()
	return skipped
}

// applyActivity sets the timeline-derived signals from act and reports whether any
// changed. carried says the refresh chained into this pass kept the item's review
// request although its search did not show it (see runEnrich).
func applyActivity(s *worklist.Signals, act github.Activity, carried bool) bool {
	// A union membership query cannot say whether the user actually spoke, so the
	// timeline settles it: an item carrying only the generic "involved" reason is
	// upgraded to "commented" once participation is proven.
	reasons, reasonChanged := s.Reasons, false
	if carried && act.RequestEnded && slices.Contains(reasons, worklist.ReasonReviewRequested) {
		// The refresh kept a request its partial search did not show; the whole
		// timeline shows it withdrawn or fulfilled. It goes first, so the upgrade
		// below judges what is left (a project author's pull request the user reviewed is
		// theirs by that review).
		reasons = slices.DeleteFunc(slices.Clone(reasons), func(r worklist.Reason) bool { return r == worklist.ReasonReviewRequested })
		reasonChanged = true
	}
	if act.Commented {
		if upgraded, ok := upgradeInvolved(reasons); ok {
			reasons, reasonChanged = upgraded, true
		}
	}
	// Only a whole timeline says who requested the review; a partial one leaves
	// what the store knows in place rather than reading as "nobody".
	requester, confirmed := act.RequestedByLogin, act.TeamConfirmed
	if !act.TimelineComplete {
		requester, confirmed = s.ReviewRequestedBy, s.TeamConfirmed
	}
	if !reasonChanged &&
		act.Participants == s.Participants && act.InboundRefs == s.InboundRefs &&
		act.OtherReviewers == s.OtherReviewers && requester == s.ReviewRequestedBy &&
		act.AwaitingMeSince.Equal(s.AwaitingMeSince) && act.AwaitingOthersSince.Equal(s.AwaitingOthersSince) &&
		reflect.DeepEqual(act.LastWord, s.LastWord) && reflect.DeepEqual(confirmed, s.TeamConfirmed) {
		return false
	}
	s.Reasons = reasons
	s.Participants = act.Participants
	s.InboundRefs = act.InboundRefs
	s.OtherReviewers = act.OtherReviewers
	s.ReviewRequestedBy = requester
	s.TeamConfirmed = confirmed
	s.AwaitingMeSince = act.AwaitingMeSince
	s.AwaitingOthersSince = act.AwaitingOthersSince
	// A turn reading of a replaced last word no longer applies (CurrentTurnReading),
	// and the reading pass that follows enrich reads the new one.
	s.LastWord = act.LastWord
	return true
}

// displayRead is what the display pass read of a pull request for its review
// button: the head (from the CI read), and, when the timeline was cut short, the
// user's latest review from the review list, read before that head.
type displayRead struct {
	Head string // the head the CI read observed; "" when not read
	// ReviewRead says the review list was read (the timeline was cut short), and
	// Commit/At/ID/Known are its answer as LatestReview gives it (ID: the newest
	// review it saw submitted, for draft receipts).
	ReviewRead bool
	Commit     string
	At         time.Time
	ID         int64
	Known      bool
}

// readDisplay reads what a pull request shows beside its ranking, inside the
// reserve-adjusted deadline as the timeline read is: the CI on its head commit, and
// what the review button needs (displayRead), with no request when the timeline
// already showed the user's latest review. ci is nil when the CI could not be read,
// and the stored summary then stands: a failed read is not "no CI".
//
// The review is always read before the head, so a review the user submits between
// the two reads can only make the button say stale until the next refresh, never
// call a review current that a push already superseded. The review list, read only
// when the timeline was cut short, is optional: it gets its own shorter deadline
// (reviewLookupBudget), so a stalled list never costs the CI read its time.
func readDisplay(ctx context.Context, gh *github.Client, token, login string, ref worklist.GitHubRef, ev github.ReviewEvidence) (ci *worklist.CISummary, d displayRead) {
	cctx, cancel := reserveContext(ctx, enrichReserve)
	defer cancel()
	if ev.Applies && !ev.Complete {
		// The latest review may be among the timeline events left unread.
		rctx, rcancel := context.WithTimeout(cctx, reviewLookupBudget(cctx))
		d.ReviewRead = true
		d.Commit, d.At, d.ID, d.Known = gh.LatestReview(rctx, token, ref.Repo, ref.Number, login)
		rcancel()
	}
	st, err := gh.CIStatusForPR(cctx, token, ref.Repo, ref.Number)
	d.Head = st.Head
	if err == nil {
		sum := st.Summary()
		ci = &sum
	}
	return ci, d
}

// resolveReviewMark returns the review mark one refresh's reads support for an item
// whose stored mark is read, or nil when they support no change.
//
// The head is the display pass's when it read one (the head its CI describes), else
// the one the timeline pass read for the last word (ev.Head). Either way the review
// it is judged against must have been read before it, so a race can only say stale:
// with the display pass's head, the review list it read just before, or else the
// whole timeline; with the timeline pass's head, only the whole timeline, read just
// before it (a review list read later is not used against an earlier head).
//
// A review confirmed that way is recorded against the head. When the head was read
// but the latest review is unknown, the stored mark is kept as the last known review,
// unconfirmed against the head (ReviewMark.Observe), unless it already names it.
// When no head was read but a review of another commit than the stored mark's is
// confirmed, the stored review is no longer the latest, so it must not stay current:
// the new review is kept unconfirmed until a head judges it (ReviewMark.Supersede).
// A confirmed absence of any review by the user changes nothing.
//
// Every mark it returns is made over read (ReviewMark.OverRead), so the store applies
// it only while read is still the mark stored: an overlapping run may have stored a
// reading of a head read later, and arrival order is not observation order.
func resolveReviewMark(read *worklist.ReviewMark, ev github.ReviewEvidence, d displayRead) *worklist.ReviewMark {
	commit, at, known := ev.Commit, ev.At, ev.Applies && ev.Complete
	var head string
	switch {
	case d.Head != "":
		head = d.Head
		if d.ReviewRead {
			commit, at, known = d.Commit, d.At, d.Known
		}
	case ev.Head != "":
		head = ev.Head
	default:
		if d.ReviewRead {
			commit, at, known = d.Commit, d.At, d.Known
		}
		if known && commit != "" {
			return read.Supersede(commit, at)
		}
		return nil
	}
	switch {
	case known && commit != "":
		return worklist.NewReviewMark(commit, at, head).OverRead(read)
	case known:
		return nil // the user has submitted no review
	default:
		return read.Observe(head)
	}
}

// reviewLookupMax bounds the optional review-list read before an item's CI read.
const reviewLookupMax = 10 * time.Second

// reviewLookupBudget is how long the review-list read may take: reviewLookupMax,
// and never more than half of what remains before ctx's deadline, so the CI read
// that follows keeps the other half.
func reviewLookupBudget(ctx context.Context) time.Duration {
	budget := reviewLookupMax
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	return budget
}

// upgradeInvolved replaces the generic ReasonInvolved with ReasonCommented, returning
// a NEW slice (the caller's may alias the store's backing array) and whether anything
// changed. It reports false when the item never carried the generic reason — an item
// already known to be authored, assigned or review-requested keeps that stronger
// relationship untouched. A pull request on the radar for its project alone (a
// project author's, ReasonDependabot or ReasonCherryPick and nothing else) gains
// ReasonCommented beside it: the user spoke there, so it is their work too.
func upgradeInvolved(reasons []worklist.Reason) ([]worklist.Reason, bool) {
	idx := -1
	for i, r := range reasons {
		if r == worklist.ReasonInvolved {
			idx = i
		}
	}
	if slices.Contains(reasons, worklist.ReasonCommented) {
		if idx < 0 {
			return reasons, false // already known
		}
		// Known twice: the comment is what involves: matched, not a second reason.
		return slices.Delete(slices.Clone(reasons), idx, idx+1), true
	}
	if idx < 0 {
		if len(reasons) == 1 && worklist.IsProjectReason(reasons[0]) {
			return []worklist.Reason{worklist.ReasonCommented, reasons[0]}, true
		}
		return reasons, false
	}
	out := make([]worklist.Reason, len(reasons))
	copy(out, reasons)
	out[idx] = worklist.ReasonCommented
	return out, true
}

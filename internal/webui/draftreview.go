package webui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// This file is the draft review (ADR 0010). At the bottom of a pull request's thread,
// "Draft Review Comments" posts a draft-review request turn and dispatches a converse
// run, which answers with the comments the conversation agrees on (a DraftReview on
// its reply). Under the newest draft the thread offers a selection and "Create
// pending review": the web tier then creates a PENDING review on GitHub with the
// write grant, from the stored draft, never from the form. The draft's text is in
// boxes the owner may edit in place: Create first saves an edit as the stored draft
// (and stops, sending nothing, when gofer would store other text than typed), and
// "Save edits" (EditDraftReview) only saves, so what is sent is exactly the text the
// owner last saw. Nothing
// is submitted on creation: the review stays a draft only the user sees until they
// submit it, on GitHub or with the receipt's "Submit review" (SubmitDraftReview),
// which sends the body GitHub's own submit dialog can drop.

// draftReviewPrompt is the request turn the button posts.
const draftReviewPrompt = "Draft review comments for the points this conversation agrees on."

// reviewAgainPrompt is the review request "Review the current revision" posts. It
// carries the shared criteria (worklist.ReviewCriteria), since ChainSynthesis weighs
// its answer against a 2nd opinion like any other review's.
const reviewAgainPrompt = "Review this PR again as it stands now: it changed since the earlier review. " + worklist.ReviewCriteria

// outdatedDraft refuses a draft stored under older rules (DraftReview.Current).
const outdatedDraft = "This draft was saved before gofer's current checks on drafted text, so gofer will not send it as it is. Nothing was created; draft the review comments again."

// draftReviewTimeout bounds creating the pending review: a few GitHub calls. It runs
// detached from the browser request, so a closed tab does not cut it short midway.
var draftReviewTimeout = 60 * time.Second // a variable so tests can shorten it

// settleTimeout bounds recording what happened to a confirmation (or releasing it),
// apart from draftReviewTimeout, which the GitHub calls may have used up.
const settleTimeout = 10 * time.Second

// ReviewCreator creates a pending review (comment.Service). A Commenter that does
// not implement it offers no draft review.
type ReviewCreator interface {
	PendingReview(ctx context.Context, userID string, rv comment.Review) (comment.ReviewResult, error)
}

// draftThread is the thread view's draft-review state. A nil one shows nothing: the
// item is not a pull request on the radar, or commenting or the assistant is off.
type draftThread struct {
	Connected bool   // the write grant is connected; otherwise the thread links to connecting it
	Redundant bool   // connected, and a redraft would repeat the draft the thread offers (RedraftRedundant): no button
	Ready     bool   // the button is enabled: a completed review, and no reply in flight
	Why       string // why the button is disabled
	Index     int    // the position of the draft the thread offers; -1 for none
	Digest    string // that draft's Digest, posted back with the selection
	// Receipt is the offered draft's confirmation, if it has one: the thread then
	// shows what happened instead of the selection. Interrupted marks a claim older
	// than draftReviewTimeout, whose request gofer never settled.
	Receipt     *worklist.DraftReceipt
	Interrupted bool
	// Submit offers to submit the review the receipt's confirmation created
	// (SubmitDraftReview: DraftReceipt.Submittable, a current draft, and a commenter
	// that submits); SubmitApprove says it is submitted as an approval
	// (submitsApproval). OwnPR marks an approving draft on the owner's own pull
	// request, which GitHub will not let them approve: it is submitted as a comment.
	Submit        bool
	SubmitApprove bool
	OwnPR         bool
	// PRURL is the pull request the offered draft is pinned to (draftPRURL), which the
	// receipt links when GitHub gave no link to the review.
	PRURL string
	// Replay marks a thread reached from a confirmation that found the offered draft
	// already confirmed (query replay=1, for the turn named by query receipt): the
	// receipt then says nothing was sent this time.
	Replay bool
	// Outdated marks a newest draft stored under older rules (DraftReview.Current):
	// it is not offered, and the thread says to draft again.
	Outdated bool
	// ReviewOutdated marks a newest draft that read a revision other than the one
	// the latest review read (WorkItem.ReviewOutdated): the thread offers a review
	// of the current revision, enabled while no reply is in flight and nothing blocks
	// it (ReviewReady, else AgainWhy). AgainKey names a review of the current revision
	// already asked for and unanswered (one the backend refused, say), which the
	// button then retries instead of asking again.
	ReviewOutdated bool
	ReviewReady    bool
	AgainKey       string
	AgainWhy       string
	// NeedsReview marks a pull request with no visible completed review, no reply in
	// flight (firstReviewable) and no review request to retry or waiting: the thread
	// offers one right there ("Review this pull request", webui.ReviewAgain), even
	// while a redraft would be redundant. Drafting does not need it when the
	// conversation already has an answered discussion (WorkItem.HasDiscussion); an
	// approval does, which ReviewNote then says.
	NeedsReview bool
	// ReviewNote, with drafting ready but no review in the conversation, says what a
	// review is still for (or why one cannot be asked for now).
	ReviewNote string
	// RetryKey names, in that state but with a review request that has no answer,
	// the request "Retry the earlier review" retries (retryCandidate): never a second
	// request, which the first's run could also answer.
	RetryKey string
	// ReviewRefused reports that the backend certainly refused the last review this
	// thread's buttons dispatched, so nothing is running (query review_refused).
	ReviewRefused bool
	// EditNote says what the last saved edit did (query draft_edit: EditDraftReview's
	// landing, or CreateDraftReview's when it saved and stopped), only while the query
	// names the offered draft (msg, digest), so a later edit's text is never shown as
	// saved by this one.
	EditNote string
	// Sel is the owner's selection carried across a save (draftSelection), applied
	// only while the query names the offered draft; nil checks every part.
	Sel *draftSelection
}

// PickComment, PickSummary and PickApprove report whether the selection checks
// comment j, the summary, or the approval.
func (v *draftThread) PickComment(j int) bool { return v.Sel == nil || v.Sel.Comments[j] }
func (v *draftThread) PickSummary() bool      { return v.Sel == nil || v.Sel.Summary }
func (v *draftThread) PickApprove() bool      { return v.Sel == nil || v.Sel.Approve }

// draftSelection is which parts of the offered draft the owner has checked, carried
// across "Save edits" (and a Create that saved and stopped) so saving never checks
// again a part the owner left out (an approval, above all). It travels in the query as the
// selection form posts it (c, summary, approve) with sel=1 marking that it is there;
// without that mark every part is checked, as the draft is first offered. A selection
// names positions in one draft, so it is read only while the query also names that
// draft (msg, digest).
type draftSelection struct {
	Comments map[int]bool
	Summary  bool
	Approve  bool
}

// postedPicks reads what a Create form checked (c, summary, approve), whether or not
// it marks a selection (sel=1).
func postedPicks(form url.Values) *draftSelection {
	return readDraftSelection(url.Values{"sel": {"1"}, "c": form["c"], "summary": form["summary"], "approve": form["approve"]})
}

// readDraftSelection reads a selection from form values, or nil when they carry none.
func readDraftSelection(q url.Values) *draftSelection {
	if q.Get("sel") != "1" {
		return nil
	}
	s := &draftSelection{Comments: map[int]bool{}, Summary: q.Get("summary") == "1", Approve: q.Get("approve") == "1"}
	for _, v := range q["c"] {
		if j, err := strconv.Atoi(v); err == nil && j >= 0 && j < worklist.MaxDraftComments {
			s.Comments[j] = true
		}
	}
	return s
}

// values encodes the selection into q, as readDraftSelection reads it; nil adds
// nothing.
func (s *draftSelection) values(q url.Values) {
	if s == nil {
		return
	}
	q.Set("sel", "1")
	for j := range worklist.MaxDraftComments {
		if s.Comments[j] {
			q.Add("c", strconv.Itoa(j))
		}
	}
	if s.Summary {
		q.Set("summary", "1")
	}
	if s.Approve {
		q.Set("approve", "1")
	}
}

// across is the selection after an edit res: each comment that survived keeps its
// mark at its new position, and the summary and the approval their own (the summary's
// checkbox is shown beside its box, even while the draft has none, so the owner set
// it). Positions the edit could not report check every comment rather than guess.
func (s *draftSelection) across(res worklist.EditResult) *draftSelection {
	if s == nil {
		return nil
	}
	out := &draftSelection{Comments: map[int]bool{}, Summary: s.Summary, Approve: s.Approve}
	if res.Kept == nil {
		for j := range worklist.MaxDraftComments {
			out.Comments[j] = true
		}
		return out
	}
	for now, before := range res.Kept {
		out.Comments[now] = s.Comments[before]
	}
	return out
}

// draftQuery is the thread's query naming the offered draft (turn key, digest) and
// carrying sel, plus extra values.
func draftQuery(key, digest string, sel *draftSelection, extra url.Values) url.Values {
	q := url.Values{"msg": {key}, "digest": {digest}}
	sel.values(q)
	for k, v := range extra {
		q[k] = v
	}
	return q
}

// Review actions a ReviewAgain form names (form "review"), each checked against its
// own condition inside the store update, so a page rendered for one never does the
// other once the thread changed (a conversation reset in another tab, say).
const (
	reviewFirst = "first" // "Review this pull request": no review, and no review request
	reviewRetry = "retry" // "Retry the earlier review": no review, and a request (form "turn") unanswered
	reviewAgain = "again" // "Review the current revision": the latest review is outdated
)

// While a review request has no answer, no other one is added: its run may still
// answer. It is retried instead (same turn, a new attempt), so the dispatcher's gate
// shares a run still in flight and the store keeps one answer per turn, whatever the
// timing. The requests that count are those after `after`: the whole thread (-1) for
// a first review, and for a review of the current revision those asked since the
// latest review landed (WorkItem.LatestReviewAt), since that review superseded any
// asked before it. Requests record no revision, only answers do, so a redraft of the
// same revision, which moves no review, leaves an outstanding re-review the one to
// retry.

// retryCandidate returns the newest review request after `after` with no answer
// that the thread can retry: visible (a hidden one waits for the user to unhide it,
// never reversed for them), and by a model it may use (retryChoices: a 2nd opinion
// only blind, never as an ordinary review that would still count as independent).
// It is -1 when there is none. An older ordinary request is a candidate even when a
// newer 2nd opinion cannot be retried.
func (h *Handler) retryCandidate(it worklist.WorkItem, after int) int {
	for i := len(it.Thread) - 1; i > after; i-- {
		m := it.Thread[i]
		if m.Role != worklist.RoleUser || m.Kind != worklist.KindReviewRequest || m.Hidden || it.Answered(it.TurnKey(i)) {
			continue
		}
		if _, _, ok := h.retryChoices(it, i); ok {
			return i
		}
	}
	return -1
}

// reviewBlocker says why no review may be asked for, or "": a review request after
// `after` has no answer and may still get one, yet the thread cannot retry it
// (hidden, or a 2nd opinion no model may run). A request whose current attempt can no longer answer
// (WorkItem.Ended: a notice ended its run, or the backend certainly refused it)
// blocks nothing.
func (h *Handler) reviewBlocker(it worklist.WorkItem, after int) string {
	for i := len(it.Thread) - 1; i > after; i-- {
		m := it.Thread[i]
		key := it.TurnKey(i)
		if m.Role != worklist.RoleUser || m.Kind != worklist.KindReviewRequest || it.Answered(key) || it.Ended(key) {
			continue
		}
		if m.Hidden {
			return "A review asked for in this conversation is hidden and has no answer yet. Unhide it to retry it."
		}
		if _, _, ok := h.retryChoices(it, i); !ok {
			return "A 2nd opinion asked for in this conversation has no answer yet, and no model it may use is configured to retry it."
		}
	}
	return ""
}

// firstReviewable reports whether the thread may act on a first review now: a pull
// request on the radar with no visible completed review and no reply plausibly in
// flight (the page polls while one is). Visible, as an approval counts it
// (WorkItem.LatestReviewAt): a review whose request or answer is hidden is out of
// the conversation, approves nothing, and so does not stand in the way of a new one.
func firstReviewable(it worklist.WorkItem, now time.Time, win worklist.Window) bool {
	return it.Type == worklist.TypePullRequest && it.OnRadar() && it.LatestReviewAt() < 0 && !it.ReplyPending(now, win)
}

// againReviewable reports whether the thread may act on a review of the current
// revision now: the latest review is outdated and no reply is plausibly in flight.
func againReviewable(it worklist.WorkItem, now time.Time, win worklist.Window) bool {
	return it.Type == worklist.TypePullRequest && it.OnRadar() && it.ReviewOutdated() && !it.ReplyPending(now, win)
}

// reviewCreator returns the commenter's pending-review side, if it has one.
func (h *Handler) reviewCreator() (ReviewCreator, bool) {
	rc, ok := h.commenter.(ReviewCreator)
	return rc, ok
}

// ReviewSubmitter submits a pending review gofer created (comment.Service). A
// Commenter that does not implement it offers no submit button: the receipt then
// leaves submitting to GitHub.
type ReviewSubmitter interface {
	SubmitReview(ctx context.Context, userID string, s comment.Submission) (comment.SubmitResult, error)
}

func (h *Handler) reviewSubmitter() (ReviewSubmitter, bool) {
	rs, ok := h.commenter.(ReviewSubmitter)
	return rs, ok
}

// draftThreadView builds the thread's draft-review state for item it.
func (h *Handler) draftThreadView(ctx context.Context, user *session.User, it worklist.WorkItem, now time.Time, win worklist.Window) *draftThread {
	if _, ok := h.reviewCreator(); !ok || !h.convEnabled || it.Type != worklist.TypePullRequest || !it.OnRadar() {
		return nil
	}
	enabled, connected := h.commentState(ctx, user)
	if !enabled {
		return nil
	}
	v := &draftThread{Connected: connected, Index: -1}
	switch {
	case connected && it.RedraftRedundant():
		v.Redundant = true
	case it.ReplyPending(now, win):
		// Before the discussion check: a first answer still running is a wait.
		v.Why = "Wait for the reply in progress, so the draft includes it."
	case !it.HasDiscussion():
		v.Why = "There is nothing in this conversation to draft review comments from yet: ask about this pull request, or have it reviewed."
	default:
		v.Ready = true
	}
	// With no review yet, offer one (or the retry of one already asked for) whether
	// or not drafting is ready, and whether or not a redraft would be redundant:
	// comments can come from any discussion, but an approval is pinned to the
	// revision a review read, so a draft that withheld one says to ask for a review,
	// and the thread must offer it.
	if firstReviewable(it, now, win) {
		switch j := h.retryCandidate(it, -1); {
		case j >= 0:
			v.RetryKey = it.TurnKey(j)
			v.ReviewNote = "The review asked for earlier has no answer. Retry it to have one: it runs as it was asked, without the messages that came after it."
		default:
			if why := h.reviewBlocker(it, -1); why != "" {
				v.ReviewNote = why
			} else {
				v.NeedsReview = true
				if v.Ready || v.Redundant {
					v.ReviewNote = "Drafting works from this conversation. To draft an approval (/lgtm, /approve), a review or a Discuss answer recommending it must have recorded the current diff."
				}
			}
		}
	}
	// An outdated basis with no review in the thread (a Discuss answer that read an
	// earlier revision) is already answered by "Review this pull request" above: one
	// review button, never two.
	if it.ReviewOutdated() && it.LatestReviewAt() >= 0 {
		v.ReviewOutdated = true
		switch {
		case it.ReplyPending(now, win):
			v.AgainWhy = "Wait for the reply in progress."
		case h.retryCandidate(it, it.LatestReviewAt()) >= 0:
			v.AgainKey = it.TurnKey(h.retryCandidate(it, it.LatestReviewAt()))
		default:
			v.AgainWhy = h.reviewBlocker(it, it.LatestReviewAt())
		}
		v.ReviewReady = v.AgainWhy == ""
	}
	// Only a draft pinned to the item's pull request as it stands is offered: a
	// write-back that changed the item's destination retires it. A draft stored under
	// older rules is not offered either, though its receipt, if it was confirmed,
	// still shows.
	if i := it.LatestDraft(); i >= 0 && connected && it.Thread[i].Draft.For(it) {
		if !it.Thread[i].Draft.Current() && it.Thread[i].DraftReceipt == nil {
			v.Outdated = true
			return v
		}
		v.Index = i
		v.Digest = it.Thread[i].Draft.Digest()
		v.PRURL = draftPRURL(it.Thread[i].Draft, it)
		v.Receipt = it.Thread[i].DraftReceipt
		v.Interrupted = v.Receipt != nil && v.Receipt.State == worklist.DraftCreating && now.Sub(v.Receipt.At) > draftReviewTimeout
		// A draft stored under older rules still shows its receipt, read-only: gofer
		// will not send text today's rules would change.
		_, submits := h.reviewSubmitter()
		d := it.Thread[i].Draft
		v.Submit = submits && v.Receipt.Submittable() && d.Current()
		v.SubmitApprove = submitsApproval(it, user, v.Receipt, d)
		v.OwnPR = v.Receipt.SubmitsApproval(d) && !v.SubmitApprove
	}
	return v
}

// submitsApproval reports whether submitting the review rec's confirmation created
// approves it: the draft approves, the owner kept the approval commands
// (DraftReceipt.SubmitsApproval), and the owner did not open the pull request, since
// GitHub refuses an author's approval. Otherwise it is submitted as a comment.
func submitsApproval(it worklist.WorkItem, user *session.User, rec *worklist.DraftReceipt, d *worklist.DraftReview) bool {
	return rec.SubmitsApproval(d) && !ownPR(it, user)
}

// ownPR reports whether the owner opened the item's pull request: its stored author
// is their login, or, for an item stored before gofer recorded authors, its signals
// name them the author (worklist.ReasonAuthor, as enrichment reads it).
func ownPR(it worklist.WorkItem, user *session.User) bool {
	if user != nil && it.GitHub.Author != "" && strings.EqualFold(it.GitHub.Author, user.Login) {
		return true
	}
	return slices.Contains(it.Signals.Reasons, worklist.ReasonAuthor)
}

// Events a submit form names (form "event"): the action its button offered, which
// the handler recomputes from the store and compares, so a form rendered for one
// never does the other (a refresh that filled in the author, say).
const (
	submitApprove = "approve"
	submitComment = "comment"
)

// submitEvent is the form value for an approval or a comment.
func submitEvent(approve bool) string {
	if approve {
		return submitApprove
	}
	return submitComment
}

// draftable reports whether a draft-review request may be added to it now: a pull
// request on the radar (so not hidden or closed) with a completed review, no reply
// in flight, and no draft a new one would only repeat (RedraftRedundant). It is the
// button's condition, checked again inside the store update.
//
// redraft, when set, is the out-of-date result page's "Draft Review Comments again",
// naming the draft (turn key and digest) GitHub refused: the item may have moved in
// ways gofer cannot see (a new head or base), so that request is judged by the draft
// it names alone. It is admitted only while that very draft is still the one
// offered, whatever its redundancy, and refused otherwise, never falling back to the
// ordinary check: once anything replaced the draft (a redraft from another tab, say,
// and a discussion since), a stale result page must not retire the newer one.
func draftable(it worklist.WorkItem, now time.Time, win worklist.Window, redraft *draftRef) bool {
	if it.Type != worklist.TypePullRequest || !it.OnRadar() || !it.HasDiscussion() || it.ReplyPending(now, win) {
		return false
	}
	if redraft != nil {
		_, ok := it.OfferedDraft(redraft.Key, redraft.Digest)
		return ok
	}
	return !it.RedraftRedundant()
}

// draftRef names one draft: the key of the turn carrying it and its Digest.
type draftRef struct{ Key, Digest string }

// DraftReview handles POST /items/draft-review, the thread's "Draft Review
// Comments". It appends the draft-review request to the item's thread and
// dispatches a converse run by the default model to answer it, then redirects back
// to the thread (Post/Redirect/Get). Nothing reaches GitHub here.
func (h *Handler) DraftReview(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	_, creates := h.reviewCreator()
	enabled, connected := h.commentState(r.Context(), user)
	if user == nil || !h.convEnabled || !creates || !enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	var redraft *draftRef // set only by the out-of-date result page's form
	if r.FormValue("redraft") == "1" {
		redraft = &draftRef{Key: r.FormValue("msg"), Digest: r.FormValue("digest")}
	}
	back := "/items/thread?id=" + url.QueryEscape(id)
	if id == "" || !connected {
		http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
		return
	}
	now := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, now)
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: draftReviewPrompt, Kind: worklist.KindDraftReviewRequest, At: now}
	appended := false
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		appended = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			if !draftable(current[i], now, runs.Window(current[i], reviewStaleAfter), redraft) {
				return nil, nil // a stale page: no review yet, a reply in flight, a draft already last, or off the radar
			}
			req := msg
			req.ReadRev, req.ReadRevKnown = current[i].VisibilityRev(), true // inside the update, ordered with every hide
			current[i].Thread = append(current[i].Thread, req)
			appended = true
			return current[i : i+1], nil
		}
		return nil, nil
	})
	if err == nil && appended {
		opt, _ := h.defaultOption()
		_ = h.pipeline.Converse(r.Context(), user.ID, worklist.TurnRef{Item: id, Turn: msg.ID}, opt.Endpoint, opt.Model)
	}
	http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
}

// ReviewAgain handles POST /items/review-again, the thread's "Review the current
// revision" and "Review this pull request": offered when the newest draft read a
// pull request revision other than the one the latest review read
// (WorkItem.ReviewOutdated), so no approval could be drafted from it, or when the
// pull request has no completed review yet, so nothing can be drafted at all. It
// appends a review request, keeping the conversation, and dispatches it to the
// default model; its answer records the revision it read, so a draft afterwards can
// use it. A stale page (the review already current, a reply in flight, the item off
// the radar) appends nothing.
func (h *Handler) ReviewAgain(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !h.convEnabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	back := "/items/thread?id=" + url.QueryEscape(id)
	action := r.FormValue("review")
	if action == "" {
		action = reviewAgain // a page rendered before forms named their action had only this one
	}
	turn := r.FormValue("turn")
	if id == "" || (action != reviewFirst && action != reviewRetry && action != reviewAgain) || (action == reviewRetry && turn == "") {
		http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
		return
	}
	now := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, now)
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Kind: worklist.KindReviewRequest, Content: reviewAgainPrompt, At: now}
	if action != reviewAgain {
		msg.Content = reviewPrompt
	}
	var (
		ref         worklist.TurnRef     // the turn to dispatch; empty when nothing changed
		retry       *worklist.RetryStamp // set when an unanswered review request is retried
		independent bool
		opt         ModelOption
	)
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		ref, retry, independent = worklist.TurnRef{}, nil, false
		for i := range current {
			it := current[i]
			if it.ID != id {
				continue
			}
			win := runs.Window(it, reviewStaleAfter)
			again := againReviewable(it, now, win)
			first := firstReviewable(it, now, win)
			switch action {
			case reviewFirst:
				if !first || h.retryCandidate(it, -1) >= 0 || h.reviewBlocker(it, -1) != "" {
					return nil, nil // reviewed since, a reply in flight, a request to retry instead, or off the radar
				}
			case reviewRetry:
				// The turn must be the one the thread offers to retry, as a first review
				// or as a review of the current revision; otherwise the page is out of date.
				j, ok := it.TurnIndex(turn)
				if !ok || !((first && h.retryCandidate(it, -1) == j) || (again && h.retryCandidate(it, it.LatestReviewAt()) == j)) {
					return nil, nil
				}
				choices, ind, _ := h.retryChoices(it, j)
				opt, independent = pickOption(choices, ""), ind
				s := current[i].Restamp(j, now)
				retry = &s
				ref = worklist.TurnRef{Item: id, Turn: s.Key, Attempt: s.Attempt}
				return current[i : i+1], nil
			case reviewAgain:
				if !again || h.retryCandidate(it, it.LatestReviewAt()) >= 0 || h.reviewBlocker(it, it.LatestReviewAt()) != "" {
					return nil, nil // the review is current (or the conversation was reset), a request to retry instead, a reply in flight, or off the radar
				}
			}
			current[i].Thread = append(current[i].Thread, msg)
			opt, _ = h.defaultOption()
			ref = worklist.TurnRef{Item: id, Turn: msg.ID}
			return current[i : i+1], nil
		}
		return nil, nil
	})
	if err != nil || ref.Turn == "" {
		http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
		return
	}
	if independent {
		err = h.pipeline.SecondOpinion(r.Context(), user.ID, ref, opt.Endpoint, opt.Model)
	} else {
		err = h.pipeline.Converse(r.Context(), user.ID, ref, opt.Endpoint, opt.Model)
	}
	if retry != nil {
		// A run for the turn was still in flight, and the retry shares it: the turn
		// keeps that run's attempt.
		h.revertShared(r.Context(), user.ID, err, []worklist.RetryStamp{*retry})
	}
	if errors.Is(err, ingest.ErrNotAccepted) {
		// The backend certainly started nothing: say so on the thread, whichever turn
		// is the latest, and leave the turn retryable at once. A new turn records the
		// refusal of its only attempt, so it is neither pending nor able to answer
		// (WorkItem.MarkRefused). A retried turn goes back to its earlier attempt, and
		// with it whatever was known of that attempt: recording the retry's refusal
		// would only replace the earlier attempt's record. Any other error leaves the
		// turn pending, since a run may exist.
		if retry != nil {
			h.undoRefusedRetry(r.Context(), user.ID, *retry)
		} else {
			h.markRefused(r.Context(), user.ID, []worklist.TurnRef{ref})
		}
		back += "&review_refused=1"
	}
	http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
}

// draftResult is the result view's data.
type draftResult struct {
	// Back is where "Back to the conversation" goes: the thread with the choices the
	// confirmation was made with (CreateDraftReview's way back), or, empty, the thread.
	Back string
	Item worklist.WorkItem
	// The pull request the confirmed draft was pinned to (pin), which the page names
	// and links: a write-back may have pointed the item at another one since.
	Repo     string
	Number   int
	PRURL    string
	Title    string // the item's title, only while the item still names that pull request
	Created  bool
	Unknown  bool
	Repeat   bool   // an earlier confirmation of this draft: nothing was sent now
	Sent     bool   // this request sent the review, so Comments, Summary and Approve are known
	URL      string // the pending review on GitHub, when GitHub gave a link
	Comments int    // inline comments sent
	Summary  bool   // the summary was sent
	Approve  bool   // the approval commands were sent
	Redraft  bool   // GitHub refused the draft as out of date: the page offers drafting again
	Key      string // the refused draft's turn key and Digest, binding that offer to it
	Digest   string
	// Body is the review body sent (the summary and approval kept), shown to copy:
	// GitHub's dialog for submitting a pending review can open with an empty summary
	// that replaces it.
	Body  string
	Error string
	// Submitted is the receipt's DraftReceipt.Submitted: what became of the review.
	Submitted string
}

// pin sets the result's pull request from draft d, the one the confirmation was for,
// not from the item as it stands: a write-back can point the item at another pull
// request after the confirmation. A nil draft leaves the item's.
func (v *draftResult) pin(d *worklist.DraftReview) {
	g := v.Item.GitHub
	v.Repo, v.Number, v.PRURL, v.Title = g.Repo, g.Number, g.URL, g.Title
	if d != nil {
		v.Repo, v.Number, v.PRURL = d.Repo, d.Number, draftPRURL(d, v.Item)
		if !d.For(v.Item) {
			v.Title = ""
		}
	}
}

// draftPRURL is the pull request draft d is pinned to, on GitHub, built from the pin
// alone: DraftReview.For compares the repository and number, never the item's stored
// URL, so a URL a write-back changed must not stand in for the pin's. A nil draft
// gives the item's URL.
func draftPRURL(d *worklist.DraftReview, it worklist.WorkItem) string {
	if d == nil {
		return it.GitHub.URL
	}
	// BoundDraft admitted only an owner/name repository and a positive number.
	return "https://github.com/" + d.Repo + "/pull/" + strconv.Itoa(d.Number)
}

// CreateDraftReview handles POST /items/draft-review/create (same-origin only). It
// creates a PENDING review on GitHub from the thread's offered draft, with the
// comments the owner kept checked (form "c", by position), the summary if checked
// (form "summary"), and, for an approving draft, its approval commands if checked
// (form "approve"; worklist.ReviewBody puts them after the summary).
//
// The draft's text is edited in place, in the same form: when the form carries text
// (draftEditForm), it is first saved as the draft (worklist.EditDraft, as Save edits
// saves it), and the selection follows each comment to its position after the edit
// (an emptied comment is removed). When gofer stored other text than typed
// (EditResult.Adjusted: a command line made inert, text cut), nothing is created: the
// thread shows the saved text to check first (draft_edit=held), so what is sent is
// always exactly what the owner last saw.
//
// The draft is read from the store, never from the form: the form names the turn and
// the draft's digest, and the draft must still be the one the thread offers
// (worklist.OfferedDraft: the newest request's reply, unchanged, and pinned to the
// item's pull request as it stands, so a write-back that changed the item's
// destination is refused). Selection may only leave comments out. Before asking
// GitHub for anything, the confirmation is claimed in the store
// (worklist.ClaimDraft), so a replay of this POST, even after the pending review was
// submitted or discarded on GitHub, or after a restart, gets the recorded receipt
// back and writes nothing; the claim is released only when GitHub certainly created
// nothing.
//
// A recorded outcome (created, or unknown) and a replay redirect back to the thread,
// whose receipt links to the review; the result page is only for a refusal or an
// outcome gofer could not record.
func (h *Handler) CreateDraftReview(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	rc, creates := h.reviewCreator()
	enabled, connected := h.commentState(r.Context(), user)
	if user == nil || !creates || !enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDraftEditForm)
	if !parseURLEncoded(r) {
		h.commentFailure(w, user, http.StatusBadRequest, "gofer could not read that form. Go back and try again.")
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	id, key, digest := r.PostForm.Get("id"), r.PostForm.Get("msg"), r.PostForm.Get("digest")
	back := "/items/thread?id=" + url.QueryEscape(id)
	fail := func(status int, msg string) {
		h.render(w, status, pageData{View: "error", User: user, Failure: msg, RetryURL: back})
	}
	const notOffered = "This draft is no longer the one the thread offers: it was cleared, hidden or replaced, or the item now points at another pull request. Nothing was created; look at the thread again."
	// read reads the item and checks the draft the form names (digest) is the one the
	// thread offers, unconfirmed; false when it answered the request itself.
	var it worklist.WorkItem
	var i int
	read := func(digest string) bool {
		var ok bool
		var err error
		it, ok, err = h.store.Get(r.Context(), user.ID, id)
		switch {
		case err != nil:
			fail(http.StatusBadGateway, "gofer could not read this item right now. Nothing was created; try again in a moment.")
			return false
		case !ok || !it.OnRadar():
			fail(http.StatusConflict, "This pull request is no longer on your radar, so gofer created nothing.")
			return false
		}
		if prior := confirmedAs(it, key, digest); prior != nil {
			http.Redirect(w, r, draftReceiptURL(id, key, prior.At, true), http.StatusSeeOther)
			return false
		}
		if j := it.LatestDraft(); j >= 0 && it.TurnKey(j) == key && it.Thread[j].Draft.For(it) && it.Thread[j].Draft.Digest() == digest && !it.Thread[j].Draft.Current() {
			fail(http.StatusConflict, outdatedDraft)
			return false
		}
		if i, ok = it.OfferedDraft(key, digest); !ok {
			fail(http.StatusConflict, notOffered)
			return false
		}
		return true
	}
	posted := digest // the revision the page showed
	// Every way back to the thread carries the page's choices, so nothing the owner
	// left unchecked is checked again (the thread applies them only to the revision
	// named), whatever fails, the first read included.
	picks := postedPicks(r.PostForm)
	back = draftThreadURL(id, draftQuery(key, digest, picks, nil))
	if !read(digest) {
		return
	}
	// replayed answers with the receipt of a confirmation that already claimed the
	// draft as one of these page revisions (confirmedAs), reading the item again, and
	// reports whether it did.
	replayed := func(digests ...string) bool {
		again, ok, err := h.store.Get(r.Context(), user.ID, id)
		if err != nil || !ok {
			return false
		}
		for _, d := range digests {
			if prior := confirmedAs(again, key, d); prior != nil {
				http.Redirect(w, r, draftReceiptURL(id, key, prior.At, true), http.StatusSeeOther)
				return true
			}
		}
		return false
	}
	// build is the review of draft d with the choices p, and its summary and approval.
	build := func(d *worklist.DraftReview, p *draftSelection) (rv comment.Review, summary string, approve bool) {
		rv = comment.Review{Repo: d.Repo, Number: d.Number, Review: ghcomment.Review{Commit: d.Commit, BaseRef: d.BaseRef, Patches: map[string]string{}}}
		for n, c := range d.Comments {
			if !p.Comments[n] {
				continue
			}
			rv.Comments = append(rv.Comments, ghcomment.ReviewComment{Path: c.Path, Line: c.Line, Side: c.Side, Body: c.Body})
			rv.Patches[c.Path] = d.Patches[c.Path]
		}
		if p.Summary {
			summary = d.Body
		}
		approve = d.Approve && p.Approve
		rv.Body = worklist.ReviewBody(summary, approve)
		if approve {
			rv.Diff = d.Diff // GitHub must still show exactly the diff the approval is of
		}
		return rv, summary, approve
	}
	empty := func(rv comment.Review) bool { return len(rv.Comments) == 0 && rv.Body == "" }
	// The claim and GitHub's calls run detached from the browser request, so a closed
	// tab does not cut them short midway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), draftReviewTimeout)
	defer cancel()
	claimedAt := h.now().UTC()
	var (
		draft   *worklist.DraftReview
		rv      comment.Review
		summary string
		approve bool
		claimed bool
	)
	// A form whose text is as stored (every rendered form posts its boxes) saves
	// nothing: no store write for it. ClaimDraft still checks the digest atomically.
	if edit, ok := draftEditForm(r.PostForm); ok && !draftUnchanged(it.Thread[i].Draft, edit) {
		// The edit is saved, and when it can be sent as it is, claimed, in one store
		// update: no other request (a retry of this one) can see the edited draft
		// unclaimed. It is saved even when it cannot be sent, so a reconnect or a
		// held landing loses no edit.
		res, stored, ok, err := worklist.EditAndClaimDraft(ctx, h.store, user.ID, id, key, digest, edit, claimedAt, func(d *worklist.DraftReview, res worklist.EditResult) (string, bool) {
			if res.Adjusted || res.Kept == nil || !connected {
				return "", false
			}
			if built, s, a := build(d, picks.across(res)); !empty(built) {
				draft, rv, summary, approve = d, built, s, a
				return rv.Body, true
			}
			return "", false
		})
		switch {
		case errors.Is(err, worklist.ErrDraftConfirmed), errors.Is(err, worklist.ErrDraftNotOffered):
			// Confirmed since the read, or saved by another request: when it was this
			// very page's (an identical request overlapping this one, its receipt
			// naming the page's revision), show what that did, never "nothing was
			// created".
			if replayed(digest) {
				return
			}
			status, msg := draftEditFailure(err, true)
			fail(status, msg)
			return
		case err != nil:
			status, msg := draftEditFailure(err, true)
			fail(status, msg)
			return
		}
		if res.Adjusted || res.Kept == nil {
			// What gofer stored is not what was typed (or positions are unknown): the
			// owner checks the saved text before anything is sent.
			http.Redirect(w, r, draftThreadURL(id, draftQuery(key, res.Digest, picks.across(res), url.Values{"draft_edit": {draftEditHeld}})), http.StatusSeeOther)
			return
		}
		picks = picks.across(res)
		back = draftThreadURL(id, draftQuery(key, res.Digest, picks, nil))
		digest = res.Digest
		if ok {
			it, claimed = stored, true
		} else if res.Changed && !read(digest) {
			return
		}
	}
	if !claimed {
		if !connected {
			http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
			return
		}
		draft = it.Thread[i].Draft
		rv, summary, approve = build(draft, picks)
		if empty(rv) {
			fail(http.StatusBadRequest, "Select at least one comment, the summary or the approval to create a pending review.")
			return
		}
		// Claim the confirmation. The claim re-checks, atomically, that the draft is
		// the one just read (same digest, still offered), so the review built above is
		// still the stored draft's.
		var prior *worklist.DraftReceipt
		var err error
		it, prior, err = worklist.ClaimDraft(ctx, h.store, user.ID, id, key, digest, posted, rv.Body, claimedAt)
		switch {
		case errors.Is(err, worklist.ErrDraftNotOffered):
			// Another tab's confirmation of this page's revision may have edited and
			// claimed the draft since the read: show what it did, never "nothing was
			// created".
			if !replayed(posted, digest) {
				fail(http.StatusConflict, notOffered)
			}
			return
		case err != nil:
			fail(http.StatusBadGateway, "gofer could not record this confirmation, so it created nothing. Try again in a moment.")
			return
		case prior != nil:
			http.Redirect(w, r, draftReceiptURL(id, key, prior.At, true), http.StatusSeeOther)
			return
		}
	}
	// settle reports whether the outcome is now recorded on the claim. It is not
	// when the write failed (the claim stands: the thread shows the draft as possibly
	// created, and no replay writes again; safe, if less precise) or when the claim
	// is gone (the conversation was reset meanwhile): either way the thread does not
	// show this outcome, so the caller does.
	settle := func(receipt *worklist.DraftReceipt) bool {
		// Its own deadline: the request's may have run out reading GitHub, and a
		// release that never lands would leave a draft nothing was sent for
		// unconfirmable.
		sctx, scancel := context.WithTimeout(context.WithoutCancel(r.Context()), settleTimeout)
		defer scancel()
		ok, err := worklist.SettleDraft(sctx, h.store, user.ID, id, key, claimedAt, receipt)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "pending review: could not record the outcome", "user", user.ID, "err", err)
		case !ok:
			slog.WarnContext(ctx, "pending review: the claim was gone, so the outcome is not recorded", "user", user.ID)
		}
		return ok
	}
	res, err := rc.PendingReview(ctx, user.ID, rv)
	settled := false // the receipt was recorded, so the thread shows it
	switch {
	case errors.Is(err, comment.ErrNotConnected):
		settle(nil)
		http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
		return
	case err != nil:
		settle(nil)
		slog.WarnContext(ctx, "pending review failed", "user", user.ID, "err", err)
		fail(http.StatusBadGateway, "gofer could not create the pending review right now; nothing was created. Try again in a moment.")
		return
	case res.Created:
		settled = settle(&worklist.DraftReceipt{State: worklist.DraftCreated, URL: res.URL, Body: rv.Body, At: claimedAt})
	case res.Unknown:
		settled = settle(&worklist.DraftReceipt{State: worklist.DraftUnknown, Body: rv.Body, At: claimedAt})
	default:
		settle(nil) // GitHub certainly created nothing: the owner may try again
	}
	slog.InfoContext(ctx, "pending review", "user", user.ID, "created", res.Created, "unknown", res.Unknown, "comments", len(rv.Comments), "approve", approve)
	// A recorded outcome is shown where the owner confirmed it: the thread, whose
	// receipt for this attempt carries the link to the review (or says the outcome is
	// unknown) and the body to paste. The result page is left for a refusal, with its
	// reason and any offer to draft again, and for an outcome the store does not hold
	// (the write failed, or the conversation was reset meanwhile), whose link would
	// otherwise be lost. It is rendered from what this request knows, restoring
	// nothing to the store.
	if settled {
		http.Redirect(w, r, draftReceiptURL(id, key, claimedAt, false), http.StatusSeeOther)
		return
	}
	view := draftResult{Back: back, Item: it, Sent: true, Created: res.Created, Unknown: res.Unknown, URL: res.URL, Comments: len(rv.Comments), Summary: summary != "", Approve: approve, Body: rv.Body, Redraft: res.Stale, Key: key, Digest: digest, Error: res.Error}
	view.pin(draft)
	status := http.StatusOK
	if !res.Created && !res.Unknown {
		status = http.StatusConflict
	}
	h.render(w, status, pageData{View: "draft-review-result", User: user, Item: it, DraftResult: &view})
}

// draftAnchor is the thread page's element holding the offered draft's form.
const draftAnchor = "draft-review"

// maxDraftEditForm bounds an edit form: every comment and the summary at the most a
// box admits (its maxlength counts characters, up to four UTF-8 bytes each, and a form
// encodes a byte as up to three), plus the rest of the form. What is stored is cut to
// the draft's own bounds (BoundDraft).
const maxDraftEditForm = 12*(worklist.MaxDraftComments*worklist.MaxDraftCommentBytes+worklist.MaxDraftBodyBytes) + 16<<10

// Values of the thread's draft_edit query: what the last saved edit did.
const (
	draftEditSaved     = "saved"
	draftEditAdjusted  = "adjusted"
	draftEditUnchanged = "unchanged"
	draftEditHeld      = "held" // Create saved the edit with changes gofer made, and created nothing
)

// draftEditNote is the thread's note for a draft_edit value, or "".
func draftEditNote(v string) string {
	switch v {
	case draftEditSaved:
		return "Your edits are saved. Check the text below, then create the pending review."
	case draftEditAdjusted:
		return "Your edits are saved, with the changes gofer makes to any drafted text: a line that would act as a bot command is kept as code, and text past gofer's limit is cut. Check the text below before you create the pending review."
	case draftEditUnchanged:
		return "Nothing changed: the text below is as it was."
	case draftEditHeld:
		return "Nothing was sent to GitHub yet. gofer saved your edits with the changes it makes to any drafted text: a line that would act as a bot command is kept as code, and text past gofer's limit is cut. Check the text below, then create the pending review."
	}
	return ""
}

// draftThreadURL is the thread, scrolled to the offered draft, with query q (the
// draft it names, the selection, the outcome of an edit).
func draftThreadURL(id string, q url.Values) string {
	q.Set("id", id)
	return "/items/thread?" + q.Encode() + "#" + draftAnchor
}

// draftEditForm reads the edit a draft form carries: form "body-<n>" is comment n's
// new text (empty removes it) and "summary-text" the summary's. It reports whether
// the form carries any of them (a form from before the text was editable in place
// carries none).
func draftEditForm(form url.Values) (worklist.DraftEdit, bool) {
	edit := worklist.DraftEdit{Comments: map[int]string{}}
	for k, v := range form {
		n, ok := strings.CutPrefix(k, "body-")
		if !ok || len(v) != 1 {
			continue
		}
		if j, err := strconv.Atoi(n); err == nil && j >= 0 && j < worklist.MaxDraftComments && strconv.Itoa(j) == n {
			edit.Comments[j] = v[0]
		}
	}
	if v, ok := form["summary-text"]; ok && len(v) == 1 {
		edit.Summary = &v[0]
	}
	return edit, len(edit.Comments) > 0 || edit.Summary != nil
}

// confirmedAs returns the receipt of item it's offered draft (turn key) when a
// confirmation of the page revision digest already claimed it: the draft is that
// revision, or the claim saved that page's edit first (DraftReceipt.Form, never
// matched by a request naming no revision). Such a request is shown the receipt and
// sends nothing.
func confirmedAs(it worklist.WorkItem, key, digest string) *worklist.DraftReceipt {
	j := it.LatestDraft()
	if j < 0 || it.TurnKey(j) != key || !it.Thread[j].Draft.For(it) {
		return nil
	}
	prior := it.Thread[j].DraftReceipt
	if prior == nil || !(it.Thread[j].Draft.Digest() == digest || prior.Form != "" && prior.Form == digest) {
		return nil
	}
	return prior
}

// draftUnchanged reports whether edit leaves d's text as it is, as a browser posts
// a box (its line endings CRLF): then there is nothing to save. A position d does
// not have changes nothing, as EditDraft ignores it.
func draftUnchanged(d *worklist.DraftReview, edit worklist.DraftEdit) bool {
	lf := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n") }
	for j, body := range edit.Comments {
		if j < len(d.Comments) && lf(body) != d.Comments[j].Body {
			return false
		}
	}
	return edit.Summary == nil || lf(*edit.Summary) == d.Body
}

// draftEditFailure is the status and message for an edit worklist.EditDraft refused;
// creating says it also created nothing.
func draftEditFailure(err error, creating bool) (int, string) {
	nothing, empty := "Your edits were not saved", "That edit would leave nothing to send, so it was not saved."
	if creating {
		nothing = "Nothing was created, and your edits were not saved"
		empty = "That edit would leave nothing to send, so it was not saved and nothing was created."
	}
	switch {
	case errors.Is(err, worklist.ErrDraftNotOffered):
		return http.StatusConflict, "This draft is no longer the one the thread offers: it was cleared, hidden, replaced or edited in another tab, or the item now points at another pull request. " + nothing + "; look at the thread again."
	case errors.Is(err, worklist.ErrDraftConfirmed):
		return http.StatusConflict, "This draft was already confirmed, so it can no longer be edited here. " + nothing + "; edit the pending review on GitHub, or draft the comments again to start over."
	case errors.Is(err, worklist.ErrDraftEditEmpty):
		return http.StatusBadRequest, empty + " To leave a comment or the summary out, uncheck it instead."
	}
	return http.StatusBadGateway, "gofer could not save your edits right now. " + nothing + "; try again in a moment."
}

// EditDraftReview handles POST /items/draft-review/edit (same-origin only), the
// draft's "Save edits": the owner's edit of the offered draft's text before it is
// confirmed, posted from the same form as Create (draftEditForm); the form names the
// draft (msg, digest). The edit is saved to the stored draft (worklist.EditDraft), bounded as any
// draft is, and nothing reaches GitHub: confirming still reads the draft from the
// store, so what the thread shows after saving is exactly what Create sends. It
// redirects back to the thread's selection, naming the draft as saved (its turn and
// new digest), saying what the save did, and carrying the owner's selection (form
// sel, c, summary, approve: draftSelection) across the edit.
func (h *Handler) EditDraftReview(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	_, creates := h.reviewCreator()
	enabled, _ := h.commentState(r.Context(), user)
	if user == nil || !creates || !enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDraftEditForm)
	if !parseURLEncoded(r) {
		h.commentFailure(w, user, http.StatusBadRequest, "gofer could not read that form. Go back and try again.")
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	id, key, digest := r.PostForm.Get("id"), r.PostForm.Get("msg"), r.PostForm.Get("digest")
	back := "/items/thread?id=" + url.QueryEscape(id)
	fail := func(status int, msg string) {
		h.render(w, status, pageData{View: "error", User: user, Failure: msg, RetryURL: back})
	}
	edit, _ := draftEditForm(r.PostForm)
	res, err := worklist.EditDraft(r.Context(), h.store, user.ID, id, key, digest, edit)
	if err != nil {
		status, msg := draftEditFailure(err, false)
		fail(status, msg)
		return
	}
	outcome := draftEditSaved
	switch {
	case res.Adjusted:
		outcome = draftEditAdjusted
	case !res.Changed:
		outcome = draftEditUnchanged
	}
	sel := readDraftSelection(r.PostForm).across(res)
	http.Redirect(w, r, draftThreadURL(id, draftQuery(key, res.Digest, sel, url.Values{"draft_edit": {outcome}})), http.StatusSeeOther)
}

// SubmitDraftReview handles POST /items/draft-review/submit (same-origin only), the
// receipt's "Submit review" ("Submit and approve" for an approval). It submits the
// pending review the confirmation created, sending the body it was created with:
// GitHub's own "Finish your review" dialog can open with an empty summary and replace
// it, losing the summary and any approval commands. It submits as an approval when
// the draft approves and the owner kept the approval commands, unless the owner
// opened the pull request (submitsApproval), and as a comment otherwise.
//
// The form names the item, the turn and the confirmation attempt (its claim time);
// everything sent comes from the store: the receipt's body and review link, and the
// draft's pull request and, for an approval, the revision approved. The receipt must
// be the one the thread offers to submit (the newest draft's, pinned to the item's
// pull request, created, not yet known submitted). GitHub's side is checked by
// comment.Service.SubmitReview (still pending, summary unchanged, and for an
// approval the revision unmoved). A submission, or a review found no longer pending,
// is recorded on the receipt (worklist.MarkDraftSubmitted), so the thread stops
// offering it; a lost answer records nothing, and the next click reads the review
// again.
func (h *Handler) SubmitDraftReview(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	rs, submits := h.reviewSubmitter()
	enabled, connected := h.commentState(r.Context(), user)
	if user == nil || !submits || !enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if !parseURLEncoded(r) {
		h.commentFailure(w, user, http.StatusBadRequest, "gofer could not read that form. Go back and try again.")
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	id, key := r.PostForm.Get("id"), r.PostForm.Get("msg")
	nanos, perr := strconv.ParseInt(r.PostForm.Get("at"), 10, 64)
	back := "/items/thread?id=" + url.QueryEscape(id)
	fail := func(status int, msg string) {
		h.render(w, status, pageData{View: "error", User: user, Failure: msg, RetryURL: back})
	}
	const notOffered = "This pending review is not one gofer can submit from here now: the conversation changed, or gofer already knows it was submitted. Nothing was submitted; look at the thread again, or submit it on GitHub."
	if perr != nil {
		fail(http.StatusBadRequest, notOffered)
		return
	}
	claimedAt := time.Unix(0, nanos)
	it, ok, err := h.store.Get(r.Context(), user.ID, id)
	switch {
	case err != nil:
		fail(http.StatusBadGateway, "gofer could not read this item right now. Nothing was submitted; try again in a moment.")
		return
	case !ok || !it.OnRadar():
		fail(http.StatusConflict, "This pull request is no longer on your radar, so gofer submitted nothing.")
		return
	}
	j, ok := it.TurnIndex(key)
	if !ok || j != it.LatestDraft() || !it.Thread[j].Draft.For(it) || it.Thread[j].DraftReceipt == nil || !it.Thread[j].DraftReceipt.At.Equal(claimedAt) {
		fail(http.StatusConflict, notOffered)
		return
	}
	rec, draft := it.Thread[j].DraftReceipt, it.Thread[j].Draft
	if rec.Submitted != "" {
		// Already done (another tab, a resubmitted form): the receipt says what.
		http.Redirect(w, r, draftReceiptURL(id, key, rec.At, false), http.StatusSeeOther)
		return
	}
	if !rec.Submittable() || !draft.Current() {
		// A draft under older rules keeps a read-only receipt (draftThreadView).
		fail(http.StatusConflict, notOffered)
		return
	}
	if !connected {
		http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
		return
	}
	approve := submitsApproval(it, user, rec, draft)
	if r.PostForm.Get("event") != submitEvent(approve) {
		fail(http.StatusConflict, "What this button submits changed since the page was shown (as an approval, or as a comment). Nothing was submitted; look at the thread again and confirm.")
		return
	}
	sub := comment.Submission{Repo: draft.Repo, Number: draft.Number, Submission: ghcomment.Submission{ReviewID: rec.ReviewID(), Body: rec.Body, Approve: approve}}
	if rec.SubmitsApproval(draft) {
		// The approval commands are in the body: whatever the event (a comment on the
		// owner's own pull request), a bot acts on them, so they go only with the
		// revision the review read.
		sub.Commit, sub.BaseRef, sub.Diff = draft.Commit, draft.BaseRef, draft.Diff
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), draftReviewTimeout)
	defer cancel()
	res, err := rs.SubmitReview(ctx, user.ID, sub)
	slog.InfoContext(ctx, "submit pending review", "user", user.ID, "submitted", res.Submitted, "unknown", res.Unknown, "gone", res.Gone, "approve", approve)
	if err == nil && (res.Submitted || res.Unknown) {
		h.refreshAfterPost(ctx, user.ID, []string{it.ID})
	}
	mark := ""
	switch {
	case errors.Is(err, comment.ErrNotConnected):
		http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
		return
	case err != nil:
		slog.WarnContext(ctx, "submit pending review failed", "user", user.ID, "err", err)
		fail(http.StatusBadGateway, "gofer could not submit the review right now; nothing was submitted. Try again in a moment.")
		return
	case res.Submitted && approve:
		mark = worklist.SubmittedApproved
	case res.Submitted:
		mark = worklist.SubmittedCommented
	case res.Gone:
		mark = worklist.SubmittedElsewhere
	case res.Unknown:
		fail(http.StatusOK, res.Error)
		return
	default:
		fail(http.StatusConflict, res.Error)
		return
	}
	sctx, scancel := context.WithTimeout(context.WithoutCancel(r.Context()), settleTimeout)
	defer scancel()
	if marked, err := worklist.MarkDraftSubmitted(sctx, h.store, user.ID, id, key, claimedAt, mark); err != nil || !marked {
		// The thread would not show it, so say it here.
		slog.WarnContext(ctx, "submit pending review: could not record the outcome", "user", user.ID, "err", err)
		msg := res.Error
		if res.Submitted {
			msg = "gofer submitted the review on GitHub, but could not record that here, so the thread may still offer to submit it: GitHub will not submit it twice."
		}
		fail(http.StatusOK, msg)
		return
	}
	http.Redirect(w, r, draftReceiptURL(id, key, claimedAt, false), http.StatusSeeOther)
}

// Parts names what the review was created with, for the result page: "2 inline
// comments, a summary and the approval commands", "the approval commands", ...
func (v draftResult) Parts() string {
	var parts []string
	if v.Comments > 0 {
		noun := "inline comments"
		if v.Comments == 1 {
			noun = "inline comment"
		}
		parts = append(parts, fmt.Sprintf("%d %s", v.Comments, noun))
	}
	if v.Summary {
		parts = append(parts, "a summary")
	}
	if v.Approve {
		parts = append(parts, "the approval commands")
	}
	switch len(parts) {
	case 0:
		return "nothing selected"
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// submittedView is what the "submittedReceipt" template shows for a created review
// gofer knows is no longer pending, on the thread's receipt and on the result page
// alike: what became of it (DraftReceipt.Submitted), its link, the body gofer saved,
// and the pull request to fall back to.
type submittedView struct{ Submitted, URL, Body, PRURL string }

// receiptAnchor is the thread page's element holding the offered draft's receipt.
const receiptAnchor = "pending-review"

// draftReceiptURL is the thread, scrolled to the receipt of the confirmation of the
// draft on turn key claimed at `at` (DraftReceipt.At, which settling keeps): one
// attempt, never just the turn, whose receipt a later attempt can replace once an
// earlier one was released. The thread GET shows that attempt's receipt, or says
// what became of it (threadReceipt). replay marks a confirmation that found the
// draft already claimed, so it sent nothing.
func draftReceiptURL(id, key string, at time.Time, replay bool) string {
	q := url.Values{"id": {id}, "receipt": {key}, "at": {strconv.FormatInt(at.UnixNano(), 10)}}
	if replay {
		q.Set("replay", "1")
	}
	return "/items/thread?" + q.Encode() + "#" + receiptAnchor
}

// Notes a thread reached from a confirmation shows when the turn no longer carries
// the receipt of the attempt it names (draftReceiptURL). gofer records no refusal: a
// release (GitHub certainly created nothing), a cleared conversation and a store
// restored from before the claim all leave the same absence, so a note never says the
// attempt created nothing, only that its outcome is not known here.
const (
	// replayUnavailable: a replay found a claim in progress whose outcome is gone.
	replayUnavailable = "This submission sent nothing to GitHub. gofer no longer has a record of what the confirmation it found in progress did, so it may or may not have created a pending review: check the pull request on GitHub before confirming again."
	// receiptUnavailable: a confirmation's recorded receipt is gone.
	receiptUnavailable = "gofer recorded what this confirmation did, but that record is no longer in this conversation. Check the pull request on GitHub for the pending review before confirming again."
)

// threadReceipt handles a thread GET reached from a confirmation (draftReceiptURL).
// When the turn carries the receipt of the attempt the link names and the thread
// view offers that draft, it marks the view (Replay) and returns false, so the thread
// renders with it. When the thread does not show that draft (commenting
// disconnected since, a newer draft offered, the item hidden), it renders the result
// page for that receipt and returns true, so the review's link is never lost to
// whatever the thread offers now. When the turn carries no receipt of that attempt,
// the thread renders as it is, with a note on what became of it (ReceiptNote), never
// another attempt's receipt as that one's. A link naming no attempt is ignored.
func (h *Handler) threadReceipt(w http.ResponseWriter, r *http.Request, user *session.User, data *pageData, now time.Time) bool {
	q := r.URL.Query()
	key := q.Get("receipt")
	at, err := strconv.ParseInt(q.Get("at"), 10, 64)
	if key == "" || err != nil {
		return false
	}
	replay := q.Get("replay") == "1"
	it := data.Item
	j, ok := it.TurnIndex(key)
	var rec *worklist.DraftReceipt
	if ok {
		rec = it.Thread[j].DraftReceipt
	}
	switch {
	case rec != nil && rec.At.Equal(time.Unix(0, at)):
		if v := data.Draft; v != nil && v.Index == j && v.Receipt != nil {
			v.Replay = replay
			return false
		}
		h.renderReceipt(w, user, it, j, replay, now)
		return true
	case replay:
		data.ReceiptNote = replayUnavailable
	default:
		// Recorded when the POST redirected, and settled receipts are never replaced.
		data.ReceiptNote = receiptUnavailable
	}
	// The pull request to check, linked only while the turn's draft is there to name
	// it: once the draft is gone, nothing verifies which pull request the confirmation
	// was for (the item's URL may have changed since), and a wrong link would send the
	// owner to check the wrong one before retrying. The note stands without it.
	if ok && it.Thread[j].Draft != nil {
		data.ReceiptNoteURL = draftPRURL(it.Thread[j].Draft, it)
	}
	return false
}

// submittedReceipt reports whether q is the thread link of a confirmation
// (draftReceiptURL) whose receipt on it records a review gofer submitted
// (SubmitDraftReview's landing): the refresh that submission asked for
// (refreshAfterPost) is watched there, so the header catches up once it lands.
func submittedReceipt(it worklist.WorkItem, q url.Values) bool {
	at, err := strconv.ParseInt(q.Get("at"), 10, 64)
	j, ok := it.TurnIndex(q.Get("receipt"))
	if err != nil || q.Get("receipt") == "" || !ok {
		return false
	}
	rec := it.Thread[j].DraftReceipt
	return rec != nil && rec.At.Equal(time.Unix(0, at)) &&
		(rec.Submitted == worklist.SubmittedApproved || rec.Submitted == worklist.SubmittedCommented)
}

// renderReceipt renders the result page for the recorded confirmation on turn j.
// replay marks a confirmation that sent nothing now and found this one.
func (h *Handler) renderReceipt(w http.ResponseWriter, user *session.User, it worklist.WorkItem, j int, replay bool, now time.Time) {
	rec := it.Thread[j].DraftReceipt
	view := draftResult{Item: it, Repeat: replay, Created: rec.State == worklist.DraftCreated, URL: rec.URL, Body: rec.Body, Submitted: rec.Submitted}
	view.pin(it.Thread[j].Draft)
	if !view.Created {
		view.Unknown = true
		switch {
		case rec.State == worklist.DraftCreating && now.Sub(rec.At) <= draftReviewTimeout:
			view.Error = "gofer is creating this pending review; reload in a moment."
		case replay:
			view.Error = "An earlier confirmation of this draft may have created a pending review: its answer was lost, or it was interrupted. Check the pull request on GitHub. gofer will not create another review from this draft; draft the comments again to start over."
		default:
			view.Error = "gofer may have created this pending review: GitHub's answer was lost, or the request was interrupted. Check the pull request on GitHub. gofer will not create another review from this draft; draft the comments again to start over."
		}
	}
	h.render(w, http.StatusOK, pageData{View: "draft-review-result", User: user, Item: it, DraftResult: &view})
}

// isDraftReviewRequest reports whether a thread turn is the draft-review request the
// button posts; the thread shows it as a notice, since the user never typed it.
func isDraftReviewRequest(m worklist.Message) bool {
	return m.Role == worklist.RoleUser && m.Kind == worklist.KindDraftReviewRequest
}

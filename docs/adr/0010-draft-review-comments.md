# ADR 0010 — Draft review comments as a pending GitHub review

Status: proposed — implemented; not yet run against real GitHub.
Date: 2026-11-24
Amends: ADR 0009 ("Posting happens in the web tier, never in a run").

## Context

A pull request's Discuss thread can hold a review, several reviews by different
models (the review panel), and the user's back-and-forth with them. Users want to turn
what that conversation agreed on into review comments on GitHub without copying them
by hand, while keeping the final say: nothing should reach the pull request's author
until the user decides.

GitHub's REST API creates a review with no `event` as **PENDING**: a draft visible only
to its author, who can edit, submit or discard it on GitHub. One pending review per user
per pull request is allowed, and the REST API cannot add comments to an existing one.

ADR 0009 introduced the opt-in write grant (`github-write`) for the bulk comment, under
the rule that it posts only the user's own comment, with no model involved. A drafted
review's text is written by a model, so this feature needs that rule amended.

## Decision

### The model drafts in a run; the web tier creates the review

1. **Request.** At the bottom of a pull request's thread, "Draft Review Comments" posts
   a user turn of kind `draft_review_request` and dispatches a `github-converse` run by
   the default model, as any Discuss turn. It is offered only when commenting is
   configured, on a pull request on the radar whose conversation has an answered
   exchange (`WorkItem.HasDiscussion`: a review, or a Discuss question answered with
   an assessment; the drafter judges what is agreed) and no reply in flight; without a
   connected write grant the thread links to connecting it instead. While it is
   disabled the thread says why in visible text (Safari shows no tooltip on a disabled
   button). With no visible review yet (a review whose request or answer is hidden
   counts for nothing, as for an approval) it also offers "Review this pull request"
   right there (`webui.ReviewAgain`), as an option when drafting already works, and
   even while a redraft would only repeat the offered draft: comments need no review,
   but an approval is pinned to the revision a review read, or a later Discuss answer
   that read the whole revision as a review does, so a draft from a discussion whose
   answers recorded no whole revision withholds an approval and says a review (or a
   Discuss answer about the current revision) is needed for it. A draft
   run's read is the ordinary newest-first window: a review kept out of order would
   push out a later word that disagrees with it. The request names the latest review
   before it and carries the revision that review recorded (`WorkItem.DraftBasis`),
   so the run tells a review that did not fit from none, and reports a stale revision
   first (hiding turns cannot make it current). An approval stands only on a read
   holding that review and every visible turn before the draft request, the earliest
   included: an owner's hold placed before the review was asked for is not lifted by
   asking for one, and the read is cut only on a thread of several megabytes, so
   requiring all of it costs little; otherwise the run withholds it and says
   why, and the store applies the same rule to the read it serves, whatever the run
   sent. The store keeps no copy of the read a run got, so it can rebuild that read
   only while visibility is as it was: an approval whose request saw an earlier turn
   hidden or unhidden since it was saved is withheld (the thread then offers drafting
   again). A draft read gives the thread a fixed share, what is left beside the largest
   item a read carries, not what the item's other fields leave now: a CI summary that
   shrinks once checks pass, or a label change, would otherwise let the store's rebuilt
   read hold a turn the run's did not. Whenever the store withholds an approval it rewrites the reply's text to
   match, removing the approval's parts (which the run writes from shared constants)
   and saying why, and keeps the comments, so the thread never describes an approval
   or a pending-review form it does not have. A read from a web tier older than the
   run names no review (`DraftBasis.Named` false): the run cannot tell no review from
   one it was not told about, so a draft that would approve drafts nothing and says
   to draft again once the update is done rather than to ask for a first review: a
   reply with no draft keeps drafting offered whichever tier stores it, where a field
   an older tier does not know would be dropped. When the read is cut short, an answer
   whose question it left out is not shown to the drafter (`WorkItem.Unpaired`): alone
   it is no evidence of agreement, since the owner's word on it may have been left
   out with the question. An older web tier marks no omission, so in its read any
   answer whose question is missing counts. The drafter is also told that only the
   newest part of the conversation is shown, whenever the read left anything out or
   comes from an older web tier, which can drop whole exchanges and leave no answer
   unpaired, so its completeness is unknown. A draft asked for before the latest review landed is what is stale, even if
   its reply lands after that review: the thread offers drafting again, not a review
   of that revision (`WorkItem.ReviewOutdated`). When a
   review request already has no answer (stalled, or
   ended by a reconnect notice), the thread offers "Retry the earlier review" instead,
   which retries that very turn (it runs as it was asked, without later messages)
   rather than adding another: the dispatcher's gate shares a run still in flight and
   the store keeps one answer per turn, so a first review is never answered twice, and
   there is nothing to wait out first. It offers the newest request it can retry: a
   hidden request is not retried until the user unhides it, and a 2nd opinion only
   blind, by a model it may use, so an older ordinary request is offered past a 2nd
   opinion no model can run. A request that may still answer but cannot be retried
   blocks a new one; once its current attempt can no longer answer (a notice ended its
   run, or the backend certainly refused its dispatch, which the turn records,
   `Message.Refused`; a refused attempt is also neither pending nor waiting to stall,
   and a retry rolled back after a refusal keeps the earlier attempt's record), a new
   ordinary review may be asked for. "Review the current revision" retries, in the
   same way, an unanswered review request asked since the latest review landed:
   requests before it are superseded by it, and a redraft of the same revision moves
   no review, so an outstanding re-review stays the one to retry. A dispatch the backend certainly refused is said so on
   the thread (about that attempt, and not while a later one runs) and leaves the turn
   retryable at once; an uncertain one stays pending.
   It is not shown while drafting again would only repeat the offered draft
   (`WorkItem.RedraftRedundant`), because the drafter would read the conversation it
   read: the draft is unconfirmed and pinned to the item's pull request, no turn after
   its request but the draft itself is visible (the drafter read only the turns before
   its request, so a correction posted while it worked counts even if answered before
   the draft landed), and no turn before the request was hidden or unhidden since the
   request was saved. Stored revisions order the two, never times: each hide or unhide
   takes the thread's next visibility revision (`Message.HiddenRev`, assigned by
   `WorkItem.SetHidden` inside the store update that saves it), and the request records
   the revision current when it was saved (`Message.ReadRev`, read inside its own
   update and kept by a retry, which restamps only the time), marking it recorded
   (`Message.ReadRevKnown`). A request saved before revisions were recorded has no
   such mark, and toggles of its time left no revision, so its draft never counts as
   redundant: such a thread keeps the button, as it did before. Runs never set any of
   these: `AppendReply` clears them on a reply. The request handler refuses a
   redundant one from a stale page. The draft's head is not compared with the item's,
   since gofer has no observation of the head it can order against the drafter's own
   read: a confirmation GitHub refuses as out of date (a new head, or a moved base)
   offers "Draft Review Comments again" on its result page, bound to that draft (its
   turn key and digest, `redraft=1`). That request is judged by the draft it names
   alone: admitted while that draft is still the one offered, whatever its redundancy,
   and refused otherwise, never falling back to the thread button's check, so a stale
   result page cannot retire a newer draft, and the "draft again" it asks for is always
   reachable.
2. **Draft (the run, read-only).** The workload (`internal/agent/draft.go`) reads the
   pull request's head commit, base branch and changed files with their patches
   (`github.Client.PullDiff`, public-only like every workload call). It annotates each
   patch with exactly the anchors GitHub accepts: `[R<n>]` for an added or unchanged
   context line, `[L<n>]` for a removed one (a context line's base number is no
   anchor). The annotated diff is bounded (256 KiB), notices for files without a patch
   included. The drafter (`llm.ReviewDrafter`) sees the visible conversation (never a
   hidden turn) and the diff, both framed as data.
3. **Anchoring is checked, not trusted.** A comment stays inline only if its file, line
   and side are an anchor the run showed the model; any other moves into the review
   summary with its location, so an agreed point is never lost to a bad anchor. The
   draft is **pinned** to what it was anchored to: the repository and pull request
   number, the head commit, the base branch, and a digest of each commented file's
   patch (`DraftReview.Patches`, SHA-256 of the patch text GitHub lists). A comment
   on a file with no recorded digest is not stored.
4. **Reply.** The run replies with a readable account (the numbered comments, the
   summary, and the points left out for lack of consensus) and a structured
   `worklist.DraftReview` on the reply (`Message.Draft`). `worklist.AppendReply`
   bounds it (`BoundDraft`: at most 30 comments, 4 KiB each, an 8 KiB summary, a valid
   pin) and drops a draft from a reply to any other kind of turn, or one pinned to a
   pull request other than the item's. Runs never read a stored draft back: neither the
   bounded reads (`ThreadWindow`) nor the whole-list read kept for older runtimes
   (`RedactDrafts`) carry it; later turns see its text.
5. **Offer.** The thread offers only the draft of the **newest** draft request
   (`WorkItem.LatestDraft`): a redraft that found nothing retires the draft before it,
   and a late reply to an older request never supersedes a newer one. It is offered
   only while the item still names the pull request the draft is pinned to. Beside each
   checkbox the page shows the exact stored text it sends (each comment's body, the
   summary) and the pull request, commit and base branch it goes to; the reply's prose
   above is only an account of it.
6. **Confirm (the web tier).** The user unchecks what they do not want and chooses
   "Create pending review on GitHub". The handler (`webui.CreateDraftReview`) requires
   a same-origin request (as ADR 0009's confirm) and reads the draft **from the
   store**: the form only names the turn, the draft's digest (which covers the pin) and
   the positions to keep. A draft that is not the one offered, whose digest differs, or
   whose pin no longer matches the item is refused, so selection can only leave
   comments out, never add or change one or move the destination.
7. **Claim.** Before gofer asks GitHub for anything, the confirmation is claimed in the
   store (`worklist.ClaimDraft`: a `DraftReceipt` in state `creating` on the draft
   turn, written in the same transaction that re-checks the draft). It is then settled
   to `created` (with the review's link) or `unknown` (the answer was lost), or
   released when GitHub certainly created nothing (`SettleDraft`), so the owner can try
   again. Settling has its own short deadline, apart from the request's, which the
   GitHub calls may have used up: a release must land even when nothing was sent
   because time ran out. A confirmation of a draft that already has a receipt sends
   nothing to GitHub and shows what the earlier one did; the thread shows the receipt
   instead of the form. A recorded outcome (`created` or `unknown`) and a replay
   redirect back to the thread, scrolled to that receipt (`#pending-review`), which
   links to the review on GitHub (the pull request's files when GitHub gave no link),
   or, for an unknown outcome, to the pull request's files to check; there is no
   separate "created" page. The redirect names one confirmation attempt: the turn
   (`receipt=<key>`) and the claim's time (`at`, `DraftReceipt.At`, which settling
   keeps), with `replay=1` for a replay, whose receipt then says nothing was sent this
   time, so of two tabs the user knows which selection took effect. The GET shows that
   attempt's receipt, never whichever draft the thread offers by then, and renders the
   result page for it when the thread no longer offers that draft (commenting
   disconnected, a newer draft from another tab, the item hidden). Both name and link
   the pull request the draft was pinned to, built from its repository and number,
   never the item's stored URL (`DraftReview.For` does not compare it). When the turn
   no longer carries that attempt's receipt, the thread says the outcome is not known
   here and to check the pull request on GitHub before confirming again, linking it
   only while the turn's draft still names it (once the draft is gone nothing verifies
   which pull request the confirmation was for, and the item's URL may have changed),
   and never shows another attempt's receipt as its result. It never says the attempt
   created nothing: gofer records no refusal, and a release, a cleared conversation and
   a store restored from before the claim all leave the same absence. That note holds
   the redirect's anchor, so the browser lands on it, not on a later attempt's receipt
   further down. The POST redirects only when
   settling wrote the outcome (`SettleDraft` reports it): if the conversation was reset
   while GitHub worked, the claim is gone and the result page shows what GitHub
   answered, writing nothing back. A result page is otherwise rendered only for a
   refusal, with its reason (and, when out of date, the offer to draft again), or an
   outcome gofer could not record, so the link is never lost. A POST answered with any server error (5xx) is `unknown`, never
   released: a 500 does not say the write was rolled back.
8. **Create.** `comment.Service.PendingReview` creates the review with the write grant
   through `internal/ghcomment` (four new calls, public repositories only, no
   redirects followed). It reads the reviews (and refuses if the user already has a
   pending one). It pages the pull request's files until it has every commented file,
   and refuses if one left the diff, lost its patch, or has a patch whose digest
   differs. Then, last, it reads the pull request: it must be open, with its head still
   the draft's commit and its base still the draft's branch. Then it sends
   `POST /repos/{repo}/pulls/{n}/reviews` with `commit_id`, the summary and the
   comments and **no `event`**. GitHub treats `commit_id` as an anchor, not a
   precondition (it accepts an older commit), so these checks are gofer's, made as close
   to the write as the API allows. gofer does not submit the review here; only the
   owner's later click on the receipt does (see "Submitting from gofer"). ADR 0012
   adds the one other review gofer submits: the bulk comment's Approve PR, an
   approval with no body.

### Consensus

The drafter is told to draft only points the conversation agrees on: a concrete,
actionable point no turn disputes, or whose dispute was settled (conceded, resolved
with evidence, or decided by the user). The user's own messages decide: an endorsed
point is agreed, a rejected one is never drafted. An unsettled disagreement is left
out and listed under "Left out — no consensus yet". A synthesis verdict of agreement
is evidence, but each point is judged on its own. With a single undisputed review,
its actionable points are agreed. This is a model judgment; the user's review of the
exact text before anything is created is the check on it.

### Approval

When the conversation agrees the pull request is ready to approve as it stands, the
drafter says so (`"approve": true`; `DraftProposal.Approve`), and the draft is marked
`DraftReview.Approve`. The review then carries `worklist.ApprovalCommands`,
`/lgtm` and `/approve` each on a line of their own, as a general comment: in the
review body, after the summary (`worklist.ReviewBody`), never on a file and line.
Those are Prow's commands, which its lgtm and approve plugins read from a submitted
review's body; on a repository without Prow they are only text.

The bar is the same as for a comment: the reviews (or the settled outcome of their
disagreement) recommend approving, no agreed point asks the author for a change before
it merges, nothing about whether it should merge is unsettled, and the user's own
messages decide. Non-blocking nits may still be drafted beside an approval; when in
doubt, the drafter does not approve. An approving draft with no comment and no summary
is still a draft (`DraftReview.Empty` counts the approval), so an approved pull request
no longer answers "nothing to draft".

The approval is a flag, not text in `Body`: the summary's bound (8 KiB, cut at the end)
can never cut the commands, and the thread offers the approval as its own checkbox,
showing exactly the text it sends, so the owner can keep the comments and leave the
approval out, or the reverse. The flag is part of the draft, so its `Digest` covers it.
The review is still created pending: the commands take effect only when the owner
submits it, on GitHub or from the receipt.

**An approval is of the revision the reviews read.** A revision is the head commit,
the base branch, and the digest of the whole diff GitHub shows
(`worklist.Revision`; `github.DiffDigest`: SHA-256 over the files sorted by path, one
line each of path, previous path, status, blob SHA and the patch's SHA-256). Every
converse reply on a pull request records the head and base it read (`Message.Head`
and `Base`, kept only as a valid pair), and a review or a Discuss answer also records
the digest of the whole diff (`Message.Diff`). A Discuss answer to "is this good to
go?" assesses the revision as a review does, and when the owner has asked for one
there is no reason to make them ask again in a review request's words: the drafter
judges whether it recommends approving, told each answer's id and the revision it
read. A run of either reads one settled snapshot first
(`github.PullDiff`: the pull request, every file, then the pull request again, settled
only when the second read names the same comparison: head, base branch, base commit
and file count; a stacked dependency merged in between moves the base commit while
leaving the rest alone, so the whole read is tried again, up to three times, and an
unrelated advance of the base still settles) and shows the model that snapshot's head
and file list, so what the model is told it reviews and what gofer records are the
same read. The model's tools read GitHub live, so after it answers the run reads the
pull request once more: if the head or base branch moved while it worked, the answer
vouches for no diff; if only the base commit moved, which any advance of the base
does, it reads the diff again, and the digest stands only if the diff still has it (a
stacked dependency merged meanwhile changes it); and if that read finds the access gone, the turn gets the reconnect
notice, never a saved review. A diff gofer cannot identify has no digest either
(`PullDiff.Unverifiable`): a list not read whole, a snapshot that did not settle, or a
file other than a new one that GitHub shows no patch for (a binary change), since its
entry names only the head blob and a merge base that moved under it would leave the
digest unchanged. An approval rests on the answer that recommends it, which the
drafter names (`approve_basis`; `Message.ApprovalBasis` on the draft's reply), not on
whichever answer landed last: a review's LGTM of an older diff, followed by a
Discuss answer about CI that read the new one (a stacked dependency merged between,
same head and base), must not lend the CI answer's digest to the LGTM, and the
drafter, shown only heads and bases, cannot tell those diffs apart.
`WorkItem.ApprovalBasis` accepts a named answer only if it is a visible review no
older than the latest review before the request (an earlier LGTM never outranks a
later review), or a later visible Discuss answer that recorded a digest. The
drafter is shown which answers those are for this draft's diff (marked "current",
`WorkItem.ApprovalBases`), so following its instructions never earns a refusal it
could not foresee. It names the recommendation whether or not it approves: when only
an outdated answer recommends approving it declines and still names it, so the reply
can say a review of this revision is needed, and naming an answer never approves
anything by itself. A drafter that
names none gets no approval: the run never picks an answer for it, since the latest
review may have read the diff without recommending it. Only `AppendReply`, for a
reply from a runtime that never named one, falls back to the latest review, as
before drafters named one. The named answer is kept on the reply even when it read
another revision (`Message.ApprovalBasis`), and `WorkItem.ReviewOutdated` judges the
draft by it, so "Review the current revision" follows what the reply asked for,
whatever later answer about something else recorded the current diff. It resolves
the name as `ApprovalBasis` does at that moment: an answer the owner hid since
vouches for nothing, and the latest visible assessment decides instead. A Discuss answer
without a digest (from before Discuss recorded one, or one the pull request moved
under) backs nothing. An approval stands only on a draft pinned to exactly the
revision that answer read, whole: the run checks it, and `AppendReply` checks it
again, clearing the flag otherwise whatever the run sent
(`worklist.NoApprovalUnnamed` for a name that is no eligible answer). The thread's
"latest" basis (`WorkItem.ReviewedRevision`, `approvalBasisBefore`: the latest review,
or a later Discuss answer with a digest) decides only what a draft's read names for
reporting a stale revision, and what `ReviewOutdated` compares when a draft named no
answer. What gofer checks is that the answer recorded the current diff: the thread
says so in those words. Whether its model looked at the changed lines (a review, like
a Discuss answer, is shown the head and file list, with tools for the rest) is a
separate question, left to a follow-up for both.
A push changes the head, a retarget the base, and a related change merged into the
base (a stacked pull request's dependency) changes the diff while leaving both alone;
an unrelated advance of the base changes none of them, since the merge base stays put.
The drafter is told the head and base, and each assistant turn's id and the revision
it read.

An approving draft carries the diff digest it approves (`DraftReview.Diff`; without a
valid one it approves nothing). When the owner keeps the approval, the web tier sends
it with the review (`ghcomment.Review.Diff`), and `PendingReview` reads every file the
pull request lists and refuses (out of date, "draft again") unless they hash to that
digest (`ghcomment.DiffDigest`, the same formula; a test holds the two equal), every
commented path is among them, and the final read of the pull request reports as many
files as were read and the same base commit the files were read against (if the base
moved, the diff is read again, up to three times, so an unrelated advance still
creates the review and a merged dependency refuses it). A pull request now past the
3000-file cap is another diff than the one approved, so it is refused as out of date,
which offers drafting again. Both sides read files the same way, 100 a page up to GitHub's 3000,
complete only when as many were read as the pull request reports (`changed_files`),
so a comparison the workload read whole is read whole here, and one it could not is
never offered. A withheld approval clears its digest with it, so the comments beside
it stay a current, confirmable draft. So
neither a push, a retarget nor a moved merge base, before the draft or after it,
turns an approval of one diff into one of another. A pull request whose diff gofer
cannot identify gets no approval, and the reply says why.

**A stale review is always flagged, and recoverable.** The run compares the latest
review's revision with the one it read whatever the drafter answered, so a drafter
that rightly declines to approve still leaves the owner a reason: the reply says the
latest review is out of date, and which part moved ("No approval drafted" when the
drafter had proposed one). The draft reply records the revision it read too, so the
thread can tell (`WorkItem.ReviewOutdated`) and offers "Review the current revision"
(`webui.ReviewAgain`, `POST /items/review-again`): a review request appended to the
conversation, which is kept, and sent to the default model. Review all skips a
reviewed pull request and a second opinion needs another model, so without this a
single-model deployment had no way back short of clearing the conversation. The
button shows only while the latest review is older than the draft: once a review
lands after it, that review is the newer reading even if the pull request moved again
in between, so the draft is what is stale, and drafting again (offered, since a turn
now follows the draft) is the way forward, never another review of the same revision.

**The checkbox is the only source of a command.** Model-written text is stored with
every line a bot would read as a command (`/word` at the start of a line: `/lgtm`,
`/approve`, `/hold`, `/retest`, ...) made inert, its command wrapped in backticks
(`worklist.NeutralizeCommands`, in `BoundDraft`, so the preview shows the stored
text). Unchecking the approval therefore leaves no approval command in what is sent.
A path such as `/usr/bin/env` is not a command line and stays as written.

Line endings are normalized to LF first: a bot splits lines at LF, and a browser turns
a bare CR into LF before the copy button reads the text, so a CR could otherwise hide
a command from the check and reveal it in what is pasted. The text stored, previewed
and copied is the normalized one.

A GitHub `suggestion` block is applied verbatim, so its text is never altered while it
stays a suggestion: one holding a command-shaped line (a `.gitignore`'s `/dist`, say)
becomes a plain `text` code block with a note after it
(`worklist.SuggestionNote`), so the author reads the point but cannot apply edited
code. A suggestion with no such line is kept exactly. Blocks are found as Markdown
parses them (goldmark), so a suggestion nested in a list, its fence indented past
three spaces, is found too, and the note is indented to stay in its list item. The
rewrite is a fixed point.

Drafts stored before a rule existed are held to it too: `DraftReview.Current` reports
whether `BoundDraft` would store the draft unchanged today. One that is not is not
offered (the thread says to draft again, and drafting again is never counted as
redundant over it) and a confirmation of it is refused (`OfferedDraft`), so an older
draft can never send text today's rules would change. A draft already confirmed still
shows its receipt.

**GitHub's submit dialog can drop the body.** GitHub's "Finish your review" dialog can
open with an empty summary, and submitting it replaces the body gofer created, while
inline comments survive: the review looks submitted, and the approval commands never
reach Prow. gofer keeps the review pending, records the body it is about to send on
the receipt (`DraftReceipt.Body`) in the claim itself, before it contacts GitHub, and
shows it, with a copy button and that warning, in the thread's receipt (where a
confirmation and a replay land) and on the result page when one is rendered, to paste into the dialog's summary before submitting. Saving it
in the claim means a confirmation cut off after GitHub created the review (still
`creating`) shows it too. The same applies to any summary.

### Submitting from gofer

Pasting the body back is a step the owner can miss: on kubernetes/test-infra#38372 an
approval was submitted from GitHub's dialog with an empty summary, so the review's
body, summary included, was lost (Prow still applied both labels there only because
that repository counts a GitHub approval as `/lgtm` and `/approve`). So the receipt of
a created review with a summary also offers **"Submit review"** ("Submit and approve"
for a review carrying the approval commands): `POST /items/draft-review/submit`
(`webui.SubmitDraftReview`, same-origin only), which submits the pending review through
`POST /repos/{repo}/pulls/{n}/reviews/{id}/events` with the body it was created with.
The submit call sets the body to the one it is sent, so sending it again is what keeps
it. The owner can still open the review on GitHub, edit, submit or discard it there,
and the paste box stays for that path.

- **What is sent comes from the store.** The form names the item, the turn and the
  confirmation attempt (`DraftReceipt.At`); the body is the receipt's (`DraftReceipt.Body`),
  the review ID is read from the receipt's link (`DraftReceipt.ReviewID`,
  `#pullrequestreview-<id>`, so a review created before this change can be submitted
  too), and the pull request and approved revision are the draft's. It is offered
  only for the receipt the thread shows (the newest draft's, pinned to the item's pull
  request), created, with a summary (GitHub's dialog can drop only a summary, and a
  comment review needs one) and a review ID (`DraftReceipt.Submittable`), and only
  for a current draft (`DraftReview.Current`): a draft stored under older rules keeps
  its receipt read-only, since submitting would publish text today's rules would
  change. The button and the POST check the same conditions.
- **The event follows what the owner kept.** `APPROVE` when the draft approves and the
  body carries the approval commands (`DraftReceipt.SubmitsApproval`), `COMMENT`
  otherwise, and `COMMENT` on the owner's own pull request (the item's author is the
  signed-in login, or, for an item stored before gofer recorded authors, its signals
  carry `ReasonAuthor`; `webui.ownPR`), since GitHub refuses an author's approval; the
  thread says so. Requesting changes stays on GitHub. The form names the event its
  button offered (`event`), and the handler refuses, asking to confirm again, when the
  event it recomputes from the store differs (a refresh filled in the author since
  the page was shown, say).
- **Exactly the confirmed text, still pending.** `ghcomment.Client.SubmitReview` reads the
  review first (`GET …/reviews/{id}`): it must still be pending (another state is
  `ErrReviewGone`: submitted on GitHub) with exactly the body gofer created it with,
  line endings aside (`ErrReviewEdited`: the owner changed it on GitHub, so they
  submit it there). Only a state GitHub gives a submitted review (`APPROVED`,
  `COMMENTED`, `CHANGES_REQUESTED`, `DISMISSED`) is gone; a missing or unrecognized
  state is an error that leaves the receipt retryable. A 404 is `ErrReviewUnseen`, never "gone": GitHub answers 404 for a
  discarded review and for one the current access cannot read (a pending review is
  its author's only), so nothing is recorded and the owner can try again. Inline
  comments are left as they stand on GitHub.
- **Approval commands are still of the revision the reviews read.** Whenever the body
  carries them (`DraftReceipt.SubmitsApproval`), whatever the event, since Prow acts on
  `/approve` in a review body even when GitHub records a comment (the owner's own pull
  request), the same check as creation runs (`checkRevision`: the whole diff's digest, then the pull
  request open with that head and base branch, re-read if the base commit moved). A
  push since creation refuses it; the review stays pending for the owner to handle.
  That walk can take a while, so the review is read again after it, last, right
  before the submit. GitHub offers no precondition on the submit, so an edit in the
  moment between that read and the POST can still be replaced: the check is best
  effort, as close to the write as the API allows. A comment without the approval
  commands is submitted without the revision check, as GitHub's own dialog would.
- **Recorded, never repeated.** A submission, or a review GitHub shows already
  submitted, is recorded on the receipt (`DraftReceipt.Submitted`,
  `worklist.MarkDraftSubmitted`, only on that attempt's created receipt), and the
  receipt then says what became of it and offers nothing, on the thread and on the
  result page a receipt link falls back to (one `submittedReceipt` template). A
  review found already submitted keeps the saved body copyable, labeled as the text
  gofer saved: GitHub may have published it without its summary. A lost answer (a 5xx
  or a dropped response) records nothing; the next click reads the review again and
  finds it submitted. GitHub submits a review once, so two tabs racing get one
  submission and a refusal; the refused tab may record "submitted elsewhere" first,
  and the accepted tab's confirmed submission then replaces it. There is no claim
  before the call, unlike creation: the read-then-submit is idempotent on GitHub's
  side.

### Editing the text before confirming

The owner may want a comment worded their way before it goes out under their name.
The offered draft is one form: each comment's and the summary's stored text sits in
a box beside its checkbox, editable in place (there was first a separate edit mode
behind an "Edit text" button; it cost a round trip for every change, and was folded
into the selection). **"Save edits"** (`POST /items/draft-review/edit`,
`webui.EditDraftReview`, same-origin only, a `formaction` of the same form) saves the
text as the draft's (`worklist.EditDraft`, one store update) and sends nothing to
GitHub. **Create** saves the form's text the same way first, then creates the review
from the stored draft, as before. So "what is sent comes from the store" still holds,
and the owner sees exactly what Create sends before pressing it, rather than a form
whose text the server would take and transform on the way out: when gofer would store
other text than typed (`EditResult.Adjusted`), Create saves it, creates nothing, and
lands on the saved text to check (`draft_edit=held`). Text that passes unchanged is
what was typed, so it is sent at once: the edit and the confirmation's claim are
written in one store update (`worklist.EditAndClaimDraft`), so no other request ever
sees the edited draft unclaimed. A form whose text is as stored saves nothing
(`webui.draftUnchanged`: no store write). A Create that saved its page's edit records
the digest the page named on its claim (`DraftReceipt.Form`, carried through
`SettleDraft` and archive merges), so a browser's retry of that request, after a
lost answer or overlapping it (its save then finds the draft changed), and another
tab's form of that revision whose claim then finds the draft changed, is shown the
receipt and sends nothing, rather than refused as a stale page. A request naming no
revision never matches a receipt that records none.

- **Only the text.** Where each comment is anchored (path, line, side), the pull
  request, revision and patch digests it is pinned to, and the approval are not
  editable; an emptied comment is removed (with its patch digest), and a summary may
  be added where the draft had none. An edit that would leave nothing to post is
  refused: unchecking leaves a part out.
- **Bounded as drafted text is.** The edit passes `BoundDraft`: trimmed only of the
  blank lines it starts with (`trimDraftText`: blank as Markdown counts it, empty or
  spaces and tabs alone, so a line holding a nonbreaking space stays; never the
  first line's indentation,
  which makes a code block, nor anything at its end, where a fence left open makes
  trailing blank lines and spaces part of the code), LF line endings, cut to its bound, and every bot-command line made inert. The approval
  commands still come from the checkbox alone, so a typed `/approve` cannot skip the
  revision check that guards them. When gofer stored anything other than what was
  typed, the thread says so (`draft_edit=adjusted` after Save edits, `held` after a
  Create that therefore sent nothing).
- **The selection survives editing.** What the owner unchecked stays unchecked: a
  save carries the form's selection (`webui.draftSelection`, query `sel`, `c`,
  `summary`, `approve`), a surviving comment keeps its mark at its new position
  (`EditResult.Kept`, empty when no comment is left and nil only when positions are
  unknown, in which case Create sends nothing), and the summary's checkbox, always
  shown so a summary can be written where the draft had none, stays as set. An edit
  never checks the approval again. On a landing, the selection and the save's notice
  (`draft_edit`) apply only while the query names the offered draft (turn key and
  digest), so reopening an old landing after another save shows neither. Every way
  back to the thread from Create, its error pages' "Try again" (even when its first
  read fails) and the result page's
  "Back to the conversation" after a refusal included, carries the choices and the
  revision they name.
- **Each edit is a new draft.** `DraftReview.Edited` counts saved edits and is part of
  the `Digest`, so a page rendered before an edit can neither confirm nor edit (the
  `OfferedDraft` check), and an edit that changes nothing writes nothing. Only the web
  tier sets it: `AppendReply` clears whatever a run sends. An edited draft is never
  redundant (`RedraftRedundant`): an edit can remove a comment but not bring it back,
  so drafting again recovers it. Of two copies of one turn (an archive merge), the
  draft kept is the one belonging to the confirmation `mergeReceipt` keeps, else the
  more edited one (`mergeDraft`).
- **No reload over unsaved text.** While a draft is offered, even with a reply
  pending, the thread's `<noscript>` timed refreshes are held (`pageData.HoldRefresh`)
  and a manual reload is offered, which also shows a reply that landed. With script, the pollers already wait while a box holds an edit, and a
  background swap keeps the form whole while anything in it was typed; once the draft
  changes under it, the held form is retired (kept to copy, its buttons disabled).
- **Before confirming only.** A draft with a receipt is what was sent; it is not
  editable (`ErrDraftConfirmed`). After creation the review is edited on GitHub.
- **The reply keeps what was drafted.** The agent turn's text, which later runs read,
  still describes the model's draft; the owner's edits live on the structured draft,
  which no run reads.

### Once per draft

ADR 0009's bulk comment form carries a one-time key held in memory. GitHub's
one-pending-review rule alone is not enough here: it protects only while the first
review is still pending, so a replayed confirmation after the user submitted or
discarded the review on GitHub would create another. The receipt (step 7) makes a draft
confirmable once, durably: it lives on the stored turn, so it survives a restart, and a
replay finds it. A claim whose request was cut off (the process died between claim and
settle) stays `creating`; after the request deadline the thread reads it as possibly
created, never as not created. To create another review, the user drafts again.

### Revalidating the hunks, not pinning the base commit

The diff is taken against the merge base of the pull request's head and its base
branch. With the head unchanged, that merge base moves when the pull request is
retargeted, or when a related change (one sharing history with this pull request) is
merged into the base branch; either can change what a line number means, or drop a
line from the diff. The base branch's tip (`base.sha`) moves whenever anything at all
is merged into it, which usually leaves the diff unchanged, so pinning it would refuse
nearly every confirmation on a busy repository; and the API offers the merge base
itself only through the compare endpoint, whose answer carries the whole comparison.

So gofer pins the base branch (a retarget refuses outright) and checks the hunks the
review actually touches: the patch of every commented file, compared by digest with
the one the comments were anchored to. A related merge that changed those patches
refuses the review; one that left them alone, like any unrelated advance of the base,
does not.

## Consequences

- ADR 0009's rule becomes: **the write grant never leaves the web tier, and posts only
  what the user confirmed: their own comment, or the text of a draft review they
  selected, created pending, and submitted only on their own later click.** A model's
  text can now reach GitHub under the user's name, but only as a pending review only
  they can see, after they saw and chose that exact text, and only through the web
  tier; it becomes visible to others when the user submits it, on GitHub or with the
  receipt's button, which sends that same text. The workload still holds read-only tokens
  and never the write grant.
- `internal/ghcomment` makes seven kinds of call instead of three.
- A draft is as good as the model's reading of the conversation. The reply lists what
  was left out, so a missed disagreement is visible before anything is created.
- Comments are anchored to the head, base branch and patches the run read. After a
  push, a retarget, or a merge into the base that changed a commented file's patch,
  the review is refused ("draft again"), never anchored to moved lines.
- Each draft creates at most one review; starting over means drafting again. Its
  text can be edited until it is confirmed; the edit is saved as the draft, so what
  is created is still what the thread showed.
- Long threads are read through the bounded thread window (`MaxItemBytes`), as every
  converse run reads them; the oldest turns of a very long thread may be left out.
- The web and runtime images must ship together: an older runtime answers a draft
  request as an ordinary Discuss turn, with no draft.

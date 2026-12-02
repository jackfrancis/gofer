# ADR 0012 — Approve PR: approve pull requests after the bulk comment posts

Status: proposed — implemented; not yet run against real GitHub.
Date: 2026-12-01
Amends: ADR 0009 (the bulk comment can also approve), ADR 0010 (besides submitting
a pending review from its receipt, gofer submits this one other review).

## Context

The bulk comment (ADR 0009) is most often used to post Prow commands such as `/lgtm`
and `/approve` on several pull requests at once. Some repositories also read an
approving GitHub review (Prow's `review_acts_as_lgtm` / `review_acts_as_approve`), and
a reviewer often wants both: the command comment, and a recorded approval on GitHub.
Doing the second by hand means opening each pull request after gofer posted.

## Decision

When the comment asks for an approval, the comment box offers **Approve PR** beside
Post. Pressing it posts the comment, exactly as written, and then submits an approving
review of each pull request, as the user, with the same write grant.

1. **When it is offered.** `comment.ApprovalWords`: the comment holds `lgtm`,
   `approve` or `/hold cancel` in any case (lifting a hold is often the last step
   before an approval), and no line cancels one: a line whose command is `/lgtm` or
   `/approve` (any case) with `cancel` anywhere in its arguments, as Prow's approve
   plugin reads it (so `/approve no-issue cancel` cancels), or `/remove-lgtm` or
   `/remove-approve`. A line may start with spaces, which Prow does not allow: reading
   more lines as cancels only withholds the button. `static/comment.js` mirrors the rule to show the button (and a line saying
   what it does) as the user types; the server checks it again and refuses Approve PR
   for any other comment (form `action=approve`). Without script the button shows only
   on a form the radar offers again with a matching comment. Post with such a comment
   still only posts. Plain substring matching is deliberate: "disapprove" also offers
   the button, which only offers; nothing is approved unless the user presses it.
2. **Only the revision the user saw.** Each radar checkbox carries the pull request's
   head commit and base branch as the row shows them beside its number
   (`webui.approvalRevision`: the commit its CI summary was read on and the base
   branch enrich read with it, `CISummary.Base`, unless that summary is contested or
   from before a hide, or the review mark read another head). A row without both
   cannot be approved: gofer has not read what the user would approve. A refill of an
   Approve PR's box (after a refusal, or after reconnecting) re-checks a row only at
   the same revision and names the rows it left unchecked; a Post's refill keeps its
   rows by destination, since a comment does not depend on the commit. The revision is
   checked on GitHub before the batch, again right before each comment, since the
   comment is a Prow command that names no commit, and once more right before the
   approval, whose commit pins the head but not the base branch. A pull request
   found pushed to or retargeted before its comment gets neither write; one found so
   between the comment and the approval keeps the comment and is not approved.
3. **Every target must be someone else's pull request, or nothing is posted.** The web
   tier checks the items as stored (`webui.approveRefusal`: a pull request, with a
   revision). It does not judge the stored author: that is a login, which a rename or
   a reused handle can make name someone else. Then, before anything is written,
   `comment.PostAndApprove` checks each on GitHub (`ghcomment.Approvable`): the
   repository public and the grant's scopes exactly `public_repo` (the check every
   write makes), no pending review of the user's there (GitHub takes no other review
   while one is pending), the item at that number still the one the row was checked
   for (its GitHub identity, read from the issue as every comment does, ADR 0009),
   and then, read last so a push, retarget or replacement while those were read is
   seen, the pull request the same item (its node ID is the issue's), open, still at
   the head and base branch the row showed, and not opened by the user (GitHub refuses self-approval; compared
   by numeric account id, from the session's `github:<id>`). The pull request node
   that first check verified is what the rest of the batch is held to: every later
   check, the comment and the approval require it, since a row stored before GitHub's
   issue ID was recorded is identified by type and creation time, which a
   replacement can share. If any fails,
   the batch posts nothing, each failing target says why and the rest say another
   could not be approved, and the comment box reopens with the comment and selection.
   Selected items the bulk comment would skip anyway (gone, hidden, closed) are
   skipped as before, and the checks apply to the rest; the box says so.
4. **Serial order: comment, then approval.** For each target in turn, gofer posts the
   comment, and only if GitHub certainly created it, submits an APPROVE review
   (GraphQL `addPullRequestReview` with `event: APPROVE`) addressed to the pull
   request node the last check verified, never by repository and number (two pull
   requests can share a head and base, as forks can, and the number can be taken by
   another item between reads), with **no body** (the comment already carries the
   words, and a repeated body would run its Prow commands twice), and `commitOID` the
   head the row showed, so the approval is of the commit the user saw, never one
   pushed meanwhile (GitHub then shows it as an approval of an earlier commit). A comment whose answer was lost is not followed by
   an approval. Every write, approvals included, keeps the bulk comment's rules: a
   second apart, the grant read again right before each is sent (after that target's
   check, which pages through GitHub; the first comment included) (a disconnect or
   reconnect stops the batch), a 401, a rate limit or
   widened scopes stops the rest, and an approval whose answer was lost, got a 5xx, or
   does not say `APPROVED` (GraphQL answers 200 whatever happened, so the body is read
   as a comment's is, ADR 0009) is reported unknown, never "approved" or "not approved";
   an unknown answer that also carries a rate limit stops the rest, as an unknown
   comment's does. The form's
   one-time key covers the whole batch, so a resubmit approves nothing twice.
5. **The radar shows both outcomes.** Each target shows whether the comment posted and
   whether the pull request was approved (or why no approval was attempted), with links
   to both; the heading counts each.

## Consequences

- gofer submits a review it did not create as pending only here: an approval with no
  body, only from Approve PR, only after the user's own comment posted on that pull
  request, and no model is involved. Otherwise it submits only a pending review it
  created, on the owner's click on its receipt (ADR 0010); it never requests changes.
- The grant is unchanged: `public_repo` already lets a classic OAuth token or personal
  access token review public pull requests, so no new scope or connection is needed.
- An approval cannot be taken back from gofer (dismissing it on GitHub is the user's,
  or a maintainer's, to do). The box says so beside the button.
- The approval names the head the radar showed, which may be older than GitHub's by
  the time the user presses the button; then that pull request is refused (before the
  batch) or skipped (during it), and the user refreshes to see the new commits. A push
  between the last read of the pull request and the comment, a fraction of a second,
  is not caught for the comment; the approval still names the checked commit.
- The base branch is recorded with the CI summary (`CISummary.Base`, bounded on every
  write-back), and a CI write's conflict check covers it with the head (`SettleCI`),
  so two refreshes on either side of a retarget mark the summary contested rather
  than let the older base win. The web and runtime images ship together: CI stored by an older runtime has no base, and
  Approve PR refuses those rows until the next refresh reads it.

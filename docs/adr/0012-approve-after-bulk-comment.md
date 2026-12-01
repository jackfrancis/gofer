# ADR 0012 — Approve PR: approve pull requests after the bulk comment posts

Status: proposed — implemented; not yet run against real GitHub.
Date: 2026-12-01
Amends: ADR 0009 (the bulk comment can also approve), ADR 0010 ("gofer never submits
a review" now has one exception, this one).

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

1. **When it is offered.** `comment.ApprovalWords`: the comment holds `lgtm` or
   `approve` in any case, and no line cancels one (a line that is `/lgtm cancel`,
   `/approve cancel`, `/remove-lgtm` or `/remove-approve`, read as Prow reads command
   lines). `static/comment.js` mirrors the rule to show the button (and a line saying
   what it does) as the user types; the server checks it again and refuses Approve PR
   for any other comment (form `action=approve`). Without script the button shows only
   on a form the radar offers again with a matching comment. Post with such a comment
   still only posts. Plain substring matching is deliberate: "disapprove" also offers
   the button, which only offers; nothing is approved unless the user presses it.
2. **Every target must be someone else's pull request, or nothing is posted.** The web
   tier checks the items as stored (`webui.approveRefusal`: a pull request, not opened
   by the signed-in login; an item stored before its author was recorded passes to
   the next check). Then, before anything is written, `comment.PostAndApprove` checks
   each on GitHub (`ghcomment.Approvable`): the repository public and the grant's
   scopes exactly `public_repo` (the check every write makes), the pull request open
   and not opened by the user (GitHub refuses self-approval), and no pending review of
   the user's there (GitHub takes no other review while one is pending). If any fails,
   the batch posts nothing, each failing target says why and the rest say another
   could not be approved, and the comment box reopens with the comment and selection.
   Selected items the bulk comment would skip anyway (gone, hidden, closed) are
   skipped as before.
3. **Serial order: comment, then approval.** For each target in turn, gofer posts the
   comment, and only if GitHub certainly created it (a 201), submits
   `POST /repos/{repo}/pulls/{n}/reviews` with `event: APPROVE`, **no body** (the
   comment already carries the words, and a repeated body would run its Prow commands
   twice), and `commit_id` the head the check read, so the approval is of the commit
   gofer saw before posting, never one pushed meanwhile (GitHub then shows it as an
   approval of an earlier commit). A comment whose answer was lost is not followed by
   an approval. Every write, approvals included, keeps the bulk comment's rules: a
   second apart, the grant read again before each (a disconnect or reconnect stops the
   batch), a 401, a rate limit or widened scopes stops the rest, and an approval whose
   answer was lost (or got a 5xx) is reported unknown, never "not approved". The form's
   one-time key covers the whole batch, so a resubmit approves nothing twice.
4. **The radar shows both outcomes.** Each target shows whether the comment posted and
   whether the pull request was approved, with links to both; the heading counts each.

## Consequences

- gofer now submits one kind of review: an approval with no body, only from Approve
  PR, only after the user's own comment posted on that pull request. It still never
  submits a pending review it created (ADR 0010), requests changes, or writes review
  text, and no model is involved.
- The grant is unchanged: `public_repo` already lets a classic OAuth token or personal
  access token review public pull requests, so no new scope or connection is needed.
- An approval cannot be taken back from gofer (dismissing it on GitHub is the user's,
  or a maintainer's, to do). The box says so beside the button.
- The approval names the head read before the batch started, which may be a few
  seconds older than the comment for a long batch.

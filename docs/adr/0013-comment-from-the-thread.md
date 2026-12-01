# ADR 0013 — Comment from an item's thread, recorded in the conversation

Status: proposed — implemented; not yet run against real GitHub.
Date: 2026-12-01
Amends: ADR 0009 (the bulk comment can also be posted from one item's thread),
ADR 0012 (so can Approve PR).

## Context

The bulk comment (ADR 0009) and Approve PR (ADR 0012) live on the radar: check rows,
write one comment, post. A reviewer who has just discussed a pull request with the
assistant on its Discuss page has to go back to the radar, find the row and check it to
say what they decided there. And the conversation never learns what they said on
GitHub, so a later question, review or draft is asked without it.

## Decision

1. **The thread's composer has a mode.** Right above the box, a picker offers Review
   (the default: a question for the assistant, as before) or Comment. In Comment mode
   the model picker is hidden and Send posts the box on GitHub as the owner's comment
   on the thread's item. The server reads the mode (`POST /items/thread`, form
   `mode=comment`), so the picker works without script; the script only hides what the
   other mode does not use. The picker shows only while commenting is connected and the
   item is on the radar (open, not hidden); connecting stays on the radar.
2. **It is the bulk comment, for one item.** The post goes through the same code
   (`postComment`, `runBatch`): the radar's one-time form key minted with the page, the
   same-origin check, URL-encoded forms only, the item pinned by its repository and
   number (`selectionValue`), the grant re-read before the write, and the same results.
   A thread's form must name its own item and nothing else. Its outcome is shown on that
   thread only (`commentView.Thread`), and a comment that posted nothing comes back in
   the composer, in Comment mode, with the reason. Nothing is kept for after
   reconnecting: the thread says to connect on the radar.
3. **Approve PR is offered beside Send** while the comment asks for an approval
   (`comment.ApprovalWords`), on a pull request whose revision gofer can vouch for
   (`approvalRevision`), which the page shows. It runs ADR 0012's checks and order
   unchanged: the comment, then an approving review pinned to that revision.
4. **The comment is recorded in the thread** as a turn of its own role,
   `worklist.RoleComment`, carrying what became of it (`Message.Comment`: the link,
   whether GitHub's answer was lost, and the approval's outcome). A comment that
   certainly posted, or may have, is recorded; one refused before posting is not. The
   web tier alone writes it (`worklist.AppendComment`); `AppendReply` clears the field
   on any reply, and a run's write-back carries no thread.
5. **Nothing waits on it, and every model reads it as the owner's word.** Every rule
   about pending, stalled, retried or answered turns reads `RoleUser` and `RoleAgent`
   only, so a comment turn is never pending, never retried, never the "latest
   question", and never answered. Discuss, research and the review drafter read it as
   the user's words said on GitHub (`worklist.PostedCommentText`), so it counts toward
   what the conversation agreed, and like any new visible turn it makes research stale.
   The owner can hide it like any turn: hidden, it is withheld from the model, and the
   comment stays on GitHub.

## Consequences

- The web and runtime images ship together: a runtime from before this change shows a
  comment turn to the model as the assistant's own words.
- A comment turn on a hidden item is still recorded (the comment is on GitHub whatever
  the radar shows), though the thread offers no comment mode while the item is hidden.
- A comment whose answer was lost is recorded as "may not have posted": the turn says
  so, and the model reads it with that caveat.

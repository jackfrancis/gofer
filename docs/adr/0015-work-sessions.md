# ADR 0015 — Work sessions: a conversation about the items a filter selects

Status: proposed — implemented.
Date: 2026-12-09

## Context

Discuss is a conversation about one item. Questions about several at once ("which of
marosset's CAPZ pull requests should I look at first?", "what do these flaky-test
issues have in common?") had nowhere to go: the user opened each item's thread and
compared the answers themselves.

The radar already narrows to such a set: the project, label and author filters, and
the title search. What the user wants to discuss is exactly what the radar shows
under them. The conversation should be found again under the same filters, and it
should not drift: a conversation about three pull requests must not quietly become one
about four because a refresh brought one in.

## Decision

1. **A work session is identified by what it is about** (`internal/worksession`): the
   filter inputs (projects, labels, authors, each "all" or a set of keys; the title
   search, trimmed and lowercased as `search.js` matches it) and the items they
   selected when it started, each by worklist ID and `worklist.Identity`, in no order.
   `worksession.Key` is a digest of both. A title, rank, CI or comment change keeps
   the key; an item joining or leaving changes it, and so does another filter or
   search. A session never follows its filter to new items.

2. **The items are the radar's ranked and Waiting rows** the filters and search select,
   not the hidden section and not the references attached under rows. A session covers
   1 to `MaxItems` (50) items; over that the box asks for narrower filters, since each
   turn hands the model a summary of every item.

3. **The box sits atop the radar**, under "Comment on selected items", with the
   Discuss composer's Model and Effort pickers. The server renders it for the filters
   and no search; the title search lives only in the browser, so `static/session.js`
   reads the box again (`GET /sessions/panel`, the filters as the bulk forms post them,
   and `q`) whenever the search changes, after a background swap (the box is a
   `data-swap-keep` island), and every 3s while a reply is pending. It never replaces
   the box while the user has typed in it. Without script the search is hidden, so the
   server's render is the right box.

4. **A send names the session it was rendered for.** The form posts the filters, the
   search and the key. The server works out the items those filters select now and
   sends nothing if they make another key (a refresh landed): the message is offered
   back, never added to a conversation about other items. From a session's own page
   the form names the session, which keeps its original items.

5. **A session run is a `github-converse` run naming the session** (run parameter
   `session`, `ingest.SessionParam`, with `turn`), so no new task needs registering
   with AEI. It reads `GET /agent/session` (the turn's window, `worksession.Window`,
   and the members' stored state through `RunPolicy.ClassifyReads`, a member whose ID
   now holds another GitHub item left out) and answers through
   `POST /agent/session/reply` (`Session.ApplyReply`: once per turn, dropped when the
   turn is gone). The model (`llm.Converser.SessionReply`) gets the filters and a
   one-line summary per item (state, author, priority and axes, rationale, why it is on
   the radar, waiting, labels, CI, the user's review), delimited as data, and the same
   read-only GitHub tools as Discuss, told to name the repository in every call and to
   look up only what the question needs.

6. **A session is read-only.** It writes no item, no research adjustment, no score and
   nothing on GitHub; Reset Conversations leaves sessions alone.

7. **Sessions are kept per owner**, at most `MaxSessions` (200): starting one past it
   drops the least recently active. SQLite stores each in `work_sessions` (migration
   5) with its listing apart from the thread, so the Work Sessions page reads no
   thread. Without `DATA_DIR` they are in memory. A thread holds at most `MaxTurns`.

8. **The Work Sessions page** (`/sessions`, linked beside Reset Conversations) lists
   every session, most recently active first, with its filters, its items and its
   first message, each linking to its page (`/sessions/view`), which shows the same and
   the whole conversation, continues it, says when the radar now shows other items for
   the same filters, and offers Retry for a turn no run is answering. Delete removes
   one.

## Consequences

- The web and runtime images ship together: an older runtime finds no item in a
  session run and fails it, which the page shows as an answer that never came (Retry).
- A pending turn is judged as a Discuss turn is: pending for `reviewStaleAfter` or while
  the gate says its run is live (`Ingestor.SessionRunning`, asking the backend once),
  else stalled. The gate keeps these records in memory.
- A run the backend certainly refused takes the message back out of the session and
  offers it to send again; an unknown outcome keeps it, for Retry.
- The search is matched on the server by the same rule as the browser's
  (case-insensitive substring after `strings.ToLower`); a title the two lowercase
  differently can only make a send refused, never send it about other items.

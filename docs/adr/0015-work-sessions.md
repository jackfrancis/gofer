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
   `data-swap-keep` island), and every 3s while a reply is pending. Because the box is
   kept through a swap, the filters it reads with come from the radar's own render
   (`[data-session-scope]`, outside the box), never from the box. It never replaces the
   box while the user has typed in it, and never loses what the user did in it: a new
   render of the box takes the composer's text and its Model and Effort choices as they
   are when it lands (never as they were when it was asked for), only the latest read's
   answer is put on screen, and when the box must be read again before a send (the
   search, the filters or the rows moved on) the text stays in the composer, still
   editable, until a new one takes it; a new box without a composer (no items, too
   many) shows it as unsent, holding the Model and Effort choices with it, until one
   can. Whenever a read lands, the box is read again if what the page shows moved on
   meanwhile, since a change made while a read is out cannot start one of its own. A search longer
   than `MaxSearchBytes` starts no session (it is refused, not cut, so the page and the
   server agree on what it matches), and the script reads the box again only when what
   the page shows changed, never because the server spelled the search differently.
   Without script the search is hidden, so the server's render is the right box.

4. **A send is about what the user saw, as the account that saw it.** Each radar row
   carries a token of its item (`data-member`, `worksession.Token`: a digest of its ID
   and identity) and the title it shows (`data-member-title`), on the item's own row,
   never its group: a background swap keeps a row the user holds whole while it
   updates the group around it, so the token is always the item on screen. Every read of the box and every send names the rows the page shows
   for the search (`shown`; session.js reads them from the page, a page without script
   sends the box's own). The box and the send both work from a fresh store read, which
   can be newer than the page (a refresh landed before the radar swapped), so when the
   rows shown are not the items gofer selects now (`TokensAgree`) the box offers no
   composer and says the page is behind (session.js swaps the radar in, once per
   state), and a send is refused, its text offered back. The form also posts the
   filters, the search and the key, and the server sends nothing if the items make
   another key. Every session form and read also names the account the page was
   rendered for (`account`); one naming another account (a tab signed in as someone
   else since) saves, sends, deletes and echoes nothing. From a session's own page the
   form names the session, which keeps its original items.

5. **A session run is a `github-converse` run naming the session** (run parameter
   `session`, `ingest.SessionParam`, with `turn`), so no new task needs registering
   with AEI. It reads `GET /agent/session`: the turn's window (`worksession.Window`)
   and one summary per member (`worksession.ReadBriefs`), which the web tier writes
   from the stored items read through `RunPolicy.ClassifyReads`, never the items
   themselves. The read is a bounded representation (`worksession.NewRead`): members
   carry only their repository, number, type and title, each cut; the filters are
   cut; each summary is at most `MaxBriefBytes`; and the history is measured as
   encoded, the oldest dropped while the whole read would exceed `MaxReadBytes`
   (2 MiB, inside the plane's 8 MiB cap), however large the stored session is. A summary (state, author, priority and axes,
   rationale, why it is on the radar, waiting, labels, CI, the user's review) leaves out
   the item's research adjustment: research is derived from Discuss turns, and the read
   holds no thread to check them still visible (`ResearchReflectsVisibleThread`), so a
   rationale from a turn the owner hid never reaches the model. An item whose last word
   asks nothing of anyone is described as nothing pending, as the radar labels it,
   never as waiting on others. A member whose ID is
   gone or now holds another GitHub item is marked unavailable, and the model is told
   not to look it up: its address may name the other item. The run answers through
   `POST /agent/session/reply` (`Session.ApplyReply`: once per turn, dropped when the
   turn is gone). The model (`llm.Converser.SessionReply`) gets the filters and those
   summaries, delimited as data, and the same read-only GitHub tools as Discuss, told to
   name the repository in every call and to look up only what the question needs.

6. **A session is read-only.** It writes no item, no research adjustment, no score and
   nothing on GitHub; Reset Conversations leaves sessions alone.

7. **Sessions are kept per owner**, at most `MaxSessions` (200). A session a first
   send creates is provisional (`Session.Provisional`) until a dispatch of a turn it
   holds is known not refused (accepted or unknown): then it is confirmed and the least
   recently active confirmed sessions past the bound go (`Store.Evict`, `Evictable`).
   Any send confirms it, from the radar or the session's own page, so a follow-up
   accepted while the first send's dispatch is out keeps the conversation if that first
   send is then refused. Only a session still holding that send's turn is confirmed,
   and only the send that confirms it evicts: a session deleted and started again under the same filters has the same key,
   so a late dispatch of the deleted one never confirms its replacement. Everything a
   send does after its dispatch (taking a refused turn back, confirming, evicting) runs
   detached from the request, bounded (`sessionCleanupTimeout`), so a browser that
   leaves never strands a refused turn. Eviction
   neither counts nor drops a provisional session, so two first sends overlapping at the
   bound, one refused, still leave `MaxSessions`; one left provisional longer than any
   send takes (the web tier stopped mid-send) counts again. A session is stored only
   with its conversation: a send the backend refused takes its turn back, and a session
   left with no turn is removed, so a refused send costs no saved conversation. SQLite stores each in `work_sessions` (migration
   5) with its listing apart from the thread, so the Work Sessions page reads no
   thread. Without `DATA_DIR` they are in memory. A thread holds at most `MaxTurns`.

8. **The Work Sessions page** (`/sessions`, linked beside Reset Conversations) lists
   every session, most recently active first, with its filters, its items and its
   first message, each linking to its page (`/sessions/view`), which shows the same and
   the whole conversation, continues it, says when the radar now shows other items for
   the same filters, and offers Retry for a turn no run is answering. Retry sends the
   turn to the model it was first sent to (`Session.Choices`, by turn), offered first
   in its own model picker. Delete removes one.

## Consequences

- The web and runtime images ship together: an older runtime cannot read a session
  run's summaries and fails it, which the page shows as an answer that never came
  (Retry).
- A pending turn is judged as a Discuss turn is: pending for `reviewStaleAfter` or while
  the gate says its run is live (`Ingestor.SessionRunning`), else stalled. The gate
  keeps these records in memory. A page's first render (the radar, a session's page)
  asks the backend nothing: a run the gate records as live is shown pending, so a slow
  controller never delays the radar. The box's own poll, a session page's no-script
  refresh (`check=1`) and Retry ask it, bounded by `sessionProbeTimeout` (5s). A run
  found ended may have answered while it was asked about, so the session is read again
  before the turn is shown as stalled, and the page shows that read. That read decides:
  stalled (and retryable) only when it succeeds and still holds the same unanswered
  turn; a failed read leaves the turn pending for the next read, and a session that
  read finds gone is never retried. On a session's page, a read answered 404 (the
  session was deleted, here or in another tab) ends the box's polling for good: it says
  so and links back to Work Sessions. On the radar a 404 means work sessions were
  turned off: the composer is replaced by a note, so no Send posts into nothing, and a
  send from an older page offers its text back. A failed store read is never a missing
  session: the box's read answers 503 and is tried again, the radar's render shows the
  box as unread (no composer, polling), and a session's page is an error to retry.
  A failed box read is tried again whether or not a reply is pending (the box on
  screen may be about another search than the page shows), waiting 2s, doubling to at
  most 30s, reset by a read that succeeds; meanwhile the reply poll waits, so only the
  backoff reads. The read retried is the one that failed: Send's read for what the page
  shows carries the typed text into the new box, so it is retried with the text kept,
  where an ordinary read waits for an empty composer. That wait has its own timer, so
  a search update after Send never cancels Send's retry; only a newer read that
  starts takes over from it, and a retry never moves the focus. A composer the user
  is in when any read replaces the box keeps the focus, caret and selection in the
  new one. Text the user wrote is always kept to copy.
- A run the backend certainly refused takes the message back out of the session and
  offers it to send again; an unknown outcome keeps it, for Retry.
- The search is matched on the server by the same rule as the browser's
  (case-insensitive substring after `strings.ToLower`); a title the two lowercase
  differently makes the rows disagree, so the box says the page is behind and offers
  nothing to send (a swap cannot settle it, so it is asked once), never a session about
  other items.

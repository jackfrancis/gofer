package worklist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// A run never reads the whole worklist: the threads grow without bound, and the agent
// plane caps a response at 8 MiB. It reads one item, with a window of its thread
// (ReadItem, GET /agent/worklist/item), or a Selection of items without their threads
// (SelectFrom, GET /agent/worklist/select). Every read is bounded by count and by
// encoded size, whatever the stored data holds: an item too large to read whole is
// projected (Project), and an oversized message is cut (ThreadWindow). The same
// functions serve the in-process sink and the agent plane, so the bounds hold on
// every backend.
const (
	// MaxSelectLimit bounds the items in one selection page and the N of a top-N
	// read. A larger request is clamped to it.
	MaxSelectLimit = 1000
	// MaxSelectBytes bounds the encoded items in one selection page. A page that
	// would pass it ends early, with a cursor to the rest; each item is at most
	// MaxBriefBytes (Project), so every page fits. It leaves half the agent plane's
	// 8 MiB response limit as headroom.
	MaxSelectBytes = 4 << 20
	// MaxItemBytes bounds the encoded item ReadItem returns, thread window included
	// (ThreadWindow).
	MaxItemBytes = 4 << 20
	// MaxSelectIDs bounds the items a Selection may name (Selection.IDs): an item
	// refresh names at most ingest's maxRefreshItems.
	MaxSelectIDs = 100
)

// Selection names a bounded read of one owner's items, without their threads.
// Enrichment and ingest page through every item; ranking reads the top N.
type Selection struct {
	// Open keeps only items on the radar (WorkItem.OnRadar): not retired
	// (Meta.CompletedAt unset) and not hidden by the owner, whose hidden items get no
	// enrichment or ranking.
	Open bool
	// After is the cursor of the page to read: empty for the first, then the next
	// value the previous page returned.
	After string
	// Limit bounds a page of a paged read, which runs in ID order (keyset paging:
	// an item added or removed between pages neither shifts nor repeats the rest).
	// Zero, or more than MaxSelectLimit, is MaxSelectLimit.
	Limit int
	// Top, when > 0, reads the Top items with the highest baseline score
	// (BaselineScore(item, now).Rank, without the model signals a ranking pass
	// replaces, which may rest on a classification since changed),
	// highest first, instead of paging by ID; Limit is ignored. It leaves out items
	// awaiting their post-unhide refresh (Metadata.AwaitingRefresh), which hold no
	// signals to rank yet, and items waiting on someone else (WorkItem.Waiting). Equal scores keep the store's first-insertion order. It is clamped to
	// MaxSelectLimit, and its pages are positions in that ranking, so a score that
	// changes between pages can shift an item across a page boundary: a reader
	// drops an ID it already has.
	Top int
	// IDs, when not empty, keeps only the items it names (an item refresh's passes,
	// which read a few items without their threads). At most MaxSelectIDs.
	IDs []string
}

// normalized applies the bounds every selection is held to.
func (sel Selection) normalized() Selection {
	if sel.Top > 0 {
		return Selection{Open: sel.Open, After: sel.After, Top: min(sel.Top, MaxSelectLimit), IDs: sel.IDs}
	}
	sel.Top = 0
	if sel.Limit <= 0 || sel.Limit > MaxSelectLimit {
		sel.Limit = MaxSelectLimit
	}
	return sel
}

// Select applies sel to an owner's items and returns the page and the cursor of the
// next one (empty when this page is the last). It copies what it returns, without
// threads and projected to MaxBriefBytes; items is not changed. A page holds at least
// one item when any remain, and at most MaxSelectBytes of them.
func Select(items []WorkItem, sel Selection, now time.Time) (page []WorkItem, next string) {
	sel = sel.normalized()
	out := make([]WorkItem, 0, len(items))
	for _, it := range items {
		if len(sel.IDs) > 0 && !slices.Contains(sel.IDs, it.ID) {
			continue
		}
		if sel.Open && !it.OnRadar() {
			continue
		}
		if sel.Top > 0 && it.Meta.AwaitingRefresh {
			// Unhidden, with no GitHub signals yet (a partial fetch may have missed it):
			// a ranking now would rest on nothing, and outlive the refresh that fills it
			// in if that pass's ranking fails. It is ranked once a refresh writes it.
			continue
		}
		if _, waiting := it.Waiting(); sel.Top > 0 && waiting {
			// Listed apart from the ranking (Resolution.Waiting): a model proposal would
			// refine an order the user is not acting on. Leaving it out here, before
			// the cutoff, gives its slot to the next item that is the user's turn.
			continue
		}
		out = append(out, it)
	}
	if sel.Top > 0 {
		// Rank by the whole item: projection would shorten the signals the score reads
		// (a label past the cut), so it runs only on what is selected.
		rank := make(map[string]float64, len(out))
		for _, it := range out {
			rank[it.ID] = BaselineScore(it, now).Rank
		}
		// Stable on ties: a fresh backfill stores the most recently active work
		// first, so a tied cutoff favors fresh work.
		slices.SortStableFunc(out, func(a, b WorkItem) int { return cmp.Compare(rank[b.ID], rank[a.ID]) })
		out = out[:min(len(out), sel.Top)]
		offset, _ := strconv.Atoi(sel.After) // ParseSelection rejects a bad one
		if offset < 0 || offset > len(out) {
			offset = len(out)
		}
		out = projectAll(out[offset:])
		n := fitBytes(out, MaxSelectBytes)
		if n < len(out) {
			next = strconv.Itoa(offset + n)
		}
		return out[:n], next
	}
	slices.SortFunc(out, func(a, b WorkItem) int { return cmp.Compare(a.ID, b.ID) })
	i, _ := slices.BinarySearchFunc(out, sel.After, func(it WorkItem, id string) int { return cmp.Compare(it.ID, id) })
	for i < len(out) && out[i].ID <= sel.After {
		i++
	}
	out = out[i:]
	page = projectAll(out[:min(len(out), sel.Limit)])
	n := fitBytes(page, MaxSelectBytes)
	if n < len(out) {
		next = page[n-1].ID
	}
	return page[:n], next
}

// projectAll returns a copy of items, each projected (Project): without its thread
// and cut to MaxBriefBytes. The read cursors stay: they are not bodies.
func projectAll(items []WorkItem) []WorkItem {
	out := make([]WorkItem, len(items))
	for i, it := range items {
		out[i] = Project(it)
	}
	return out
}

// fitBytes returns how many of items, from the start, fit in budget bytes of JSON —
// at least one, so a page always makes progress (each item is projected, so one
// item is far under the budget).
func fitBytes(items []WorkItem, budget int) int {
	used := 0
	for i, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			b = nil
		}
		used += len(b) + 1
		if used > budget && i > 0 {
			return i
		}
	}
	return len(items)
}

// SelectFrom applies sel to the owner's items in store, reading only what the
// selection needs: a paged read fetches the page's rows after the cursor, a top-N
// read the owner's items without threads. The items a selection names (IDs) are
// filtered by the store, before its page limit: filtered after it, a page of other
// items would hide the named ones and end the read with no cursor.
func SelectFrom(ctx context.Context, store Store, ownerID string, sel Selection, now time.Time) ([]WorkItem, string, error) {
	sel = sel.normalized()
	q := BriefQuery{Open: sel.Open, IDs: sel.IDs}
	if sel.Top == 0 {
		// One row past the page tells Select whether another page follows.
		q.After, q.Limit = sel.After, sel.Limit+1
	}
	items, err := store.Briefs(ctx, ownerID, q)
	if err != nil {
		return nil, "", err
	}
	page, next := Select(items, sel, now)
	return page, next, nil
}

// BriefQuery names the items Store.Briefs returns, without their threads.
type BriefQuery struct {
	// Open keeps only items on the radar (WorkItem.OnRadar): neither retired nor
	// hidden.
	Open bool
	// IDs, when not empty, keeps only the items it names, before Limit applies.
	IDs []string
	// With Limit > 0, Briefs returns up to Limit items whose ID sorts after After,
	// in ID order. Otherwise it returns every item, in first-insertion order.
	After string
	Limit int
}

// ApplyBriefQuery is Store.Briefs over items already in memory (in first-insertion
// order): the reference the stores' own implementations match.
func ApplyBriefQuery(items []WorkItem, q BriefQuery) []WorkItem {
	out := make([]WorkItem, 0, len(items))
	for _, it := range items {
		if len(q.IDs) > 0 && !slices.Contains(q.IDs, it.ID) {
			continue
		}
		if q.Open && !it.OnRadar() {
			continue
		}
		if q.Limit > 0 && it.ID <= q.After {
			continue
		}
		it.Thread = nil
		out = append(out, it)
	}
	if q.Limit > 0 {
		slices.SortFunc(out, func(a, b WorkItem) int { return cmp.Compare(a.ID, b.ID) })
		out = out[:min(len(out), q.Limit)]
	}
	return out
}

// LatestUserTurn is the turn an item read (ReadItem, ThreadWindow) is given to name
// the stored thread's newest user turn. It is never a turn's key: those are
// generated IDs or "pos:N".
const LatestUserTurn = "@latest-user"

// ReadItem returns the owner's item with id and a window of its thread
// (ThreadWindow) that keeps the turn named by turn, at most MaxItemBytes encoded. ok
// is false if the owner has no such item: another owner's item is never found.
//
// A turn named by its own ID that the row at id does not hold may have moved with its
// conversation (a rename, MergeRunItems) after the run was dispatched: the read then
// returns the row holding it among those recording the same GitHub issue ID
// (movedTurnCandidates, as a reply is routed, replyTarget), under that row's ID, so
// the run answers the turn where it is now. Only a live row is such an address: an
// archive (ArchivedID) still names the path another item took, so a run reading it
// would read that item's GitHub context; a turn held only there is not found here
// (the run has nothing to answer), though a reply already computed is still routed to
// it. Only a missing turn costs the lookup.
//
// A target the owner cleared with Hide all (clearedTarget) is not served: the read
// holds the item with no thread, so a run of any runtime finds nothing to answer and
// sends nothing to a model, a worker dispatched before the clear included.
func ReadItem(ctx context.Context, store Store, ownerID, id, turn string) (WorkItem, bool, error) {
	if IsArchivedID(id) {
		// An archive's path is another item's now: a run reading it would take that
		// item's GitHub context as this one's. It is not served (the run finds
		// nothing to answer); a reply already computed is still routed to it.
		return WorkItem{}, false, nil
	}
	it, ok, err := store.Get(ctx, ownerID, id)
	if err != nil {
		return WorkItem{}, false, err
	}
	if movableTurn(turn) && (!ok || !holdsTurnID(it, turn)) {
		moved, found, err := movedTurnRow(ctx, store, ownerID, id, turn)
		if err != nil {
			return WorkItem{}, false, err
		}
		if found {
			it, ok = moved, true
		}
	}
	if !ok {
		return WorkItem{}, false, nil
	}
	if clearedTarget(it, turn) {
		bare := it
		bare.Thread = nil
		return ThreadWindow(bare, "", MaxItemBytes), true, nil
	}
	return ThreadWindow(it, turn, MaxItemBytes), true, nil
}

// clearedTarget reports whether turn (a key, or LatestUserTurn resolved against the
// whole thread) names a user turn of it that Hide all cleared: hidden, marked
// Message.HiddenByAll. No run answers such a turn (ReadItem, agent.turnToAnswer).
func clearedTarget(it WorkItem, turn string) bool {
	var (
		i  int
		ok bool
	)
	switch turn {
	case "":
		return false // research: its window never holds a hidden turn
	case LatestUserTurn:
		i, ok = it.LastUserTurn()
	default:
		i, ok = it.TurnIndex(turn)
	}
	return ok && it.Thread[i].Role == RoleUser && it.Thread[i].Hidden && it.Thread[i].HiddenByAll
}

// movedTurnRow finds the live row holding turn among those a conversation addressed
// to id may have moved to (movedTurnCandidates), reading rows without threads to find
// them. Archives are skipped: their path is not the item's address.
func movedTurnRow(ctx context.Context, store Store, ownerID, id, turn string) (WorkItem, bool, error) {
	briefs, err := store.Briefs(ctx, ownerID, BriefQuery{})
	if err != nil {
		return WorkItem{}, false, err
	}
	for _, cand := range movedTurnCandidates(briefs, id) {
		if IsArchivedID(cand) {
			continue
		}
		it, ok, err := store.Get(ctx, ownerID, cand)
		if err != nil {
			return WorkItem{}, false, err
		}
		if ok && holdsTurnID(it, turn) {
			return it, true, nil
		}
	}
	return WorkItem{}, false, nil
}

// ThreadWindow returns a copy of item, projected (Project), whose thread is cut so
// the whole encoded item is at most budget bytes: one long conversation, or one
// oversized message, cannot outgrow a read. A key or reply link that a turn's
// position implied (TurnKey, a legacy reply) is first written into the turn, so the
// window answers TurnKey, Answered and ReplyTo for its turns as the whole thread
// does, and a reply keyed from it lands on the right stored turn.
//
// With turn naming a user turn (a Discuss run), the window is what answering it
// needs. If the stored thread already answers it, the window is the turn and its
// first reply, so the run sees it is done. Otherwise it is the turn and, before it,
// as many of the visible turns as fit, newest first; turns after it are left out
// (none of them answers it, and the model sees only what precedes it). For a
// synthesis request, the reviews it weighs (Message.Reviews) are kept before any
// other turn. A draft-review request names the latest review before it and carries
// the revision that review recorded (WorkItem.DraftBasis), whether or not the
// review fits.
//
// LatestUserTurn names the stored thread's newest user turn (a Discuss run
// dispatched without a turn answers it), resolved here against the whole thread,
// so the window is built for it as for a named turn. A window of the newest turns
// could hold only later replies and lose the question.
//
// Without a turn (research), the window is the newest visible turns that fit, oldest
// first: a hidden turn is withheld from the model, so it is not sent at all, and so
// is a comment whose outcome is not known yet (Message.WithheldFromModel), in every
// window.
//
// A turn the window must keep that does not fit is cut (truncateMessage), with a
// note saying so.
func ThreadWindow(item WorkItem, turn string, budget int) WorkItem {
	full := item
	th := slices.Clone(item.Thread)
	for i := range th {
		th[i].ID = full.TurnKey(i)
		th[i].Draft, th[i].DraftReceipt = nil, nil // a run reads a draft's summary (its Content), never the draft itself
		if th[i].Role == RoleAgent && th[i].ReplyTo == "" && th[i].Notice == "" && i > 0 && full.Thread[i-1].Role == RoleUser {
			th[i].ReplyTo = full.TurnKey(i - 1)
		}
	}
	out := Project(item)
	left := budget - encodedSize(out) - len(`,"thread":[]`)
	if len(th) == 0 || left <= 0 {
		return out
	}
	keyed := item
	keyed.Thread = th
	if turn == LatestUserTurn {
		turn = ""
		if i, ok := keyed.LastUserTurn(); ok {
			turn = th[i].ID
		}
	}
	var window []Message
	if anchor, ok := keyed.TurnIndex(turn); turn != "" && ok && th[anchor].Role == RoleUser {
		if reply, answered := keyed.replies()[th[anchor].ID]; answered {
			ask := truncateMessage(th[anchor], left/2)
			window = []Message{ask, truncateMessage(th[reply], left-messageSize(ask))}
		} else {
			if th[anchor].Kind == KindSynthesisRequest && len(th[anchor].Reviews) == 0 {
				// A synthesis request stored before it named its reviews: name the ones it
				// compares now, from the whole thread, before the budget trims it, so a
				// review that does not fit makes the run decline (SynthesisInputs)
				// instead of leaving a smaller comparison it cannot tell from the whole.
				th[anchor].Reviews = keyed.synthesisReviews(anchor, keyed.replies())
			}
			if th[anchor].Kind == KindDraftReviewRequest {
				// The thread's share of a draft's read does not depend on the item's
				// other fields (a CI summary, labels), which change without the
				// conversation changing: it is what is left beside the largest item a
				// read carries (MaxBriefBytes). So the store, rebuilding the read to
				// judge an approval (readsReviewWhole), rebuilds the read the run got
				// while the visible thread is the same, and no read of an older web tier
				// (whose share was at least that) held less. A budget too small for
				// that reserve (tests only) keeps the ordinary share.
				if fixed := budget - MaxBriefBytes - len(`,"thread":[]`); fixed > 0 {
					left = min(left, fixed)
				}
				// A draft approves only the revision the latest review before it read,
				// and only on a read of the whole visible conversation: the request
				// carries the review into the read (DraftBasis), so the run can tell a
				// review that did not fit from none, and a stale revision from a read
				// cut short. The turns themselves are the ordinary newest-first window:
				// keeping the review out of order would push out a later word that
				// disagrees with it.
				th[anchor].Reviews, th[anchor].Head, th[anchor].Base, th[anchor].Diff = nil, "", "", ""
				th[anchor].BasisNamed = true
				if j := keyed.approvalBasisBefore(anchor); j >= 0 {
					r := th[j].revision()
					th[anchor].Reviews = []string{th[keyed.requestOf(j)].ID}
					th[anchor].Head, th[anchor].Base, th[anchor].Diff = r.Head, r.Base, r.Diff
				}
			}
			// A turn kept after visible turns left out is marked (Message.Omitted):
			// room for one mark, and two more for each turn kept out of order (a
			// synthesis's reviews), is reserved with it.
			const mark = len(`,"omitted":true`)
			ask := th[anchor]
			if messageSize(ask)+mark > left {
				ask = truncateMessage(ask, left/2)
			}
			used := messageSize(ask) + mark
			keep := map[int]bool{}
			// A synthesis request weighs the reviews it names (Message.Reviews): they
			// go in first, each request with its answer, so a long discussion since
			// cannot push them out. One that is hidden, or does not fit, is left out,
			// and the run declines (SynthesisReady).
			if th[anchor].Kind == KindSynthesisRequest {
				replies := keyed.replies()
				for _, k := range keyed.synthesisReviews(anchor, replies) {
					q, ok := keyed.TurnIndex(k)
					a, answered := replies[k]
					if !ok || !answered || q >= anchor || a >= anchor || th[q].Hidden || th[a].Hidden {
						continue
					}
					if s := messageSize(th[q]) + messageSize(th[a]) + 4*mark; used+s <= left {
						used += s
						keep[q], keep[a] = true, true
					}
				}
			}
			for i := anchor - 1; i >= 0; i-- {
				if th[i].WithheldFromModel() || keep[i] {
					continue // withheld from the model, or already in
				}
				s := messageSize(th[i])
				if used+s > left {
					break
				}
				used += s
				keep[i] = true
			}
			// A kept turn after visible turns that did not fit (since the kept turn
			// before it, or the start of the thread) is marked: the read is not whole
			// there (WorkItem.OmitsTurns). A hidden turn left out is no gap: it is
			// withheld from the model anyway.
			gap := false
			for i := 0; i < anchor; i++ {
				switch {
				case keep[i]:
					m := th[i]
					m.Omitted = gap
					window = append(window, m)
					gap = false
				case !th[i].WithheldFromModel():
					gap = true
				}
			}
			ask.Omitted = gap
			window = append(window, ask)
		}
	} else {
		used := 0
		for i := len(th) - 1; i >= 0; i-- {
			m := th[i]
			if m.WithheldFromModel() {
				continue // withheld from the model, as research never sends it
			}
			s := messageSize(m)
			if used+s > left {
				if len(window) > 0 {
					break
				}
				m = truncateMessage(m, left)
				s = messageSize(m)
			}
			used += s
			window = append(window, m)
		}
		slices.Reverse(window)
	}
	out.Thread = window
	return out
}

// readsReviewWhole reports whether a run's read of the draft-review request at i,
// as ReadItem serves it, holds the latest review before it and every visible turn
// before the request (DraftBasis.Read).
func (w WorkItem) readsReviewWhole(i int) bool {
	key := w.TurnKey(i)
	win := ThreadWindow(w, key, MaxItemBytes)
	k, ok := win.TurnIndex(key)
	return ok && win.DraftBasis(k).Read
}

// truncationNote ends a message cut to fit a read.
const truncationNote = "\n\n[gofer: this message was cut from %d bytes to fit a read]"

// truncateMessage returns m cut to at most budget encoded bytes (messageSize). It
// cuts the content, ending it with a note that says so; if even the empty message
// does not fit, it returns it without content.
func truncateMessage(m Message, budget int) Message {
	if messageSize(m) <= budget {
		return m
	}
	original := len(m.Content)
	note := fmt.Sprintf(truncationNote, original)
	content := m.Content
	n := budget - messageSize(Message{ID: m.ID, ReplyTo: m.ReplyTo, Role: m.Role, Model: m.Model, Kind: m.Kind, Verdict: m.Verdict, Reviews: m.Reviews, Attempt: m.Attempt, Hidden: m.Hidden, HiddenByAll: m.HiddenByAll, Notice: m.Notice, Comment: m.Comment, Head: m.Head, At: m.At}) - len(note)
	for range 64 {
		if n <= 0 {
			break
		}
		m.Content = truncateUTF8(content, n) + note
		size := messageSize(m)
		if size <= budget {
			return m
		}
		// JSON escaping can make the content longer than its bytes: shrink in
		// proportion to the overshoot.
		n = min(n-1, int(float64(n)*float64(budget)/float64(size)))
	}
	m.Content = ""
	return m
}

// messageSize is a turn's encoded size in a thread, separator included.
func messageSize(m Message) int { return encodedSize(m) + 1 }

// Find returns a copy of the item with id, thread included, and whether it is in
// items.
func Find(items []WorkItem, id string) (WorkItem, bool) {
	for _, it := range items {
		if it.ID == id {
			it.Thread = slices.Clone(it.Thread)
			return it, true
		}
	}
	return WorkItem{}, false
}

// Query is the query a Selection travels as on GET /agent/worklist/select.
func (sel Selection) Query() url.Values {
	q := url.Values{}
	if sel.Open {
		q.Set("open", "1")
	}
	if sel.After != "" {
		q.Set("after", sel.After)
	}
	if sel.Top > 0 {
		q.Set("top", strconv.Itoa(sel.Top))
	} else if sel.Limit > 0 {
		q.Set("limit", strconv.Itoa(sel.Limit))
	}
	for _, id := range sel.IDs {
		q.Add("id", id)
	}
	return q
}

// ParseSelection reads a Selection from a GET /agent/worklist/select query. The
// bounds are applied when the selection is read (SelectFrom), not here.
func ParseSelection(q url.Values) (Selection, error) {
	var sel Selection
	switch q.Get("open") {
	case "", "0":
	case "1":
		sel.Open = true
	default:
		return Selection{}, errors.New("worklist: open must be 0 or 1")
	}
	for name, dst := range map[string]*int{"top": &sel.Top, "limit": &sel.Limit} {
		v := q.Get(name)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Selection{}, errors.New("worklist: " + name + " must be a non-negative integer")
		}
		*dst = n
	}
	if ids := q["id"]; len(ids) > 0 {
		if len(ids) > MaxSelectIDs {
			return Selection{}, fmt.Errorf("worklist: at most %d ids", MaxSelectIDs)
		}
		for _, id := range ids {
			if id == "" {
				return Selection{}, errors.New("worklist: an empty id")
			}
		}
		sel.IDs = slices.Clone(ids)
	}
	sel.After = q.Get("after")
	if sel.Top > 0 && sel.After != "" {
		if n, err := strconv.Atoi(sel.After); err != nil || n < 0 {
			return Selection{}, errors.New("worklist: a top-N cursor must be a non-negative integer")
		}
	}
	return sel, nil
}

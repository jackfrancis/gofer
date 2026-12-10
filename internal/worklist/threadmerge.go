package worklist

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// mergeConversations returns the one conversation of several copies of an item (its
// archives, or a row archived onto a key that already keeps one): the thread holding
// every turn any copy holds, once, and its read cursor (ThreadReadThrough, else the
// legacy ThreadReadAt). A copy whose thread another copy already holds identically
// adds nothing, so with one conversation it is returned untouched.
//
// Otherwise each copy's thread is first made self-describing (selfKeyed): a turn
// stored before turns had IDs is keyed by its position (TurnKey), and a legacy reply
// answers the turn before it, so both would change meaning as soon as a turn is
// inserted before them. Such a turn is given a stable ID, and every reference to its
// position in its own copy (a reply's ReplyTo, a synthesis request's Reviews, the
// read cursor) is rewritten to that ID, as are the links positions implied (a legacy
// reply's question, a legacy synthesis request's reviews).
//
// Then, from the longest thread, each other copy's turns are merged in its own order
// (spliceThread): a turn already present (by ID) is reconciled with that copy
// (reconcileTurn: a hide on either stands); a missing one goes after the turn before
// it in its copy, and after any turns of the thread it joins that are unrelated to
// its copy and no later than it, so each copy's order, and with it every question
// before its replies, holds whatever a retry did to a turn's time. Visibility
// revisions of a merged-in copy are moved past the thread's (they were counted apart),
// and a draft-review request no longer claims to know what changed since it was saved
// (ReadRevKnown), since turns it never read may now sit before it.
//
// The read cursor names the merged thread's latest reply only if some copy's cursor
// did; otherwise the longest copy's stands, so a reply no copy showed reads unread.
func mergeConversations(copies []WorkItem) ([]Message, string, time.Time) {
	var convs []WorkItem
	for _, c := range copies {
		if len(c.Thread) == 0 && c.ThreadReadThrough == "" && c.ThreadReadAt.IsZero() {
			continue
		}
		if !slices.ContainsFunc(convs, func(d WorkItem) bool {
			return reflect.DeepEqual(d.Thread, c.Thread) && d.ThreadReadThrough == c.ThreadReadThrough && d.ThreadReadAt.Equal(c.ThreadReadAt)
		}) {
			convs = append(convs, c)
		}
	}
	switch len(convs) {
	case 0:
		return nil, "", time.Time{}
	case 1:
		return convs[0].Thread, convs[0].ThreadReadThrough, convs[0].ThreadReadAt
	}
	longest := 0
	for i, c := range convs {
		if len(c.Thread) > len(convs[longest].Thread) {
			longest = i
		}
	}
	convs[0], convs[longest] = convs[longest], convs[0]
	ns := turnNamespace(copies)
	for i := range convs {
		convs[i] = selfKeyed(convs[i], ns)
	}
	merged := slices.Clone(convs[0].Thread)
	inserted := false
	for _, c := range convs[1:] {
		var ins bool
		merged, ins = spliceThread(merged, c.Thread)
		inserted = inserted || ins
	}
	if inserted {
		for i := range merged {
			if merged[i].Kind == KindDraftReviewRequest {
				merged[i].ReadRevKnown = false
			}
		}
	}
	out := WorkItem{Thread: merged, ThreadReadThrough: convs[0].ThreadReadThrough, ThreadReadAt: convs[0].ThreadReadAt}
	if latest := out.LatestReplyKey(); latest != "" {
		for _, c := range convs {
			if c.ThreadReadThrough == latest {
				out.ThreadReadThrough = latest
			}
		}
	}
	if out.ThreadReadThrough == "" && out.ThreadReadAt.IsZero() {
		for _, c := range convs[1:] {
			if c.ThreadReadAt.After(out.ThreadReadAt) {
				out.ThreadReadAt = c.ThreadReadAt
			}
		}
	}
	return out.Thread, out.ThreadReadThrough, out.ThreadReadAt
}

// noTurn prefixes a link that names no turn: what selfKeyed states for a legacy link
// whose source had nothing to point to (a legacy reply with no question before it, a
// legacy synthesis request with no reviews to weigh), so the merged thread never
// infers one from a turn the merge put next to it. TurnKey never starts with it.
const noTurn = "none:"

// turnNamespace names the item a conversation belongs to, so a legacy turn's ID
// (legacyTurnID) never equals another item's: turns of different items can share a
// role, time and text (Review all once stamped one prompt and time on every item of
// a batch), and a reply is routed to a turn by its ID across rows. It is the item's
// immutable GitHub issue ID whenever a copy, or the returning item a caller vouches
// for (OwnerArchives), supplies it, since two items can be created in the same
// second; else its type and creation time, which a copy stored before the ID was
// recorded keeps; else its path.
func turnNamespace(copies []WorkItem) string {
	for _, c := range copies {
		if c.GitHub.IssueID != 0 {
			return "gh-" + strconv.FormatInt(c.GitHub.IssueID, 10)
		}
	}
	for _, c := range copies {
		if !c.Signals.OpenedAt.IsZero() {
			return string(c.Type) + "-" + c.Signals.OpenedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	for _, c := range copies {
		if c.ID != "" {
			id, _, _ := strings.Cut(c.ID, "@")
			return id
		}
	}
	return ""
}

// selfKeyed returns c with every turn of its thread keyed by an ID and every link
// stated, not implied by position: a turn without an ID gets a stable one
// (legacyTurnID in namespace ns, the same for the same turn in every copy of one
// item, never another item's), each reference to a position (ReplyTo, Reviews, the
// read cursor) names that ID, a legacy reply names the user turn before it (as
// replies reads it), and a legacy synthesis request names the reviews it weighed
// (synthesisReviews). Where its source had none to name, the link is stated as none
// (noTurn), never left to be inferred again. The input is not changed.
func selfKeyed(c WorkItem, ns string) WorkItem {
	ids := make(map[string]string)
	seen := make(map[string]int)
	for i, m := range c.Thread {
		if m.ID != "" {
			continue
		}
		sig := m.Role + "\x00" + m.At.UTC().Format(time.RFC3339Nano) + "\x00" + m.Content
		ids[c.TurnKey(i)] = legacyTurnID(ns, sig, seen[sig])
		seen[sig]++
	}
	replies := c.replies()
	key := func(k string) string {
		if id, ok := ids[k]; ok {
			return id
		}
		return k
	}
	th := make([]Message, len(c.Thread))
	for i, m := range c.Thread {
		self := key(c.TurnKey(i))
		if m.Kind == KindSynthesisRequest && len(m.Reviews) == 0 {
			if m.Reviews = c.synthesisReviews(i, replies); len(m.Reviews) == 0 {
				m.Reviews = []string{noTurn + self}
			}
		}
		if m.Role == RoleAgent && m.ReplyTo == "" && m.Notice == "" {
			if i > 0 && c.Thread[i-1].Role == RoleUser {
				m.ReplyTo = c.TurnKey(i - 1)
			} else {
				m.ReplyTo = noTurn + self
			}
		}
		m.ReplyTo = key(m.ReplyTo)
		if len(m.Reviews) > 0 {
			rs := make([]string, len(m.Reviews))
			for j, r := range m.Reviews {
				rs[j] = key(r)
			}
			m.Reviews = rs
		}
		m.ID = self
		th[i] = m
	}
	c.Thread = th
	c.ThreadReadThrough = key(c.ThreadReadThrough)
	return c
}

// legacyTurnID is the ID given a turn stored before turns had IDs, from the item it
// belongs to (ns, turnNamespace), what the turn is (sig: its role, time and content)
// and which such turn of its thread it is (n), so the same turn gets the same ID in
// every copy of its item and no other item's turn gets it.
func legacyTurnID(ns, sig string, n int) string {
	h := sha256.Sum256([]byte(ns + "\x00" + sig + "\x00" + strconv.Itoa(n)))
	return "legacy-" + hex.EncodeToString(h[:12])
}

// spliceThread merges other's turns into merged (both self-keyed), reporting whether
// it inserted any. See mergeConversations.
func spliceThread(merged, other []Message) ([]Message, bool) {
	inOther := make(map[string]bool, len(other))
	for _, m := range other {
		inOther[m.ID] = true
	}
	offset := WorkItem{Thread: merged}.VisibilityRev()
	inserted := false
	prev := -1
	for _, m := range other {
		if m.HiddenRev > 0 {
			m.HiddenRev += offset
		}
		if m.ReadRev > 0 {
			m.ReadRev += offset
		}
		if at := slices.IndexFunc(merged, func(x Message) bool { return x.ID == m.ID }); at >= 0 {
			merged[at] = reconcileTurn(merged[at], m)
			prev = max(prev, at)
			continue
		}
		pos := prev + 1
		for pos < len(merged) && !inOther[merged[pos].ID] && !merged[pos].At.After(m.At) {
			pos++
		}
		merged = slices.Insert(merged, pos, m)
		prev, inserted = pos, true
	}
	return merged, inserted
}

// reconcileTurn returns the turn kept, of two copies of one turn (one ID) from
// different copies of the item: kept, with the owner's edits of other it lacks. A
// hide on either copy stands (hiding withholds a turn from the model until the owner
// unhides it, and the two copies' revisions cannot be ordered), with that copy's
// revision, and so does a Hide all's mark on a hidden copy (HiddenByAll); a draft that
// only other records is taken from it, and of two drafts the one belonging to the
// confirmation kept (mergeDraft); and the receipts of its confirmation are reconciled
// (mergeReceipt).
func reconcileTurn(kept, other Message) Message {
	if other.Hidden && !kept.Hidden {
		kept.Hidden, kept.HiddenRev, kept.HiddenByAll = true, other.HiddenRev, other.HiddenByAll
	} else if other.Hidden {
		// Both hidden: a Hide all on either copy stands, whatever the merge order.
		kept.HiddenByAll = kept.HiddenByAll || other.HiddenByAll
	}
	kept.Draft = mergeDraft(kept, other)
	kept.DraftReceipt = mergeReceipt(kept.DraftReceipt, other.DraftReceipt)
	return kept
}

// mergeDraft returns the draft kept of two copies of one turn's: the one belonging to
// the confirmation mergeReceipt keeps, so the turn's draft and receipt always describe
// one confirmation (a receipt's text is the text of the draft it confirmed, and edits
// stop once a draft is confirmed); with no receipt on either, the one the owner edited
// more (DraftReview.Edited), else kept's.
func mergeDraft(kept, other Message) *DraftReview {
	switch a, b := kept.DraftReceipt, other.DraftReceipt; {
	case other.Draft == nil:
		return kept.Draft
	case kept.Draft == nil:
		return other.Draft
	case a != nil && b != nil:
		if !sameAttempt(a, b) && b.At.After(a.At) {
			return other.Draft // mergeReceipt keeps the later claim's receipt
		}
		return kept.Draft
	case a != nil:
		return kept.Draft
	case b != nil, other.Draft.Edited > kept.Draft.Edited:
		return other.Draft
	}
	return kept.Draft
}

// sameAttempt reports whether two receipts record one confirmation attempt: the same
// claim time, or the same GitHub review.
func sameAttempt(a, b *DraftReceipt) bool {
	return a.At.Equal(b.At) || a.ReviewID() != 0 && a.ReviewID() == b.ReviewID()
}

// mergeReceipt returns the receipt of a draft's confirmation that two copies of its
// turn record. Two receipts of one attempt (the same claim time, or the same GitHub
// review) are one record, kept as far as either got: created over unknown over
// creating, with the review's link, and a submission over none (a confirmed one over
// "elsewhere", as MarkDraftSubmitted records it), so a submitted review is never
// offered for submission again, including one a copy still being created saw
// submitted (DraftReceipt.Seen). Receipts of different attempts are not merged: the
// later claim's stands, as the turn records only its latest attempt.
func mergeReceipt(a, b *DraftReceipt) *DraftReceipt {
	switch {
	case b == nil:
		return a
	case a == nil:
		return b
	}
	if !sameAttempt(a, b) {
		if b.At.After(a.At) {
			return b
		}
		return a
	}
	rank := map[string]int{DraftCreating: 0, DraftUnknown: 1, DraftCreated: 2}
	out := *a
	if rank[b.State] > rank[out.State] || out.URL == "" && b.URL != "" {
		out.State, out.URL = b.State, b.URL
	}
	if out.Body == "" {
		out.Body = b.Body
	}
	if out.Form == "" {
		out.Form = b.Form
	}
	if out.Submitted == "" || out.Submitted == SubmittedElsewhere && b.Submitted != "" {
		out.Submitted = b.Submitted
	}
	// The IDs a copy still being created saw submitted (Seen) are evidence about the
	// review the other copy records created, as SettleDraft would have matched them:
	// a pending receipt whose review is among them was submitted. Only a receipt
	// being created keeps them, every copy's.
	seen := addSeen(a.Seen, b.Seen...)
	out.Seen = nil
	switch {
	case out.State == DraftCreating:
		out.Seen = seen
	case out.State == DraftCreated && out.Submitted == "" && slices.Contains(seen, out.ReviewID()):
		out.Submitted = SubmittedElsewhere
	}
	return &out
}

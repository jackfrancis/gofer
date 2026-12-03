package worklist

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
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
	for i := range convs {
		convs[i] = selfKeyed(convs[i])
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

// selfKeyed returns c with every turn of its thread keyed by an ID and every link
// stated, not implied by position: a turn without an ID gets a stable one
// (legacyTurnID, the same for the same turn in every copy), each reference to a
// position (ReplyTo, Reviews, the read cursor) names that ID, a legacy reply names
// the user turn before it (as replies reads it), and a legacy synthesis request names
// the reviews it weighed (synthesisReviews). The input is not changed.
func selfKeyed(c WorkItem) WorkItem {
	ids := make(map[string]string)
	seen := make(map[string]int)
	for i, m := range c.Thread {
		if m.ID != "" {
			continue
		}
		sig := m.Role + "\x00" + m.At.UTC().Format(time.RFC3339Nano) + "\x00" + m.Content
		ids[c.TurnKey(i)] = legacyTurnID(sig, seen[sig])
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
		if m.Kind == KindSynthesisRequest && len(m.Reviews) == 0 {
			m.Reviews = c.synthesisReviews(i, replies)
		}
		if m.Role == RoleAgent && m.ReplyTo == "" && m.Notice == "" && i > 0 && c.Thread[i-1].Role == RoleUser {
			m.ReplyTo = c.TurnKey(i - 1)
		}
		m.ReplyTo = key(m.ReplyTo)
		if len(m.Reviews) > 0 {
			rs := make([]string, len(m.Reviews))
			for j, r := range m.Reviews {
				rs[j] = key(r)
			}
			m.Reviews = rs
		}
		m.ID = key(c.TurnKey(i))
		th[i] = m
	}
	c.Thread = th
	c.ThreadReadThrough = key(c.ThreadReadThrough)
	return c
}

// legacyTurnID is the ID given a turn stored before turns had IDs, from what the turn
// is (sig: its role, time and content) and which such turn of its thread it is (n),
// so the same turn gets the same ID in every copy.
func legacyTurnID(sig string, n int) string {
	h := sha256.Sum256([]byte(sig + "\x00" + strconv.Itoa(n)))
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
// revision; a draft or a receipt of its confirmation that only other records is
// taken from it.
func reconcileTurn(kept, other Message) Message {
	if other.Hidden && !kept.Hidden {
		kept.Hidden, kept.HiddenRev = true, other.HiddenRev
	}
	if kept.Draft == nil && other.Draft != nil {
		kept.Draft = other.Draft
	}
	if kept.DraftReceipt == nil && other.DraftReceipt != nil {
		kept.DraftReceipt = other.DraftReceipt
	}
	return kept
}

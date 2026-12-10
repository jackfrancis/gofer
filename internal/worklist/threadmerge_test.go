package worklist

import (
	"slices"
	"testing"
	"time"
)

// Two copies share a stable user turn and then diverge. The owner hid the turn on the
// shorter copy: the merge keeps the hide, whichever copy's thread is longer.
// (Reproduced in the PR #82 review.)
func TestOwnerStateOfKeepsAHideOnASharedTurn(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	shared := Message{ID: "shared", Role: RoleUser, Content: "Turn the owner hid", At: at}
	long := WorkItem{Thread: []Message{shared, {ID: "u2", Role: RoleUser, Content: "Another turn", At: at.Add(time.Hour)}}}
	other := WorkItem{Thread: []Message{shared}}
	if !other.SetHidden(0, true) {
		t.Fatal("fixture: expected user visibility edit")
	}
	got := OwnerStateOf(long, []WorkItem{other})
	i, ok := got.TurnIndex("shared")
	if !ok {
		t.Fatal("lost shared turn")
	}
	if !got.Thread[i].Hidden || got.Thread[i].HiddenRev != other.Thread[0].HiddenRev || !got.Thread[i].WithheldFromModel() {
		t.Fatalf("merged shared turn: hidden=%v rev=%d withheld=%v; edited copy was hidden at rev=%d", got.Thread[i].Hidden, got.Thread[i].HiddenRev, got.Thread[i].WithheldFromModel(), other.Thread[0].HiddenRev)
	}
}

// A retry re-stamps the existing user turn, not its position. The reply to the shared
// turn in the other copy must still land after that turn. (Reproduced in the PR #82
// review.)
func TestOwnerStateOfKeepsAReplyAfterARetriedQuestion(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := Message{ID: "q", Role: RoleUser, Content: "Original question", At: at}
	a := WorkItem{Thread: []Message{q, {ID: "follow", Role: RoleUser, Content: "A follow-up", At: at.Add(3 * time.Hour)}, {ID: "extra", Role: RoleUser, Content: "Another follow-up", At: at.Add(4 * time.Hour)}}}
	b := WorkItem{Thread: []Message{q}}
	a.Restamp(0, at.Add(2*time.Hour))
	if ch, err := AppendReply(&b, "q", Message{ID: "reply", Content: "Answer", At: at.Add(time.Hour)}); err != nil || !ch {
		t.Fatal(ch, err)
	}
	got := OwnerStateOf(a, []WorkItem{b})
	qi, qok := got.TurnIndex("q")
	ri, rok := got.TurnIndex("reply")
	if !qok || !rok {
		t.Fatalf("missing a turn: request=%v, reply=%v", qok, rok)
	}
	if ri <= qi {
		t.Fatalf("time-interleaving put the reply at %d before its own question at %d (the original thread had q before reply)", ri, qi)
	}
}

// A legacy synthesis request names the reviews it weighed by position; a merge that
// inserts turns before it must keep it weighing the same reviews, and a draft-review
// request that turns it never read now precede claims no knowledge of what changed
// since it was saved.
func TestMergeKeepsLegacyLinksAndDropsDraftRevisionClaims(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	legacy := WorkItem{Thread: []Message{
		{Role: RoleUser, Kind: KindReviewRequest, Content: "review", At: at.Add(10 * time.Minute)},
		{Role: RoleAgent, Content: "looks fine", At: at.Add(11 * time.Minute)},
		{Role: RoleUser, Kind: KindReviewRequest, Content: "review again", At: at.Add(12 * time.Minute)},
		{Role: RoleAgent, Content: "still fine", At: at.Add(13 * time.Minute)},
		{Role: RoleUser, Kind: KindSynthesisRequest, Content: "compare", At: at.Add(14 * time.Minute)},
		{ID: "draft", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft", At: at.Add(15 * time.Minute), ReadRevKnown: true},
	}}
	before := legacy.synthesisReviews(4, legacy.replies())
	other := WorkItem{Thread: []Message{{ID: "early", Role: RoleUser, Content: "an earlier question", At: at}}}
	got := OwnerStateOf(legacy, []WorkItem{other})
	if got.Thread[0].ID != "early" {
		t.Fatalf("the earlier question should lead the merged thread, got %+v", got.Thread[0])
	}
	syn, ok := got.TurnIndex(got.Thread[5].ID)
	if !ok || got.Thread[syn].Kind != KindSynthesisRequest {
		t.Fatalf("synthesis request not at 5: %+v", got.Thread)
	}
	var want []string
	for _, k := range before {
		p := got.turnPositionIn(legacy, k)
		want = append(want, got.Thread[p].ID)
	}
	if !slices.Equal(got.synthesisReviews(syn, got.replies()), want) || len(want) != 2 {
		t.Errorf("synthesis weighs %v, want the same two reviews %v", got.synthesisReviews(syn, got.replies()), want)
	}
	for _, k := range want {
		if !got.Answered(k) {
			t.Errorf("review %s no longer answered after the merge", k)
		}
	}
	d, _ := got.TurnIndex("draft")
	if got.Thread[d].ReadRevKnown {
		t.Error("draft request still claims to know what changed since it was saved")
	}
}

// turnPositionIn maps a position key of src to the position of the same turn in w,
// matched by content (test helper: the fixture's contents are distinct).
func (w WorkItem) turnPositionIn(src WorkItem, key string) int {
	p := src.turnPosition(key)
	for i, m := range w.Thread {
		if m.Content == src.Thread[p].Content {
			return i
		}
	}
	return -1
}

// Two archived copies hold one confirmation: one recorded review 77 created, the
// other was still creating it and saw 77 submitted (DraftReceipt.Seen). Restoring
// the thread marks the created receipt submitted elsewhere, whichever copy comes
// first, and keeps no Seen; a review it did not see changes nothing. (Reproduced
// in the PR #104 review.)
func TestOwnerStateOfSettlesAReceiptAnotherCopySawSubmitted(t *testing.T) {
	at := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	copyOf := func(r DraftReceipt) WorkItem {
		return draftPR(
			Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft", At: at},
			Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x"), DraftReceipt: &r, At: at},
		)
	}
	created := copyOf(DraftReceipt{State: DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-77", Body: "x", At: at})
	for name, tc := range map[string]struct {
		seen []int64
		want string
	}{
		"saw it submitted":   {[]int64{55, 77}, SubmittedElsewhere},
		"saw another review": {[]int64{55}, ""},
	} {
		creating := copyOf(DraftReceipt{State: DraftCreating, Body: "x", At: at, Seen: tc.seen})
		for order, rows := range [][2]WorkItem{{created, creating}, {creating, created}} {
			got := OwnerStateOf(rows[0], rows[1:])
			i, ok := got.TurnIndex("a")
			if !ok {
				t.Fatalf("%s, order %d: lost the draft turn", name, order)
			}
			r := got.Thread[i].DraftReceipt
			if r.State != DraftCreated || r.Submitted != tc.want || r.Seen != nil {
				t.Errorf("%s, order %d: receipt %+v, want created, submitted %q, nothing seen kept", name, order, r, tc.want)
			}
		}
	}
}

package worklist

import (
	"testing"
	"time"
)

// HideAll hides every visible turn at one new visibility revision, leaves a turn
// already hidden as it was (its revision too), and skips a comment still being
// posted; once it has run, nothing is left for it to hide.
func TestHideAllHidesEveryVisibleTurn(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	window := 5 * time.Minute
	w := WorkItem{ID: "pr1", Type: TypePullRequest, Thread: []Message{
		{ID: "q1", Role: RoleUser, Content: "q1", At: now.Add(-time.Hour)},
		{ID: "a1", Role: RoleAgent, ReplyTo: "q1", Content: "a1", Hidden: true, HiddenRev: 2},
		{ID: "r", Role: RoleUser, Kind: KindReviewRequest, Content: "review", At: now.Add(-50 * time.Minute)},
		{ID: "a2", Role: RoleAgent, ReplyTo: "r", Content: "a2"},
		{ID: "c1", Role: RoleComment, Content: "posting", At: now.Add(-time.Minute), Comment: &PostedComment{Pending: true}},
		{ID: "c2", Role: RoleComment, Content: "interrupted", At: now.Add(-time.Hour), Comment: &PostedComment{Pending: true}},
	}}
	if !w.CanHideAll(now, window) {
		t.Fatal("a thread with visible turns offers Hide all")
	}
	if n := w.HideAll(now, window); n != 4 {
		t.Fatalf("HideAll hid %d turns, want 4 (every visible turn but the comment in flight)", n)
	}
	for _, m := range w.Thread {
		switch m.ID {
		case "a1":
			if !m.Hidden || m.HiddenRev != 2 || !m.HiddenByAll {
				t.Errorf("a turn already hidden keeps its revision and is marked, got %+v", m)
			}
		case "c1":
			if m.Hidden || m.HiddenRev != 0 {
				t.Errorf("a comment still being posted is not hidden, got %+v", m)
			}
		default:
			if !m.Hidden || m.HiddenRev != 3 {
				t.Errorf("turn %s: want hidden at revision 3 (one above the thread's), got %+v", m.ID, m)
			}
		}
	}
	if w.CanHideAll(now, window) || w.HideAll(now, window) != 0 {
		t.Fatal("after Hide all, only the comment in flight is visible, and it cannot be hidden yet")
	}
	// Once its post's window has passed, it can be.
	later := now.Add(window)
	if !w.CanHideAll(later, window) || w.HideAll(later, window) != 1 || !w.Thread[4].Hidden || w.Thread[4].HiddenRev != 4 {
		t.Fatalf("a comment past its window is hidden at the next revision, got %+v", w.Thread[4])
	}
	if (WorkItem{}).CanHideAll(now, window) {
		t.Fatal("an empty thread has nothing to hide")
	}
}

// A reply that lands for a turn Hide all hid is stored hidden too, at that turn's
// revision, whatever the run sent, so a late answer never reenters the conversation
// the owner cleared; once the owner unhides the turn itself, its reply lands visible.
func TestReplyToTurnHiddenByAllLandsHidden(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	w := WorkItem{ID: "pr1", Type: TypePullRequest, Thread: []Message{
		{ID: "q1", Role: RoleUser, Content: "late", At: now.Add(-6 * time.Minute)},
		{ID: "q2", Role: RoleUser, Content: "also late", At: now.Add(-6 * time.Minute)},
	}}
	w.HideAll(now, time.Minute)
	if !w.Thread[0].HiddenByAll || !w.Thread[1].HiddenByAll {
		t.Fatal("HideAll marks the turns it hid")
	}
	ok, err := AppendReply(&w, "q1", Message{ID: "a1", Content: "the answer", Hidden: false})
	if !ok || err != nil {
		t.Fatalf("the reply is recorded (%v, %v)", ok, err)
	}
	if a := w.Thread[2]; !a.Hidden || a.HiddenRev != w.Thread[0].HiddenRev || !a.HiddenByAll || !a.WithheldFromModel() {
		t.Fatalf("a reply to a turn Hide all hid lands hidden at its revision, got %+v", a)
	}

	// The owner unhides q2 alone: that decision replaces Hide all's for it.
	if !w.SetHidden(1, false) || w.Thread[1].HiddenByAll {
		t.Fatalf("unhiding a turn clears its Hide all mark, got %+v", w.Thread[1])
	}
	if ok, _ := AppendReply(&w, "q2", Message{ID: "a2", Content: "visible"}); !ok || w.Thread[3].Hidden {
		t.Fatalf("a reply to a turn the owner unhid lands visible, got %+v", w.Thread[3])
	}

	// A turn hidden on its own (not by Hide all) keeps today's rule.
	v := WorkItem{ID: "pr2", Thread: []Message{{ID: "q", Role: RoleUser, Content: "q"}}}
	v.SetHidden(0, true)
	if ok, _ := AppendReply(&v, "q", Message{ID: "a", Content: "a", HiddenByAll: true}); !ok || v.Thread[1].Hidden || v.Thread[1].HiddenByAll {
		t.Fatalf("a run cannot mark its reply hidden, got %+v", v.Thread[1])
	}
}

// Merging two copies of a turn keeps a Hide all on either copy, with its mark,
// whichever copy is kept, also when both are hidden.
func TestReconcileTurnKeepsHiddenByAll(t *testing.T) {
	got := reconcileTurn(Message{ID: "q"}, Message{ID: "q", Hidden: true, HiddenRev: 3, HiddenByAll: true})
	if !got.Hidden || got.HiddenRev != 3 || !got.HiddenByAll {
		t.Fatalf("a hidden copy over a visible one: got %+v", got)
	}
	alone := Message{ID: "q", Hidden: true, HiddenRev: 1}
	byAll := Message{ID: "q", Hidden: true, HiddenRev: 2, HiddenByAll: true}
	for _, pair := range [][2]Message{{alone, byAll}, {byAll, alone}} {
		if got := reconcileTurn(pair[0], pair[1]); !got.Hidden || !got.HiddenByAll || got.HiddenRev != pair[0].HiddenRev {
			t.Fatalf("both hidden (kept %+v): got %+v, want the kept revision and the mark", pair[0], got)
		}
	}
}

// Hide all covers a question the owner had already hidden on its own and left
// unanswered: its revision stays, and a late answer to it lands hidden.
func TestHideAllCoversQuestionAlreadyHidden(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	w := WorkItem{ID: "pr1", Thread: []Message{
		{ID: "q1", Role: RoleUser, Content: "hidden earlier, unanswered", At: now.Add(-10 * time.Minute)},
		{ID: "q2", Role: RoleUser, Content: "visible", At: now.Add(-9 * time.Minute)},
		{ID: "a2", Role: RoleAgent, ReplyTo: "q2", Content: "a2"},
	}}
	w.SetHidden(0, true)
	if n := w.HideAll(now, time.Minute); n != 2 {
		t.Fatalf("HideAll hid %d turns, want 2", n)
	}
	if q := w.Thread[0]; !q.Hidden || q.HiddenRev != 1 || !q.HiddenByAll {
		t.Fatalf("an already hidden question keeps its revision and is marked, got %+v", q)
	}
	if ok, _ := AppendReply(&w, "q1", Message{ID: "late", Content: "late"}); !ok || !w.Thread[3].Hidden {
		t.Fatalf("a late answer to it lands hidden, got %+v", w.Thread[3])
	}
}

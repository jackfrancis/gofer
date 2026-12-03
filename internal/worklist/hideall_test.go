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
			if !m.Hidden || m.HiddenRev != 2 {
				t.Errorf("a turn already hidden keeps its revision, got %+v", m)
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

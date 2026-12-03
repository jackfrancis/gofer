package worklist

import (
	"context"
	"testing"
	"time"
)

// As TestLegacyTurnIDsAreScopedToTheirItem, but the two PRs, in different
// repositories, were created in the same second: their legacy turns are keyed by
// their distinct issue IDs, so a late reply still lands on its own PR. (Reproduced
// in the PR #82 review.)
func TestLegacyTurnIDsPreferTheIssueID(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	const owner = "owner"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bulk := Message{Role: RoleUser, Content: "Can you review this PR?", Kind: KindReviewRequest, At: at.Add(time.Hour)}
	var rows []WorkItem
	var fresh []WorkItem
	for n, repo := range []string{"o/first", "o/second"} {
		a := pathItem(int64(101+n*101), "Original", 1+n, 5)
		a.GitHub.Repo = repo
		a.ID = GitHubItemID(repo, 1)
		a.Signals.OpenedAt = at // different repositories and distinct known immutable IDs, but the same GitHub creation second
		b := a
		b.GitHub.IssueID += 300
		b.GitHub.Title = "Another occupant"
		b.Signals.OpenedAt = at.Add(3 * time.Hour)
		legacy := a
		legacy.GitHub.IssueID = 0
		legacy.ID = ArchivedID(legacy)
		legacy.Meta.CompletedAt = at.Add(2 * time.Hour)
		legacy.Thread = []Message{bulk}
		modern := a
		modern.ID = ArchivedID(modern)
		modern.Meta.CompletedAt = at.Add(2 * time.Hour)
		if n == 0 {
			legacy.Thread = append(legacy.Thread, Message{Role: RoleUser, Content: "First PR older note", At: at.Add(61 * time.Minute)})
			modern.Thread = []Message{{ID: "first-note", Role: RoleUser, Content: "First modern note", At: at.Add(2 * time.Hour)}}
		} else {
			modern.Thread = []Message{{ID: "second-note", Role: RoleUser, Content: "Second modern note", At: at.Add(2 * time.Hour)}, {ID: "second-follow", Role: RoleUser, Content: "Second modern follow-up", At: at.Add(3 * time.Hour)}}
		}
		rows = append(rows, b, legacy, modern)
		fresh = append(fresh, a)
	}
	s.Seed(owner, rows...)
	for _, a := range fresh {
		if err := s.Update(ctx, owner, func(cur []WorkItem) ([]WorkItem, error) {
			out, _ := AddItem(cur, a, at.Add(4*time.Hour))
			return out, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	key := func(w WorkItem) string {
		for i, m := range w.Thread {
			if m.Kind == KindReviewRequest && m.Content == bulk.Content {
				return w.TurnKey(i)
			}
		}
		t.Fatal("fixture: review missing")
		return ""
	}
	first, ok, _ := s.Get(ctx, owner, fresh[0].ID)
	if !ok {
		t.Fatal("first PR absent")
	}
	oldPath := first.ID
	queuedKey := key(first)
	second, ok, _ := s.Get(ctx, owner, fresh[1].ID)
	if !ok {
		t.Fatal("second PR absent")
	}
	t.Logf("independent review keys: %s vs %s", queuedKey, key(second))
	first.ID = GitHubItemID("o/moved", 1)
	first.GitHub.Repo = "o/moved"
	second.ID = oldPath
	second.GitHub.Repo = "o/first"
	first.GitHub.Relocate, first.GitHub.AtPath = true, true
	second.GitHub.Relocate, second.GitHub.AtPath = true, true
	first.Thread, second.Thread = nil, nil
	if err := s.Update(ctx, owner, func(cur []WorkItem) ([]WorkItem, error) { return MergeRunItems(cur, []WorkItem{first, second}), nil }); err != nil {
		t.Fatal(err)
	}
	if err := ApplyReply(ctx, s, owner, oldPath, queuedKey, Message{ID: "run-for-101", Role: RoleAgent, Content: "Answer for PR 101", At: at.Add(5 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	occupant, _, _ := s.Get(ctx, owner, oldPath)
	moved, _, _ := s.Get(ctx, owner, first.ID)
	if occupant.GitHub.IssueID != 202 || moved.GitHub.IssueID != 101 {
		t.Fatal("bad fixture: move did not land")
	}
	if _, leaked := occupant.TurnIndex("run-for-101"); leaked {
		t.Fatalf("reply dispatched for 101 was stored in PR %d; PR 101 answered=%v", occupant.GitHub.IssueID, moved.Answered(key(moved)))
	}
}

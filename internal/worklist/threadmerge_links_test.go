package worklist

import (
	"context"
	"testing"
	"time"
)

// Before turns had IDs, Review all PRs captured one clock reading and used the same
// prompt and time for every PR in the batch, so independent PRs can hold identical
// legacy turns. Once re-keyed, their IDs are routed across rows by the reply router,
// so each item's must be its own: a late reply lands on the PR it was dispatched
// for, after paths changed hands. (Reproduced in the PR #82 review.)
func TestLegacyTurnIDsAreScopedToTheirItem(t *testing.T) {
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
		a.Signals.OpenedAt = at.Add(time.Duration(n) * time.Minute)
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

// Two copies of a draft reply carry the same claim time and GitHub review ID; only
// the shorter copy has recorded the owner's submission of that review. The merge
// keeps it submitted. (Reproduced in the PR #82 review.)
func TestOwnerStateOfKeepsASubmittedReceipt(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pr := draftPR(Message{ID: "q", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"}, Message{ID: "a", Role: RoleAgent, ReplyTo: "q", Content: "drafted", Draft: pinned("the body")})
	s := NewMemoryStore()
	s.Seed("o", pr)
	if _, _, err := ClaimDraft(ctx, s, "o", pr.ID, "a", pr.Thread[1].Draft.Digest(), "", "the body", at); err != nil {
		t.Fatal(err)
	}
	if ok, err := SettleDraft(ctx, s, "o", pr.ID, "a", at, &DraftReceipt{State: DraftCreated, At: at, Body: "the body", URL: "https://github.com/o/r/pull/1#pullrequestreview-77"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	pending, _, _ := s.Get(ctx, "o", pr.ID)
	pending.Thread = append(pending.Thread, Message{ID: "additional", Role: RoleUser, Content: "other branch's question", At: at.Add(time.Hour)})
	if ok, err := MarkDraftSubmitted(ctx, s, "o", pr.ID, "a", at, SubmittedCommented); err != nil || !ok {
		t.Fatal(ok, err)
	}
	submitted, _, _ := s.Get(ctx, "o", pr.ID)
	if submitted.Thread[1].DraftReceipt.Submittable() {
		t.Fatal("fixture: terminal receipt missing")
	}
	merged := OwnerStateOf(pending, []WorkItem{submitted})
	i, _ := merged.TurnIndex("a")
	r := merged.Thread[i].DraftReceipt
	if r.Submitted != SubmittedCommented || r.Submittable() {
		t.Fatalf("review %d was submitted, after archive merge Submitted=%q and Submittable=%v", r.ReviewID(), r.Submitted, r.Submittable())
	}
}

// A source that held no visible reviews for a legacy synthesis must not gain input
// reviews from another independently archived discussion. (Reproduced in the PR #82
// review.)
func TestOwnerStateOfKeepsAnEmptyLegacySynthesisEmpty(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := WorkItem{Thread: []Message{
		{ID: "hidden1", Role: RoleUser, Kind: KindReviewRequest, Content: "r1", At: at}, {ID: "a1", Role: RoleAgent, ReplyTo: "hidden1", Content: "first", At: at},
		{ID: "hidden2", Role: RoleUser, Kind: KindReviewRequest, Content: "r2", At: at}, {ID: "a2", Role: RoleAgent, ReplyTo: "hidden2", Content: "second", At: at},
		{ID: "legacy-synth", Role: RoleUser, Kind: KindSynthesisRequest, Content: "compare", At: at.Add(4 * time.Hour)}}}
	a.SetHidden(0, true)
	a.SetHidden(2, true)
	if a.SynthesisReady("legacy-synth") {
		t.Fatal("fixture: original round no longer has visible inputs")
	}
	b := WorkItem{Thread: []Message{{ID: "other1", Role: RoleUser, Kind: KindReviewRequest, Content: "other review", At: at.Add(time.Hour)}, {ID: "oa1", Role: RoleAgent, ReplyTo: "other1", Content: "one", At: at.Add(time.Hour)}, {ID: "other2", Role: RoleUser, Kind: KindReviewRequest, Content: "other review two", At: at.Add(time.Hour)}, {ID: "oa2", Role: RoleAgent, ReplyTo: "other2", Content: "two", At: at.Add(time.Hour)}}}
	m := OwnerStateOf(a, []WorkItem{b})
	if inputs, ok := m.SynthesisInputs("legacy-synth"); ok {
		var ids []string
		for _, it := range inputs {
			ids = append(ids, it.ID)
		}
		t.Fatalf("legacy request that had zero available reviews now weighs foreign inputs %v", ids)
	}
}

// A legacy thread may end in two agent replies: only the first has a preceding
// request. Merging may insert an unrelated question, but must not answer it.
// (Reproduced in the PR #82 review.)
func TestOwnerStateOfKeepsAnUnpairedLegacyReplyUnpaired(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := WorkItem{Thread: []Message{{Role: RoleUser, Content: "question one", At: at}, {Role: RoleAgent, Content: "answer one", At: at.Add(time.Minute)}, {Role: RoleAgent, Content: "unpaired legacy reply", At: at.Add(3 * time.Minute)}}}
	other := WorkItem{Thread: []Message{{ID: "unrelated", Role: RoleUser, Content: "other question", At: at.Add(2 * time.Minute)}}}
	if first.requestOf(2) != -1 || other.Answered("unrelated") {
		t.Fatal("bad input histories")
	}
	got := OwnerStateOf(first, []WorkItem{other})
	if got.Answered("unrelated") {
		t.Fatalf("a user turn which was unanswered in its own archive is now answered by %q", got.Thread[got.replies()["unrelated"]].Content)
	}
}

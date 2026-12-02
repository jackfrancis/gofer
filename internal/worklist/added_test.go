package worklist

import (
	"slices"
	"testing"
	"time"
)

func freshAdded(n int) WorkItem {
	return WorkItem{
		ID: GitHubItemID("o/r", n), Source: "github", Type: TypePullRequest,
		GitHub:  GitHubRef{Repo: "o/r", Number: n, Title: "fresh", State: "open"},
		Signals: Signals{Reasons: []Reason{ReasonAuthor}, Labels: []string{"bug"}},
	}
}

func TestAddItemNew(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out, got := AddItem(nil, freshAdded(1), at)
	if got != AddNew || len(out) != 1 {
		t.Fatalf("outcome %v, %d items", got, len(out))
	}
	it := out[0]
	if !it.AddedAt.Equal(at) || !it.Meta.AwaitingRefresh || !it.OnRadar() || !it.CreatedAt.Equal(at) {
		t.Errorf("new added item: %+v", it)
	}
	if !slices.Equal(it.Signals.Reasons, []Reason{ReasonAuthor, ReasonAdded}) || !slices.Equal(it.Signals.Labels, []string{"bug"}) {
		t.Errorf("signals: %+v", it.Signals)
	}
	// Awaiting its refresh, it carries no score.
	if r := Rescore(it, at); r.Rank != 0 {
		t.Errorf("an item awaiting its refresh was scored: %v", r.Rank)
	}
}

func TestAddItemExisting(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	thread := []Message{{Role: RoleUser, Content: "hi"}}

	onRadar := freshAdded(1)
	onRadar.Thread = thread
	onRadar.Meta.Rank = 0.5
	out, got := AddItem([]WorkItem{onRadar}, freshAdded(1), at)
	if got != AddKept || len(out) != 1 || !out[0].AddedAt.Equal(at) || out[0].Meta.Rank != 0.5 ||
		!slices.Contains(out[0].Signals.Reasons, ReasonAdded) || len(out[0].Thread) != 1 {
		t.Fatalf("on the radar: %v %+v", got, out)
	}
	if out, got := AddItem(out, freshAdded(1), at.Add(time.Hour)); got != AddAlready || out != nil {
		t.Errorf("already added: %v %+v", got, out)
	}

	hidden := freshAdded(2)
	hidden.Meta.HiddenAt = at
	if out, got := AddItem([]WorkItem{hidden}, freshAdded(2), at); got != AddHidden || out != nil {
		t.Errorf("hidden: %v %+v", got, out)
	}

	retired := freshAdded(3)
	retired.Thread = thread
	retired.Meta.CompletedAt = at.Add(-time.Hour)
	retired.CreatedAt = at.Add(-48 * time.Hour)
	retired.GitHub.CI = &CISummary{SHA: "abc", Passed: 1}
	retired.GitHub.MyReview = &ReviewMark{}
	out, got = AddItem([]WorkItem{retired}, freshAdded(3), at)
	if got != AddReturned || len(out) != 1 {
		t.Fatalf("retired: %v %+v", got, out)
	}
	it := out[0]
	if !it.OnRadar() || !it.Meta.AwaitingRefresh || len(it.Thread) != 1 || !it.CreatedAt.Equal(retired.CreatedAt) ||
		it.GitHub.Title != "fresh" || it.GitHub.CI == nil || !it.GitHub.CI.Stale || it.GitHub.MyReview != nil {
		t.Errorf("returned item: %+v", it)
	}
}

func TestAddItemLimit(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	if _, got := AddItem(current, freshAdded(1), at); got != AddFull {
		t.Errorf("past the limit: %v", got)
	}
	// A retired added item does not count.
	current[0].Meta.CompletedAt = at
	if _, got := AddItem(current, freshAdded(1), at); got != AddNew {
		t.Errorf("under the limit: %v", got)
	}
}

// AddedAt is the owner's: a run can neither set nor clear it.
func TestMergeKeepsAddedAt(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stored := freshAdded(1)
	stored.AddedAt = at
	run := freshAdded(1)
	if got := MergeRunItems([]WorkItem{stored}, []WorkItem{run}); !got[0].AddedAt.Equal(at) {
		t.Errorf("a write-back cleared AddedAt: %v", got[0].AddedAt)
	}
	claim := freshAdded(2)
	claim.AddedAt = at
	if got := MergeRunItems(nil, []WorkItem{claim}); !got[0].AddedAt.IsZero() {
		t.Errorf("a run added an item: %v", got[0].AddedAt)
	}
	plain := freshAdded(3)
	run3 := freshAdded(3)
	run3.AddedAt = at
	if got := MergeRunItems([]WorkItem{plain}, []WorkItem{run3}); !got[0].AddedAt.IsZero() {
		t.Errorf("a run marked an item added: %v", got[0].AddedAt)
	}
}

func TestAddedReasonScores(t *testing.T) {
	var c []Contribution
	if got := relevanceScore(Signals{Reasons: []Reason{ReasonAdded}}, &c); got != 0.7 || len(c) != 1 || c[0].Detail != "on your radar as work you added" {
		t.Errorf("relevance %v, %+v", got, c)
	}
}

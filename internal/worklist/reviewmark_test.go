package worklist

import (
	"strings"
	"testing"
	"time"
)

var (
	reviewA = strings.Repeat("a", 40)
	reviewB = strings.Repeat("b", 40)
)

func reviewedPR(m *ReviewMark) WorkItem {
	return WorkItem{ID: "github:o/r#1", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 1, MyReview: m}}
}

func TestReviewState(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	current := &ReviewMark{Commit: reviewA, At: at, Head: strings.ToUpper(reviewA)}
	stale := &ReviewMark{Commit: reviewA, At: at, Head: reviewB}
	hidden := reviewedPR(current)
	hidden.Meta.HiddenAt = at
	retired := reviewedPR(current)
	retired.Meta.CompletedAt = at
	issue := reviewedPR(current)
	issue.Type = TypeIssue
	for _, tc := range []struct {
		name string
		it   WorkItem
		want ReviewState
	}{
		{"never reviewed", reviewedPR(nil), ReviewNone},
		{"at the head", reviewedPR(current), ReviewCurrent},
		{"pushed since", reviewedPR(stale), ReviewStale},
		{"not a commit", reviewedPR(&ReviewMark{Commit: "main", Head: "main"}), ReviewNone},
		{"no head", reviewedPR(&ReviewMark{Commit: reviewA}), ReviewNone},
		{"hidden", hidden, ReviewNone},
		{"retired", retired, ReviewNone},
		{"issue", issue, ReviewNone},
	} {
		if got := tc.it.ReviewState(); got != tc.want {
			t.Errorf("%s: ReviewState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Only enrich reads the mark: a write-back with none (a refresh, rank, retire) keeps
// the stored one, and one that carries a mark replaces it.
func TestMergeRunItemsKeepsReviewMark(t *testing.T) {
	stored := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA))
	got := MergeRunItems([]WorkItem{stored}, []WorkItem{reviewedPR(nil)})
	if len(got) != 1 || !got[0].GitHub.MyReview.Equal(stored.GitHub.MyReview) {
		t.Fatalf("a write-back with no mark must keep the stored one, got %+v", got[0].GitHub.MyReview)
	}
	if got[0].GitHub.MyReview == stored.GitHub.MyReview {
		t.Fatal("the kept mark must be a copy, not the stored pointer")
	}
	fresh := NewReviewMark(reviewA, time.Time{}, reviewB)
	got = MergeRunItems([]WorkItem{stored}, []WorkItem{reviewedPR(fresh)})
	if !got[0].GitHub.MyReview.Equal(fresh) {
		t.Fatalf("a write-back's mark must win, got %+v", got[0].GitHub.MyReview)
	}
}

func TestRunPolicyBoundsReviewMark(t *testing.T) {
	items := []WorkItem{
		reviewedPR(&ReviewMark{Commit: strings.ToUpper(reviewA), Head: reviewB}),
		reviewedPR(&ReviewMark{Commit: `"><script>`, Head: reviewB}),
	}
	NewRunPolicy(nil).Apply(items)
	if m := items[0].GitHub.MyReview; m == nil || m.Commit != reviewA || m.Head != reviewB {
		t.Fatalf("a valid mark is kept, lowercased: %+v", m)
	}
	if m := items[1].GitHub.MyReview; m != nil {
		t.Fatalf("a mark that names no commit is dropped: %+v", m)
	}
}

// Enrich skips a hidden item, so the mark it kept may name an old head: unhiding
// clears it until enrich reads it again.
func TestUnhideClearsReviewMark(t *testing.T) {
	it := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA))
	HideItem(&it, time.Now())
	if it.GitHub.MyReview == nil {
		t.Fatal("hiding keeps the GitHub fields, the mark among them")
	}
	UnhideItem(&it)
	if it.GitHub.MyReview != nil || it.ReviewState() != ReviewNone {
		t.Fatalf("unhide must clear the mark, got %+v", it.GitHub.MyReview)
	}
}

// A head read that cannot confirm the latest review leaves the last known review in
// place, unconfirmed, so it never shows as current against a head it was not judged
// with; a head the mark already names changes nothing.
func TestReviewMarkObserve(t *testing.T) {
	m := NewReviewMark(reviewA, time.Time{}, reviewA)
	if m.Observe(reviewA) != nil || m.Observe(strings.ToUpper(reviewA)) != nil {
		t.Fatal("the head the mark names changes nothing")
	}
	if (*ReviewMark)(nil).Observe(reviewB) != nil || m.Observe("main") != nil {
		t.Fatal("no mark, or no commit observed, changes nothing")
	}
	o := m.Observe(reviewB)
	if o == nil || !o.Unconfirmed || o.Commit != reviewA || o.Head != reviewB || o.Equal(m) {
		t.Fatalf("Observe = %+v, want the last known review against the new head, unconfirmed", o)
	}
	if st := reviewedPR(o).ReviewState(); st != ReviewNone {
		t.Fatalf("an unconfirmed mark shows %q, want nothing", st)
	}
	items := []WorkItem{reviewedPR(o)}
	NewRunPolicy(nil).Apply(items)
	if got := items[0].GitHub.MyReview; !got.Equal(o) || got.Over == nil || !got.Over.Equal(m) {
		t.Fatalf("the policy must keep the unconfirmed mark as sent, with the mark it was made over, got %+v", got)
	}
	if fresh := NewReviewMark(reviewB, time.Time{}, reviewB); fresh.Equal(o) {
		t.Fatal("a confirmed reading must replace an unconfirmed one")
	}
}

// An unconfirmed mark in a write-back is only an observation of the head, made over
// the mark the run read: the merge applies it only while that mark is still the one
// stored, since arrival order is not observation order.
func TestMergeRunItemsAppliesHeadObservationToStoredMark(t *testing.T) {
	reviewC := strings.Repeat("c", 40)
	confirmedA := NewReviewMark(reviewA, time.Time{}, reviewA)
	confirmedB := NewReviewMark(reviewB, time.Time{}, reviewB)
	observeB := confirmedA.Observe(reviewB) // built from the run's read of A at A
	for _, tc := range []struct {
		name   string
		stored *ReviewMark
		want   *ReviewMark
	}{
		{"stored as read", confirmedA, observeB},
		// Another writer confirmed a review since the run read A: of B, or of a newer C.
		{"confirmed since", confirmedB, confirmedB},
		{"confirmed on a newer head", NewReviewMark(reviewC, time.Time{}, reviewC), NewReviewMark(reviewC, time.Time{}, reviewC)},
		{"none stored", nil, nil},
		{"already unconfirmed at B", observeB, observeB},
		// Another writer saw the head at C after this run read A at A.
		{"another head stored", NewReviewMark(reviewA, time.Time{}, reviewC), NewReviewMark(reviewA, time.Time{}, reviewC)},
	} {
		got := MergeRunItems([]WorkItem{reviewedPR(tc.stored)}, []WorkItem{reviewedPR(observeB)})
		if m := got[0].GitHub.MyReview; !m.Equal(tc.want) || (m != nil && m.Over != nil) {
			t.Errorf("%s: merged mark %+v, want %+v, stored without Over", tc.name, m, tc.want)
		}
	}
}

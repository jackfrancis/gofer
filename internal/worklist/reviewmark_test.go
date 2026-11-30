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

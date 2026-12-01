package worklist

import (
	"testing"
	"time"
)

// A write-back of a later GitHub item at a reused ID archives the stored item, its
// conversation and hidden flag with it, retired under ArchivedID, and stores the later
// item as new; a write-back about the earlier item after that is dropped; copies whose
// creation times are unknown merge as before.
func TestMergeRunItemsReplacement(t *testing.T) {
	jan, mar := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	hidden := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	old := WorkItem{ID: "github:o/r#1", Source: "github", Type: TypePullRequest,
		GitHub:  GitHubRef{Repo: "o/r", Number: 1, Title: "Old", Merged: true},
		Signals: Signals{OpenedAt: jan},
		Thread:  []Message{{ID: "m1", Role: RoleUser, Content: "about the old one"}},
		Meta:    Metadata{HiddenAt: hidden},
	}
	later := WorkItem{ID: old.ID, Source: "github", Type: TypeIssue,
		GitHub: GitHubRef{Repo: "o/r", Number: 1, Title: "New"}, Signals: Signals{OpenedAt: mar},
		Thread: []Message{{ID: "forged", Role: RoleUser, Content: "a run cannot write a thread"}}}

	out := MergeRunItems([]WorkItem{old}, []WorkItem{later})
	if len(out) != 2 {
		t.Fatalf("wrote %d items, want the archived and the new", len(out))
	}
	archived, fresh := out[0], out[1]
	if archived.ID != ArchivedID(old) || archived.ID == old.ID || archived.Meta.CompletedAt.IsZero() ||
		len(archived.Thread) != 1 || !archived.Meta.HiddenAt.Equal(hidden) || archived.GitHub.Title != "Old" {
		t.Fatalf("archived = %+v", archived)
	}
	if fresh.ID != old.ID || fresh.GitHub.Title != "New" || len(fresh.Thread) != 0 || fresh.IsHidden() {
		t.Fatalf("the later item carried the old owner state: %+v", fresh)
	}

	// The earlier item's write-back, from a run that read it before the replacement.
	stale := old
	stale.Thread, stale.Meta = nil, Metadata{}
	if out := MergeRunItems([]WorkItem{fresh}, []WorkItem{stale}); len(out) != 0 {
		t.Fatalf("a write-back about the earlier item was stored: %+v", out)
	}

	// Unknown creation times: the same item, as before.
	unknown := later
	unknown.Signals.OpenedAt = time.Time{}
	if out := MergeRunItems([]WorkItem{old}, []WorkItem{unknown}); len(out) != 1 || out[0].ID != old.ID || len(out[0].Thread) != 1 {
		t.Fatalf("a copy with no creation time was treated as a replacement: %+v", out)
	}
}

func TestSameGitHubItem(t *testing.T) {
	jan, mar := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pr := WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: jan}}
	for _, tc := range []struct {
		name string
		b    WorkItem
		want bool
	}{
		{"same", WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: jan}}, true},
		{"created later", WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: mar}}, false},
		{"other type", WorkItem{Type: TypeIssue, Signals: Signals{OpenedAt: jan}}, false},
		{"creation unknown", WorkItem{Type: TypePullRequest}, true},
	} {
		if got := SameGitHubItem(pr, tc.b); got != tc.want {
			t.Errorf("%s: SameGitHubItem = %v, want %v", tc.name, got, tc.want)
		}
	}
}

package storage

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// Rows persisted by the PR #82 base's own Add Work and Discuss handlers: an item
// archived under its legacy key (type and creation time) holding two questions, and
// under its issue ID holding a third, posted independently. A return gathers both
// conversations: no saved turn is lost or duplicated, on either store. (Reproduced in
// the PR #82 review.)
func TestAddWorkReturnMergesSplitArchiveThreads(t *testing.T) {
	data, err := os.ReadFile("testdata/split_archive_threads.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []worklist.WorkItem
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	const owner = "github:1"
	const key = "github:o/r#7"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, s := range worklistImpls(t) {
		t.Run(name, func(t *testing.T) {
			if err := s.Upsert(ctx, owner, rows...); err != nil {
				t.Fatal(err)
			}
			fresh := worklist.WorkItem{ID: key, Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, IssueID: 101, State: "open", Title: "A"}, Signals: worklist.Signals{OpenedAt: at}, AddedSeen: at.Add(3 * time.Hour)}
			if err := s.Update(ctx, owner, func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
				out, _ := worklist.AddItem(cur, fresh, at.Add(5*time.Hour))
				return out, nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := s.List(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			for _, r := range got {
				for _, m := range r.Thread {
					counts[m.Content]++
				}
			}
			for _, want := range []string{"Before numeric IDs, first question", "Before numeric IDs, second question", "After numeric IDs, independent question"} {
				if counts[want] != 1 {
					t.Errorf("returning Add Work left %d copies of %q, want 1; surviving turns: %v", counts[want], want, counts)
				}
			}
		})
	}
}

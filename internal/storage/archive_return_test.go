package storage

import (
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// Add Work bringing back an item archived from its path keeps its discussion in
// exactly one row, on both stores, through the real read-modify-upsert: the archive
// comes from a normal run write, and a later return of the other item archives
// nothing empty over it. (Reproduced in the PR #82 review.)
func TestAddWorkReturnKeepsArchivedDiscussion(t *testing.T) {
	for name, store := range worklistImpls(t) {
		t.Run(name, func(t *testing.T) {
			const owner = "owner"
			const key = "github:o/r#7"
			at := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
			a := worklist.WorkItem{ID: key, Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, IssueID: 101, State: "open", Title: "A", UpdatedAt: at}, Signals: worklist.Signals{OpenedAt: at}, Thread: []worklist.Message{{ID: "saved", Role: worklist.RoleUser, Content: "Original A"}}, ThreadReadThrough: "saved"}
			if err := store.Upsert(ctx, owner, a); err != nil {
				t.Fatal(err)
			}
			b := worklist.WorkItem{ID: key, Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, IssueID: 202, State: "open", Title: "B", UpdatedAt: at.Add(time.Hour), AtPath: true}, Signals: worklist.Signals{OpenedAt: at.Add(time.Hour)}}
			refreshB := func() {
				t.Helper()
				if err := store.Update(ctx, owner, func(rows []worklist.WorkItem) ([]worklist.WorkItem, error) {
					return worklist.MergeRunItems(rows, []worklist.WorkItem{b}), nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			refreshB()
			saved, ok, err := store.Get(ctx, owner, worklist.ArchivedID(a))
			if !ok || err != nil || len(saved.Thread) != 1 {
				t.Fatal("fixture did not establish the archived discussion", ok, err)
			}
			fresh := a
			fresh.Thread = nil
			fresh.ThreadReadThrough = ""
			fresh.GitHub.UpdatedAt = at.Add(2 * time.Hour)
			if err := store.Update(ctx, owner, func(rows []worklist.WorkItem) ([]worklist.WorkItem, error) {
				out, _ := worklist.AddItem(rows, fresh, at.Add(2*time.Hour))
				return out, nil
			}); err != nil {
				t.Fatal(err)
			}
			refreshB()
			rows, err := store.List(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, it := range rows {
				for _, m := range it.Thread {
					if m.ID == "saved" && m.Content == "Original A" {
						count++
					}
				}
			}
			if count != 1 {
				t.Fatalf("original discussion survives in %d rows (want 1); %d total persisted rows", count, len(rows))
			}
		})
	}
}

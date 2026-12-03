package storage

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// Rows from the PR base's real Add Work, Discuss and ApplyReply paths: a legacy
// archive holding an answered review whose request has no ID (keyed pos:0, its reply
// naming pos:0), and an ID-keyed archive holding other turns. A return that merges
// them keeps the association, not just both strings: the review is still answered,
// on both stores. (Reproduced in the PR #82 review.)
func TestAddWorkReturnKeepsALegacyReviewAnswered(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy_answered_review.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []worklist.WorkItem
	if err := json.Unmarshal(raw, &rows); err != nil {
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
			if err := s.Update(ctx, owner, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
				out, _ := worklist.AddItem(current, fresh, at.Add(5*time.Hour))
				return out, nil
			}); err != nil {
				t.Fatal(err)
			}
			got, ok, err := s.Get(ctx, owner, key)
			if !ok || err != nil {
				t.Fatal(ok, err)
			}
			q, answer := -1, -1
			for i, m := range got.Thread {
				if m.Content == "Legacy review request" {
					q = i
				}
				if m.Content == "Answer to the legacy review" {
					answer = i
				}
			}
			if q < 0 || answer < 0 {
				t.Fatalf("restore omitted legacy request/reply (indices %d, %d)", q, answer)
			}
			if k := got.TurnKey(q); !got.Answered(k) || got.LatestReviewAt() != answer {
				t.Fatalf("restored %d turns; request=%q, reply_to=%q, Answered=%v, LatestReviewAt=%d (want %d)", len(got.Thread), k, got.Thread[answer].ReplyTo, got.Answered(k), got.LatestReviewAt(), answer)
			}
		})
	}
}

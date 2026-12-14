package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The current GitHub search result for #1 is another contributor's draft.
// Manually tracking #1 should change only #1, not turn the draft into an
// unsearched project that keeps other updates indefinitely.
func TestRefreshAddedDraftMakesNoProject(t *testing.T) {
	for _, added := range []bool{false, true} {
		t.Run(fmt.Sprintf("added=%t", added), func(t *testing.T) {
			one, two := projectStateRelated(), prItem(2)
			one.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
			if added {
				one.AddedAt, one.AddedSeen = one.GitHub.UpdatedAt, one.GitHub.UpdatedAt
				worklist.SyncAddedReason(&one)
			}
			two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
			two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
			items := projectStateRefresh(t, true, one, two)
			a, b := itemByID(t, items, one.ID), itemByID(t, items, two.ID)
			if !a.GitHub.Draft || a.OnRadar() != added {
				t.Fatalf("setup: #1 draft=%t added=%t onRadar=%t", a.GitHub.Draft, a.IsAdded(), a.OnRadar())
			}
			if b.OnRadar() {
				t.Fatalf("#1 is an added draft, but project-only #2 remains active: %+v", b.Signals.Reasons)
			}
		})
	}
}

// A live pre-IssueID row matches the hit by path and type. Its newer ready
// state wins (keepNewerState / settlePins), so #2 should be kept like it is
// for the exact same row with an IssueID.
func TestRefreshLegacyRowAnchorsProject(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, draft := range []bool{false, true} {
			t.Run(fmt.Sprintf("legacy=%t/draftHit=%t", legacy, draft), func(t *testing.T) {
				one, two := projectStateRelated(), prItem(2)
				if legacy {
					one.GitHub.IssueID = 0
				}
				two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
				two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
				items := projectStateRefresh(t, draft, one, two)
				a, b := itemByID(t, items, one.ID), itemByID(t, items, two.ID)
				if !a.OnRadar() || a.GitHub.Draft || !a.GitHub.UpdatedAt.Equal(one.GitHub.UpdatedAt) {
					t.Fatalf("setup: #1 onRadar=%t draft=%t updated=%s", a.OnRadar(), a.GitHub.Draft, a.GitHub.UpdatedAt)
				}
				if !b.OnRadar() {
					t.Errorf("newer stored #1 stays on radar, but #2 retired; stored #1 IssueID=%d", a.GitHub.IssueID)
				}
			})
		}
	}
}

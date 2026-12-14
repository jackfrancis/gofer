package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// A direct read of a Dependabot pull request proves no involvement, but cannot
// disprove the involves: match an earlier search recorded: a one-item refresh keeps
// it until a full refresh's searches replace the reasons.
func TestRefreshItemKeepsDependabotInvolvement(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := func(updated time.Time, reasons ...worklist.Reason) worklist.WorkItem {
		return worklist.WorkItem{
			ID: "github:o/a#7", Source: "github", Type: worklist.TypePullRequest,
			GitHub:  worklist.GitHubRef{Repo: "o/a", Number: 7, IssueID: 707, State: "open", Author: worklist.DependabotLogin, UpdatedAt: updated},
			Signals: worklist.Signals{Reasons: reasons, OpenedAt: at},
		}
	}
	stored := item(at, worklist.ReasonInvolved, worklist.ReasonDependabot)
	read := github.ItemRead{Item: item(at.Add(time.Hour), worklist.ReasonDependabot)}
	out := refreshItem(Params{}, stored, read)
	if len(out.writes) != 1 {
		t.Fatalf("writes %+v, want one", out.writes)
	}
	if got, want := out.writes[0].Signals.Reasons, []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}; !slices.Equal(got, want) {
		t.Fatalf("reasons %v, want %v", got, want)
	}

	// On the radar for its project alone, it stays so.
	out = refreshItem(Params{}, item(at, worklist.ReasonDependabot), read)
	if got := out.writes[0].Signals.Reasons; !slices.Equal(got, []worklist.Reason{worklist.ReasonDependabot}) {
		t.Fatalf("project-only reasons %v", got)
	}
}

func TestWithInvolvement(t *testing.T) {
	dep := []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonDependabot}
	got := withInvolvement(dep, []worklist.Reason{worklist.ReasonCommented, worklist.ReasonAuthor, worklist.ReasonDependabot})
	if want := []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonCommented, worklist.ReasonDependabot}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	if dep[1] != worklist.ReasonDependabot {
		t.Fatal("the read's slice was changed")
	}
	// Any other read keeps its own fallback.
	plain := []worklist.Reason{worklist.ReasonInvolved}
	if got := withInvolvement(plain, []worklist.Reason{worklist.ReasonCommented}); !slices.Equal(got, plain) {
		t.Fatalf("non-Dependabot read %v", got)
	}
}

// A direct read that settles a search's observation keeps the observation's
// involvement on a Dependabot pull request (returning).
func TestReturningKeepsDependabotInvolvement(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	it := worklist.WorkItem{
		ID: "github:o/a#7", Type: worklist.TypePullRequest,
		GitHub:  worklist.GitHubRef{Repo: "o/a", Number: 7, IssueID: 707, State: "open", UpdatedAt: at},
		Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonDependabot}},
	}
	obs := it
	obs.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
	w, _ := returning(it, worklist.WorkItem{}, obs, false, false, "me", true, at)
	if want := []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}; !slices.Equal(w.Signals.Reasons, want) {
		t.Fatalf("reasons %v, want %v", w.Signals.Reasons, want)
	}
}

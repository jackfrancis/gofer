package agent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// projectStateRefresh runs a full refresh over existing in which the only related PR,
// #1, is a human's (a draft when draft is set), and the open Dependabot PR #2 is
// never returned by a relationship search (fixtures of dependabot_refresh_test.go).
func projectStateRefresh(t *testing.T, draft bool, existing ...worklist.WorkItem) []worklist.WorkItem {
	t.Helper()
	hit := fmt.Sprintf(`{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","draft":%t,"updated_at":"2026-12-01T09:00:00Z","user":{"login":"alice"},"pull_request":{"url":"x"},"body":"cc @me"}`, draft)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, d3Page(false, hit))
		case strings.Contains(q, "author:app/dependabot"):
			fmt.Fprint(w, d3Page(false, d3Open2))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			fmt.Fprint(w, `{"head":{"sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	sink := &memSink{items: existing}
	runLifecycleIngest(t, srv, sink)
	return sink.items
}

// projectStateRelated is #1 as stored: open and ready, newer than the search's copy.
func projectStateRelated() worklist.WorkItem {
	one := prItem(1)
	one.GitHub.Author, one.GitHub.IssueID = "alice", 101
	one.GitHub.UpdatedAt = time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)
	one.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved}
	return one
}

// As in TestRefreshUnsearchedProjectRetiresNothing, but GitHub's search
// returned a stale draft instead of a stale closed hit. A newer ready version
// keeps the project alive; a newer draft really removes it.
func TestRefreshProjectFromStaleDraftObservation(t *testing.T) {
	for _, newerReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("newerReady=%t", newerReady), func(t *testing.T) {
			one, two := projectStateRelated(), prItem(2)
			if !newerReady {
				one.GitHub.UpdatedAt = one.GitHub.UpdatedAt.Add(-10 * time.Minute)
			}
			two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
			two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
			items := projectStateRefresh(t, true, one, two)
			a, b := itemByID(t, items, one.ID), itemByID(t, items, two.ID)
			if a.OnRadar() != newerReady {
				t.Fatalf("setup: #1 on radar=%t, expected %t", a.OnRadar(), newerReady)
			}
			if b.OnRadar() != a.OnRadar() {
				t.Errorf("#1 on radar=%t, draft=%t; unsearched #2 on radar=%t", a.OnRadar(), a.GitHub.Draft, b.OnRadar())
			}
		})
	}
}

// A merge under a previous repo name is final (TestRunIngestMovedMergeStaysFinal).
// A stale hit can't make a project just because it came under the new name.
func TestRefreshProjectNotMadeByAMovedMerge(t *testing.T) {
	for _, rename := range []bool{false, true} {
		t.Run(fmt.Sprintf("rename=%t", rename), func(t *testing.T) {
			one := projectStateRelated()
			if rename {
				one.ID, one.GitHub.Repo = "github:o/old#1", "o/old"
			}
			one.GitHub.Merged, one.GitHub.State = true, "closed"
			one.Meta.CompletedAt = one.GitHub.UpdatedAt
			items := projectStateRefresh(t, false, one)
			a := itemByID(t, items, "github:o/r#1")
			if a.OnRadar() || !a.GitHub.Merged {
				t.Fatalf("setup: expected #1 to remain merged, got active=%t merged=%t", a.OnRadar(), a.GitHub.Merged)
			}
			if b, ok := worklist.Find(items, "github:o/r#2"); ok && b.OnRadar() {
				t.Errorf("#1 merged at the final path; #2 is active with reasons=%v even though there is no open relationship PR", b.Signals.Reasons)
			}
		})
	}
}

// An update the store holds newer than the search's copy is left out of the write
// (a stale hit), yet it leaves with its project like any other after a complete
// fetch.
func TestRefreshStaleUpdateLeavesWithItsProject(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, d3Page(false, d3Open1))
		case strings.Contains(q, "author:app/dependabot"):
			fmt.Fprint(w, d3Page(false, d3Closed1, d3Open2))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	two := prItem(2)
	two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
	two.GitHub.UpdatedAt = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) // newer than the hit
	two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
	sink := &memSink{items: []worklist.WorkItem{two}}
	runLifecycleIngest(t, srv, sink)
	if got := itemByID(t, sink.items, two.ID); got.OnRadar() {
		t.Errorf("#2 still on the radar though #1, its project's only work, closed")
	}
}

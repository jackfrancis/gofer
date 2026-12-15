package agent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Same setup as TestCherryPickOfUnsearchedProject: the project was not searched,
// but the relationship hit itself *was* observed and written at its new path.
func TestCherryPickUnsearchedDoesNotKeepBothNames(t *testing.T) {
	one := projectStateRelated()
	one.GitHub.Author = worklist.DependabotLogin
	one.GitHub.Repo, one.ID = "o/old", "github:o/old#1"
	one.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
	hit := strings.ReplaceAll(d3Closed1, "/repos/o/r", "/repos/o/old")
	items := cpProjectRefresh(t, hit, false, one)
	if !itemByID(t, items, "github:o/r#1").OnRadar() {
		t.Fatal("setup: newer stored relationship should keep o/r on radar")
	}
	if itemByID(t, items, one.ID).OnRadar() {
		t.Errorf("issue ID %d is active as both o/old#1 and o/r#1", one.GitHub.IssueID)
	}
}

// The previously tracked cherry-pick moved to a path where the user
// had added a different item. The read confirms the new occupant. A partial
// involvement search still cannot disprove the user's participation on that PR.
func TestCherryPickPartialMoveToReusedPath(t *testing.T) {
	moved := cpStored("o/old", 102)
	former := cpStored("o/r", 202)
	former.GitHub.Author = "alice"
	former.AddedAt, former.AddedSeen = former.GitHub.UpdatedAt, former.GitHub.UpdatedAt
	former.Signals.Reasons = []worklist.Reason{worklist.ReasonAdded}
	items := cpProjectRefresh(t, d3Open1, true, moved, former)
	if cpOnRadar(items, 101) {
		t.Fatal("setup: project should have lost its only observed relationship")
	}
	if cpOnRadar(items, 202) {
		t.Error("the displaced occupant should be retired")
	}
	if !cpOnRadar(items, 102) {
		t.Error("the direct read confirmed #2 is still open, but the partial refresh retired both copies of issue ID 102")
	}
}

// A direct read of an added row independently proves it is gone. A dropped
// robot hit at its canonical path must not cancel that direct-read retirement.
func TestCherryPickPartialKeepsDirectRetirement(t *testing.T) {
	for _, tc := range []string{"not found", "different occupant"} {
		t.Run(tc, func(t *testing.T) {
			old := cpStored("o/old", 202)
			old.GitHub.Author = "alice"
			old.AddedAt, old.AddedSeen = old.GitHub.UpdatedAt, old.GitHub.UpdatedAt
			old.Signals.Reasons = []worklist.Reason{worklist.ReasonAdded}
			var read atomic.Bool
			srv := httptest.NewServer(githubtest.OnePull(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/repos/o/r", r.URL.Path == "/repos/o/old":
					fmt.Fprint(w, `{"id":11,"full_name":"o/r","private":false}`)
				case strings.Contains(q, "is:pr is:open involves:"):
					fmt.Fprint(w, d3Page(true, strings.ReplaceAll(d3Open1, "/repos/o/r", "/repos/o/old")))
				case strings.Contains(q, "author:app/dependabot"):
					fmt.Fprint(w, d3Page(false, d3Closed1))
				case strings.Contains(q, "author:"+worklist.CherryPickLogin):
					fmt.Fprint(w, d3Page(false, cpRobotHit))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, d3NoHits)
				case r.URL.Path == "/repos/o/r/issues/2":
					read.Store(true)
					if tc == "not found" {
						http.NotFound(w, r)
						return
					}
					fmt.Fprint(w, cpRobotHit)
				default:
					fmt.Fprint(w, `[]`)
				}
			})))
			defer srv.Close()
			sink := &memSink{items: []worklist.WorkItem{old}}
			runLifecycleIngest(t, srv, sink)
			if !read.Load() {
				t.Fatal("setup: added item was not read")
			}
			if cpOnRadar(sink.items, 202) {
				t.Error("dropped project search hit undid the direct read's retirement of an added item")
			}
		})
	}
}

// A relationship hit positively shows a merge at the canonical path. Not
// having searched that project for updates cannot undo the merge.
func TestCherryPickUnsearchedMergeRetiresOldPath(t *testing.T) {
	one := projectStateRelated()
	one.GitHub.Repo, one.ID = "o/old", "github:o/old#1"
	two := cpStored("o/old", 102)
	s := worklist.NewMemoryStore()
	s.Seed("owner", one, two)
	stale := strings.NewReplacer("/repos/o/r", "/repos/o/old", worklist.DependabotLogin, one.GitHub.Author).Replace(d3Closed1)
	merged := strings.NewReplacer("/repos/o/r", "/repos/o/old", worklist.DependabotLogin, worklist.CherryPickLogin).Replace(d3Merged2)
	runMoveRefresh(t, s, []string{stale, merged}, nil, map[string]string{"o/old": "o/r"}, nil)
	rows, err := s.List(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	if !itemByID(t, rows, "github:o/r#1").OnRadar() || !itemByID(t, rows, "github:o/r#2").GitHub.Merged {
		t.Fatal("setup: expected #1 open and #2 merged at o/r")
	}
	if cpOnRadar(rows, 102) {
		t.Errorf("#2 remains on the radar at the old path despite a confirmed merge at the new path")
	}
}

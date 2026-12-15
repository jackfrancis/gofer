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

// cpRobotHit is the cherry-pick robot's open #2 in o/r.
const cpRobotHit = `{"id":102,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"k8s-infra-cherrypick-robot"},"pull_request":{"url":"x"}}`

// cpStored is the robot's #2 (issue ID id) as stored at repo, where the user
// commented.
func cpStored(repo string, id int64) worklist.WorkItem {
	w := prItem(2)
	w.ID, w.GitHub.Repo = "github:"+repo+"#2", repo
	w.GitHub.IssueID, w.GitHub.Author = id, worklist.CherryPickLogin
	w.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	w.Signals.Reasons = []worklist.Reason{worklist.ReasonCommented}
	return w
}

// The gate resolves o/old to o/r. When the only relationship PR (#1) is open in
// the first search, Dependabot's later search shows it closed. The robot search
// returns open #2. A direct read confirms #2's identity if the path was reused.
func cpProjectRefresh(t *testing.T, relationship string, partial bool, prior ...worklist.WorkItem) []worklist.WorkItem {
	t.Helper()
	srv := httptest.NewServer(githubtest.OnePull(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/repos/o/r", r.URL.Path == "/repos/o/old":
			fmt.Fprint(w, `{"id":11,"full_name":"o/r","private":false}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, d3Page(partial, relationship))
		case strings.Contains(q, "author:app/dependabot"):
			if strings.Contains(relationship, `"state":"closed"`) {
				t.Error("setup: project should not have been searched")
			}
			fmt.Fprint(w, d3Page(false, d3Closed1))
		case strings.Contains(q, "author:"+worklist.CherryPickLogin):
			if strings.Contains(relationship, `"state":"closed"`) {
				t.Error("setup: project should not have been searched")
			}
			fmt.Fprint(w, d3Page(false, cpRobotHit))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		case r.URL.Path == "/repos/o/r/issues/2":
			fmt.Fprint(w, cpRobotHit)
		case r.URL.Path == "/repos/o/r/pulls/2":
			fmt.Fprint(w, `{"id":1234,"number":2,"user":{"login":"k8s-infra-cherrypick-robot"},"state":"open","updated_at":"2026-12-01T09:02:00Z","head":{"sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	})))
	defer srv.Close()
	sink := &memSink{items: prior}
	runLifecycleIngest(t, srv, sink)
	return sink.items
}

func cpOnRadar(items []worklist.WorkItem, id int64) bool {
	for _, it := range items {
		if it.GitHub.IssueID == id && it.OnRadar() {
			return true
		}
	}
	return false
}

// A partial refresh that finds the project gone leaves a cherry-pick as stored,
// including one stored under the repository's former name: relocate's retirement of
// that row goes with the move it was for.
func TestCherryPickPartialRefreshKeepsMovedUpdate(t *testing.T) {
	for _, repo := range []string{"o/r", "o/old"} {
		t.Run(repo, func(t *testing.T) {
			// Previously involved; the partial involves: result does not disprove it.
			items := cpProjectRefresh(t, d3Open1, true, cpStored(repo, 102))
			if cpOnRadar(items, 101) {
				t.Fatal("setup: #1 should be closed")
			}
			if !cpOnRadar(items, 102) {
				t.Error("partial refresh lost the previously tracked, still open cherry-pick")
			}
		})
	}
}

// The owner's add of the item a path held is not the add of a cherry-pick GitHub now
// serves there: once the project is gone the cherry-pick is recorded retired, which
// displaces the added item, and only the added item itself stays.
func TestCherryPickAtReusedAddedPath(t *testing.T) {
	for _, id := range []int64{102, 202} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			old := cpStored("o/r", id)
			if id != 102 {
				old.GitHub.Author = "alice"
			}
			old.AddedAt, old.AddedSeen = old.GitHub.UpdatedAt, old.GitHub.UpdatedAt
			old.Signals.Reasons = []worklist.Reason{worklist.ReasonAdded}
			items := cpProjectRefresh(t, d3Open1, false, old)
			if cpOnRadar(items, 101) {
				t.Fatal("setup: #1 should be closed")
			}
			if got := cpOnRadar(items, 102); got != (id == 102) {
				t.Errorf("unrelated cherry-pick on radar=%t; user added issue ID %d, new occupant's ID is 102", got, id)
			}
			if id != 102 && cpOnRadar(items, id) {
				t.Error("displaced Add Work item still active")
			}
		})
	}
}

// A closed search copy suppressed project searches, but the store's newer open
// state of #1 wins: the project was never searched, so its stored cherry-pick,
// under its current or former name, is not retired for its absence. No author
// search can say anything about an issue, which a complete fetch retires.
func TestCherryPickOfUnsearchedProject(t *testing.T) {
	for _, tc := range []struct {
		repo string
		typ  worklist.ItemType
	}{
		{"o/r", worklist.TypePullRequest}, {"o/old", worklist.TypePullRequest}, {"o/r", worklist.TypeIssue},
	} {
		t.Run(string(tc.typ)+"/"+tc.repo, func(t *testing.T) {
			one := projectStateRelated()
			one.GitHub.Author = worklist.DependabotLogin
			one.GitHub.Repo, one.ID = tc.repo, "github:"+tc.repo+"#1"
			one.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
			two := cpStored(tc.repo, 102)
			two.Type = tc.typ
			if tc.typ == worklist.TypePullRequest {
				two.Signals.Reasons = []worklist.Reason{worklist.ReasonCherryPick}
			}
			hit := strings.ReplaceAll(d3Closed1, "/repos/o/r", "/repos/"+tc.repo)
			items := cpProjectRefresh(t, hit, false, one, two)
			if !itemByID(t, items, "github:o/r#1").OnRadar() {
				t.Fatal("setup: newer stored relationship should keep o/r on radar")
			}
			if got := cpOnRadar(items, 102); got != (tc.typ == worklist.TypePullRequest) {
				t.Errorf("stored %s on radar=%t after no project search and a complete relationship search", tc.typ, got)
			}
		})
	}
}

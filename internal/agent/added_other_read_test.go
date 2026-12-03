package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Search already establishes that B is the user's work, and a contested path's read
// settles the path to B, closed. The added item A's own read then finds B there,
// merged: a later copy of B, kept, so a stale open hit cannot put B back on the
// radar. A's add and discussion never go to B. (Reproduced in the PR #82 review.)
func TestAddedReadKeepsAReplacementsLaterMerge(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := addedPR(1, mustTime(tieEarlier))
	a.GitHub.IssueID = 101
	a.GitHub.UpdatedAt = mustTime(tieEarlier)
	a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "A's original discussion"}}
	s.Seed("owner", a)
	hit := func(id int64, when string) string { return moveHit(id, "o/r", 1, "PR", when) }
	close := func(raw string) string { return strings.Replace(raw, `"state":"open"`, `"state":"closed"`, 1) }
	t2 := "2026-03-01T10:00:00Z"
	plainClose := close(hit(202, tieAt))
	merge := strings.Replace(close(hit(202, t2)), `"pull_request":{`, `"pull_request":{"merged_at":"`+t2+`",`, 1)
	var reads atomic.Int32
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, moveSearch([]string{hit(202, tieEarlier)}))
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
			fmt.Fprint(w, moveSearch([]string{hit(101, tieEarlier)}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case r.URL.Path == "/repos/o/r/issues/1":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, plainClose)
			} else {
				fmt.Fprint(w, merge)
			}
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	g := getItem(s, a.ID)
	if reads.Load() != 2 {
		t.Fatalf("fixture expected two identity reads, got %d", reads.Load())
	}
	if g.GitHub.IssueID != 202 || !g.GitHub.Merged || g.OnRadar() {
		t.Errorf("both reads named B, second showed merge: stored ID=%d merged=%v onRadar=%v title=%q", g.GitHub.IssueID, g.GitHub.Merged, g.OnRadar(), g.GitHub.Title)
	}
	runMoveRefresh(t, s, []string{hit(202, tieLater)}, nil, nil, nil)
	g = getItem(s, a.ID)
	if g.OnRadar() {
		t.Errorf("the next open search hit, from before the merge, put B back on the radar (version %s)", g.GitHub.UpdatedAt)
	}
}

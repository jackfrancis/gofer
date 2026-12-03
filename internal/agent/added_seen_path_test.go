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

// Both late reads below name the same item, with the same old GitHub version.
// Changing only that stale payload's state (closed, or open and dropped later as
// older than the stored reopen) must not change who occupies the path: the read's
// identity counts before whether it writes. (Reproduced in the PR #82 review.)
func TestStaleAddedReadStillNamesThePathOccupant(t *testing.T) {
	for _, lastState := range []string{"closed", "open"} {
		t.Run(lastState, func(t *testing.T) {
			s := worklist.NewMemoryStore()
			a := addedPR(1, mustTime(tieEarlier))
			a.GitHub.IssueID = 101
			a.GitHub.UpdatedAt = mustTime(tieLater)
			a.GitHub.Title = "Stored reopened A"
			a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "A's discussion"}}
			s.Seed("owner", a)
			oldA := moveHit(101, "o/r", 1, "A from the index", tieEarlier)
			bHit := moveHit(202, "o/r", 1, "B from the index", tieAt)
			bClosed := strings.Replace(moveHit(202, "o/r", 1, "B once at the path", tieLater), `"state":"open"`, `"state":"closed"`, 1)
			latest := strings.Replace(oldA, `"state":"open"`, fmt.Sprintf(`"state":%q`, lastState), 1)
			var reads atomic.Int32
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
					fmt.Fprint(w, moveSearch([]string{bHit}))
				case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
					fmt.Fprint(w, moveSearch([]string{oldA}))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, moveSearch(nil))
				case r.URL.Path == "/repos/o/r/issues/1":
					if reads.Add(1) == 1 {
						fmt.Fprint(w, bClosed)
					} else {
						fmt.Fprint(w, latest)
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
			if g.GitHub.IssueID != 101 || !g.OnRadar() || !g.IsAdded() || len(g.Thread) != 1 {
				t.Errorf("last GET named 101 (%s), older than the stored reopen; canonical id=%d live=%v added=%v turns=%d", lastState, g.GitHub.IssueID, g.OnRadar(), g.IsAdded(), len(g.Thread))
			}
		})
	}
}

package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// B matches review-requested:@me for one team request, with no personal request.
// Entering as a reopened replacement, it is the same review-search evidence as an
// ordinary hit: the team request is attributed and awaits the user. (Reproduced in
// the PR #82 review.)
func TestReopenedReplacementKeepsReviewSearchEvidence(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		sname := "ordinary hit"
		if reopen {
			sname = "reopened replacement"
		}
		t.Run(sname, func(t *testing.T) {
			s := worklist.NewMemoryStore()
			a := addedPR(1, mustTime(tieEarlier))
			a.GitHub.IssueID = 101
			a.GitHub.UpdatedAt = mustTime(tieEarlier)
			if reopen {
				s.Seed("owner", a)
			}
			hit := func(n int64, when string) string { return moveHit(n, "o/r", 1, "PR", when) }
			earlierClose := strings.Replace(hit(202, tieAt), `"state":"open"`, `"state":"closed"`, 1)
			current := hit(202, tieLater)
			var reads atomic.Int32
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
					fmt.Fprint(w, moveSearch([]string{hit(202, tieEarlier)}))
				case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && reopen:
					fmt.Fprint(w, moveSearch([]string{hit(101, tieEarlier)}))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, moveSearch(nil))
				case r.URL.Path == "/repos/o/r/issues/1":
					if reads.Add(1) == 1 && reopen {
						fmt.Fprint(w, earlierClose)
					} else {
						fmt.Fprint(w, current)
					}
				case r.URL.Path == "/repos/o/r/pulls/1":
					fmt.Fprint(w, withIssueID(tiePull(1, "PR", tieOpened, tieLater, false), 1202))
				case r.URL.Path == "/repos/o/r/issues/1/timeline":
					fmt.Fprint(w, `[{"event":"reviewed","id":11,"state":"changes_requested","user":{"login":"me"},"body":"Please revise","commit_id":"sha1","submitted_at":"2026-01-01T10:00:00Z"},{"event":"review_requested","actor":{"login":"lead"},"requested_team":{"slug":"my-team"},"created_at":"2026-02-01T00:00:01Z"}]`)
				default:
					fmt.Fprint(w, `[]`)
				}
			}))
			defer srv.Close()
			if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
				t.Fatal(err)
			}
			g := getItem(s, a.ID)
			if g.GitHub.IssueID != 202 || !g.OnRadar() || !slices.Contains(g.Signals.Reasons, worklist.ReasonReviewRequested) {
				t.Fatalf("fixture: review hit not live for 202; id=%d active=%v reasons=%v", g.GitHub.IssueID, g.OnRadar(), g.Signals.Reasons)
			}
			_, waiting := g.Waiting()
			if g.Signals.TeamConfirmed == nil || g.Signals.AwaitingMeSince.IsZero() || g.Signals.ReviewRequestedBy != "lead" || waiting {
				t.Errorf("search returned 202 and the team request is outstanding; confirmed=%v awaitingMe=%v requester=%q waitingOnOthers=%v", g.Signals.TeamConfirmed, g.Signals.AwaitingMeSince, g.Signals.ReviewRequestedBy, waiting)
			}
		})
	}
}

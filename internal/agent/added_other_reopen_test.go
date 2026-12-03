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

// Search matched B, the viewer's own PR; both direct reads also identify B, the first
// closed, the second, the added item A's own read, open a second later. A owns the
// old add and thread. The reopen puts B on the radar without transferring either
// piece of A's owner state. (Reproduced in the PR #82 review.)
func TestAddedReadKeepsAReplacementsLaterReopen(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := addedPR(1, mustTime(tieEarlier))
	a.GitHub.IssueID = 101
	a.GitHub.UpdatedAt = mustTime(tieEarlier)
	a.Thread = []worklist.Message{{ID: "saved", Role: worklist.RoleUser, Content: "A's original discussion"}}
	s.Seed("owner", a)
	byMe := func(when string) string {
		return strings.Replace(moveHit(202, "o/r", 1, "B authored by me", when), `"login":"alice"`, `"login":"me"`, 1)
	}
	earlierClose := strings.Replace(byMe(tieAt), `"state":"open"`, `"state":"closed"`, 1)
	reopened := byMe(tieLater)
	var reads atomic.Int32
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, moveSearch([]string{moveHit(101, "o/r", 1, "A, old path", tieEarlier)}))
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
			fmt.Fprint(w, moveSearch([]string{byMe(tieEarlier)}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case r.URL.Path == "/repos/o/r/issues/1":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, earlierClose)
			} else {
				fmt.Fprint(w, reopened)
			}
		case r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, strings.Replace(withIssueID(tiePull(1, "B authored by me", tieOpened, tieLater, false), 1202), `"login":"alice"`, `"login":"me"`, 1))
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if reads.Load() < 2 {
		t.Fatalf("fixture: expected at least two independent direct reads, got %d", reads.Load())
	}
	g := getItem(s, a.ID)
	if g.GitHub.IssueID != 202 || !g.OnRadar() || g.GitHub.State != "open" || g.IsAdded() || len(g.Thread) != 0 || !slices.Contains(g.Signals.Reasons, worklist.ReasonAuthor) {
		t.Fatalf("202 matched involves and both reads identified its author as me; second read open %s, stored ID=%d state=%s updated=%s onRadar=%v reasons=%v", tieLater, g.GitHub.IssueID, g.GitHub.State, g.GitHub.UpdatedAt, g.OnRadar(), g.Signals.Reasons)
	}
}

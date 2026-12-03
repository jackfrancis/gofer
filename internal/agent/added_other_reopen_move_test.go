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

// Search matched B, the viewer's own PR; both direct reads also identify B, which
// was reopened since the first. B already had a hidden flag and a discussion under
// its repository's former name: the reopen is observed at its path like any hit, so
// relocation brings them with it. A's owner state never moves to B. (Reproduced in
// the PR #82 review.)
func TestAddedReadReopenRelocatesTheReplacement(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := addedPR(1, mustTime(tieEarlier))
	a.GitHub.IssueID = 101
	a.GitHub.UpdatedAt = mustTime(tieEarlier)
	a.Thread = []worklist.Message{{ID: "saved", Role: worklist.RoleUser, Content: "A's original discussion"}}
	previous := prItem(1, worklist.Message{ID: "b-original", Role: worklist.RoleUser, Content: "B's independent discussion"})
	previous.ID, previous.GitHub.Repo = "github:o/former#1", "o/former"
	previous.GitHub.IssueID = 202
	previous.GitHub.UpdatedAt = mustTime(tieEarlier)
	previous.GitHub.Author = "me"
	previous.Signals.OpenedAt = mustTime(tieOpened)
	worklist.HideItem(&previous, mustTime(tieAt))
	s.Seed("owner", a, previous)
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
	if g.GitHub.IssueID != 202 || g.IsAdded() || !g.IsHidden() || len(g.Thread) != 1 || g.Thread[0].ID != "b-original" {
		old := getItem(s, previous.ID)
		t.Fatalf("reopened replacement 202 at new path: id=%d hidden=%v turns=%d active=%v; its former row still has hidden=%v turns=%d", g.GitHub.IssueID, g.IsHidden(), len(g.Thread), g.OnRadar(), old.IsHidden(), len(old.Thread))
	}
}

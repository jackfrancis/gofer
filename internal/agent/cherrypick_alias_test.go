package agent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Like TestCherryPickUnsearchedMergeRetiresOldPath, but also exercise a
// pre-IssueID row and a former address that now names a different GitHub item.
func TestCherryPickUnsearchedCanonicalOccupant(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"same item", 102}, {"legacy", 0}, {"displaced", 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := projectStateRelated()
			two := cpStored("o/old", tc.id)
			s := worklist.NewMemoryStore()
			s.Seed("owner", one, two)
			stale := strings.ReplaceAll(d3Closed1, worklist.DependabotLogin, one.GitHub.Author)
			merged := strings.NewReplacer("/repos/o/r", "/repos/o/old", worklist.DependabotLogin, worklist.CherryPickLogin).Replace(d3Merged2)
			runMoveRefresh(t, s, []string{stale, merged}, nil, map[string]string{"o/old": "o/r"}, nil)
			rows, err := s.List(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			current := itemByID(t, rows, "github:o/r#2")
			if !itemByID(t, rows, "github:o/r#1").OnRadar() || !current.GitHub.Merged || current.GitHub.IssueID != 102 {
				t.Fatal("setup: expected #1 open and #2 merged at o/r")
			}
			if old := itemByID(t, rows, two.ID); old.OnRadar() {
				t.Errorf("%s (issue ID %d) is active even though its canonical path now holds merged PR 102", old.ID, old.GitHub.IssueID)
			}
		})
	}
}

// Inverse of TestCherryPickPartialMoveToReusedPath: the former path, not the
// destination, changed hands. A partial involves: result doesn't disprove
// involvement in #102, but it cannot be left at the old address either.
func TestCherryPickPartialMoveFromReusedPath(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			moved := cpStored("o/old", 102)
			moved.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "check this change"}}
			replacement := `{"id":202,"number":2,"repository_url":"https://api.github.com/repos/o/old","state":"open","updated_at":"2026-12-01T09:02:00Z","user":{"login":"me"},"pull_request":{"url":"x"}}`
			srv := httptest.NewServer(githubtest.OnePull(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/repos/o/r":
					fmt.Fprint(w, `{"id":11,"full_name":"o/r","private":false}`)
				case r.URL.Path == "/repos/o/old":
					fmt.Fprint(w, `{"id":22,"full_name":"o/old","private":false}`)
				case strings.Contains(q, "is:pr is:open involves:"):
					fmt.Fprint(w, d3Page(partial, d3Open1, replacement))
				case strings.Contains(q, "author:app/dependabot"):
					fmt.Fprint(w, d3Page(false, d3Closed1))
				case strings.Contains(q, "author:"+worklist.CherryPickLogin):
					fmt.Fprint(w, d3Page(false, cpRobotHit))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, d3NoHits)
				case r.URL.Path == "/repos/o/old/issues/2":
					fmt.Fprint(w, replacement)
				case r.URL.Path == "/repos/o/old/pulls/2":
					fmt.Fprint(w, `{"id":2222,"number":2,"state":"open","user":{"login":"me"},"updated_at":"2026-12-01T09:02:00Z","base":{"repo":{"full_name":"o/old"}},"head":{"sha":"sha2"}}`)
				default:
					fmt.Fprint(w, `[]`)
				}
			})))
			defer srv.Close()
			sink := &memSink{items: []worklist.WorkItem{moved}}
			runLifecycleIngest(t, srv, sink)
			current := itemByID(t, sink.items, moved.ID)
			if !current.OnRadar() || current.GitHub.IssueID != 202 || len(current.Thread) != 0 {
				t.Fatal("setup: replacement should occupy o/old#2 with no inherited thread")
			}
			if cpOnRadar(sink.items, 101) {
				t.Fatal("setup: only observed relationship at o/r should have closed")
			}
			if got := cpOnRadar(sink.items, 102); got != partial {
				t.Errorf("previously involved cherry-pick 102 active=%t, want %t", got, partial)
			} else if partial {
				got := itemByID(t, sink.items, "github:o/r#2")
				if got.GitHub.IssueID != 102 || len(got.Thread) != 1 || got.Thread[0].ID != "q" {
					t.Error("the tracked cherry-pick and its conversation must move together")
				}
			}
		})
	}
}

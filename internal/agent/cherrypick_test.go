package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

const (
	cpHuman1     = `{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"me"},"pull_request":{"url":"x"}}`
	cpHumanDone1 = `{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":"2026-12-01T09:01:00Z","user":{"login":"me"},"pull_request":{"url":"x"}}`
	cpRobot2     = `{"id":102,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"k8s-infra-cherrypick-robot"},"pull_request":{"url":"x"}}`
)

// cpRefresh runs a full refresh over existing against the given involves: pull
// request and cherry-pick search answers, and returns what is stored after it.
func cpRefresh(t *testing.T, pulls, robot string, existing ...worklist.WorkItem) []worklist.WorkItem {
	t.Helper()
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, pulls)
		case strings.Contains(q, "author:k8s-infra-cherrypick-robot"):
			fmt.Fprint(w, robot)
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
	if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	return sink.items
}

// The cherry-pick robot's open pull request in a project the user's own open work
// is in joins the radar for that project alone.
func TestRefreshAddsCherryPickOfProject(t *testing.T) {
	items := cpRefresh(t, d3Page(false, cpHuman1), d3Page(false, cpRobot2))
	got := itemByID(t, items, "github:o/r#2")
	if !got.OnRadar() || !slices.Equal(got.Signals.Reasons, []worklist.Reason{worklist.ReasonCherryPick}) {
		t.Fatalf("cherry-pick onRadar=%t reasons=%v, want on the radar for its project", got.OnRadar(), got.Signals.Reasons)
	}
}

// Once the project's only work of the user's closes, a stored cherry-pick there
// leaves the radar after a complete fetch, as a Dependabot update does.
func TestRefreshCherryPickLeavesWithItsProject(t *testing.T) {
	stored := prItem(2)
	stored.GitHub.Author, stored.GitHub.IssueID = worklist.CherryPickLogin, 102
	stored.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	stored.Signals.Reasons = []worklist.Reason{worklist.ReasonCherryPick}
	items := cpRefresh(t, d3Page(false, cpHumanDone1), d3Page(false, cpRobot2), stored)
	if got := itemByID(t, items, stored.ID); got.OnRadar() {
		t.Errorf("cherry-pick of a project gone still on the radar, reasons=%v", got.Signals.Reasons)
	}
}

// A direct read of a cherry-pick keeps the involvement a search recorded, and the
// enrich upgrade treats it as a project author's pull request.
func TestCherryPickInvolvementAndUpgrade(t *testing.T) {
	got := withInvolvement([]worklist.Reason{worklist.ReasonCherryPick}, []worklist.Reason{worklist.ReasonCommented, worklist.ReasonCherryPick})
	if !slices.Equal(got, []worklist.Reason{worklist.ReasonCommented, worklist.ReasonCherryPick}) {
		t.Errorf("withInvolvement %v", got)
	}
	got, ok := upgradeInvolved([]worklist.Reason{worklist.ReasonCherryPick})
	if !ok || !slices.Equal(got, []worklist.Reason{worklist.ReasonCommented, worklist.ReasonCherryPick}) {
		t.Errorf("upgradeInvolved %v %v", got, ok)
	}
}

// A stored cherry-pick missing from a complete fetch in a project that was never
// searched is kept as stored, unless the fetch observed the same item elsewhere: a
// transfer to another repository leaves nothing at the row's canonical path, but
// the row is still only a former address, and stays retired.
func TestSettleProjectsUnsearchedObservedElsewhere(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	one := prItem(1)
	one.GitHub.Author, one.GitHub.IssueID = "me", 101
	two := prItem(2)
	two.GitHub.Author, two.GitHub.IssueID = worklist.CherryPickLogin, 102
	two.Signals.Reasons = []worklist.Reason{worklist.ReasonCherryPick}
	moved := two
	moved.ID, moved.GitHub.Repo, moved.GitHub.Number = "github:o/x#5", "o/x", 5
	moved.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonCherryPick}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, observed := range []bool{false, true} {
		t.Run(fmt.Sprintf("observed=%t", observed), func(t *testing.T) {
			fetch := github.Fetch{Items: []worklist.WorkItem{one}, ProjectSearched: map[string]bool{}, Viewer: "me"}
			items := []worklist.WorkItem{one, retire(two, now)}
			if observed {
				fetch.Items = append(fetch.Items, moved)
				items = append(items, moved)
			}
			out := settleProjects(items, []worklist.WorkItem{one, two}, fetch, true, map[string]bool{two.ID: true}, nil, now, log)
			_, retired := worklist.Find(out, two.ID)
			if retired != observed {
				t.Errorf("former row retired=%t, want %t", retired, observed)
			}
		})
	}
}

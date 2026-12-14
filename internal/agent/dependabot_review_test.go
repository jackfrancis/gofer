package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// A one-item refresh right after the user approved a Dependabot pull request they
// were asked to review: the ended request goes before the timeline's proof that
// they took part is applied, so the item keeps "commented".
func TestItemRefreshAfterReviewKeepsParticipation(t *testing.T) {
	bot := func(s string) string {
		return strings.Replace(s, `"state":"open"`, `"state":"open","user":{"login":"dependabot[bot]"}`, 1)
	}
	srv := (&itemGitHub{}).server(t, bot(openPR1), bot(readyPull1), `[{"event":"review_requested","created_at":"2026-01-01T09:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},{"event":"reviewed","submitted_at":"2026-01-02T09:00:00Z","state":"approved","user":{"login":"me"},"id":222,"commit_id":"sha1"}]`)
	stored := prItem(1)
	stored.GitHub.Author = "dependabot[bot]"
	stored.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonDependabot}
	sink := &memSink{items: []worklist.WorkItem{stored}}
	runItemRefresh(t, srv, sink, stored.ID, nil)
	got := itemByID(t, sink.items, stored.ID).Signals
	if slices.Contains(got.Reasons, worklist.ReasonReviewRequested) || !slices.Contains(got.Reasons, worklist.ReasonCommented) {
		t.Errorf("per-item refresh after fulfilling review: reasons=%v participants=%v", got.Reasons, got.Participants)
	}
}

// A partial involves: search proves nothing about a Dependabot pull request's
// involvement: the one the store recorded is kept while its own search returns it.
func TestPartialInvolvesSearchKeepsDependabotInvolvement(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:issue is:open involves:"):
			fmt.Fprint(w, `{"total_count":1,"items":[{"id":232,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"open","user":{"login":"me"}}]}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, `{"incomplete_results":true,"total_count":1,"items":[]}`)
		case strings.Contains(q, "author:app/dependabot"):
			fmt.Fprint(w, `{"total_count":1,"items":[{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"body":"cc @me"}]}`)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, `{"total_count":0,"items":[]}`)
		case r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"head":{"sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	stored := prItem(1)
	stored.GitHub.Author = "dependabot[bot]"
	stored.GitHub.IssueID = 101
	stored.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
	sink := &memSink{items: []worklist.WorkItem{stored}}
	if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, sink.items, stored.ID).Signals.Reasons
	if !slices.Contains(got, worklist.ReasonInvolved) {
		t.Errorf("partial involves search removed prior involvement: reasons=%v", got)
	}
}

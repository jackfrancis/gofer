package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Every repository is searched exactly once, in the order given, and no query is
// longer than GitHub accepts once is:public is added.
func TestDependabotQueries(t *testing.T) {
	if got := dependabotQueries(nil); got != nil {
		t.Fatalf("no projects: %q, want no search", got)
	}
	var repos []string
	for i := range 40 {
		repos = append(repos, "kubernetes-sigs/some-long-project-name-"+strings.Repeat("x", i%7))
	}
	qs := dependabotQueries(repos)
	if len(qs) < 2 {
		t.Fatalf("%d queries for 40 long names, want them split", len(qs))
	}
	var got []string
	for _, q := range qs {
		if n := len(publicQuery(q)); n > maxSearchQuery {
			t.Errorf("query of %d characters: %q", n, q)
		}
		if !strings.HasPrefix(q, dependabotQuery+" repo:") || !hasTypeQualifier(q) {
			t.Errorf("query %q", q)
		}
		for _, f := range strings.Fields(strings.TrimPrefix(q, dependabotQuery)) {
			got = append(got, strings.TrimPrefix(f, "repo:"))
		}
	}
	if !slices.Equal(got, repos) {
		t.Fatalf("repositories searched %q, want %q", got, repos)
	}
}

// The open Dependabot pull requests of every project the user's own open work is in
// join the worklist; a project known only from a closed hit or another
// contributor's draft is not searched.
func TestFetchWorklistAddsDependabotPRsOfRadarProjects(t *testing.T) {
	var mu sync.Mutex
	var dependabotQ []string
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		}
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "is:issue") && strings.Contains(q, "involves:@me"):
			_, _ = w.Write([]byte(`{"total_count":2,"items":[
				{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/a","state":"open","user":{"login":"me"}},
				{"id":102,"number":2,"repository_url":"https://api.github.com/repos/o/closed","state":"closed","user":{"login":"me"}}]}`))
		case strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			_, _ = w.Write([]byte(`{"total_count":2,"items":[
				{"id":103,"number":3,"repository_url":"https://api.github.com/repos/o/drafts","state":"open","draft":true,"user":{"login":"someone"},"pull_request":{"url":"x"}},
				{"id":104,"number":4,"repository_url":"https://api.github.com/repos/x/y","state":"open","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"}}]}`))
		case strings.Contains(q, "review-requested:@me"):
			_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
		case strings.Contains(q, "author:app/dependabot"):
			mu.Lock()
			dependabotQ = append(dependabotQ, q)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"total_count":2,"items":[
				{"id":110,"number":10,"repository_url":"https://api.github.com/repos/o/a","state":"open","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"}},
				{"id":104,"number":4,"repository_url":"https://api.github.com/repos/x/y","state":"open","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"}}]}`))
		default:
			t.Errorf("unexpected query %q", q)
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer srv.Close()

	f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{dependabotQuery + " repo:o/a repo:x/y is:public"}; !slices.Equal(dependabotQ, want) {
		t.Fatalf("dependabot searches %q, want %q", dependabotQ, want)
	}
	if !f.Complete {
		t.Error("fetch incomplete, want complete")
	}
	got := map[string][]worklist.Reason{}
	for _, it := range f.Items {
		got[it.ID] = it.Signals.Reasons
	}
	want := map[string][]worklist.Reason{
		"github:o/a#1": {worklist.ReasonAuthor},
		// The closed hit is in Items for ingest to retire (agent.retireClosed).
		"github:o/closed#2": {worklist.ReasonAuthor},
		// On the radar for its project alone.
		"github:o/a#10": {worklist.ReasonDependabot},
		// Involved too: both searches returned it, one item.
		"github:x/y#4": {worklist.ReasonInvolved, worklist.ReasonDependabot},
	}
	if len(got) != len(want) {
		t.Fatalf("items %v, want %v", got, want)
	}
	for id, rs := range want {
		if !slices.Equal(got[id], rs) {
			t.Errorf("%s reasons %v, want %v", id, got[id], rs)
		}
	}
}

// A Dependabot search that fails never fails the fetch: the rest of it stands, and
// the fetch is incomplete, so nothing is retired by its absence.
func TestFetchWorklistDependabotSearchFailureIsPartial(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		}
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "author:app/dependabot"):
			w.WriteHeader(http.StatusUnprocessableEntity)
		case strings.Contains(q, "is:issue") && strings.Contains(q, "involves:@me"):
			_, _ = w.Write([]byte(`{"total_count":1,"items":[{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/a","state":"open","user":{"login":"me"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
		}
	}))
	defer srv.Close()

	f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if f.Complete {
		t.Error("fetch complete after a failed Dependabot search, want incomplete")
	}
	if !f.ReviewRequestsComplete {
		t.Error("the review search was whole")
	}
	if len(f.Items) != 1 || f.Items[0].ID != "github:o/a#1" {
		t.Fatalf("items %+v, want the involves: hit", f.Items)
	}
}

// A Dependabot pull request carries ReasonDependabot from any search or read; only
// involves: adds involvement beside it, and the viewer's own relationships stand.
func TestReasonsForDependabot(t *testing.T) {
	pr := func(author string, assignees ...string) searchItem {
		it := searchItem{PullRequest: &struct {
			URL      string     `json:"url"`
			MergedAt *time.Time `json:"merged_at"`
		}{URL: "x"}}
		it.User = &struct {
			Login     string `json:"login"`
			AvatarURL string `json:"avatar_url"`
		}{Login: author}
		for _, a := range assignees {
			it.Assignees = append(it.Assignees, struct {
				Login string `json:"login"`
			}{a})
		}
		return it
	}
	bot := pr("Dependabot[bot]")
	cases := []struct {
		name string
		from worklist.Reason
		it   searchItem
		want []worklist.Reason
	}{
		{"dependabot search", worklist.ReasonDependabot, bot, []worklist.Reason{worklist.ReasonDependabot}},
		{"direct read", readFrom(bot), bot, []worklist.Reason{worklist.ReasonDependabot}},
		{"involves", worklist.ReasonInvolved, bot, []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}},
		{"assigned", worklist.ReasonDependabot, pr("dependabot[bot]", "me"), []worklist.Reason{worklist.ReasonDependabot, worklist.ReasonAssignee}},
		{"review", worklist.ReasonReviewRequested, bot, []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonDependabot}},
		{"added", worklist.ReasonAdded, bot, []worklist.Reason{worklist.ReasonAdded, worklist.ReasonDependabot}},
		{"not dependabot", readFrom(pr("someone")), pr("someone"), []worklist.Reason{worklist.ReasonInvolved}},
	}
	for _, c := range cases {
		if got := reasonsFor(c.from, c.it, "me"); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// An issue opened by an account of that name is not a Dependabot pull request.
	issue := bot
	issue.PullRequest = nil
	if issue.dependabot() {
		t.Error("an issue counted as a Dependabot pull request")
	}
}

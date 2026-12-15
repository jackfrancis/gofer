package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// The cherry-pick robot's open pull requests in every project the user's own open
// work is in join the worklist, as Dependabot's do: searched with their own author
// qualifier, under the same repo: qualifiers, and named as on the radar for their
// project alone unless a relationship search returned them too.
func TestFetchWorklistAddsCherryPicksOfRadarProjects(t *testing.T) {
	var mu sync.Mutex
	var cherryQ []string
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		}
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "is:issue") && strings.Contains(q, "involves:@me"):
			_, _ = w.Write([]byte(`{"total_count":1,"items":[
				{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/a","state":"open","user":{"login":"me"}}]}`))
		case strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			_, _ = w.Write([]byte(`{"total_count":1,"items":[
				{"id":104,"number":4,"repository_url":"https://api.github.com/repos/x/y","state":"open","user":{"login":"k8s-infra-cherrypick-robot"},"assignees":[{"login":"me"}],"pull_request":{"url":"x"}}]}`))
		case strings.Contains(q, "review-requested:@me"), strings.Contains(q, "author:app/dependabot"):
			_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
		case strings.Contains(q, "author:k8s-infra-cherrypick-robot"):
			mu.Lock()
			cherryQ = append(cherryQ, q)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"total_count":2,"items":[
				{"id":110,"number":10,"repository_url":"https://api.github.com/repos/o/a","state":"open","user":{"login":"K8s-Infra-Cherrypick-Robot"},"pull_request":{"url":"x"}},
				{"id":104,"number":4,"repository_url":"https://api.github.com/repos/x/y","state":"open","user":{"login":"k8s-infra-cherrypick-robot"},"assignees":[{"login":"me"}],"pull_request":{"url":"x"}}]}`))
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
	want := []string{projectQuery("author:k8s-infra-cherrypick-robot") + " repo:o/a repo:x/y is:public"}
	if !slices.Equal(cherryQ, want) {
		t.Fatalf("cherry-pick searches %q, want %q", cherryQ, want)
	}
	if !f.Complete {
		t.Error("fetch incomplete, want complete")
	}
	got := map[string][]worklist.Reason{}
	for _, it := range f.Items {
		got[it.ID] = it.Signals.Reasons
	}
	wantReasons := map[string][]worklist.Reason{
		"github:o/a#1": {worklist.ReasonAuthor},
		// On the radar for its project alone (the login's case ignored).
		"github:o/a#10": {worklist.ReasonCherryPick},
		// Assigned to the user too: both searches returned it, one item.
		"github:x/y#4": {worklist.ReasonCherryPick, worklist.ReasonAssignee},
	}
	if len(got) != len(wantReasons) {
		t.Fatalf("items %v, want %v", got, wantReasons)
	}
	for id, rs := range wantReasons {
		if !slices.Equal(got[id], rs) {
			t.Errorf("%s reasons %v, want %v", id, got[id], rs)
		}
	}
	if !f.ProjectOnly["github:o/a#10"] || f.ProjectOnly["github:x/y#4"] || f.ProjectOnly["github:o/a#1"] {
		t.Errorf("ProjectOnly %v, want only o/a#10", f.ProjectOnly)
	}
}

// A direct read of a cherry-pick starts from its project reason, as Dependabot's
// does; an issue the robot opened is not one.
func TestCherryPickReadFrom(t *testing.T) {
	var it searchItem
	if err := json.Unmarshal([]byte(`{"number":1,"user":{"login":"k8s-infra-cherrypick-robot"},"pull_request":{"url":"x"}}`), &it); err != nil {
		t.Fatal(err)
	}
	if got := readFrom(it); got != worklist.ReasonCherryPick {
		t.Errorf("readFrom %q, want %q", got, worklist.ReasonCherryPick)
	}
	it.PullRequest = nil
	if got := readFrom(it); got != worklist.ReasonInvolved {
		t.Errorf("issue: readFrom %q, want %q", got, worklist.ReasonInvolved)
	}
}

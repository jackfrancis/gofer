package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Each test starts with one known open Dependabot PR (#2); #1 is a second PR in the
// same repo.
const (
	d3NoHits  = `{"total_count":0,"items":[]}`
	d3Issue   = `{"id":103,"number":3,"repository_url":"https://api.github.com/repos/o/r","state":"open","user":{"login":"me"}}`
	d3Open1   = `{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"body":"cc @me"}`
	d3Closed1 = `{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":"2026-12-01T09:01:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"body":"cc @me"}`
	d3Open2   = `{"id":102,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"}}`
	d3Merged2 = `{"id":102,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":"2026-12-01T09:01:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x","merged_at":"2026-12-01T09:01:00Z"}}`
)

func d3Page(incomplete bool, hits ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"incomplete_results":%t,"items":[%s]}`, len(hits), incomplete, strings.Join(hits, ","))
}

// d3Refresh runs a full refresh over the stored #2 (prior reasons beside
// ReasonDependabot) against the given search answers and #2's timeline, and returns
// #2 as stored after it.
func d3Refresh(t *testing.T, issues, pulls, bots, timeline string, prior ...worklist.Reason) worklist.WorkItem {
	t.Helper()
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:issue is:open involves:"):
			fmt.Fprint(w, issues)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, pulls)
		case strings.Contains(q, "author:app/dependabot"):
			fmt.Fprint(w, bots)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		case r.URL.Path == "/repos/o/r/issues/2/timeline":
			fmt.Fprint(w, timeline)
		case r.URL.Path == "/repos/o/r/pulls/2":
			fmt.Fprint(w, `{"head":{"sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	stored := prItem(2)
	stored.GitHub.Author, stored.GitHub.IssueID = worklist.DependabotLogin, 102
	stored.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	stored.Signals.Reasons = append(slices.Clone(prior), worklist.ReasonDependabot)
	sink := &memSink{items: []worklist.WorkItem{stored}}
	if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	return itemByID(t, sink.items, stored.ID)
}

// A confirmed merge is positive evidence even if the repo is no longer a project.
func TestRefreshRecordsMergeWhenProjectCloses(t *testing.T) {
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			got := d3Refresh(t, d3NoHits, d3Page(false, d3Open1), d3Page(partial, d3Closed1, d3Merged2), `[]`)
			if !got.GitHub.Merged || got.Meta.CompletedAt.IsZero() {
				t.Errorf("GitHub reported #2 merged: onRadar=%t state=%s merged=%t retired=%t", got.OnRadar(), got.GitHub.State, got.GitHub.Merged, !got.Meta.CompletedAt.IsZero())
			}
		})
	}
}

// GitHub's issue search can be incomplete while PR involvement is conclusive.
func TestRefreshIssueSearchDoesNotSupplyPRInvolvement(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partialIssues=%t", partial), func(t *testing.T) {
			got := d3Refresh(t, d3Page(partial, d3Issue), d3NoHits, d3Page(false, d3Open2), `[]`, worklist.ReasonInvolved)
			if slices.Contains(got.Signals.Reasons, worklist.ReasonInvolved) {
				t.Errorf("PR involvement walk was complete without #2, got %v", got.Signals.Reasons)
			}
		})
	}
}

// The timeline refines the generic involves match, not a second reason for the same comment.
func TestRefreshPartialInvolvementDoesNotDoubleCountComment(t *testing.T) {
	const timeline = `[{"event":"commented","created_at":"2026-12-01T08:00:00Z","user":{"login":"me"},"body":"Looks good"}]`
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partialPRs=%t", partial), func(t *testing.T) {
			got := d3Refresh(t, d3NoHits, d3Page(partial, d3Open2), d3Page(false, d3Open2), timeline, worklist.ReasonCommented)
			if !slices.Equal(got.Signals.Reasons, []worklist.Reason{worklist.ReasonCommented, worklist.ReasonDependabot}) {
				t.Errorf("one proven comment: reasons=%v", got.Signals.Reasons)
			}
		})
	}
}

// The only relationship hit appears closed in the bot search. The store saw it
// open at that very second, and the direct tie read confirms it is still open.
func TestRefreshOpenProjectConfirmedByTieRead(t *testing.T) {
	const fresh = `{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:01:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"body":"cc @me","title":"Confirmed reopen"}`
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, d3Page(false, d3Open1))
		case strings.Contains(q, "author:app/dependabot"):
			fmt.Fprint(w, d3Page(false, d3Closed1, d3Open2))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		case r.URL.Path == "/repos/o/r/issues/1":
			fmt.Fprint(w, fresh)
		case r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"id":999,"number":1,"state":"open","updated_at":"2026-12-01T09:01:00Z","user":{"login":"dependabot[bot]"},"body":"cc @me","title":"Confirmed reopen","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"sha1"}}`)
		case r.URL.Path == "/repos/o/r/pulls/2":
			fmt.Fprint(w, `{"head":{"sha":"sha2"},"base":{"repo":{"full_name":"o/r"}}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	one, two := prItem(1), prItem(2)
	one.GitHub.Author, one.GitHub.IssueID = worklist.DependabotLogin, 101
	one.GitHub.UpdatedAt = time.Date(2026, 12, 1, 9, 1, 0, 0, time.UTC)
	one.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
	two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
	two.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
	sink := &memSink{items: []worklist.WorkItem{one, two}}
	if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got1 := itemByID(t, sink.items, one.ID)
	got2 := itemByID(t, sink.items, two.ID)
	if !got1.OnRadar() || got1.GitHub.Title != "Confirmed reopen" || !slices.Contains(got1.Signals.Reasons, worklist.ReasonInvolved) {
		t.Fatalf("setup: failed to re-read #1: state=%v title=%s reasons=%v", got1.GitHub.State, got1.GitHub.Title, got1.Signals.Reasons)
	}
	if !got2.OnRadar() {
		t.Errorf("#1 confirmed open, #2 explicitly returned open, but #2 retired=%t", !got2.Meta.CompletedAt.IsZero())
	}
}

// An open update whose project is gone (the project's only qualifying item closed)
// leaves the radar as a complete fetch retires anything it no longer returns, and
// stays as stored after a partial one, which proves nothing gone.
func TestRefreshOpenUpdateLeavesWithItsProject(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			got := d3Refresh(t, d3NoHits, d3Page(false, d3Open1), d3Page(partial, d3Closed1, d3Open2), `[]`)
			if retired := !got.Meta.CompletedAt.IsZero(); retired != !partial {
				t.Errorf("retired=%t onRadar=%t, want retired only after a complete fetch", retired, got.OnRadar())
			}
		})
	}
}

// A project only ingest's reconciliation shows (the store holds the only qualifying
// item open, newer than a closed search copy) was never searched for Dependabot:
// its stored updates are not retired as missing.
func TestRefreshUnsearchedProjectRetiresNothing(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case strings.Contains(q, "is:pr is:open involves:"):
			fmt.Fprint(w, d3Page(false, d3Closed1))
		case strings.Contains(q, "author:app/dependabot"):
			t.Errorf("searched %q for a project the searches showed closed", q)
			fmt.Fprint(w, d3NoHits)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, d3NoHits)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	one, two := prItem(1), prItem(2)
	one.GitHub.Author, one.GitHub.IssueID = worklist.DependabotLogin, 101
	one.GitHub.UpdatedAt = time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC) // newer than the closed copy
	one.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonDependabot}
	two.GitHub.Author, two.GitHub.IssueID = worklist.DependabotLogin, 102
	two.GitHub.UpdatedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	two.Signals.Reasons = []worklist.Reason{worklist.ReasonDependabot}
	sink := &memSink{items: []worklist.WorkItem{one, two}}
	if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, sink.items, one.ID); !got.OnRadar() {
		t.Fatalf("setup: #1 retired=%t, want the store's newer open state kept", !got.Meta.CompletedAt.IsZero())
	}
	if got := itemByID(t, sink.items, two.ID); !got.OnRadar() {
		t.Errorf("#2 retired=%t though its project was never searched", !got.Meta.CompletedAt.IsZero())
	}
}

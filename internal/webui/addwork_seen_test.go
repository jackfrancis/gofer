package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/agent"
	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

type seenFinder func() ghcomment.Issue

func (f seenFinder) FindWork(context.Context, string, string, int) (ghcomment.Issue, error) {
	return f(), nil
}

type seenVendor struct{}

func (seenVendor) Vend(context.Context, string) (string, error) { return "tok", nil }

// Add Work records the GitHub version it read open (AddedSeen), and ingest weighs
// states against that, never against AddedAt, gofer's save time. Here GitHub served
// the open snapshot at 12:00:00, the PR closed at 12:00:01 while the answer was in
// flight, and the add was saved at 12:00:02: the fresh reads of the close retire it.
// (Reproduced in the PR #82 review.)
func TestAddWorkComparesGitHubVersionNotSaveTime(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	t1, t2 := t0.Add(time.Second), t0.Add(2*time.Second)
	now := t0
	upstream := ghcomment.Issue{Repo: "o/r", Number: 1, Title: "PR", State: "open", PullRequest: true, UpdatedAt: t0}
	finder := seenFinder(func() ghcomment.Issue {
		openResponse := upstream
		upstream.State = "closed"
		upstream.UpdatedAt = t1
		now = t2
		return openResponse
	})
	store := worklist.NewMemoryStore()
	h := addHandler(store, finder, &recordPipeline{}, now)
	h.now = func() time.Time { return now }
	rec := postAdd(h, "o/r#1", "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/search/issues":
			fmt.Fprint(w, `{"total_count":0,"items":[]}`)
		case "/repos/o/r/issues/1":
			fmt.Fprintf(w, `{"id":101,"number":1,"title":"PR","state":%q,"updated_at":%q,"repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"}}`, upstream.State, upstream.UpdatedAt.Format(time.RFC3339))
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	for range 2 {
		if err := agent.Run(context.Background(), agent.Params{JobType: agent.JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, seenVendor{}, agent.NewStoreSink(store, "github:1")); err != nil {
			t.Fatal(err)
		}
	}
	g, ok, err := store.Get(context.Background(), "github:1", "github:o/r#1")
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if g.OnRadar() {
		t.Fatalf("open snapshot %s; genuine close %s; add saved %s; two fresh closed reads left the PR on the radar", t0, t1, g.AddedAt)
	}
}

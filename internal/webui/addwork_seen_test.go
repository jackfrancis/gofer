package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

// Add Work's observation is one GitHub snapshot: its version dates only the fields it
// read (an add on an existing row records them together), and the single-item
// refresh weighs it exactly as a full refresh does. (Reproduced in the PR #82
// review.)
func TestAddWorkObservationIsOneSnapshot(t *testing.T) {
	ctx := context.Background()
	const owner = "github:1"
	const id = "github:o/r#1"
	t0 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	collect := func(t *testing.T, s *worklist.MemoryStore, readState, search string, at time.Time, itemID string) {
		t.Helper()
		raw := fmt.Sprintf(`{"id":101,"number":1,"repository_url":"https://api.github.com/repos/o/r","title":"Ready now","state":%q,"updated_at":%q,"created_at":"2026-01-01T00:00:00Z","user":{"login":"me"},"draft":false,"pull_request":{"url":"x"}}`, readState, at.Format(time.RFC3339))
		srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			switch {
			case r.URL.Path == "/user":
				fmt.Fprint(w, `{"login":"me"}`)
			case r.URL.Path == "/search/issues" && search != "" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
				fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, raw)
			case r.URL.Path == "/search/issues":
				fmt.Fprint(w, `{"total_count":0,"items":[]}`)
			case r.URL.Path == "/repos/o/r/issues/1":
				fmt.Fprint(w, raw)
			case r.URL.Path == "/repos/o/r/pulls/1":
				fmt.Fprintf(w, `{"id":1101,"number":1,"state":%q,"updated_at":%q,"draft":false,"title":"Ready now","user":{"login":"me"},"base":{"repo":{"full_name":"o/r"}}}`, readState, at.Format(time.RFC3339))
			default:
				fmt.Fprint(w, `[]`)
			}
		}))
		defer srv.Close()
		if err := agent.Run(ctx, agent.Params{JobType: agent.JobIngest, ItemID: itemID, GitHubBaseURL: srv.URL, Client: srv.Client()}, seenVendor{}, agent.NewStoreSink(s, owner)); err != nil {
			t.Fatal(err)
		}
	}
	add := func(t *testing.T, s *worklist.MemoryStore) {
		t.Helper()
		f := &fakeFinder{issue: ghcomment.Issue{Repo: "o/r", Number: 1, Title: "Ready now", State: "open", PullRequest: true, Author: "me", Draft: false, UpdatedAt: t1}}
		rec := postAdd(addHandler(s, f, &recordPipeline{}, t1.Add(time.Minute)), "o/r#1", "Sec-Fetch-Site", "same-origin")
		if rec.Code != http.StatusSeeOther {
			t.Fatal(rec.Code)
		}
	}
	t.Run("add on an existing row must not upgrade the previous draft to the ready version", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		old := worklist.WorkItem{ID: id, Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{IssueID: 101, Repo: "o/r", Number: 1, Title: "Old draft", Author: "me", State: "open", Draft: true, UpdatedAt: t0}, Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonAuthor}}}
		s.Seed(owner, old)
		add(t, s)
		for range 2 {
			collect(t, s, "open", "hit", t1, "")
		}
		g, ok, err := s.Get(ctx, owner, id)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if g.GitHub.Draft || g.GitHub.Title != "Ready now" {
			t.Errorf("Add Work and two searches returned ready at %s; stored draft=%v title=%q version=%s", t1, g.GitHub.Draft, g.GitHub.Title, g.GitHub.UpdatedAt)
		}
	})
	t.Run("per-item and full refresh agree on an unmerged close older than Add Work's open read", func(t *testing.T) {
		for _, itemID := range []string{"", id} {
			s := worklist.NewMemoryStore()
			add(t, s)
			collect(t, s, "closed", "", t0, itemID)
			g, ok, err := s.Get(ctx, owner, id)
			if !ok || err != nil {
				t.Fatal(ok, err)
			}
			if !g.OnRadar() {
				t.Errorf("item filter %q: stale close %s beat Add Work's open snapshot %s", itemID, g.GitHub.UpdatedAt, t1)
			}
		}
	})
}

// A renamed or recreated repository can serve a PR at the number of a stored issue.
// Add Work verifies the item (issue ID, else type and creation time) before touching
// the stored row: the predecessor is archived with its discussion, never given the
// PR's fields. (Reproduced in the PR #82 review.)
func TestAddWorkVerifiesTheItemAtThePath(t *testing.T) {
	const owner = "github:1"
	const key = "github:o/r#1"
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	old := worklist.WorkItem{ID: key, Source: "github", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{IssueID: 101, Repo: "o/r", Number: 1, State: "open", Author: "alice", Title: "Original issue", UpdatedAt: t0}, Signals: worklist.Signals{OpenedAt: t0}, Thread: []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "Original issue's discussion"}}}
	s := worklist.NewMemoryStore()
	s.Seed(owner, old)
	finder := &fakeFinder{issue: ghcomment.Issue{Repo: "o/r", Number: 1, Title: "Replacement PR", State: "open", PullRequest: true, Draft: true, CreatedAt: t1, UpdatedAt: t2, Author: "bob"}}
	rec := postAdd(addHandler(s, finder, &recordPipeline{}, t2.Add(time.Second)), "o/r#1", "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	g, ok, err := s.Get(context.Background(), owner, key)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if g.GitHub.IssueID == 101 && (g.GitHub.Title == finder.issue.Title || g.GitHub.Draft || g.GitHub.UpdatedAt.Equal(t2)) {
		t.Fatalf("Add Work served Bob's replacement draft PR; stored original id=%d type=%s author=%s title=%q draft=%v updated=%v thread=%s", g.GitHub.IssueID, g.Type, g.GitHub.Author, g.GitHub.Title, g.GitHub.Draft, g.GitHub.UpdatedAt, g.Thread[0].Content)
	}
	if g.Type != worklist.TypePullRequest || g.GitHub.Title != finder.issue.Title || len(g.Thread) != 0 {
		t.Errorf("path row: type=%s title=%q thread=%d, want the replacement PR, new", g.Type, g.GitHub.Title, len(g.Thread))
	}
	items, _ := s.List(context.Background(), owner)
	kept := false
	for _, it := range items {
		kept = kept || (worklist.IsArchivedID(it.ID) && it.GitHub.IssueID == 101 && len(it.Thread) == 1)
	}
	if !kept {
		t.Error("the original issue and its discussion were not archived")
	}
}

package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// FetchItem maps a pull request read directly, as a search hit is mapped, taking what
// the issue and the pull share from the pull, under the repository's canonical name.
func TestFetchItemPullRequest(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/issues/7":
			// The issues endpoint says ready; the pull says draft and wins.
			_, _ = w.Write([]byte(`{"id":555,"number":7,"title":"Add a cache","html_url":"https://github.com/o/r/pull/7","state":"open","draft":false,
				"updated_at":"2026-03-04T05:06:07Z","created_at":"2026-03-01T00:00:00Z","comments":3,
				"repository_url":"` + "http://" + r.Host + `/repos/o/r",
				"user":{"login":"Alice","avatar_url":"https://avatars.githubusercontent.com/u/42?v=4"},
				"assignees":[{"login":"me"}],"labels":[{"name":"bug","color":"d73a4a"}],
				"pull_request":{"url":"x"}}`))
		case "/repos/o/r/pulls/7":
			_, _ = w.Write([]byte(`{"id":999,"number":7,"title":"Add a cache","html_url":"https://github.com/o/r/pull/7","state":"open","draft":true,"merged_at":null,
				"updated_at":"2026-03-04T05:06:07Z","created_at":"2026-03-01T00:00:00Z","comments":3,
				"user":{"login":"Alice","avatar_url":"https://avatars.githubusercontent.com/u/42?v=4"},
				"assignees":[{"login":"me"}],"labels":[{"name":"bug","color":"d73a4a"}],
				"base":{"repo":{"full_name":"o/r"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 7, "me")
	if err != nil {
		t.Fatal(err)
	}
	it := got.Item
	if it.GitHub.IssueID != 555 {
		t.Fatalf("issue id = %d, want the issue's (555), never the pull's", it.GitHub.IssueID)
	}
	if it.ID != "github:o/r#7" || it.GitHub.Repo != "o/r" || it.Type != worklist.TypePullRequest {
		t.Fatalf("item = %q %q %q", it.ID, it.GitHub.Repo, it.Type)
	}
	if !it.GitHub.Draft || it.GitHub.Merged || it.GitHub.State != "open" {
		t.Fatalf("state: draft=%v merged=%v state=%q; want the pull's draft state", it.GitHub.Draft, it.GitHub.Merged, it.GitHub.State)
	}
	if !it.GitHub.UpdatedAt.Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) || it.Signals.Comments != 3 {
		t.Fatalf("updated %v comments %d", it.GitHub.UpdatedAt, it.Signals.Comments)
	}
	if !slices.Equal(it.Signals.Reasons, []worklist.Reason{worklist.ReasonAssignee}) {
		t.Fatalf("reasons = %v; want the assignment the payload proves", it.Signals.Reasons)
	}
	if it.GitHub.LabelColor("bug") != "d73a4a" || it.GitHub.AuthorAvatar != "u/42" {
		t.Fatalf("label color %q, avatar %q", it.GitHub.LabelColor("bug"), it.GitHub.AuthorAvatar)
	}
	// Alice's draft is not the viewer's work.
	if !got.OthersDraft {
		t.Fatal("OthersDraft = false for another contributor's draft")
	}
}

// A closed issue reads as closed, with its reason; the viewer's own item is theirs.
func TestFetchItemClosedIssue(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues/9" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"number":9,"title":"Flaky","state":"closed","state_reason":"completed","user":{"login":"ME"}}`))
	}))
	defer srv.Close()

	got, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 9, "me")
	if err != nil {
		t.Fatal(err)
	}
	if got.OthersDraft || got.Item.Type != worklist.TypeIssue || got.Item.GitHub.State != "closed" || got.Item.GitHub.StateReason != "completed" {
		t.Fatalf("read = %+v", got)
	}
	if !slices.Equal(got.Item.Signals.Reasons, []worklist.Reason{worklist.ReasonAuthor}) {
		t.Fatalf("reasons = %v", got.Item.Signals.Reasons)
	}
}

// A private repository is refused before any item is read, and an unreadable pull
// fails the read rather than guess its draft state.
func TestFetchItemRefusals(t *testing.T) {
	t.Run("private", func(t *testing.T) {
		var reads int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := githubtest.RepoLookup(r); ok {
				_, _ = w.Write([]byte(`{"id":1,"full_name":"o/r","private":true}`))
				return
			}
			reads++
		}))
		defer srv.Close()
		_, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 1, "me")
		if !errors.Is(err, ErrNotPublic) || reads != 0 {
			t.Fatalf("err = %v, reads = %d; want ErrNotPublic and no item read", err, reads)
		}
	})
	t.Run("pull unreadable", func(t *testing.T) {
		srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/o/r/issues/2" {
				_, _ = w.Write([]byte(`{"number":2,"state":"open","pull_request":{"url":"x"}}`))
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		if _, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 2, "me"); err == nil {
			t.Fatal("FetchItem succeeded with the pull unreadable")
		}
	})
}

// The pull, read after the issue, decides a pull request's lifecycle: one that merged
// between the two reads is recorded closed and merged, at the pull's update time,
// never merged yet open.
func TestFetchItemPullDecidesLifecycle(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/issues/7":
			_, _ = w.Write([]byte(`{"number":7,"state":"open","updated_at":"2026-03-01T00:00:00Z","pull_request":{"url":"x"}}`))
		case "/repos/o/r/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"state":"closed","merged_at":"2026-03-01T00:00:05Z","updated_at":"2026-03-01T00:00:05Z","base":{"repo":{"full_name":"o/r"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	got, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 7, "me")
	if err != nil {
		t.Fatal(err)
	}
	g := got.Item.GitHub
	if g.State != "closed" || !g.Merged || !g.UpdatedAt.Equal(time.Date(2026, 3, 1, 0, 0, 5, 0, time.UTC)) {
		t.Fatalf("state %q merged %v updated %v; want the pull's", g.State, g.Merged, g.UpdatedAt)
	}
}

// A review requested of the viewer by name is recorded; a team request, or a request
// of someone else, is not.
func TestFetchItemPersonalReviewRequest(t *testing.T) {
	for _, tc := range []struct {
		name, reviewers string
		want            bool
	}{
		{"viewer", `"requested_reviewers":[{"login":"bob"},{"login":"ME"}]`, true},
		{"others", `"requested_reviewers":[{"login":"bob"}],"requested_teams":[{"slug":"my-team"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/issues/7":
					_, _ = w.Write([]byte(`{"number":7,"state":"open","user":{"login":"alice"},"pull_request":{"url":"x"}}`))
				case "/repos/o/r/pulls/7":
					_, _ = w.Write([]byte(`{"number":7,"state":"open","user":{"login":"alice"},` + tc.reviewers + `,"base":{"repo":{"full_name":"o/r"}}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			got, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 7, "me")
			if err != nil {
				t.Fatal(err)
			}
			rs := got.Item.Signals.Reasons
			if slices.Contains(rs, worklist.ReasonReviewRequested) != tc.want || (tc.want && slices.Contains(rs, worklist.ReasonInvolved)) {
				t.Fatalf("reasons = %v, want review requested %v", rs, tc.want)
			}
		})
	}
}

// A lagging issue answer never stamps its older fields with the pull's newer time:
// title, labels, assignees and comments come from the pull too, and only the
// reactions, which the pull does not carry, from the issue.
func TestFetchItemLaggingIssue(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/issues/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"Old title","state":"open","updated_at":"2026-03-01T00:00:00Z","comments":1,
				"labels":[{"name":"old","color":"000000"}],"reactions":{"total_count":4},"pull_request":{"url":"x"}}`))
		case "/repos/o/r/pulls/7":
			_, _ = w.Write([]byte(`{"number":7,"title":"New title","state":"open","updated_at":"2026-03-01T00:05:00Z","comments":2,
				"labels":[{"name":"new","color":"ffffff"}],"assignees":[{"login":"me"}],"base":{"repo":{"full_name":"o/r"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	got, err := newTestClient(srv).FetchItem(context.Background(), "tok", "o/r", 7, "me")
	if err != nil {
		t.Fatal(err)
	}
	it := got.Item
	if it.GitHub.Title != "New title" || !slices.Equal(it.Signals.Labels, []string{"new"}) || it.Signals.Comments != 2 ||
		!it.GitHub.UpdatedAt.Equal(time.Date(2026, 3, 1, 0, 5, 0, 0, time.UTC)) {
		t.Fatalf("took the issue's older fields: title %q labels %v comments %d updated %v", it.GitHub.Title, it.Signals.Labels, it.Signals.Comments, it.GitHub.UpdatedAt)
	}
	if !slices.Equal(it.Signals.Reasons, []worklist.Reason{worklist.ReasonAssignee}) || it.Signals.Reactions != 4 {
		t.Fatalf("reasons %v reactions %d; want the pull's assignment and the issue's reactions", it.Signals.Reasons, it.Signals.Reactions)
	}
}

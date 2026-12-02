package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// The comments and review summaries the timeline holds name the item's references,
// newest first; a bot's words are left out.
func TestItemActivityReferences(t *testing.T) {
	srv := timelineServer(`[
		{"event":"commented","created_at":"2026-01-01T00:00:00Z","actor":{"login":"bob"},"body":"blocked on #7"},
		{"event":"commented","created_at":"2026-01-02T00:00:00Z","actor":{"login":"ci-bot","type":"Bot"},"body":"see #9"},
		{"event":"reviewed","state":"commented","submitted_at":"2026-01-03T00:00:00Z","user":{"login":"amy"},"body":"Dup of other/x#3, also #7"},
		{"event":"commented","created_at":"2026-01-04T00:00:00Z","actor":{"login":"amy"},"body":"this is #1 itself"}
	]`)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	want := []worklist.RefKey{{Repo: "other/x", Number: 3}, {Repo: "o/r", Number: 7}}
	if !reflect.DeepEqual(a.References, want) {
		t.Fatalf("References = %v, want %v", a.References, want)
	}
}

// The body of a search hit is read only for its references, an empty list when it
// names none.
func TestWorkItemBodyRefs(t *testing.T) {
	hit := searchItem{Number: 1, RepositoryURL: defaultBaseURL + "/repos/o/r", Body: "Fixes #3 and o/r#1 (itself)"}
	it := hit.workItem(nil, time.Now())
	if got := it.GitHub.BodyRefs; got == nil || !reflect.DeepEqual(got.Refs, []worklist.RefKey{{Repo: "o/r", Number: 3}}) {
		t.Fatalf("BodyRefs = %+v", got)
	}
	hit.Body = ""
	if got := hit.workItem(nil, time.Now()).GitHub.BodyRefs; got == nil || len(got.Refs) != 0 {
		t.Fatalf("BodyRefs of an empty body = %+v, want an empty list", got)
	}
}

func TestRefSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/secret/repo":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "full_name": "secret/repo", "private": true})
			return
		case "/repos/o/r/issues/7":
			_, _ = w.Write([]byte(`{"repository_url":"` + "http://" + r.Host + `/repos/o/r","title":"Add it","state":"closed",
				"draft":false,"user":{"login":"bob","avatar_url":"https://avatars.githubusercontent.com/u/5?v=4"},
				"labels":[{"name":"kind/bug","color":"D73A4A"}],"pull_request":{"merged_at":"2026-01-01T00:00:00Z"}}`))
			return
		case "/repos/o/r/issues/8":
			http.NotFound(w, r)
			return
		case "/repos/o/r/issues/9":
			http.Error(w, "boom", http.StatusBadGateway)
			return
		case "/repos/o/r/issues/11":
			http.Error(w, "deleted", http.StatusGone)
			return
		case "/repos/old/r/issues/12":
			// Transferred: GitHub answers for the issue where it now lives.
			_, _ = w.Write([]byte(`{"repository_url":"http://` + r.Host + `/repos/new/r","number":37,"title":"Moved","state":"open"}`))
			return
		}
		githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }).ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.Client(), srv.URL)
	ctx := context.Background()

	s, err := c.RefSummary(ctx, "tok", worklist.RefKey{Repo: "o/r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	want := worklist.RefSummary{Repo: "o/r", Number: 7, Type: worklist.TypePullRequest, Title: "Add it", State: "closed",
		Merged: true, Author: "bob", AuthorAvatar: "u/5", Labels: []string{"kind/bug"}, LabelColors: map[string]string{"kind/bug": "d73a4a"}}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("RefSummary = %+v, want %+v", s, want)
	}
	for _, ref := range []worklist.RefKey{{Repo: "secret/repo", Number: 1}, {Repo: "o/r", Number: 8}, {Repo: "o/r", Number: 11}} {
		if _, err := c.RefSummary(ctx, "tok", ref); !errors.Is(err, ErrRefGone) {
			t.Errorf("RefSummary(%v) err = %v, want ErrRefGone", ref, err)
		}
	}
	if _, err := c.RefSummary(ctx, "tok", worklist.RefKey{Repo: "o/r", Number: 9}); err == nil || errors.Is(err, ErrRefGone) {
		t.Errorf("a 502 = %v, want a transient error", err)
	}
	moved, err := c.RefSummary(ctx, "tok", worklist.RefKey{Repo: "old/r", Number: 12})
	if err != nil || moved.Ref() != (worklist.RefKey{Repo: "old/r", Number: 12}) || moved.Resolved == nil ||
		*moved.Resolved != (worklist.RefKey{Repo: "new/r", Number: 37}) {
		t.Errorf("a transferred issue = %+v, %v; want it keyed as asked, resolved to new/r#37", moved, err)
	}
}

// A transferred reference whose destination answers 410 is gone there: the error
// names the destination (by its canonical name, the transfer's /repositories/{id}
// form resolved through the gate). One gone at the address asked names none.
func TestRefSummaryGoneAtDestination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/old/r/issues/12":
			http.Redirect(w, r, "http://"+r.Host+"/repositories/77/issues/37", http.StatusMovedPermanently)
			return
		case "/repositories/77":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77, "full_name": "new/r", "private": false})
			return
		case "/repositories/77/issues/37":
			http.Error(w, "deleted", http.StatusGone)
			return
		case "/repos/old/r/issues/13":
			http.Error(w, "deleted", http.StatusGone)
			return
		case "/repos/old/r/issues/14":
			http.Redirect(w, r, "http://"+r.Host+"/repositories/79/issues/14", http.StatusMovedPermanently)
			return
		case "/repositories/79":
			http.Error(w, "forbidden", http.StatusForbidden) // this token only: says nothing
			return
		case "/repos/old/project":
			// Renamed: the gate learns the canonical name before the issue is asked.
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 78, "full_name": "new/project", "private": false})
			return
		case "/repos/new/project/issues/12":
			http.Error(w, "deleted", http.StatusGone)
			return
		}
		githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }).ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.Client(), srv.URL)
	_, err := c.RefSummary(context.Background(), "tok", worklist.RefKey{Repo: "old/r", Number: 12})
	var ge *RefGoneError
	if !errors.Is(err, ErrRefGone) || !errors.As(err, &ge) || ge.Resolved != (worklist.RefKey{Repo: "new/r", Number: 37}) {
		t.Fatalf("err = %v (%+v), want gone at new/r#37", err, ge)
	}
	_, err = c.RefSummary(context.Background(), "tok", worklist.RefKey{Repo: "old/r", Number: 13})
	if !errors.Is(err, ErrRefGone) || errors.As(err, &ge) {
		t.Fatalf("err = %v, want plain ErrRefGone for a deletion at the address asked", err)
	}
	// A redirect to a repository that refuses this token (403) is unread, not gone.
	_, err = c.RefSummary(context.Background(), "tok", worklist.RefKey{Repo: "old/r", Number: 14})
	if err == nil || errors.Is(err, ErrRefGone) {
		t.Fatalf("err = %v, want a refusal that is not ErrRefGone", err)
	}
	// A repository renamed before the issue was asked: gone under its canonical name.
	_, err = c.RefSummary(context.Background(), "tok", worklist.RefKey{Repo: "old/project", Number: 12})
	if !errors.Is(err, ErrRefGone) || !errors.As(err, &ge) || ge.Resolved != (worklist.RefKey{Repo: "new/project", Number: 12}) {
		t.Fatalf("err = %v (%+v), want gone at new/project#12", err, ge)
	}
}

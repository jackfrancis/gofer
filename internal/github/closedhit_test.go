package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
)

// closedHitServer answers the radar queries: the PR search returns involves, the
// review search returns reviews (either may be empty).
func closedHitServer(involves, reviews string) *httptest.Server {
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		}
		q := r.URL.Query().Get("q")
		items := ""
		switch {
		case strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			items = involves
		case strings.Contains(q, "review-requested:@me"):
			items = reviews
		}
		n := 0
		if items != "" {
			n = 1
		}
		fmt.Fprintf(w, `{"total_count":%d,"items":[%s]}`, n, items)
	}))
}

// GitHub's index can keep matching a pull request as open for a while after it was
// merged, while the payload it returns says closed. Such a hit is not open work: it is
// reported as a close (Fetch.Closed), not as a hit, without the AtPath mark only a
// direct read earns, and the fetch stays complete.
func TestFetchWorklistReportsClosedSearchHit(t *testing.T) {
	const merged = `{"number":70,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":"2026-12-02T17:05:11Z","user":{"login":"me"},"pull_request":{"url":"x","merged_at":"2026-12-02T17:05:11Z"}}`
	const open = `{"number":80,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-02T17:22:42Z","user":{"login":"me"},"pull_request":{"url":"x"}}`
	srv := closedHitServer(merged+","+open, "")
	defer srv.Close()
	f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Items) != 1 || f.Items[0].GitHub.Number != 80 {
		t.Fatalf("items %+v, want only the open #80", f.Items)
	}
	c, ok := f.Closed["github:o/r#70"]
	if !ok || len(f.Closed) != 1 {
		t.Fatalf("Closed %v, want the merged #70", f.Closed)
	}
	if !c.GitHub.Merged || c.GitHub.State != "closed" || c.GitHub.AtPath {
		t.Errorf("closed #70 reported as merged=%v state=%q atPath=%v, want merged, closed, no AtPath", c.GitHub.Merged, c.GitHub.State, c.GitHub.AtPath)
	}
	if !f.Complete {
		t.Error("a closed hit made the fetch incomplete")
	}
}

// A merged PR whose payload still says "open" (state lags merged_at) is closed too.
func TestFetchWorklistMergedHitIsClosed(t *testing.T) {
	const merged = `{"number":70,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-02T17:05:11Z","user":{"login":"me"},"pull_request":{"url":"x","merged_at":"2026-12-02T17:05:11Z"}}`
	srv := closedHitServer(merged, "")
	defer srv.Close()
	f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Items) != 0 || len(f.Closed) != 1 {
		t.Fatalf("items %d, Closed %d; want the merged PR reported closed", len(f.Items), len(f.Closed))
	}
}

// Two copies of one item at the same second, one open and one closed: the closed copy
// wins whichever search returned it first, as a draft wins a tie with a ready copy.
// A strictly newer open copy (reopened) wins over an older closed one.
func TestFetchWorklistClosedCopyWinsTie(t *testing.T) {
	const (
		open   = `{"number":7,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":%q,"user":{"login":"someone"},"pull_request":{"url":"x"}}`
		closed = `{"number":7,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":%q,"user":{"login":"someone"},"pull_request":{"url":"x"}}`
		at     = "2026-11-02T00:00:00Z"
		later  = "2026-11-03T00:00:00Z"
	)
	cases := []struct {
		name, involves, reviews string
		closed                  bool
	}{
		{"tie, open first", fmt.Sprintf(open, at), fmt.Sprintf(closed, at), true},
		{"tie, closed first", fmt.Sprintf(closed, at), fmt.Sprintf(open, at), true},
		{"reopened later", fmt.Sprintf(closed, at), fmt.Sprintf(open, later), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := closedHitServer(tc.involves, tc.reviews)
			defer srv.Close()
			f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
			if err != nil {
				t.Fatal(err)
			}
			if tc.closed {
				if len(f.Items) != 0 || len(f.Closed) != 1 {
					t.Fatalf("items %d, Closed %d; want the closed copy to win", len(f.Items), len(f.Closed))
				}
				return
			}
			if len(f.Items) != 1 || len(f.Closed) != 0 {
				t.Fatalf("items %d, Closed %d; want the newer open copy kept", len(f.Items), len(f.Closed))
			}
		})
	}
}

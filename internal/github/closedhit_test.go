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
// merged, while the payload it returns says closed. Such a hit stays a hit, as the
// payload shows it (closed, merged), for ingest to reconcile and retire: it is not
// reported as a direct read's close (Fetch.Closed), and the fetch stays complete.
func TestFetchWorklistKeepsClosedSearchHitAsShown(t *testing.T) {
	const merged = `{"number":70,"repository_url":"https://api.github.com/repos/o/r","state":"closed","updated_at":"2026-12-02T17:05:11Z","user":{"login":"me"},"pull_request":{"url":"x","merged_at":"2026-12-02T17:05:11Z"}}`
	const open = `{"number":80,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-02T17:22:42Z","user":{"login":"me"},"pull_request":{"url":"x"}}`
	srv := closedHitServer(merged+","+open, "")
	defer srv.Close()
	f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Items) != 2 || len(f.Closed) != 0 || !f.Complete {
		t.Fatalf("items %d, Closed %d, complete %v; want both hits, no direct-read close, complete", len(f.Items), len(f.Closed), f.Complete)
	}
	for _, it := range f.Items {
		if it.GitHub.Number == 70 && (!it.GitHub.Merged || it.GitHub.State != "closed" || it.GitHub.AtPath) {
			t.Errorf("#70 kept as merged=%v state=%q atPath=%v, want merged, closed, no AtPath", it.GitHub.Merged, it.GitHub.State, it.GitHub.AtPath)
		}
	}
}

// Two copies of one item: a merge is final, so a merged copy wins over an unmerged
// one whatever the times say (a later open copy is inconsistent, never a reopen).
// Otherwise the newer copy wins, and on a same-second tie the closed copy wins
// whichever search returned it first, as a draft wins a tie with a ready copy.
func TestFetchWorklistReconcilesClosedCopies(t *testing.T) {
	const (
		hit    = `{"number":7,"id":701,"repository_url":"https://api.github.com/repos/o/r","state":%q,"updated_at":%q,"user":{"login":"someone"},"pull_request":{"url":"x"%s}}`
		at     = "2026-11-02T00:00:00Z"
		later  = "2026-11-03T00:00:00Z"
		merged = `,"merged_at":"2026-11-02T00:00:00Z"`
	)
	copyOf := func(state, updated, extra string) string { return fmt.Sprintf(hit, state, updated, extra) }
	cases := []struct {
		name, involves, reviews string
		state                   string
		merged                  bool
	}{
		{"tie, open first", copyOf("open", at, ""), copyOf("closed", at, ""), "closed", false},
		{"tie, closed first", copyOf("closed", at, ""), copyOf("open", at, ""), "closed", false},
		{"reopened later", copyOf("closed", at, ""), copyOf("open", later, ""), "open", false},
		{"merged over unmerged close, unmerged first", copyOf("closed", at, ""), copyOf("closed", at, merged), "closed", true},
		{"merged over unmerged close, merged first", copyOf("closed", at, merged), copyOf("closed", at, ""), "closed", true},
		{"merged over a later open copy", copyOf("open", later, ""), copyOf("closed", at, merged), "closed", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := closedHitServer(tc.involves, tc.reviews)
			defer srv.Close()
			f, err := NewClient(srv.Client(), srv.URL).FetchWorklistDetail(context.Background(), "tok")
			if err != nil {
				t.Fatal(err)
			}
			if len(f.Items) != 1 {
				t.Fatalf("items %d, want the one item", len(f.Items))
			}
			if g := f.Items[0].GitHub; g.State != tc.state || g.Merged != tc.merged {
				t.Errorf("kept state=%q merged=%v, want state=%q merged=%v", g.State, g.Merged, tc.state, tc.merged)
			}
		})
	}
}

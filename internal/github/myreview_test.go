package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
)

// pathRecorder serves timeline as routesServer does and records every path asked.
func pathRecorder(timeline string, next bool) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if strings.Contains(r.URL.Path, "/timeline") {
			if next {
				w.Header().Set("Link", fmt.Sprintf(`<%s?page=99>; rel="next"`, r.URL.Path))
			}
			_, _ = w.Write([]byte(timeline))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// The timeline pass keeps what the timeline showed of the user's latest SUBMITTED
// review (a later pending review, which gofer creates, and other reviewers' reviews
// do not move it), and makes no request for the review button: the head and any
// review list are read by enrich's display pass.
func TestItemActivityMyReviewEvidence(t *testing.T) {
	timeline := `[
		{"event":"reviewed","id":1,"state":"commented","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":2,"state":"commented","commit_id":"` + shaB + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":3,"state":"pending","commit_id":"` + shaC + `","user":{"login":"me"}},
		{"event":"reviewed","id":4,"state":"commented","commit_id":"` + shaC + `","submitted_at":"2026-01-03T00:00:00Z","user":{"login":"bob"}},
		{"event":"commented","created_at":"2026-01-04T00:00:00Z","actor":{"login":"carol"}}
	]`
	for _, tc := range []struct {
		name string
		next bool
		opts ActivityOptions
		want ReviewEvidence
	}{
		{"whole timeline", false, ActivityOptions{Author: "owner", PullRequest: true},
			ReviewEvidence{Applies: true, Complete: true, Commit: shaB, At: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), ID: 2}},
		// The latest may be unread: the display pass reads the review list.
		{"timeline cut short", true, ActivityOptions{Author: "owner", PullRequest: true},
			ReviewEvidence{Applies: true, Commit: shaB, At: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), ID: 2}},
		// Replying inline on one's own pull request makes a review; it is not one.
		{"own pull request", false, ActivityOptions{Author: "me", PullRequest: true}, ReviewEvidence{}},
		{"issue", false, ActivityOptions{Author: "owner"}, ReviewEvidence{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, paths := pathRecorder(timeline, tc.next)
			defer srv.Close()
			a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if a.MyReview != tc.want {
				t.Fatalf("MyReview = %+v, want %+v", a.MyReview, tc.want)
			}
			for _, p := range paths() {
				if strings.Contains(p, "/pulls/") {
					t.Errorf("the timeline pass asked %s for the review button", p)
				}
			}
		})
	}
}

// reviewPages serves n pages of reviews by bob, with the user's reviews (by page)
// added, and counts the review-list requests. GitHub's Link header names the next
// and last pages.
func reviewPages(t *testing.T, n int, mine map[int]string, withLast bool, calls *[]int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls/1/reviews" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		*calls = append(*calls, page)
		if page < n {
			link := fmt.Sprintf(`<%s?per_page=100&page=%d>; rel="next"`, r.URL.Path, page+1)
			if withLast {
				link += fmt.Sprintf(`, <%s?per_page=100&page=%d>; rel="last"`, r.URL.Path, n)
			}
			w.Header().Set("Link", link)
		}
		day := time.Date(2026, 1, page, 0, 0, 0, 0, time.UTC)
		body := `[{"user":{"login":"bob"},"state":"APPROVED","commit_id":"` + shaC + `","submitted_at":"` + day.Format(time.RFC3339) + `"}`
		if sha, ok := mine[page]; ok {
			body += `,{"id":` + strconv.Itoa(page*10) + `,"user":{"login":"me"},"state":"COMMENTED","commit_id":"` + sha + `","submitted_at":"` + day.Add(time.Hour).Format(time.RFC3339) + `"}` +
				`,{"user":{"login":"me"},"state":"PENDING","commit_id":"` + shaC + `"}`
		}
		_, _ = w.Write([]byte(body + "]"))
	}))
}

// The review list is oldest first, so the newest review is looked for from the last
// page backwards, within the same request budget as the timeline.
func TestLatestReviewReadsNewestPagesFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pages    int
		mine     map[int]string
		noLast   bool
		commit   string
		ok       bool
		requests []int
	}{
		{"one page", 1, map[int]string{1: shaA}, false, shaA, true, []int{1}},
		{"none at all", 1, nil, false, "", true, []int{1}},
		// Far past the oldest 500 reviews: found on the last page but one.
		{"newest pages", 20, map[int]string{1: shaA, 19: shaB}, false, shaB, true, []int{1, 20, 19}},
		{"only the first page", 3, map[int]string{1: shaA}, false, shaA, true, []int{1, 3, 2}},
		{"none within budget", 20, map[int]string{1: shaA}, false, "", false, []int{1, 20, 19, 18, 17}},
		{"no last page named", 3, map[int]string{1: shaA}, true, "", false, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []int
			srv := reviewPages(t, tc.pages, tc.mine, !tc.noLast, &calls)
			defer srv.Close()
			commit, _, id, ok := NewClient(srv.Client(), srv.URL).LatestReview(context.Background(), "tok", "o/r", 1, "me")
			if commit != tc.commit || ok != tc.ok {
				t.Fatalf("LatestReview = %q, %v; want %q, %v", commit, ok, tc.commit, tc.ok)
			}
			// Each page's review of the user's has ID page*10.
			for page, sha := range tc.mine {
				if sha == commit && id != int64(page*10) {
					t.Errorf("LatestReview's ID = %d, want %d", id, page*10)
				}
			}
			if len(tc.mine) == 0 && id != 0 {
				t.Errorf("no review, but ID %d", id)
			}
			if fmt.Sprint(calls) != fmt.Sprint(tc.requests) {
				t.Fatalf("read pages %v, want %v", calls, tc.requests)
			}
		})
	}
}

// CIStatusForPR reports the head it read even when the checks then cannot be read,
// so enrich judges the review button against that one observation.
func TestCIStatusForPRReportsHead(t *testing.T) {
	srv := routesServer(`[]`, map[string]string{"/repos/o/r/pulls/1": `{"head":{"ref":"b","sha":"` + shaB + `"}}`})
	defer srv.Close()
	st, err := NewClient(srv.Client(), srv.URL).CIStatusForPR(context.Background(), "tok", "o/r", 1)
	if err == nil {
		t.Fatal("fixture: the checks must be unreadable")
	}
	if st.Head != shaB {
		t.Fatalf("Head = %q, want %q", st.Head, shaB)
	}
}

// Only a review GitHub answers with a submitted state and a submission time names
// a submitted review for draft receipts: no state, an unknown one, pending or no
// time names none, and the newest such review is the largest ID, apart from the
// review the button reads.
func TestSubmittedReviewID(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	me := &struct {
		Login string `json:"login"`
	}{"me"}
	for name, tc := range map[string]struct {
		reviews []pullReview
		want    int64
	}{
		"submitted": {[]pullReview{{ID: 7, User: me, State: "CHANGES_REQUESTED", CommitID: shaA, SubmittedAt: at}}, 7},
		"dismissed": {[]pullReview{{ID: 7, User: me, State: "DISMISSED", CommitID: shaA, SubmittedAt: at}}, 7},
		"no state":  {[]pullReview{{ID: 7, User: me, CommitID: shaA, SubmittedAt: at}}, 0},
		"no time":   {[]pullReview{{ID: 7, User: me, State: "COMMENTED", CommitID: shaA}}, 0},
		"unknown":   {[]pullReview{{ID: 7, User: me, State: "SOMETHING", CommitID: shaA, SubmittedAt: at}}, 0},
		"pending":   {[]pullReview{{ID: 7, User: me, State: "PENDING", CommitID: shaA}}, 0},
		"another's": {[]pullReview{{ID: 7, User: &struct {
			Login string `json:"login"`
		}{"bob"}, State: "APPROVED", CommitID: shaA, SubmittedAt: at}}, 0},
		"newest kept": {[]pullReview{{ID: 9, User: me, State: "APPROVED", SubmittedAt: at}, {ID: 7, User: me, State: "COMMENTED", CommitID: shaA, SubmittedAt: at.Add(time.Hour)}}, 9},
	} {
		if _, _, id := latestBy(tc.reviews, "me"); id != tc.want {
			t.Errorf("%s: ID %d, want %d", name, id, tc.want)
		}
	}

	timeline := `[
		{"event":"reviewed","id":5,"state":"commented","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":6,"commit_id":"` + shaB + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":8,"state":"approved","commit_id":"` + shaB + `","user":{"login":"me"}}
	]`
	srv, _ := pathRecorder(timeline, false)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", ActivityOptions{Author: "owner", PullRequest: true})
	if err != nil {
		t.Fatal(err)
	}
	if a.MyReview.ID != 5 {
		t.Errorf("timeline ID %d, want 5: a review with no state or no time names none", a.MyReview.ID)
	}
}

// When the budget runs out before the latest review is found, the reviews the
// pages read showed submitted still name one: on a long list whose owner's only
// review is on the first page, every refresh would otherwise leave a draft's
// receipt pending.
func TestLatestReviewKeepsSubmittedIDPastBudget(t *testing.T) {
	var calls []int
	srv := reviewPages(t, 20, map[int]string{1: shaA}, true, &calls)
	defer srv.Close()
	commit, _, id, ok := NewClient(srv.Client(), srv.URL).LatestReview(context.Background(), "tok", "o/r", 1, "me")
	if commit != "" || ok || id != 10 {
		t.Errorf("LatestReview = %q, %v, ID %d; want unknown, with ID 10 from page 1", commit, ok, id)
	}
}

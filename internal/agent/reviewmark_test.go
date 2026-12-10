package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

var (
	markA = strings.Repeat("a", 40)
	markB = strings.Repeat("b", 40)
)

// Enrich records the user's latest review beside the head it read (GitHubRef.MyReview)
// on a pull request they did not author, and only there.
func TestRunEnrichRecordsReviewMark(t *testing.T) {
	review := `[{"event":"reviewed","id":1,"state":"approved","commit_id":"` + markA + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(review))
		case r.URL.Path == "/repos/o/r/pulls/1", r.URL.Path == "/repos/o/r/pulls/2":
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + markB + `"}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	sink := &memSink{items: []worklist.WorkItem{
		{ID: "pr1", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"}},
		{ID: "mine", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2, Author: "me"}},
	}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	want := worklist.NewReviewMark(markA, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), markB)
	if got := sink.items[0].GitHub.MyReview; !got.Equal(want) {
		t.Errorf("pr1 mark = %+v, want %+v", got, want)
	}
	if sink.items[0].ReviewState() != worklist.ReviewStale {
		t.Errorf("a review of an older commit is stale, got %q", sink.items[0].ReviewState())
	}
	if got := sink.items[1].GitHub.MyReview; got != nil {
		t.Errorf("the user's own pull request carries no review mark, got %+v", got)
	}
}

// The review button and CI are judged against one head read: if the author pushes
// between the timeline pass (whose last-word check reads the head too) and the
// display pass, the mark names the head the stored CI ran on, never the earlier one.
func TestRunEnrichJudgesReviewAgainstTheCIHead(t *testing.T) {
	var mu sync.Mutex
	heads := 0
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			// The user's review is the last word, so the timeline pass reads the head.
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"commented","body":"looks fine","commit_id":"` + markA + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			mu.Lock()
			heads++
			head := markA
			if heads > 1 {
				head = markB // the author pushed between the passes
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + head + `"}}`))
		case r.URL.Path == "/repos/o/r/commits/"+markB+"/status":
			_, _ = w.Write([]byte(`{"sha":"` + markB + `","total_count":1,"statuses":[{"context":"unit","state":"success"}]}`))
		case r.URL.Path == "/repos/o/r/commits/"+markB+"/check-runs":
			_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"}}}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if heads != 2 {
		t.Fatalf("fixture: want one head read per pass, got %d", heads)
	}
	it := sink.items[0]
	if it.GitHub.CI == nil || it.GitHub.CI.SHA != markB {
		t.Fatalf("CI = %+v, want the summary for %s", it.GitHub.CI, markB)
	}
	if it.GitHub.MyReview == nil || it.GitHub.MyReview.Head != it.GitHub.CI.SHA || it.ReviewState() != worklist.ReviewStale {
		t.Fatalf("mark = %+v (%q), want it judged against the CI head %s: stale", it.GitHub.MyReview, it.ReviewState(), markB)
	}
}

// The timeline pass gathers ranking signals, so the button's reads (the review list
// when a timeline is cut short, the head) wait for the display pass: none is made
// before every timeline has been read.
func TestRunEnrichDefersReviewReads(t *testing.T) {
	var mu sync.Mutex
	var order []string
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		order = append(order, r.URL.Path)
		mu.Unlock()
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			// Always another page: every timeline is cut short.
			w.Header().Set("Link", `<`+r.URL.Path+`?page=99>; rel="next"`)
			_, _ = w.Write([]byte(`[{"event":"commented","created_at":"2026-01-02T00:00:00Z","actor":{"login":"bob"}}]`))
		case strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"COMMENTED","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z"}]`))
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + markA + `"}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	var items []worklist.WorkItem
	for n := 1; n <= 9; n++ {
		items = append(items, worklist.WorkItem{ID: "pr" + strconv.Itoa(n), Source: "github", Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: "o/r", Number: n, Author: "owner"}})
	}
	items = append(items, worklist.WorkItem{ID: "issue", Source: "github", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 10}})
	sink := &memSink{items: items}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	lastTimeline, firstButton := -1, len(order)
	for i, p := range order {
		switch {
		case strings.HasSuffix(p, "/timeline"):
			lastTimeline = i
		case strings.Contains(p, "/pulls/") && firstButton == len(order):
			firstButton = i
		}
	}
	if firstButton < lastTimeline {
		t.Fatalf("a button read (%s) came before the last timeline read:\n%s", order[firstButton], strings.Join(order, "\n"))
	}
	for _, it := range sink.items {
		if it.Type == worklist.TypePullRequest && it.ReviewState() != worklist.ReviewCurrent {
			t.Errorf("%s: state %q, want reviewed (from the review list)", it.ID, it.ReviewState())
		}
		if it.Signals.Participants != 1 {
			t.Errorf("%s: participants %d, want the timeline's 1", it.ID, it.Signals.Participants)
		}
	}
}

// displayServer serves one pull request (#1) whose timeline is always cut short, so
// the review list is needed; reviews answers that list. Its head is head and its CI
// one passing status.
func displayServer(head string, reviews http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			w.Header().Set("Link", `<`+r.URL.Path+`?page=99>; rel="next"`)
			_, _ = w.Write([]byte(`[{"event":"commented","created_at":"2026-01-02T00:00:00Z","actor":{"login":"bob"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1/reviews":
			reviews(w, r)
		case r.URL.Path == "/repos/o/r/pulls/1":
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + head + `"}}`))
		case r.URL.Path == "/repos/o/r/commits/"+head+"/status":
			_, _ = w.Write([]byte(`{"sha":"` + head + `","total_count":1,"statuses":[{"context":"unit","state":"success"}]}`))
		case r.URL.Path == "/repos/o/r/commits/"+head+"/check-runs":
			_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
}

// A stored review of A must not stay green once a refresh sees the head at B, even
// when the review list cannot be read to say whether the user reviewed B: the button
// shows nothing until a read confirms the latest review.
func TestRunEnrichUnconfirmedReviewAgainstANewHead(t *testing.T) {
	enrich := func(srv *httptest.Server, sink *memSink) {
		t.Helper()
		if err := Run(context.Background(),
			Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
			fakeVendor{token: "t"}, sink); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, at, markA)}}}}
	if sink.items[0].ReviewState() != worklist.ReviewCurrent {
		t.Fatal("fixture: the stored review is current")
	}

	down := displayServer(markB, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) })
	defer down.Close()
	enrich(down, sink)
	it := sink.items[0]
	if it.GitHub.CI == nil || it.GitHub.CI.SHA != markB {
		t.Fatalf("fixture: CI = %+v, want it read at %s", it.GitHub.CI, markB)
	}
	if m := it.GitHub.MyReview; m == nil || !m.Unconfirmed || m.Commit != markA || m.Head != markB || it.ReviewState() != worklist.ReviewNone {
		t.Fatalf("mark = %+v (%q), want the review of %s kept, unconfirmed against %s, showing nothing", m, it.ReviewState(), markA, markB)
	}

	up := displayServer(markB, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"APPROVED","commit_id":"` + markB + `","submitted_at":"2026-01-03T00:00:00Z"}]`))
	})
	defer up.Close()
	enrich(up, sink)
	if it := sink.items[0]; it.ReviewState() != worklist.ReviewCurrent || it.GitHub.MyReview.Unconfirmed {
		t.Fatalf("once the list is read, the review of the head is current: %+v (%q)", it.GitHub.MyReview, it.ReviewState())
	}
}

// The review list is optional, the CI is not: a list that stalls gets only part of
// the time left, and the healthy CI read after it still lands.
func TestRunEnrichStalledReviewListLeavesTimeForCI(t *testing.T) {
	srv := displayServer(markB, func(_ http.ResponseWriter, r *http.Request) {
		select { // hang until the client gives up
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	})
	defer srv.Close()
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", CI: &worklist.CISummary{SHA: markA, Pending: 1}}}}}
	ctx, cancel := context.WithTimeout(context.Background(), enrichReserve+2*time.Second)
	defer cancel()
	if err := Run(ctx, Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if ci := sink.items[0].GitHub.CI; ci == nil || ci.SHA != markB || ci.Passed != 1 {
		t.Fatalf("CI = %+v, want the fresh summary for %s despite the stalled review list", ci, markB)
	}
}

// A head the ranking pass already read (for the last word) judges the review the
// whole timeline showed when the display pass's own head read fails: one refresh
// that saw the push never leaves the badge green.
func TestRunEnrichKeepsTheRankingPassHead(t *testing.T) {
	var mu sync.Mutex
	heads := 0
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			// The user's review is the last word, so the ranking pass reads the head.
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"commented","body":"looks fine","commit_id":"` + markA + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			mu.Lock()
			heads++
			first := heads == 1
			mu.Unlock()
			if !first {
				http.Error(w, "gone", http.StatusNotFound) // the display pass's read fails
				return
			}
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + markB + `"}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, time.Time{}, markA)}}}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if heads != 2 {
		t.Fatalf("fixture: want one head read per pass, got %d", heads)
	}
	it := sink.items[0]
	if lw := it.Signals.LastWord; lw == nil || !lw.Answered {
		t.Fatalf("fixture: the ranking pass must see the push answer the review, last word %+v", lw)
	}
	if m := it.GitHub.MyReview; m == nil || m.Unconfirmed || m.Commit != markA || m.Head != markB || it.ReviewState() != worklist.ReviewStale {
		t.Fatalf("mark = %+v (%q), want the review of A judged stale against %s", m, it.ReviewState(), markB)
	}
}

// An older run that observes the head without reading the reviews must not undo a
// review another writer confirmed meanwhile: the observation is applied to the mark
// stored at merge time.
func TestRunEnrichObservationKeepsANewerConfirmation(t *testing.T) {
	srv := displayServer(markB, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) })
	defer srv.Close()
	confirmed := worklist.NewReviewMark(markB, time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), markB)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, time.Time{}, markA)}}}}
	sink.beforeIngest = func() { sink.items[0].GitHub.MyReview = confirmed } // the newer run lands first
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if it := sink.items[0]; !it.GitHub.MyReview.Equal(confirmed) || it.ReviewState() != worklist.ReviewCurrent {
		t.Fatalf("mark = %+v (%q), want the newer confirmed review of %s kept", it.GitHub.MyReview, it.ReviewState(), markB)
	}
}

// The ranking pass's evidence is resolved for every item, even one the display pass
// never reached for lack of time: a push the ranking pass saw turns the badge stale.
func TestRunEnrichResolvesReviewWhenDisplayIsSkipped(t *testing.T) {
	var mu sync.Mutex
	heads := 0
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case r.URL.Path == "/repos/o/r/issues/1/timeline":
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"approved","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			mu.Lock()
			heads++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + markB + `"}}`))
		case r.URL.Path == "/repos/o/r/issues/2/timeline":
			<-r.Context().Done() // holds the ranking pass to its cutoff: no display pass
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{
		{ID: "pr", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, at, markA)}},
		{ID: "other", Source: "github", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2, Author: "owner"}},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), enrichReserve+2*time.Second)
	defer cancel()
	if err := Run(ctx, Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	it := itemByID(t, sink.items, "pr")
	if heads != 1 || it.Signals.LastWord == nil || !it.Signals.LastWord.Answered {
		t.Fatalf("fixture: want the ranking pass's head read only, seeing the push; reads=%d last word %+v", heads, it.Signals.LastWord)
	}
	if m := it.GitHub.MyReview; m == nil || m.Head != markB || it.ReviewState() != worklist.ReviewStale {
		t.Fatalf("mark = %+v (%q), want the review of A judged stale against %s", m, it.ReviewState(), markB)
	}
}

// A re-review the whole timeline confirmed, on the head the ranking pass read, turns
// a stale badge green even when the display pass's head read fails.
func TestRunEnrichConfirmsReReviewFromTheRankingPass(t *testing.T) {
	var mu sync.Mutex
	heads := 0
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"approved","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}},` +
				`{"event":"reviewed","id":2,"state":"approved","commit_id":"` + markB + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			mu.Lock()
			heads++
			first := heads == 1
			mu.Unlock()
			if !first {
				http.Error(w, "gone", http.StatusNotFound) // the display pass's read fails
				return
			}
			_, _ = w.Write([]byte(`{"head":{"ref":"b","sha":"` + markB + `"}}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, at, markB)}}}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	it := sink.items[0]
	if heads != 2 || it.Signals.LastWord == nil || it.Signals.LastWord.Head != markB {
		t.Fatalf("fixture: want the ranking head B and a failed display read; reads=%d last word %+v", heads, it.Signals.LastWord)
	}
	if m := it.GitHub.MyReview; m == nil || m.Commit != markB || it.ReviewState() != worklist.ReviewCurrent {
		t.Fatalf("mark = %+v (%q), want the re-review of %s current", m, it.ReviewState(), markB)
	}
}

// An older observation that lands after another writer confirmed a review on a newer
// head never replaces that review: it was made over a mark no longer stored. Its CI
// (for B) does land, and the confirmed review of C is no verdict on the head that CI
// describes, so the badge shows nothing until the next refresh, never green; the
// review of C itself stays stored as it was.
func TestRunEnrichOlderObservationKeepsANewerHead(t *testing.T) {
	markC := strings.Repeat("c", 40)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newest := worklist.NewReviewMark(markC, at.Add(time.Hour), markC)
	srv := displayServer(markB, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) })
	defer srv.Close()
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, at, markA)}}}}
	sink.beforeIngest = func() { sink.items[0].GitHub.MyReview = newest } // saw C, lands first
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	it := sink.items[0]
	if it.GitHub.CI == nil || it.GitHub.CI.SHA != markB {
		t.Fatalf("fixture: CI = %+v, want this run's for %s", it.GitHub.CI, markB)
	}
	if m := it.GitHub.MyReview; !m.Equal(newest) || it.ReviewState() != worklist.ReviewNone {
		t.Fatalf("mark = %+v (%q), want the review of %s kept as stored, hidden beside CI for %s", m, it.ReviewState(), markC, markB)
	}
}

// A later review the whole timeline confirmed means the stored one is no longer the
// latest, even when no head could be read to judge it: the badge stops saying the
// old review is current.
func TestRunEnrichSupersededReviewWithNoHead(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"approved","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}},` +
				`{"event":"reviewed","id":2,"state":"approved","commit_id":"` + markB + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			http.Error(w, "gone", http.StatusNotFound) // no head read in either pass
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: worklist.NewReviewMark(markA, at, markA)}}}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	it := sink.items[0]
	if m := it.GitHub.MyReview; m == nil || !m.Unconfirmed || m.Commit != markB || it.ReviewState() != worklist.ReviewNone {
		t.Fatalf("mark = %+v (%q), want the review of %s kept unconfirmed, showing nothing", m, it.ReviewState(), markB)
	}
}

// A confirmed reading is applied only over the mark its run read: an older run that
// judged the review against an earlier head cannot turn a stale badge green again.
// Its CI (for A) lands, so the stored stale verdict against B is hidden beside it.
func TestRunEnrichConfirmedWriteKeepsALaterHead(t *testing.T) {
	srv := displayServer(markA, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"APPROVED","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z"}]`))
	})
	defer srv.Close()
	later := worklist.NewReviewMark(markA, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), markB)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"}}}}
	sink.beforeIngest = func() { sink.items[0].GitHub.MyReview = later } // judged against B, lands first
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	it := sink.items[0]
	if m := it.GitHub.MyReview; m == nil || m.Commit != markA || m.Head != markB || it.ReviewState() == worklist.ReviewCurrent {
		t.Fatalf("mark = %+v (%q), want the reading against the later head %s kept, never green", m, it.ReviewState(), markB)
	}
	if it.ReviewState() != worklist.ReviewNone {
		t.Fatalf("badge %q beside CI for %s, want nothing", it.ReviewState(), it.GitHub.CI.SHA)
	}
}

// conflictBarrier holds a run's write-back until released, so two runs can both
// read before either writes.
type conflictBarrier struct {
	Sink
	ready, release chan struct{}
}

func (s *conflictBarrier) Ingest(ctx context.Context, items []worklist.WorkItem) error {
	close(s.ready)
	select {
	case <-s.release:
		return s.Sink.Ingest(ctx, items)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Two overlapping runs read the same review of A; the first sees head A, the second
// head B, and they write in that order against a real store. The second's stale
// verdict loses the conflict, and so does its CI for B, which would replace CI the
// first stored after the second read: the stored CI is kept, contested, and the
// badge must not stay green for A beside it.
func TestOverlappingRunsKeepBadgeAndCIConsistent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := worklist.NewMemoryStore()
	store.Seed("me", worklist.WorkItem{ID: "pr", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"}})
	sink := NewStoreSink(store, "me")
	reviews := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"APPROVED","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z"}]`))
	}
	a, b := displayServer(markA, reviews), displayServer(markB, reviews)
	defer a.Close()
	defer b.Close()
	stage := func(srv *httptest.Server) (*conflictBarrier, chan error) {
		h := &conflictBarrier{Sink: sink, ready: make(chan struct{}), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "t"}, h)
		}()
		select {
		case <-h.ready:
		case err := <-done:
			t.Fatalf("fixture: run ended before writing: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("fixture: run never reached its write")
		}
		return h, done
	}
	ha, da := stage(a)
	hb, db := stage(b) // both have read; neither has written
	close(ha.release)
	if err := <-da; err != nil {
		t.Fatal(err)
	}
	close(hb.release)
	if err := <-db; err != nil {
		t.Fatal(err)
	}
	it, ok, err := store.Get(ctx, "me", "pr")
	if !ok || err != nil || it.GitHub.CI == nil || it.GitHub.CI.SHA != markA || !it.GitHub.CI.Contested {
		t.Fatalf("want the first run's CI for %s kept, contested by the second's for %s: %+v, %v", markA, markB, it.GitHub.CI, err)
	}
	if st := it.ReviewState(); st != worklist.ReviewNone {
		t.Fatalf("badge %q for %+v beside contested CI", st, it.GitHub.MyReview)
	}
}

// writeTap hands a run's write-back to the test, then holds it until released.
type writeTap struct {
	Sink
	items   chan []worklist.WorkItem
	release chan struct{}
}

func (s *writeTap) Ingest(ctx context.Context, items []worklist.WorkItem) error {
	s.items <- items
	select {
	case <-s.release:
		return s.Sink.Ingest(ctx, items)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CI was already on A, so the run that confirms the review of A at A sends only the
// mark; an overlapping run that read head B but not the reviews sends only CI. The
// CI lands first, then the mark, whose precondition still holds: the badge must not
// say Reviewed beside CI for B.
func TestMarkOnlyWriteBesideNewerCI(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := worklist.NewMemoryStore()
	store.Seed("me", worklist.WorkItem{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", CI: &worklist.CISummary{SHA: markA, Passed: 1}}})
	sink := NewStoreSink(store, "me")
	a := displayServer(markA, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"APPROVED","commit_id":"` + markA + `","submitted_at":"2026-01-01T00:00:00Z"}]`))
	})
	defer a.Close()
	b := displayServer(markB, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) })
	defer b.Close()
	stage := func(srv *httptest.Server) (*writeTap, worklist.WorkItem, chan error) {
		h := &writeTap{Sink: sink, items: make(chan []worklist.WorkItem, 1), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "t"}, h)
		}()
		select {
		case items := <-h.items:
			return h, items[0], done
		case err := <-done:
			t.Fatalf("fixture: run ended before writing: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("fixture: run never reached its write")
		}
		return nil, worklist.WorkItem{}, nil
	}
	ha, wa, da := stage(a)
	hb, wb, db := stage(b)
	if wa.GitHub.CI != nil || wa.GitHub.MyReview == nil || wb.GitHub.CI == nil || wb.GitHub.MyReview != nil {
		t.Fatalf("fixture: want a mark-only write and a CI-only write: A=%+v B=%+v", wa.GitHub, wb.GitHub)
	}
	close(hb.release)
	if err := <-db; err != nil {
		t.Fatal(err)
	}
	close(ha.release)
	if err := <-da; err != nil {
		t.Fatal(err)
	}
	it, ok, err := store.Get(ctx, "me", "pr")
	if !ok || err != nil || it.GitHub.CI == nil || it.GitHub.CI.SHA != markB {
		t.Fatalf("fixture: want CI for %s stored: %+v, %v", markB, it.GitHub.CI, err)
	}
	if st := it.ReviewState(); st != worklist.ReviewNone {
		t.Fatalf("badge %q for %+v beside CI for %s, want nothing", st, it.GitHub.MyReview, markB)
	}
}

// Run X read the timeline before the user reviewed A, then read head B after the
// push, and stored CI for B with no mark. Run Y read the review of A and head A
// before the push, and its write lands last: its mark's precondition holds (no mark
// was stored), and its CI for A rolls X's back. The badge must not say Reviewed for a
// head GitHub has left.
func TestDelayedWriteCannotRollBackAPush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), enrichReserve+time.Minute)
	defer cancel()
	var reviewed, pushed atomic.Bool
	var prReads atomic.Int32
	xAtHead, xGo := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			if !reviewed.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":1,"event":"reviewed","user":{"login":"me"},"state":"approved","submitted_at":"2026-01-01T00:00:00Z","commit_id":"` + markA + `"}]`))
		case r.URL.Path == "/repos/o/r/pulls/1":
			if prReads.Add(1) == 1 { // X's display read waits for the push
				close(xAtHead)
				select {
				case <-xGo:
				case <-r.Context().Done():
					return
				}
			}
			head := markA
			if pushed.Load() {
				head = markB
			}
			_, _ = w.Write([]byte(`{"head":{"ref":"main","sha":"` + head + `"}}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			parts := strings.Split(r.URL.Path, "/")
			_, _ = w.Write([]byte(`{"sha":"` + parts[len(parts)-2] + `","total_count":1,"statuses":[{"context":"unit","state":"success"}]}`))
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	store := worklist.NewMemoryStore()
	store.Seed("me", worklist.WorkItem{ID: "pr", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"}})
	sink := NewStoreSink(store, "me")
	launch := func(s Sink) chan error {
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Params{JobType: JobEnrich, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "t"}, s)
		}()
		return done
	}
	x := launch(sink)
	select {
	case <-xAtHead:
	case err := <-x:
		t.Fatalf("fixture: X ended early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fixture: X never reached its head read")
	}
	reviewed.Store(true)
	h := &writeTap{Sink: sink, items: make(chan []worklist.WorkItem, 1), release: make(chan struct{})}
	y := launch(h)
	select {
	case items := <-h.items:
		if w := items[0]; w.ReviewState() != worklist.ReviewCurrent || w.GitHub.CI == nil || w.GitHub.CI.SHA != markA ||
			w.GitHub.CIRead == nil || *w.GitHub.CIRead != "" {
			t.Fatalf("fixture: want Y's write to carry review A, CI A and the CI it read (none): %+v", w.GitHub)
		}
	case err := <-y:
		t.Fatalf("fixture: Y ended early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fixture: Y never reached its write")
	}
	pushed.Store(true)
	close(xGo)
	if err := <-x; err != nil {
		t.Fatal(err)
	}
	if it, _, _ := store.Get(ctx, "me", "pr"); it.GitHub.CI == nil || it.GitHub.CI.SHA != markB || it.GitHub.MyReview != nil {
		t.Fatalf("fixture: want X to store CI for %s and no mark: %+v", markB, it.GitHub)
	}
	close(h.release)
	if err := <-y; err != nil {
		t.Fatal(err)
	}
	it, _, err := store.Get(ctx, "me", "pr")
	if err != nil {
		t.Fatal(err)
	}
	if ci := it.GitHub.CI; ci == nil || ci.SHA != markB || !ci.Contested {
		t.Fatalf("CI = %+v, want the stored CI for %s kept, contested, never rolled back", ci, markB)
	}
	if st := it.ReviewState(); st != worklist.ReviewNone {
		t.Fatalf("badge %q for %+v beside CI %+v after a push to %s was stored", st, it.GitHub.MyReview, it.GitHub.CI, markB)
	}
	if it.GitHub.CIRead != nil {
		t.Fatal("CIRead stored")
	}
}

// An enrich that cannot read the head writes its other changes without the mark it
// read, so a newer one stored meanwhile stands; so does rank's write-back.
func TestReviewMarkSurvivesOtherWriteBacks(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.Contains(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"commented","commit_id":"` + markA + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`))
		case strings.Contains(r.URL.Path, "/pulls/"):
			http.Error(w, "boom", http.StatusInternalServerError) // head unreadable
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	read := worklist.NewReviewMark(markA, time.Time{}, markA)
	newer := worklist.NewReviewMark(markA, time.Time{}, markB)
	sink := &memSink{items: []worklist.WorkItem{{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner", MyReview: read}}}}
	sink.beforeIngest = func() { sink.items[0].GitHub.MyReview = newer }
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if sink.items[0].Signals.Participants != 1 {
		t.Fatal("fixture: the timeline change must be written")
	}
	if !sink.items[0].GitHub.MyReview.Equal(newer) {
		t.Fatalf("enrich reverted the mark to %+v", sink.items[0].GitHub.MyReview)
	}

	sink.items[0].GitHub.MyReview = read
	sink.beforeIngest = func() { sink.items[0].GitHub.MyReview = newer }
	if err := Run(context.Background(), Params{JobType: JobRank}, fakeVendor{}, sink); err != nil {
		t.Fatal(err)
	}
	if sink.items[0].Signals.Proposed == nil {
		t.Fatal("fixture: rank must write the item back")
	}
	if !sink.items[0].GitHub.MyReview.Equal(newer) {
		t.Fatalf("rank reverted the mark to %+v", sink.items[0].GitHub.MyReview)
	}
}

// A refresh that reads a contested summary sends its contest revision with the
// commit it read, so its write settles the contest it saw.
func TestRunEnrichSettlesTheContestItRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), enrichReserve+time.Minute)
	defer cancel()
	store := worklist.NewMemoryStore()
	store.Seed("me", worklist.WorkItem{ID: "pr", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner",
			CI: &worklist.CISummary{SHA: markB, Passed: 1, Contested: true, ContestRev: 3}}})
	srv := displayServer(markA, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"me"},"state":"APPROVED","submitted_at":"2026-01-01T00:00:00Z","commit_id":"` + markA + `"}]`))
	})
	defer srv.Close()
	if err := Run(ctx, Params{JobType: JobEnrich, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "t"}, NewStoreSink(store, "me")); err != nil {
		t.Fatal(err)
	}
	it, _, err := store.Get(ctx, "me", "pr")
	if err != nil {
		t.Fatal(err)
	}
	if ci := it.GitHub.CI; ci == nil || ci.SHA != markA || ci.Contested || ci.ContestRev != 3 {
		t.Fatalf("CI = %+v, want the fresh read of %s, contest settled, revision kept", ci, markA)
	}
	if st := it.ReviewState(); st != worklist.ReviewCurrent {
		t.Fatalf("badge %q, want Reviewed once the contest is settled", st)
	}
}

// The newest review enrich saw submitted settles a draft's receipt even when no
// head could be read for the button (no mark is written): it travels apart from
// the mark (GitHubRef.SubmittedReview), and the merge marks the receipt.
func TestRunEnrichSettlesAReceiptWithoutAHead(t *testing.T) {
	review := `[{"event":"reviewed","id":77,"state":"changes_requested","commit_id":"` + markA + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}]`
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(review))
		case r.URL.Path == "/repos/o/r/pulls/1":
			http.NotFound(w, r) // no head
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	receipt := &worklist.DraftReceipt{State: worklist.DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-77", Body: "x", At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	sink := &memSink{items: []worklist.WorkItem{{
		ID: "pr1", Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Author: "owner"},
		Thread: []worklist.Message{{ID: "a", Role: worklist.RoleAgent, Content: "drafted", DraftReceipt: receipt}},
	}}}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	got := sink.items[0]
	if got.GitHub.MyReview != nil || got.GitHub.SubmittedReview != 77 || got.Thread[0].DraftReceipt.Submitted != worklist.SubmittedElsewhere {
		t.Errorf("mark %+v, submitted review %d, receipt %+v", got.GitHub.MyReview, got.GitHub.SubmittedReview, got.Thread[0].DraftReceipt)
	}
}

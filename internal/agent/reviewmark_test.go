package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

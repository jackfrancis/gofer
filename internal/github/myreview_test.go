package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
)

func pullWithHead(sha string) string { return fmt.Sprintf(`{"head":{"sha":%q}}`, sha) }

// The mark is the user's latest SUBMITTED review: a later pending review (gofer
// creates them) and other reviewers' reviews do not move it.
func TestItemActivityMyReviewIsLatestSubmitted(t *testing.T) {
	timeline := `[
		{"event":"reviewed","id":1,"state":"commented","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":2,"state":"approved","commit_id":"` + shaB + `","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}},
		{"event":"reviewed","id":3,"state":"pending","commit_id":"` + shaC + `","user":{"login":"me"}},
		{"event":"reviewed","id":4,"state":"approved","commit_id":"` + shaC + `","submitted_at":"2026-01-04T00:00:00Z","user":{"login":"bob"}}
	]`
	pr := ActivityOptions{Author: "owner", PullRequest: true}

	a := activityRoutes(t, timeline, map[string]string{"/repos/o/r/pulls/1": pullWithHead(shaB)}, pr)
	if !a.MyReviewKnown || a.MyReview == nil || a.MyReview.Commit != shaB || a.MyReview.Head != shaB {
		t.Fatalf("MyReview = %+v (known %v), want review of %s at head %s", a.MyReview, a.MyReviewKnown, shaB, shaB)
	}
	if want := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC); !a.MyReview.At.Equal(want) {
		t.Fatalf("At = %v, want %v", a.MyReview.At, want)
	}

	a = activityRoutes(t, timeline, map[string]string{"/repos/o/r/pulls/1": pullWithHead(shaC)}, pr)
	if !a.MyReviewKnown || a.MyReview == nil || a.MyReview.Commit != shaB || a.MyReview.Head != shaC {
		t.Fatalf("after a push: MyReview = %+v (known %v), want review of %s at head %s", a.MyReview, a.MyReviewKnown, shaB, shaC)
	}
}

func TestItemActivityMyReviewUnknownOrNone(t *testing.T) {
	mine := `[{"event":"reviewed","id":1,"state":"commented","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}}]`
	head := map[string]string{"/repos/o/r/pulls/1": pullWithHead(shaA)}
	for _, tc := range []struct {
		name     string
		timeline string
		routes   map[string]string
		opts     ActivityOptions
		known    bool
	}{
		// A whole timeline with no review by the user: known, none.
		{"no review", `[{"event":"commented","created_at":"2026-01-01T00:00:00Z","actor":{"login":"me"}}]`, head, ActivityOptions{Author: "owner", PullRequest: true}, true},
		// Replying inline on one's own pull request makes a review; it is not one.
		{"own pull request", mine, head, ActivityOptions{Author: "me", PullRequest: true}, false},
		{"issue", mine, head, ActivityOptions{Author: "owner"}, false},
		// Which revision the review covers cannot be told without the head.
		{"head unreadable", mine, nil, ActivityOptions{Author: "owner", PullRequest: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := activityRoutes(t, tc.timeline, tc.routes, tc.opts)
			if a.MyReview != nil || a.MyReviewKnown != tc.known {
				t.Fatalf("MyReview = %+v, known %v; want none, known %v", a.MyReview, a.MyReviewKnown, tc.known)
			}
		})
	}
}

// Past the timeline's pages the latest review may be unread, so the pull request's
// reviews are read instead.
func TestItemActivityMyReviewPastTheTimeline(t *testing.T) {
	reviews := func(body string) *httptest.Server {
		return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/timeline"):
				// Always another page: the timeline is never read whole.
				w.Header().Set("Link", fmt.Sprintf(`<%s?page=99>; rel="next"`, r.URL.Path))
				_, _ = w.Write([]byte(`[{"event":"reviewed","id":1,"state":"commented","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"}}]`))
			case r.URL.Path == "/repos/o/r/pulls/1/reviews":
				_, _ = w.Write([]byte(body))
			case r.URL.Path == "/repos/o/r/pulls/1":
				_, _ = w.Write([]byte(pullWithHead(shaC)))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		}))
	}
	pr := ActivityOptions{Author: "owner", PullRequest: true}
	srv := reviews(`[
		{"user":{"login":"me"},"state":"COMMENTED","commit_id":"` + shaA + `","submitted_at":"2026-01-01T00:00:00Z"},
		{"user":{"login":"me"},"state":"APPROVED","commit_id":"` + shaC + `","submitted_at":"2026-03-01T00:00:00Z"},
		{"user":{"login":"me"},"state":"PENDING","commit_id":"` + shaB + `"}
	]`)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", pr)
	if err != nil {
		t.Fatal(err)
	}
	if a.TimelineComplete || !a.MyReviewKnown || a.MyReview == nil || a.MyReview.Commit != shaC || a.MyReview.Head != shaC {
		t.Fatalf("MyReview = %+v (known %v, complete %v), want the reviews endpoint's latest at %s", a.MyReview, a.MyReviewKnown, a.TimelineComplete, shaC)
	}

	bad := reviews(`{`)
	defer bad.Close()
	a, err = NewClient(bad.Client(), bad.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", pr)
	if err != nil {
		t.Fatal(err)
	}
	if a.MyReviewKnown || a.MyReview != nil {
		t.Fatalf("unreadable reviews: MyReview = %+v, known %v; want unknown", a.MyReview, a.MyReviewKnown)
	}
}

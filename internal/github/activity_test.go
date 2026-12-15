package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
)

func timelineServer(body string) *httptest.Server {
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/timeline") {
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
}

// A review requested of "me" with no engagement since ⇒ the ball is in my court.
func TestItemActivityAwaitingMe(t *testing.T) {
	srv := timelineServer(`[
		{"event":"commented","created_at":"2026-01-01T00:00:00Z","actor":{"login":"bob"}},
		{"event":"review_requested","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}
	]`)
	defer srv.Close()

	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.AwaitingMeSince.IsZero() {
		t.Fatal("expected AwaitingMeSince to be set")
	}
	if !a.AwaitingOthersSince.IsZero() {
		t.Fatal("should not be awaiting others")
	}
	if a.RequestedByLogin != "bob" {
		t.Fatalf("expected RequestedByLogin=bob, got %q", a.RequestedByLogin)
	}
	if a.Participants != 1 {
		t.Fatalf("expected 1 participant, got %d", a.Participants)
	}
}

// "me" left the last decisive review ⇒ the ball is in the author's court.
func TestItemActivityAwaitingOthers(t *testing.T) {
	srv := timelineServer(`[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},
		{"event":"reviewed","state":"changes_requested","submitted_at":"2026-01-03T00:00:00Z","user":{"login":"me"}},
		{"event":"cross-referenced","created_at":"2026-01-02T00:00:00Z"}
	]`)
	defer srv.Close()

	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if !a.AwaitingMeSince.IsZero() {
		t.Fatal("should not be awaiting me (I reviewed last)")
	}
	if a.AwaitingOthersSince.IsZero() {
		t.Fatal("expected AwaitingOthersSince to be set")
	}
	if a.InboundRefs != 1 {
		t.Fatalf("expected 1 inbound ref, got %d", a.InboundRefs)
	}
}

// timelinePages serves the timeline in pages of timelinePerPage, oldest first, and
// counts the timeline requests.
func timelinePages(t *testing.T, events []string, calls *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/timeline") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		*calls++
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		lo := min((page-1)*timelinePerPage, len(events))
		hi := min(lo+timelinePerPage, len(events))
		if hi < len(events) {
			w.Header().Set("Link", fmt.Sprintf(`<%s?page=%d>; rel="next"`, r.URL.Path, page+1))
		}
		_, _ = w.Write([]byte("[" + strings.Join(events[lo:hi], ",") + "]"))
	}))
}

// filler is n comment events that leave the review state alone.
func filler(n int, at time.Time) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf(`{"event":"commented","created_at":%q,"actor":{"login":"carol"}}`, at.Add(time.Duration(i)*time.Second).Format(time.RFC3339))
	}
	return out
}

// The pending request's requester is the latest one, even when the earlier bot
// request is on the first page and the human re-request on the second.
func TestItemActivityLatestRequesterAcrossPages(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []string{`{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}}`}
	events = append(events, filler(timelinePerPage, base.Add(time.Hour))...)
	events = append(events, `{"event":"review_requested","created_at":"2026-01-03T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}}`)
	var calls int
	srv := timelinePages(t, events, &calls)
	defer srv.Close()

	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "alice" {
		t.Fatalf("RequestedByLogin = %q, want the latest requester alice", a.RequestedByLogin)
	}
	if want := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC); !a.AwaitingMeSince.Equal(want) {
		t.Fatalf("AwaitingMeSince = %v, want %v", a.AwaitingMeSince, want)
	}
	if calls != 2 {
		t.Fatalf("timeline calls = %d, want 2", calls)
	}
}

// A request withdrawn by review_request_removed is no longer pending: no requester,
// and the ball is not in login's court. A later request makes it pending again.
func TestItemActivityRequestRemoved(t *testing.T) {
	removed := `[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}},
		{"event":"review_request_removed","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}
	]`
	srv := timelineServer(removed)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "" || !a.AwaitingMeSince.IsZero() {
		t.Fatalf("withdrawn request still pending: requester %q since %v", a.RequestedByLogin, a.AwaitingMeSince)
	}
	if !a.TimelineComplete || !a.RequestEnded {
		t.Fatalf("a whole timeline ending in a withdrawal: complete=%v ended=%v, want both", a.TimelineComplete, a.RequestEnded)
	}

	// Another reviewer's removal does not withdraw login's request.
	srv2 := timelineServer(`[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}},
		{"event":"review_request_removed","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"dave"},"actor":{"login":"bob"}},
		{"event":"review_requested","created_at":"2026-01-01T12:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}}
	]`)
	defer srv2.Close()
	a, err = NewClient(srv2.Client(), srv2.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "alice" {
		t.Fatalf("RequestedByLogin = %q, want alice", a.RequestedByLogin)
	}
	if a.RequestEnded {
		t.Fatal("login's request is pending; RequestEnded must be false")
	}
}

// RequestEnded is positive evidence only: login's own review fulfils the request,
// while a timeline with no request event for login (a team request, say) proves
// nothing.
func TestItemActivityRequestEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		timeline string
		ended    bool
	}{
		"own review fulfils it": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},
			{"event":"reviewed","submitted_at":"2026-01-02T00:00:00Z","state":"commented","user":{"login":"me"}}
		]`, true},
		"no request event for login": {`[
			{"event":"commented","created_at":"2026-01-01T00:00:00Z","actor":{"login":"bob"}}
		]`, false},
		"re-requested after a review": {`[
			{"event":"reviewed","submitted_at":"2026-01-01T00:00:00Z","state":"commented","user":{"login":"me"}},
			{"event":"review_requested","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}
		]`, false},
		// login may be on the team, which GitHub's review-requested search counts.
		"team request after own review": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}},
			{"event":"reviewed","submitted_at":"2026-01-02T00:00:00Z","state":"approved","user":{"login":"me"}},
			{"event":"review_requested","created_at":"2026-01-03T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"bob"}}
		]`, false},
		"team request withdrawn after own review": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}},
			{"event":"reviewed","submitted_at":"2026-01-02T00:00:00Z","state":"approved","user":{"login":"me"}},
			{"event":"review_requested","created_at":"2026-01-03T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"bob"}},
			{"event":"review_request_removed","created_at":"2026-01-04T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"bob"}}
		]`, true},
		"own review fulfils an earlier team request": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"bob"}},
			{"event":"review_requested","created_at":"2026-01-01T01:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}},
			{"event":"reviewed","submitted_at":"2026-01-02T00:00:00Z","state":"approved","user":{"login":"me"}}
		]`, true},
		"team-only request withdrawn": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"alice"}},
			{"event":"review_request_removed","created_at":"2026-01-02T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"alice"}}
		]`, true},
		"team-only request pending": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"alice"}}
		]`, false},
		"fulfilled team request, then personal withdrawal": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"alice"}},
			{"event":"reviewed","submitted_at":"2026-01-02T00:00:00Z","state":"approved","user":{"login":"me"}},
			{"event":"review_requested","created_at":"2026-01-03T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},
			{"event":"review_request_removed","created_at":"2026-01-04T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}
		]`, true},
		"one of two team requests withdrawn": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"team-a"},"actor":{"login":"alice"}},
			{"event":"review_requested","created_at":"2026-01-01T01:00:00Z","requested_team":{"slug":"team-b"},"actor":{"login":"alice"}},
			{"event":"review_request_removed","created_at":"2026-01-02T00:00:00Z","requested_team":{"slug":"team-a"},"actor":{"login":"alice"}}
		]`, false},
		"personal withdrawal leaves a team request": {`[
			{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_team":{"slug":"my-team"},"actor":{"login":"bob"}},
			{"event":"review_requested","created_at":"2026-01-01T01:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}},
			{"event":"review_request_removed","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"alice"}}
		]`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := timelineServer(tc.timeline)
			defer srv.Close()
			a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
			if err != nil {
				t.Fatal(err)
			}
			if a.RequestEnded != tc.ended || !a.TimelineComplete {
				t.Fatalf("RequestEnded = %v (complete %v), want %v", a.RequestEnded, a.TimelineComplete, tc.ended)
			}
		})
	}
}

// A timeline longer than the pages read leaves the latest events unseen (here, the
// withdrawal of the request), so who is waiting is unknown: no requester and no
// waiting timestamps, rather than values from older events.
func TestItemActivityTruncatedTimelineWaitingUnknown(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := []string{`{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}}`}
	events = append(events, filler(timelinePerPage*timelineMaxPages-1, base.Add(time.Hour))...)
	events = append(events, `{"event":"review_request_removed","created_at":"2026-02-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}`)
	var calls int
	srv := timelinePages(t, events, &calls)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "" || !a.AwaitingMeSince.IsZero() || !a.AwaitingOthersSince.IsZero() {
		t.Fatalf("truncated timeline: requester %q, awaiting me %v, awaiting others %v; want all unset",
			a.RequestedByLogin, a.AwaitingMeSince, a.AwaitingOthersSince)
	}
	if calls != timelineMaxPages {
		t.Fatalf("timeline calls = %d, want the cap %d", calls, timelineMaxPages)
	}
	if a.TimelineComplete || a.RequestEnded {
		t.Fatalf("truncated timeline: complete=%v ended=%v, want neither", a.TimelineComplete, a.RequestEnded)
	}
}

// A timeline of exactly the cap is read whole: the Link header, not a full last
// page, says whether events remain.
func TestItemActivityFullFinalPageIsComplete(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := filler(timelinePerPage*timelineMaxPages-1, base)
	events = append(events, `{"event":"review_requested","created_at":"2026-02-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}}`)
	var calls int
	srv := timelinePages(t, events, &calls)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "k8s-ci-robot" || a.AwaitingMeSince.IsZero() {
		t.Fatalf("requester %q, awaiting me %v; want the bot's request at the last event", a.RequestedByLogin, a.AwaitingMeSince)
	}
	if calls != timelineMaxPages {
		t.Fatalf("timeline calls = %d, want %d", calls, timelineMaxPages)
	}
}

// A comment by the requested user does not end their review request: the requester
// is still reported (so a bot's request stays classified as automated) even though
// the ball is no longer in their court. Submitting a review ends it.
func TestItemActivityPendingRequestOutlivesComment(t *testing.T) {
	srv := timelineServer(`[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}},
		{"event":"commented","created_at":"2026-01-02T00:00:00Z","actor":{"login":"me"}}
	]`)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "k8s-ci-robot" {
		t.Fatalf("RequestedByLogin = %q after a comment, want the pending request's k8s-ci-robot", a.RequestedByLogin)
	}
	if !a.AwaitingMeSince.IsZero() {
		t.Fatal("the user spoke last; the ball is not in their court")
	}

	srv2 := timelineServer(`[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"k8s-ci-robot"}},
		{"event":"reviewed","state":"commented","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"}}
	]`)
	defer srv2.Close()
	a, err = NewClient(srv2.Client(), srv2.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.RequestedByLogin != "" {
		t.Fatalf("RequestedByLogin = %q after the user's review, want none pending", a.RequestedByLogin)
	}
}

func TestCICommand(t *testing.T) {
	for body, want := range map[string]bool{
		"/test pull-kubernetes-e2e":            true,
		"/test all":                            true,
		"/TEST all":                            true,
		"/test":                                true,
		"/retest":                              true,
		"  /retest  \r\n":                      true,
		"/release-note-none":                   true,
		"/triage accepted":                     true,
		"/label tide/merge-method-squash":      true,
		"/retest\n\n/release-note-none":        true,
		"/triage accepted\n/label area/foo":    true,
		"":                                     false,
		"  \n ":                                false,
		"/testing":                             false,
		"/retest please":                       false,
		"/retest-required":                     false,
		"/triage needs-information":            false,
		"/release-note-none\nWhy is this red?": false,
		"/test all\nLGTM once green":           false,
		"Thanks! /retest":                      false,
		"/lgtm":                                false,
		"/hold":                                false,
	} {
		if got := ciCommand(body); got != want {
			t.Errorf("ciCommand(%q) = %v, want %v", body, got, want)
		}
	}
}

// A CI command is no word: the user's /retest after their own question leaves the
// question as the last word, and the author's /retest after it is no answer.
func TestItemActivityCICommandsAreNoWord(t *testing.T) {
	srv := timelineServer(`[
		{"event":"commented","id":1,"created_at":"2026-01-01T00:00:00Z","actor":{"login":"bob"},"body":"Here it is."},
		{"event":"commented","id":2,"created_at":"2026-01-02T00:00:00Z","actor":{"login":"me"},"body":"Why does this change the default?"},
		{"event":"commented","id":3,"created_at":"2026-01-03T00:00:00Z","actor":{"login":"me"},"body":"/retest"},
		{"event":"commented","id":4,"created_at":"2026-01-04T00:00:00Z","actor":{"login":"bob"},"body":"/test pull-e2e\n/label area/foo"}
	]`)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.LastWord == nil || a.LastWord.ID != "comment:2" {
		t.Fatalf("LastWord = %+v, want the user's question (comment:2)", a.LastWord)
	}
	if want := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC); !a.AwaitingOthersSince.Equal(want) {
		t.Fatalf("AwaitingOthersSince = %v, want %v", a.AwaitingOthersSince, want)
	}

	// The user's only words are CI commands: not waiting on anyone, a review request
	// still awaits them, and they still took part.
	srv2 := timelineServer(`[
		{"event":"review_requested","created_at":"2026-01-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},
		{"event":"commented","id":5,"created_at":"2026-01-02T00:00:00Z","actor":{"login":"me"},"body":"/triage accepted\n/release-note-none"}
	]`)
	defer srv2.Close()
	a, err = NewClient(srv2.Client(), srv2.URL).ItemActivity(context.Background(), "tok", "o/r", 1, "me")
	if err != nil {
		t.Fatal(err)
	}
	if a.LastWord != nil || !a.AwaitingOthersSince.IsZero() {
		t.Fatalf("a CI command took the last word: %+v, waiting since %v", a.LastWord, a.AwaitingOthersSince)
	}
	if a.AwaitingMeSince.IsZero() {
		t.Fatal("a CI command answered the review request")
	}
	if !a.Commented {
		t.Fatal("a CI command should still prove participation")
	}
}

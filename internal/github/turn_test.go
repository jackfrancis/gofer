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
	"github.com/jackfrancis/gofer/internal/worklist"
)

func activityFor(t *testing.T, timeline string, opts ActivityOptions) Activity {
	t.Helper()
	srv := timelineServer(timeline)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", opts)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// My question to the author is the last human word: the item waits on others, and
// the last word records the comment, its text and whom it mentions.
func TestItemActivityLastWordIsMyQuestion(t *testing.T) {
	a := activityFor(t, `[
		{"event":"commented","id":11,"created_at":"2026-01-01T00:00:00Z","actor":{"login":"author"},"body":"here is the fix"},
		{"event":"commented","id":12,"created_at":"2026-01-02T00:00:00Z","actor":{"login":"me"},"body":"@author can you downscope this? cc @me @Third, mail me@example.com"}
	]`, ActivityOptions{Author: "author"})
	if a.AwaitingOthersSince.IsZero() || !a.AwaitingMeSince.IsZero() {
		t.Fatalf("want waiting on others, got me=%v others=%v", a.AwaitingMeSince, a.AwaitingOthersSince)
	}
	lw := a.LastWord
	if lw == nil {
		t.Fatal("no last word recorded")
	}
	if lw.ID != "comment:12" || lw.Decisive || !lw.At.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("last word = %+v", *lw)
	}
	if !strings.Contains(lw.Text, "downscope") {
		t.Fatalf("text not recorded: %q", lw.Text)
	}
	if got := strings.Join(lw.Mentions, ","); got != "author,Third" {
		t.Fatalf("mentions = %q, want author,Third (not me, not an email)", got)
	}
}

// A bot's comment after mine (prow's "needs rebase", codecov, a [bot] account) does not
// take the last word.
func TestItemActivityBotCommentsDoNotTakeTheLastWord(t *testing.T) {
	for name, bot := range map[string]string{
		"listed":    `{"login":"k8s-ci-robot","type":"User"}`,
		"bot type":  `{"login":"netlify","type":"Bot"}`,
		"bot login": `{"login":"codecov[bot]","type":"User"}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := activityFor(t, `[
				{"event":"reviewed","id":5,"state":"changes_requested","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"me"},"body":"@author are you willing to downscope?"},
				{"event":"commented","id":6,"created_at":"2026-01-03T00:00:00Z","actor":`+bot+`,"body":"PR needs rebase."}
			]`, ActivityOptions{Author: "author", Bots: []string{"K8s-Ci-Robot"}})
			if a.AwaitingOthersSince.IsZero() {
				t.Fatal("a bot's comment took the last word")
			}
			if a.LastWord == nil || a.LastWord.ID != "review:5" || !a.LastWord.Decisive {
				t.Fatalf("last word = %+v, want my decisive review", a.LastWord)
			}
		})
	}
}

// On someone else's PR, a force-push or marking it ready after my comment answers it:
// GitHub dates both itself. A commit's own date says nothing about when it was pushed,
// whichever side of my comment it falls.
func TestItemActivityAuthorPushAnswers(t *testing.T) {
	comment := `{"event":"commented","id":5,"created_at":"2026-01-02T00:00:00Z","actor":{"login":"me"},"body":"a few nits"}`
	for name, push := range map[string]string{
		"force-push": `{"event":"head_ref_force_pushed","created_at":"2026-01-03T00:00:00Z","actor":{"login":"author"}}`,
		"ready":      `{"event":"ready_for_review","created_at":"2026-01-03T00:00:00Z","actor":{"login":"author"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := activityFor(t, "["+comment+","+push+"]", ActivityOptions{Author: "author"})
			if !a.AwaitingOthersSince.IsZero() || a.LastWord != nil {
				t.Fatalf("still waiting on others after the author's %s", name)
			}
		})
	}
	for _, date := range []string{"2026-01-01T00:00:00Z", "2026-01-03T00:00:00Z"} {
		a := activityFor(t, `[`+comment+`,{"event":"committed","sha":"abc","committer":{"date":"`+date+`"}}]`, ActivityOptions{Author: "author"})
		if a.AwaitingOthersSince.IsZero() {
			t.Fatalf("a commit dated %s decided the turn by its date", date)
		}
	}
}

// On my own PR, my pushes are not an answer to me, and a reviewer's request for
// changes leaves the next step with me, not with "the author".
func TestItemActivityOwnPR(t *testing.T) {
	a := activityFor(t, `[
		{"event":"commented","id":1,"created_at":"2026-01-01T00:00:00Z","actor":{"login":"me"},"body":"@rev does this address it?"},
		{"event":"committed","sha":"abc","committer":{"date":"2026-01-02T00:00:00Z"}}
	]`, ActivityOptions{Author: "me"})
	if a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.Mentions[0] != "rev" {
		t.Fatalf("my own push answered my question: %+v", a)
	}
	a = activityFor(t, `[
		{"event":"reviewed","id":2,"state":"changes_requested","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"rev"},"body":"please rename"}
	]`, ActivityOptions{Author: "me"})
	if !a.AwaitingOthersSince.IsZero() {
		t.Fatal("a request for changes on my own PR was counted as waiting on others")
	}
	// Without the author known, a decisive review by someone else still reads as the
	// author's turn (the behaviour before ActivityOptions).
	a = activityFor(t, `[
		{"event":"reviewed","id":2,"state":"approved","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"rev"}}
	]`, ActivityOptions{})
	if a.AwaitingOthersSince.IsZero() || a.LastWord != nil {
		t.Fatalf("decisive review by another: others=%v lastWord=%+v", a.AwaitingOthersSince, a.LastWord)
	}
}

// The author's reply after my comment, inline (a "reviewed" event) or not, ends the wait.
func TestItemActivityReplyEndsTheWait(t *testing.T) {
	a := activityFor(t, `[
		{"event":"commented","id":1,"created_at":"2026-01-01T00:00:00Z","actor":{"login":"me"},"body":"why?"},
		{"event":"reviewed","id":2,"state":"commented","submitted_at":"2026-01-02T00:00:00Z","user":{"login":"author"},"body":""}
	]`, ActivityOptions{Author: "author"})
	if !a.AwaitingOthersSince.IsZero() || a.LastWord != nil {
		t.Fatal("the author's reply did not end the wait")
	}
}

// routesServer serves the timeline and, by path, the pull request and a review's
// comments; any other path answers [] (an unreadable pull request).
func routesServer(timeline string, routes map[string]string) *httptest.Server {
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/timeline") {
			_, _ = w.Write([]byte(timeline))
			return
		}
		if body, ok := routes[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
}

func activityRoutes(t *testing.T, timeline string, routes map[string]string, opts ActivityOptions) Activity {
	t.Helper()
	srv := routesServer(timeline, routes)
	defer srv.Close()
	a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", opts)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// My personal review request, unanswered by me, outranks another reviewer's approval.
func TestItemActivityPendingPersonalRequestOutranksAReview(t *testing.T) {
	a := activityFor(t, `[
		{"event":"review_requested","requested_reviewer":{"login":"me"},"actor":{"login":"owner"},"created_at":"2026-01-01T00:00:00Z"},
		{"event":"reviewed","id":1,"state":"approved","user":{"login":"another-reviewer"},"submitted_at":"2026-01-02T00:00:00Z"}
	]`, ActivityOptions{Author: "owner"})
	if a.AwaitingMeSince.IsZero() || !a.AwaitingOthersSince.IsZero() {
		t.Fatalf("awaiting me=%v others=%v; want my pending request to win", a.AwaitingMeSince, a.AwaitingOthersSince)
	}
}

// A team request made after my review awaits me when the review-requested:@me search
// confirms it may include me; without that word team membership is unknown.
func TestItemActivityTeamRequestAfterMyReview(t *testing.T) {
	timeline := `[
		{"event":"reviewed","id":1,"state":"approved","user":{"login":"me"},"submitted_at":"2026-01-01T00:00:00Z"},
		{"event":"review_requested","requested_team":{"slug":"my-team"},"actor":{"login":"owner"},"created_at":"2026-01-02T00:00:00Z"}
	]`
	a := activityFor(t, timeline, ActivityOptions{Author: "owner", ReviewRequested: true})
	if a.AwaitingMeSince.IsZero() || !a.AwaitingOthersSince.IsZero() {
		t.Fatalf("confirmed team request: awaiting me=%v others=%v", a.AwaitingMeSince, a.AwaitingOthersSince)
	}
	a = activityFor(t, timeline, ActivityOptions{Author: "owner"})
	if a.AwaitingOthersSince.IsZero() {
		t.Fatal("an unconfirmed team request displaced my review's last word")
	}
}

// A commit made before my review but pushed after it changes the head: the review's
// last word stands only while the head is the commit it reviewed.
func TestItemActivityReviewStandsOnlyOnItsCommit(t *testing.T) {
	timeline := `[
		{"event":"reviewed","id":1,"commit_id":"first","state":"changes_requested","user":{"login":"me"},"submitted_at":"2026-01-03T00:00:00Z","body":"please split"},
		{"event":"committed","sha":"second","committer":{"date":"2026-01-02T00:00:00Z"}}
	]`
	pr := ActivityOptions{Author: "owner", PullRequest: true}
	if a := activityRoutes(t, timeline, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"second"}}`}, pr); !a.AwaitingOthersSince.IsZero() {
		t.Fatal("still waiting after the head moved past the reviewed commit")
	}
	if a := activityRoutes(t, timeline, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"first"}}`}, pr); a.AwaitingOthersSince.IsZero() || a.LastWord == nil {
		t.Fatal("the head is the reviewed commit, yet the review's last word was dropped")
	}
	if a := activityRoutes(t, timeline, nil, pr); !a.AwaitingOthersSince.IsZero() {
		t.Fatal("an unreadable head left the item waiting")
	}
	// On my own PR my pushes are no answer to me: no head read.
	own := `[{"event":"commented","id":2,"created_at":"2026-01-03T00:00:00Z","actor":{"login":"me"},"body":"@rev ok now?"}]`
	if a := activityRoutes(t, own, nil, ActivityOptions{Author: "me", PullRequest: true}); a.AwaitingOthersSince.IsZero() {
		t.Fatal("my own PR: my last comment no longer waits")
	}
}

// A review with no summary is read through its inline comments.
func TestItemActivityInlineOnlyReview(t *testing.T) {
	timeline := `[{"event":"reviewed","id":5,"commit_id":"h","submitted_at":"2026-01-01T00:00:00Z","user":{"login":"me"},"body":"","state":"commented"}]`
	a := activityRoutes(t, timeline, map[string]string{
		"/repos/o/r/pulls/1":                    `{"head":{"sha":"h"}}`,
		"/repos/o/r/pulls/1/reviews/5/comments": `[{"id":6,"body":"I'll fix this tomorrow"},{"id":7,"body":"@owner also this?"}]`,
	}, ActivityOptions{Author: "owner", PullRequest: true})
	if a.LastWord == nil || !strings.Contains(a.LastWord.Text, "fix this tomorrow") || len(a.LastWord.Mentions) != 1 {
		t.Fatalf("inline-only review: last word %+v", a.LastWord)
	}
	// Comments that cannot be read leave the last word without text.
	a = activityRoutes(t, timeline, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"h"}}`, "/repos/o/r/pulls/1/reviews/5/comments": `{`}, ActivityOptions{Author: "owner"})
	if a.LastWord == nil || a.LastWord.Text != "" {
		t.Fatalf("unreadable inline comments: last word %+v", a.LastWord)
	}
}

// @dependabot[bot] names a bot account, not the user "dependabot".
func TestItemActivityBotMention(t *testing.T) {
	a := activityFor(t, `[{"event":"commented","id":1,"body":"@dependabot[bot] rebase please","actor":{"login":"me"},"created_at":"2026-01-01T00:00:00Z"}]`, ActivityOptions{Author: "owner"})
	if a.LastWord == nil || len(a.LastWord.Mentions) > 0 {
		t.Fatalf("bot mention parsed as %v", a.LastWord)
	}
}

// A comment names no commit: the head first seen with it is kept (opts.Prior), and a
// later head means the author pushed since, even a commit dated before the question.
// The answer holds on later reads, and a new comment anchors afresh.
func TestItemActivityCommentAnchoredToTheHead(t *testing.T) {
	const q = `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner can you add the test?","created_at":"2026-01-03T00:00:00Z"}`
	pr := ActivityOptions{Author: "owner", PullRequest: true}
	first := activityRoutes(t, "["+q+"]", map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"aaaaaaa"}}`}, pr)
	if first.AwaitingOthersSince.IsZero() || first.LastWord == nil || first.LastWord.Head != "aaaaaaa" {
		t.Fatalf("first read: waiting since %v, last word %+v", first.AwaitingOthersSince, first.LastWord)
	}
	pr.Prior = first.LastWord
	pushed := "[" + q + `,{"event":"committed","sha":"bbbbbbb","committer":{"date":"2026-01-02T00:00:00Z"}}]`
	after := activityRoutes(t, pushed, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"bbbbbbb"}}`}, pr)
	if !after.AwaitingOthersSince.IsZero() {
		t.Fatal("still waiting after the head moved past the one first seen with my question")
	}
	if after.LastWord == nil || after.LastWord.Head != "aaaaaaa" {
		t.Fatalf("the answered last word must keep its anchor, got %+v", after.LastWord)
	}
	pr.Prior = after.LastWord
	if again := activityRoutes(t, pushed, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"bbbbbbb"}}`}, pr); !again.AwaitingOthersSince.IsZero() {
		t.Fatal("the next read forgot the push and waited again")
	}
	// An unreadable head anchors nothing, and the timeline decides.
	pr.Prior = nil
	if u := activityRoutes(t, "["+q+"]", nil, pr); u.AwaitingOthersSince.IsZero() || u.LastWord.Head != "" {
		t.Fatalf("unreadable head: waiting since %v, head %q", u.AwaitingOthersSince, u.LastWord.Head)
	}
	// An issue has no head to read.
	if i := activityFor(t, "["+q+"]", ActivityOptions{Author: "owner"}); i.AwaitingOthersSince.IsZero() {
		t.Fatal("an issue comment stopped waiting")
	}
}

// A committer clock ahead of my review does not clear it while its commit is the head.
func TestItemActivityReviewIgnoresCommitClocks(t *testing.T) {
	a := activityRoutes(t, `[
		{"event":"committed","sha":"5a3e","committer":{"date":"2026-01-03T10:05:00Z"}},
		{"event":"reviewed","id":3,"state":"changes_requested","user":{"login":"me"},"submitted_at":"2026-01-03T10:00:00Z","commit_id":"5a3e"}
	]`, map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"5a3e"}}`}, ActivityOptions{Author: "owner", PullRequest: true})
	if a.AwaitingOthersSince.IsZero() {
		t.Fatal("a commit clock five minutes ahead cleared a review of the head")
	}
}

// A team request counts as mine only when nothing else explains the search hit, and
// then names its requester.
func TestItemActivityTeamRequestNeedsEvidence(t *testing.T) {
	personal := `[
		{"event":"review_requested","requested_reviewer":{"login":"me"},"actor":{"login":"owner"},"created_at":"2026-01-01T00:00:00Z"},
		{"event":"commented","id":1,"body":"@owner can you split this?","actor":{"login":"me"},"created_at":"2026-01-02T00:00:00Z"},
		{"event":"review_requested","requested_team":{"slug":"not-my-team"},"actor":{"login":"maintainer"},"created_at":"2026-01-03T00:00:00Z"}
	]`
	if a := activityFor(t, personal, ActivityOptions{Author: "owner", ReviewRequested: true}); a.AwaitingOthersSince.IsZero() || !a.AwaitingMeSince.IsZero() {
		t.Fatal("my own pending request explains the search hit, yet a team request displaced my question")
	}
	// Two team requests, both since my review: which names me is unknown, but either
	// way I owe a review. Their actors differ, so no requester is named.
	two := `[
		{"event":"reviewed","id":1,"state":"changes_requested","user":{"login":"me"},"submitted_at":"2026-01-01T00:00:00Z"},
		{"event":"review_requested","requested_team":{"slug":"a"},"actor":{"login":"lead1"},"created_at":"2026-01-02T00:00:00Z"},
		{"event":"review_requested","requested_team":{"slug":"b"},"actor":{"login":"lead2"},"created_at":"2026-01-03T00:00:00Z"}
	]`
	a := activityFor(t, two, ActivityOptions{Author: "owner", ReviewRequested: true})
	if !a.AwaitingMeSince.Equal(time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)) || !a.AwaitingOthersSince.IsZero() || a.RequestedByLogin != "" {
		t.Fatalf("two team requests since my review: awaiting me %v, others %v, requested by %q", a.AwaitingMeSince, a.AwaitingOthersSince, a.RequestedByLogin)
	}
	// One team request from before my comment and one after: the one naming me may be
	// the older, which my comment already answered, so the timeline decides.
	mixed := `[
		{"event":"review_requested","requested_team":{"slug":"a"},"actor":{"login":"lead1"},"created_at":"2026-01-01T00:00:00Z"},
		{"event":"commented","id":2,"actor":{"login":"me"},"body":"@owner why?","created_at":"2026-01-02T00:00:00Z"},
		{"event":"review_requested","requested_team":{"slug":"b"},"actor":{"login":"lead2"},"created_at":"2026-01-03T00:00:00Z"}
	]`
	if a := activityFor(t, mixed, ActivityOptions{Author: "owner", ReviewRequested: true}); !a.AwaitingMeSince.IsZero() || a.AwaitingOthersSince.IsZero() {
		t.Fatalf("mixed team requests: awaiting me %v, others %v", a.AwaitingMeSince, a.AwaitingOthersSince)
	}
	one := `[{"event":"review_requested","requested_team":{"slug":"my-team"},"actor":{"login":"review-bot"},"created_at":"2026-01-02T00:00:00Z"}]`
	if a := activityFor(t, one, ActivityOptions{Author: "owner", ReviewRequested: true}); a.AwaitingMeSince.IsZero() || a.RequestedByLogin != "review-bot" {
		t.Fatalf("one team request: awaiting me %v, requested by %q", a.AwaitingMeSince, a.RequestedByLogin)
	}
}

// Inline comments are read across pages; a review longer than the pages read has no
// text, so no turn is read from part of it.
func TestItemActivityInlineReviewPages(t *testing.T) {
	const timeline = `[{"event":"reviewed","id":5,"state":"commented","user":{"login":"me"},"submitted_at":"2026-01-03T10:00:00Z","commit_id":"5a3e"}]`
	serve := func(pages int) *httptest.Server {
		return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/o/r/issues/1/timeline":
				fmt.Fprint(w, timeline)
			case "/repos/o/r/pulls/1":
				fmt.Fprint(w, `{"head":{"sha":"5a3e"}}`)
			case "/repos/o/r/pulls/1/reviews/5/comments":
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page < pages {
					w.Header().Set("Link", fmt.Sprintf(`<%s?per_page=100&page=%d>; rel="next"`, r.URL.Path, page+1))
					fmt.Fprint(w, "["+strings.Repeat(`{"body":"Please fix this"},`, 99)+`{"body":"Please fix this"}]`)
					return
				}
				fmt.Fprint(w, `[{"body":"I'll implement these changes tomorrow."}]`)
			default:
				http.NotFound(w, r)
			}
		}))
	}
	read := func(pages int) *worklist.LastWord {
		srv := serve(pages)
		defer srv.Close()
		a, err := NewClient(srv.Client(), srv.URL).ItemActivityFor(context.Background(), "tok", "o/r", 1, "me", ActivityOptions{Author: "owner", PullRequest: true})
		if err != nil {
			t.Fatal(err)
		}
		return a.LastWord
	}
	if lw := read(2); lw == nil || !strings.Contains(lw.Text, "tomorrow") {
		t.Fatalf("two pages: last word %+v, want page two's promise read", lw)
	}
	lw := read(reviewCommentPages + 1)
	if lw == nil || lw.Text != "" {
		t.Fatalf("more pages than read: last word text %q, want none", lw.Text)
	}
	if _, waiting := (worklist.WorkItem{Signals: worklist.Signals{AwaitingOthersSince: time.Now(), LastWord: lw}}).Waiting(); waiting {
		t.Fatal("a review read only in part made the item wait")
	}
}

// A push answered this version of the last word: later reads keep it answered, even
// without a head, and an edit is a new last word, anchored afresh.
func TestItemActivityAnsweredLastWord(t *testing.T) {
	const q = `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner can you add the test?","created_at":"2026-01-03T00:00:00Z"}`
	pr := ActivityOptions{Author: "owner", PullRequest: true, Prior: worklist.NewLastWord("comment:1", time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), false, []string{"owner"}, "@owner can you add the test?")}
	pr.Prior.Head = "aaaaaaa"
	answered := activityRoutes(t, "["+q+"]", map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"bbbbbbb"}}`}, pr)
	if !answered.AwaitingOthersSince.IsZero() || answered.LastWord == nil || !answered.LastWord.Answered {
		t.Fatalf("the push should answer the question: %+v", answered.LastWord)
	}
	pr.Prior = answered.LastWord
	if a := activityRoutes(t, "["+q+"]", nil, pr); !a.AwaitingOthersSince.IsZero() || !a.LastWord.Answered {
		t.Fatal("an unreadable head revived an answered question")
	}
	edited := `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner and a release note?","created_at":"2026-01-03T00:00:00Z"}`
	a := activityRoutes(t, "["+edited+"]", map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"bbbbbbb"}}`}, pr)
	if a.AwaitingOthersSince.IsZero() || a.LastWord.Answered || a.LastWord.Head != "bbbbbbb" {
		t.Fatalf("an edited question should wait, anchored to the head now: %+v", a.LastWord)
	}
	// A review request outranking the last word keeps it, answered state and all.
	req := `{"event":"review_requested","requested_reviewer":{"login":"me"},"actor":{"login":"owner"},"created_at":"2026-01-04T00:00:00Z"}`
	if a := activityRoutes(t, "["+q+","+req+"]", nil, ActivityOptions{Author: "owner", PullRequest: true, Prior: answered.LastWord}); a.AwaitingMeSince.IsZero() || a.LastWord == nil || !a.LastWord.Answered {
		t.Fatalf("a pending request dropped the last word: awaiting me %v, last word %+v", a.AwaitingMeSince, a.LastWord)
	}
}

// A runtime from before CI commands were skipped stored the user's /retest as the last
// word. Its push evidence belongs to the question beneath it: a push since the command
// answers the question, and one already recorded stands; with no push it still waits
// at the command's head. A question edited after the command is new, anchored afresh.
func TestItemActivityStoredCommandKeepsPushEvidence(t *testing.T) {
	const q = `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner can you add the test?","created_at":"2026-01-03T00:00:00Z"}`
	const retest = `{"event":"commented","id":2,"actor":{"login":"me"},"body":"/retest","created_at":"2026-01-04T00:00:00Z"}`
	stored := func(answered bool) ActivityOptions {
		p := worklist.NewLastWord("comment:2", time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), false, nil, "/retest")
		p.Head, p.Answered = "aaaaaaa", answered
		return ActivityOptions{Author: "owner", PullRequest: true, Prior: p}
	}
	head := func(sha string) map[string]string {
		return map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"` + sha + `"}}`}
	}
	timeline := "[" + q + "," + retest + "]"

	a := activityRoutes(t, timeline, head("bbbbbbb"), stored(false))
	if !a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.ID != "comment:1" || !a.LastWord.Answered || a.LastWord.Head != "aaaaaaa" {
		t.Fatalf("a push since the stored command should answer the question: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}
	// The next read keys on the question itself and keeps it answered.
	if a := activityRoutes(t, timeline, nil, ActivityOptions{Author: "owner", PullRequest: true, Prior: a.LastWord}); !a.AwaitingOthersSince.IsZero() || !a.LastWord.Answered {
		t.Fatalf("the answered question came back: %+v", a.LastWord)
	}

	if a := activityRoutes(t, timeline, nil, stored(true)); !a.AwaitingOthersSince.IsZero() || a.LastWord == nil || !a.LastWord.Answered {
		t.Fatalf("an answer recorded on the stored command was lost: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}

	a = activityRoutes(t, timeline, head("aaaaaaa"), stored(false))
	if a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.Answered || a.LastWord.Head != "aaaaaaa" {
		t.Fatalf("with no push the question should still wait at the command's head: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}

	edited := `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner and a release note?","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-05T00:00:00Z"}`
	a = activityRoutes(t, "["+edited+","+retest+"]", head("bbbbbbb"), stored(true))
	if a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.Answered || a.LastWord.Head != "bbbbbbb" {
		t.Fatalf("a question edited after the command should wait, anchored to the head now: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}
}

// A stored command edited into another command before the upgraded refresh is still
// the same comment, so its push evidence still passes to the question beneath it; a
// review recovered beneath a stored command keeps its own commit.
func TestItemActivityStoredCommandEditedOrOverAReview(t *testing.T) {
	const q = `{"event":"commented","id":1,"actor":{"login":"me"},"body":"@owner can you add the test?","created_at":"2026-01-03T00:00:00Z"}`
	const testAll = `{"event":"commented","id":2,"actor":{"login":"me"},"body":"/test all","created_at":"2026-01-04T00:00:00Z","updated_at":"2026-01-06T00:00:00Z"}`
	stored := func(head string, answered bool) ActivityOptions {
		p := worklist.NewLastWord("comment:2", time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), false, nil, "/retest")
		p.Head, p.Answered = head, answered
		return ActivityOptions{Author: "owner", PullRequest: true, Prior: p}
	}
	head := func(sha string) map[string]string {
		return map[string]string{"/repos/o/r/pulls/1": `{"head":{"sha":"` + sha + `"}}`}
	}

	a := activityRoutes(t, "["+q+","+testAll+"]", head("bbbbbbb"), stored("aaaaaaa", false))
	if !a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.ID != "comment:1" || !a.LastWord.Answered {
		t.Fatalf("an edited stored command lost its push evidence: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}
	if a := activityRoutes(t, "["+q+","+testAll+"]", nil, stored("aaaaaaa", true)); !a.AwaitingOthersSince.IsZero() || a.LastWord == nil || !a.LastWord.Answered {
		t.Fatalf("an edited stored command lost its recorded answer: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}
	// A stored word that was no command is matched only as stored.
	notCommand := stored("aaaaaaa", true)
	notCommand.Prior = worklist.NewLastWord("comment:2", time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), false, nil, "Ping?")
	notCommand.Prior.Head, notCommand.Prior.Answered = "aaaaaaa", true
	if a := activityRoutes(t, "["+q+","+testAll+"]", head("bbbbbbb"), notCommand); a.AwaitingOthersSince.IsZero() || a.LastWord.Answered || a.LastWord.Head != "bbbbbbb" {
		t.Fatalf("a stored word edited into a command passed its evidence on: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}

	const review = `{"event":"reviewed","id":1,"state":"commented","body":"Please add a test.","user":{"login":"me"},"submitted_at":"2026-01-03T00:00:00Z","commit_id":"aaaaaaa"}`
	const retest = `{"event":"commented","id":2,"actor":{"login":"me"},"body":"/retest","created_at":"2026-01-04T00:00:00Z"}`
	a = activityRoutes(t, "["+review+","+retest+"]", nil, stored("bbbbbbb", true))
	if !a.AwaitingOthersSince.IsZero() || a.LastWord == nil || a.LastWord.ID != "review:1" || !a.LastWord.Answered || a.LastWord.Head != "aaaaaaa" {
		t.Fatalf("the recovered review should stay answered on its own commit: waiting %v, %+v", a.AwaitingOthersSince, a.LastWord)
	}
}

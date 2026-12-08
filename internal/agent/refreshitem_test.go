package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// itemGitHub stubs GitHub for a one-item refresh of o/r#1: issue is the issues
// endpoint's body for it, pull the pulls endpoint's, timeline its timeline. Every
// request path is recorded.
type itemGitHub struct {
	mu    sync.Mutex
	paths []string
}

func (g *itemGitHub) server(t *testing.T, issue, pull, timeline string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.paths = append(g.paths, r.URL.Path)
		g.mu.Unlock()
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case "/repos/o/r/issues/1":
			_, _ = w.Write([]byte(issue))
		case "/repos/o/r/pulls/1":
			_, _ = w.Write([]byte(pull))
		case "/repos/o/r/issues/1/timeline":
			_, _ = w.Write([]byte(timeline))
		case "/repos/o/r/commits/sha1/status":
			_, _ = w.Write([]byte(`{"sha":"sha1","total_count":1,"statuses":[{"context":"unit","state":"success"}]}`))
		case "/repos/o/r/commits/sha1/check-runs":
			_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// touched reports whether any recorded request path contains s.
func (g *itemGitHub) touched(s string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.ContainsFunc(g.paths, func(p string) bool { return strings.Contains(p, s) })
}

// itemIDRanker proposes for every item and records which.
type itemIDRanker struct {
	mu  sync.Mutex
	ids []string
}

func (r *itemIDRanker) Propose(_ context.Context, it worklist.WorkItem) (worklist.AxisProposal, error) {
	r.mu.Lock()
	r.ids = append(r.ids, it.ID)
	r.mu.Unlock()
	return worklist.AxisProposal{Relevance: 0.5, Impact: 0.5, Engagement: 0.5, Urgency: 0.5}, nil
}

func runItemRefresh(t *testing.T, srv *httptest.Server, sink Sink, id string, ranker worklist.AxisRanker) {
	t.Helper()
	if err := Run(context.Background(), Params{JobType: JobIngest, ItemID: id, Provider: "github",
		GitHubBaseURL: srv.URL, Client: srv.Client(), Ranker: ranker}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
}

const openPR1 = `{"number":1,"title":"Fresh title","html_url":"https://github.com/o/r/pull/1","state":"open",
	"updated_at":"2026-02-01T00:00:00Z","labels":[{"name":"bug","color":"d73a4a"}],"pull_request":{"url":"x"}}`

const readyPull1 = `{"number":1,"title":"Fresh title","html_url":"https://github.com/o/r/pull/1","state":"open","draft":false,
	"updated_at":"2026-02-01T00:00:00Z","labels":[{"name":"bug","color":"d73a4a"}],"head":{"ref":"b","sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`

// A one-item refresh reads that item directly, with no search, and takes its fresh
// GitHub fields, timeline and CI, keeping the thread; enrich and rank touch it alone.
func TestRunIngestItemRefreshesOneItem(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t, openPR1, readyPull1,
		`[{"event":"review_requested","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}]`)
	turn := worklist.Message{ID: "m1", Role: worklist.RoleUser, Content: "hi"}
	one := prItem(1, turn)
	one.GitHub.Title = "Stale title"
	one.GitHub.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	other := prItem(2)
	other.GitHub.Title = "Untouched"
	sink := &memSink{items: []worklist.WorkItem{one, other}}
	ranker := &itemIDRanker{}

	runItemRefresh(t, srv, sink, one.ID, ranker)

	got := itemByID(t, sink.items, one.ID)
	if got.GitHub.Title != "Fresh title" || !slices.Equal(got.Signals.Labels, []string{"bug"}) {
		t.Fatalf("fresh fields not taken: title %q labels %v", got.GitHub.Title, got.Signals.Labels)
	}
	if len(got.Thread) != 1 || got.Thread[0].ID != "m1" {
		t.Fatalf("thread lost: %+v", got.Thread)
	}
	if got.Signals.ReviewRequestedBy != "bob" || got.Signals.AwaitingMeSince.IsZero() {
		t.Fatalf("enrich did not read the timeline: requester %q, awaiting %v", got.Signals.ReviewRequestedBy, got.Signals.AwaitingMeSince)
	}
	if got.GitHub.CI == nil || got.GitHub.CI.Passed != 1 {
		t.Fatalf("CI not read: %+v", got.GitHub.CI)
	}
	if !got.Meta.CompletedAt.IsZero() {
		t.Fatal("an open item was retired")
	}
	if g.touched("/search/") {
		t.Fatal("a one-item refresh ran a search")
	}
	if g.touched("/issues/2") || g.touched("/pulls/2") {
		t.Fatal("a one-item refresh read another item")
	}
	if !slices.Equal(ranker.ids, []string{one.ID}) {
		t.Fatalf("ranked %v; want the refreshed item alone", ranker.ids)
	}
	if o := itemByID(t, sink.items, other.ID); o.GitHub.Title != "Untouched" || o.Signals.Proposed != nil {
		t.Fatalf("the other item changed: %+v", o)
	}
}

// A one-item refresh that finds the item merged retires it with the state it read,
// keeping its thread, and spends nothing on enriching or ranking it.
func TestRunIngestItemRetiresClosed(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t,
		`{"number":1,"title":"Done","state":"closed","updated_at":"2026-02-01T00:00:00Z","pull_request":{"url":"x"}}`,
		`{"number":1,"state":"closed","draft":false,"merged_at":"2026-02-01T00:00:00Z","base":{"repo":{"full_name":"o/r"}}}`, `[]`)
	one := prItem(1, worklist.Message{ID: "m1", Role: worklist.RoleUser, Content: "hi"})
	sink := &memSink{items: []worklist.WorkItem{one}}
	ranker := &itemIDRanker{}

	runItemRefresh(t, srv, sink, one.ID, ranker)

	got := itemByID(t, sink.items, one.ID)
	if got.Meta.CompletedAt.IsZero() || !got.GitHub.Merged || got.GitHub.State != "closed" {
		t.Fatalf("not retired as merged: completed %v merged %v state %q", got.Meta.CompletedAt, got.GitHub.Merged, got.GitHub.State)
	}
	if len(got.Thread) != 1 {
		t.Fatal("retiring lost the thread")
	}
	if g.touched("/timeline") || len(ranker.ids) > 0 {
		t.Fatal("a retired item was enriched or ranked")
	}
}

// Another contributor's draft is retired, its draft state recorded.
func TestRunIngestItemRetiresOthersDraft(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t,
		`{"number":1,"title":"WIP","state":"open","updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"pull_request":{"url":"x"}}`,
		`{"number":1,"title":"WIP","state":"open","draft":true,"updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"base":{"repo":{"full_name":"o/r"}}}`, `[]`)
	sink := &memSink{items: []worklist.WorkItem{prItem(1)}}

	runItemRefresh(t, srv, sink, "github:o/r#1", nil)

	got := sink.items[0]
	if got.Meta.CompletedAt.IsZero() || !got.GitHub.Draft {
		t.Fatalf("draft not retired: completed %v draft %v", got.Meta.CompletedAt, got.GitHub.Draft)
	}
}

// Another contributor's draft the owner added (Add Work) stays on the radar, as a
// full refresh keeps it, and takes the fresh fields its read shows.
func TestRunIngestItemKeepsAddedDraftFresh(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t,
		`{"number":1,"title":"WIP v2","state":"open","comments":3,"updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"pull_request":{"url":"x"}}`,
		`{"number":1,"title":"WIP v2","state":"open","draft":true,"comments":3,"updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"head":{"ref":"b","sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`, `[]`)
	added := prItem(1)
	added.GitHub.Title = "WIP"
	added.GitHub.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	added.AddedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{added}}

	runItemRefresh(t, srv, sink, "github:o/r#1", nil)

	got := sink.items[0]
	if !got.Meta.CompletedAt.IsZero() {
		t.Fatal("an added draft was retired")
	}
	if got.GitHub.Title != "WIP v2" || !got.GitHub.Draft || got.Signals.Comments != 3 {
		t.Fatalf("fresh fields not taken: title %q draft %v comments %d", got.GitHub.Title, got.GitHub.Draft, got.Signals.Comments)
	}
}

// Only an item on the radar is refreshed: a hidden or retired one, or one that is
// gone, makes no GitHub call and changes nothing.
func TestRunIngestItemSkipsOffRadar(t *testing.T) {
	now := time.Now().UTC()
	hidden := prItem(1)
	hidden.Meta.HiddenAt = now
	retired := prItem(2)
	retired.Meta.CompletedAt = now
	for _, id := range []string{hidden.ID, retired.ID, "github:o/r#9"} {
		g := &itemGitHub{}
		srv := g.server(t, openPR1, readyPull1, `[]`)
		sink := &memSink{items: []worklist.WorkItem{hidden, retired}}
		runItemRefresh(t, srv, sink, id, nil)
		if g.touched("/") || sink.ingests != 0 {
			t.Fatalf("%s: GitHub called (%v) or written (%d)", id, g.paths, sink.ingests)
		}
	}
}

// With no review search behind it, a one-item refresh keeps a stored review request
// for the timeline to judge: kept while it is outstanding, dropped once the timeline
// shows it withdrawn.
func TestRunIngestItemCarriedReviewRequest(t *testing.T) {
	const requested = `{"event":"review_requested","created_at":"2026-01-01T09:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}`
	const withdrawn = `{"event":"review_request_removed","created_at":"2026-01-02T09:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}`
	for _, tc := range []struct {
		name     string
		timeline string
		want     bool
	}{
		{"outstanding", "[" + requested + "]", true},
		{"withdrawn", "[" + requested + "," + withdrawn + "]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &itemGitHub{}
			srv := g.server(t, openPR1, readyPull1, tc.timeline)
			stored := prItem(1)
			stored.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
			stored.Signals.ReviewRequestedBy = "bob"
			sink := &memSink{items: []worklist.WorkItem{stored}}
			runItemRefresh(t, srv, sink, stored.ID, nil)
			got := slices.Contains(sink.items[0].Signals.Reasons, worklist.ReasonReviewRequested)
			if got != tc.want {
				t.Fatalf("review requested = %v, want %v (reasons %v)", got, tc.want, sink.items[0].Signals.Reasons)
			}
		})
	}
}

// A closed answer older than the stored state (the store saw the PR reopened since)
// is stale: it neither retires the item nor rolls its state back.
func TestRunIngestItemStaleClosedKeepsNewerOpen(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t,
		`{"number":1,"title":"T","state":"closed","updated_at":"2026-02-01T00:00:00Z","pull_request":{"url":"x"}}`,
		`{"number":1,"state":"closed","updated_at":"2026-02-01T00:00:00Z","base":{"repo":{"full_name":"o/r"}}}`, `[]`)
	stored := prItem(1)
	stored.GitHub.UpdatedAt = time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	sink := &memSink{items: []worklist.WorkItem{stored}}

	runItemRefresh(t, srv, sink, stored.ID, nil)

	got := sink.items[0]
	if !got.Meta.CompletedAt.IsZero() || got.GitHub.State != "open" || !got.GitHub.UpdatedAt.Equal(stored.GitHub.UpdatedAt) {
		t.Fatalf("a stale closed answer changed the item: completed %v state %q updated %v", got.Meta.CompletedAt, got.GitHub.State, got.GitHub.UpdatedAt)
	}
}

// A draft another contributor closed without marking it ready is retired with its
// closure recorded, so the thread page shows it closed, not unknown.
func TestRunIngestItemClosedDraftRecordsClosure(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t,
		`{"number":1,"title":"WIP","state":"closed","updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"pull_request":{"url":"x"}}`,
		`{"number":1,"title":"WIP","state":"closed","draft":true,"updated_at":"2026-02-01T00:00:00Z","user":{"login":"alice"},"base":{"repo":{"full_name":"o/r"}}}`, `[]`)
	sink := &memSink{items: []worklist.WorkItem{prItem(1)}}

	runItemRefresh(t, srv, sink, "github:o/r#1", nil)

	got := sink.items[0]
	if got.Meta.CompletedAt.IsZero() || got.GitHub.State != "closed" {
		t.Fatalf("closed draft: completed %v state %q; want retired as closed", got.Meta.CompletedAt, got.GitHub.State)
	}
}

// A review newly requested of the user by name, which the pull names, is recorded on
// the refreshed item.
func TestRunIngestItemNewPersonalRequest(t *testing.T) {
	g := &itemGitHub{}
	srv := g.server(t, openPR1,
		`{"number":1,"state":"open","requested_reviewers":[{"login":"me"}],"head":{"ref":"b","sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`,
		`[{"event":"review_requested","created_at":"2026-01-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}]`)
	stored := prItem(1)
	stored.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved}
	sink := &memSink{items: []worklist.WorkItem{stored}}

	runItemRefresh(t, srv, sink, stored.ID, nil)

	s := sink.items[0].Signals
	if !slices.Contains(s.Reasons, worklist.ReasonReviewRequested) || s.ReviewRequestedBy != "bob" {
		t.Fatalf("reasons %v requester %q; want the personal request and its requester", s.Reasons, s.ReviewRequestedBy)
	}
}

// A merge or close the one-item refresh confirmed stands against the next full
// refresh's stale open search hit from the same second: the item stays retired, in the
// state read, rather than resurface open.
func TestRunIngestItemConfirmedCloseSurvivesStaleHit(t *testing.T) {
	const at = "2026-02-01T00:00:00Z"
	for _, tc := range []struct {
		name, issue, pull string
		merged            bool
	}{
		{"merged pull request",
			`{"number":1,"title":"T","state":"closed","updated_at":"` + at + `","pull_request":{"url":"x"}}`,
			`{"number":1,"title":"T","state":"closed","merged_at":"` + at + `","updated_at":"` + at + `","base":{"repo":{"full_name":"o/r"}}}`, true},
		{"closed pull request",
			`{"number":1,"title":"T","state":"closed","updated_at":"` + at + `","pull_request":{"url":"x"}}`,
			`{"number":1,"title":"T","state":"closed","updated_at":"` + at + `","base":{"repo":{"full_name":"o/r"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &itemGitHub{}
			sink := &memSink{items: []worklist.WorkItem{prItem(1)}}
			runItemRefresh(t, g.server(t, tc.issue, tc.pull, `[]`), sink, "github:o/r#1", nil)
			if sink.items[0].Meta.CompletedAt.IsZero() {
				t.Fatal("the one-item refresh did not retire the closed PR")
			}

			// The full refresh's search still shows it open, at the same second.
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/user":
					_, _ = w.Write([]byte(`{"login":"me"}`))
				case r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "involves:@me") && strings.Contains(r.URL.Query().Get("q"), "is:pr"):
					_, _ = w.Write([]byte(`{"items":[{"number":1,"title":"T","html_url":"u","state":"open","updated_at":"` + at + `","repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"}}]}`))
				case r.URL.Path == "/search/issues":
					_, _ = w.Write([]byte(`{"items":[]}`))
				default:
					_, _ = w.Write([]byte(`[]`))
				}
			}))
			t.Cleanup(srv.Close)
			if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := sink.items[0]
			if got.Meta.CompletedAt.IsZero() || got.GitHub.State != "closed" || got.GitHub.Merged != tc.merged {
				t.Fatalf("a stale open hit resurfaced it: completed %v state %q merged %v", got.Meta.CompletedAt, got.GitHub.State, got.GitHub.Merged)
			}
		})
	}
}

// fullRefreshServer answers a full refresh whose PR search returns hit, and the direct
// reads of o/r#1 with issue and pull (an empty body answers 404). It counts the
// direct reads.
func fullRefreshServer(t *testing.T, hit, issue, pull string, reads *int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case r.URL.Path == "/search/issues" && strings.Contains(q, "involves:@me") && strings.Contains(q, "is:pr"):
			_, _ = w.Write([]byte(`{"items":[` + hit + `]}`))
		case r.URL.Path == "/search/issues":
			_, _ = w.Write([]byte(`{"items":[]}`))
		case r.URL.Path == "/repos/o/r/issues/1" || r.URL.Path == "/repos/o/r/pulls/1":
			mu.Lock()
			*reads++
			mu.Unlock()
			body := issue
			if strings.Contains(r.URL.Path, "/pulls/") {
				body = pull
			}
			if body == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A close and a reopen within one GitHub second leave the recorded close tied with the
// open hit: the full refresh reads the item directly, and resurfaces it only if GitHub
// says it is open now. A stale hit of a real close keeps it closed.
func TestRunIngestTiedCloseAskedDirectly(t *testing.T) {
	const at = "2026-02-01T00:00:00Z"
	const hit = `{"number":1,"title":"T","html_url":"u","state":"open","created_at":"2026-01-01T00:00:00Z","updated_at":"` + at + `","repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"}}`
	issue := `{"number":1,"title":"T","state":"open","created_at":"2026-01-01T00:00:00Z","updated_at":"` + at + `","pull_request":{"url":"x"}}`
	pull := func(state string) string {
		return `{"number":1,"title":"T","state":"` + state + `","created_at":"2026-01-01T00:00:00Z","updated_at":"` + at + `","base":{"repo":{"full_name":"o/r"}}}`
	}
	for _, tc := range []struct {
		name, pull string
		open       bool
	}{
		{"reopened in the same second", pull("open"), true},
		{"stale hit of a real close", pull("closed"), false},
		{"unreadable", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := prItem(1)
			stored.GitHub.State, stored.GitHub.UpdatedAt = "closed", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			stored.Signals.OpenedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			stored.Meta.CompletedAt = time.Now().UTC()
			sink := &memSink{items: []worklist.WorkItem{stored}}
			var reads int
			srv := fullRefreshServer(t, hit, issue, tc.pull, &reads)
			if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := sink.items[0]
			if open := got.Meta.CompletedAt.IsZero(); open != tc.open {
				t.Fatalf("open = %v, want %v (state %q)", open, tc.open, got.GitHub.State)
			}
			if reads == 0 {
				t.Fatal("the tie was decided without a direct read")
			}
		})
	}
}

// Merge finality holds only for the same GitHub item: a new item at a reused path and
// number (another type, or created later) is not kept off the radar by an old merge,
// and no direct read is spent on it.
func TestRunIngestReusedNumberIsANewItem(t *testing.T) {
	merged := prItem(1)
	merged.GitHub.State, merged.GitHub.Merged = "closed", true
	merged.GitHub.UpdatedAt = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	merged.Signals.OpenedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	merged.Meta.CompletedAt = time.Now().UTC()
	for _, tc := range []struct{ name, hit string }{
		// An older update time than the merge, as a stale hit would have: only the
		// identity check lets it through.
		{"an issue", `{"number":1,"title":"New","html_url":"u","state":"open","created_at":"2026-02-01T00:00:00Z","updated_at":"2026-02-01T00:00:00Z","repository_url":"https://api.github.com/repos/o/r"}`},
		{"a pull request created later", `{"number":1,"title":"New","html_url":"u","state":"open","created_at":"2026-02-01T00:00:00Z","updated_at":"2026-02-01T00:00:00Z","repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &memSink{items: []worklist.WorkItem{merged}}
			var reads int
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/user":
					_, _ = w.Write([]byte(`{"login":"me"}`))
				case r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "involves:@me"):
					_, _ = w.Write([]byte(`{"items":[` + tc.hit + `]}`))
				case r.URL.Path == "/search/issues":
					_, _ = w.Write([]byte(`{"items":[]}`))
				case r.URL.Path == "/repos/o/r/issues/1": // a direct read (enrich's CI reads the pull)
					reads++
					http.NotFound(w, r)
				default:
					_, _ = w.Write([]byte(`[]`))
				}
			}))
			t.Cleanup(srv.Close)
			if err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := sink.items[0]
			if !got.Meta.CompletedAt.IsZero() || got.GitHub.Title != "New" || got.GitHub.Merged {
				t.Fatalf("the new item was kept off the radar: completed %v title %q merged %v", got.Meta.CompletedAt, got.GitHub.Title, got.GitHub.Merged)
			}
			if reads != 0 {
				t.Fatalf("%d direct reads for a new item", reads)
			}
		})
	}
}

// An item refresh of several items (Params.Items: the refresh owed after a post)
// reads each directly, with no search, and enriches and ranks those that stay open,
// alone. One whose read fails is left as stored, the others go on, and the run
// reports the failure; an item it does not name is never read. Its stored items are
// read only through selections naming them, never a thread window (threadless).
func TestRunIngestItemsRefreshesEachItem(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	pr := func(n int, state string) string {
		return fmt.Sprintf(`{"number":%d,"title":"Fresh %d","html_url":"https://github.com/o/r/pull/%d","state":%q,
			"updated_at":"2026-02-01T00:00:00Z","merged_at":%s,"pull_request":{"url":"x"},"draft":false,
			"head":{"ref":"b","sha":"sha%d"},"base":{"repo":{"full_name":"o/r"}}}`, n, n, n, state,
			map[bool]string{true: `"2026-02-01T00:00:00Z"`, false: "null"}[state == "closed"], n)
	}
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case "/repos/o/r/issues/1", "/repos/o/r/pulls/1":
			_, _ = w.Write([]byte(pr(1, "open")))
		case "/repos/o/r/issues/2", "/repos/o/r/pulls/2":
			_, _ = w.Write([]byte(pr(2, "open")))
		case "/repos/o/r/issues/3", "/repos/o/r/pulls/3":
			_, _ = w.Write([]byte(pr(3, "closed")))
		case "/repos/o/r/issues/4", "/repos/o/r/pulls/4":
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	var items []worklist.WorkItem
	for n := 1; n <= 5; n++ {
		it := prItem(n)
		it.GitHub.Title = "Stale"
		it.GitHub.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		items = append(items, it)
	}
	mem := &memSink{items: items}
	sink := &batchSink{threadless: threadless{mem}}
	ranker := &itemIDRanker{}

	err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client(),
		Ranker: ranker, Items: []string{"github:o/r#1", "github:o/r#2", "github:o/r#3", "github:o/r#4"}}, fakeVendor{token: "tok"}, sink)
	if err == nil || !strings.Contains(err.Error(), "github:o/r#4") {
		t.Fatalf("err = %v, want the failed read of #4 reported", err)
	}
	// One write-back for the three items read, the retirement first (each write-back
	// is a store update that reads the owner's whole worklist).
	if len(sink.batches) == 0 || !slices.Equal(sink.batches[0], []string{"github:o/r#3", "github:o/r#1", "github:o/r#2"}) {
		t.Fatalf("write-backs %q; want #3, #1 and #2 in the first, #3 first", sink.batches)
	}
	for _, n := range []int{1, 2} {
		got := itemByID(t, mem.items, fmt.Sprintf("github:o/r#%d", n))
		if got.GitHub.Title != fmt.Sprintf("Fresh %d", n) || !got.Meta.CompletedAt.IsZero() {
			t.Fatalf("#%d not refreshed: title %q completed %v", n, got.GitHub.Title, got.Meta.CompletedAt)
		}
	}
	if got := itemByID(t, mem.items, "github:o/r#3"); got.Meta.CompletedAt.IsZero() {
		t.Fatal("#3 was merged: it must be retired")
	}
	for _, n := range []int{4, 5} {
		if got := itemByID(t, mem.items, fmt.Sprintf("github:o/r#%d", n)); got.GitHub.Title != "Stale" {
			t.Fatalf("#%d changed: %+v", n, got.GitHub)
		}
	}
	slices.Sort(ranker.ids)
	if !slices.Equal(ranker.ids, []string{"github:o/r#1", "github:o/r#2"}) {
		t.Fatalf("ranked %v; want the open refreshed items alone", ranker.ids)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.Contains(p, "/search/") || strings.Contains(p, "/5") {
			t.Fatalf("an item refresh read %s", p)
		}
	}
}

// batchSink records the items of each write-back, and fails any write-back naming
// fail with failErr (writing nothing of it).
type batchSink struct {
	threadless
	batches [][]string
	fail    string
	failErr error
}

func (b *batchSink) Ingest(ctx context.Context, items []worklist.WorkItem) error {
	var ids []string
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	b.batches = append(b.batches, ids)
	if b.fail != "" && slices.Contains(ids, b.fail) {
		return b.failErr
	}
	return b.threadless.Ingest(ctx, items)
}

// freshPRs serves two open pull requests, #1 and #2, each titled "Fresh".
func freshPRs(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case "/repos/o/r/issues/1", "/repos/o/r/pulls/1", "/repos/o/r/issues/2", "/repos/o/r/pulls/2":
			n := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"), "/repos/o/r/pulls/")
			fmt.Fprintf(w, `{"number":%s,"title":"Fresh","html_url":"https://github.com/o/r/pull/%s","state":"open",
				"updated_at":"2026-02-01T00:00:00Z","pull_request":{"url":"x"},"draft":false,
				"head":{"ref":"b","sha":"sha"},"base":{"repo":{"full_name":"o/r"}}}`, n, n)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A write-back the agent plane certainly refused (a 4xx: nothing stored) is sent
// again an item at a time: the item whose write is refused is reported, left as
// stored and neither enriched nor ranked, and the others land and go on. One whose
// outcome is unknown (a lost answer, a 5xx) may have landed, so it is never sent
// again (a resend could put back fields older than a write since): its items are
// reported and go no further.
func TestRunIngestItemsFailedWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		sends     int      // write-backs naming #2
		fresh     []string // written
		wantRanks []string
	}{
		"refused": {&PlaneStatusError{What: "ingest", Status: http.StatusRequestEntityTooLarge}, 2, []string{"github:o/r#1"}, []string{"github:o/r#1"}},
		"unknown": {&PlaneStatusError{What: "ingest", Status: http.StatusBadGateway}, 1, nil, nil},
		"lost":    {errors.New("connection reset"), 1, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			srv := freshPRs(t)
			var items []worklist.WorkItem
			for n := 1; n <= 2; n++ {
				it := prItem(n)
				it.GitHub.Title = "Stale"
				items = append(items, it)
			}
			mem := &memSink{items: items}
			sink := &batchSink{threadless: threadless{mem}, fail: "github:o/r#2", failErr: tc.err}
			ranker := &itemIDRanker{}
			err := Run(context.Background(), Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client(),
				Ranker: ranker, Items: []string{"github:o/r#1", "github:o/r#2"}}, fakeVendor{token: "tok"}, sink)
			if err == nil || !strings.Contains(err.Error(), "github:o/r#2") {
				t.Fatalf("err = %v, want the failed write of #2 reported", err)
			}
			sends := 0
			for _, b := range sink.batches {
				if slices.Contains(b, "github:o/r#2") {
					sends++
				}
			}
			if sends != tc.sends {
				t.Fatalf("write-backs %q: #2 sent %d times, want %d", sink.batches, sends, tc.sends)
			}
			for _, id := range []string{"github:o/r#1", "github:o/r#2"} {
				want := "Stale"
				if slices.Contains(tc.fresh, id) {
					want = "Fresh"
				}
				if got := itemByID(t, mem.items, id); got.GitHub.Title != want {
					t.Fatalf("%s title %q, want %q", id, got.GitHub.Title, want)
				}
			}
			if !slices.Equal(ranker.ids, tc.wantRanks) {
				t.Fatalf("ranked %v; want %v", ranker.ids, tc.wantRanks)
			}
		})
	}
}

// The reads stop itemFetchReserve before the run's deadline: an item already read is
// written back under the run's context even when a later read runs out the time.
func TestRunIngestItemsWritesWhatWasReadBeforeTheDeadline(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case "/repos/o/r/issues/1", "/repos/o/r/pulls/1":
			_, _ = w.Write([]byte(`{"number":1,"title":"Merged","html_url":"https://github.com/o/r/pull/1","state":"closed",
				"updated_at":"2026-02-01T00:00:00Z","merged_at":"2026-02-01T00:00:00Z","pull_request":{"url":"x"},"draft":false,
				"head":{"ref":"b","sha":"sha"},"base":{"repo":{"full_name":"o/r"}}}`))
		case "/repos/o/r/issues/2", "/repos/o/r/pulls/2":
			<-r.Context().Done() // GitHub never answers within the run
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	mem := &memSink{items: []worklist.WorkItem{prItem(1), prItem(2)}}
	ctx, cancel := context.WithTimeout(context.Background(), itemFetchReserve+500*time.Millisecond)
	defer cancel()
	err := Run(ctx, Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client(),
		Items: []string{"github:o/r#1", "github:o/r#2"}}, fakeVendor{token: "tok"}, ctxSink{threadless{mem}})
	if err == nil || !strings.Contains(err.Error(), "github:o/r#2") {
		t.Fatalf("err = %v, want the unfinished read of #2 reported", err)
	}
	if got := itemByID(t, mem.items, "github:o/r#1"); got.Meta.CompletedAt.IsZero() || !got.GitHub.Merged {
		t.Fatalf("#1, read merged, must be retired: %+v", got.Meta)
	}
}

// ctxSink fails a write-back whose context is done, as the agent plane's HTTP client
// does.
type ctxSink struct{ threadless }

func (c ctxSink) Ingest(ctx context.Context, items []worklist.WorkItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.threadless.Ingest(ctx, items)
}

// oldTier is a web tier from before Selection.IDs: it ignores them.
type oldTier struct{ threadless }

func (o oldTier) Select(ctx context.Context, sel worklist.Selection) ([]worklist.WorkItem, string, error) {
	sel.IDs = nil
	return o.threadless.Select(ctx, sel)
}

// A web tier that ignores the selection's IDs ranks the whole worklist, where a named
// item can fall past the cutoff: an answer naming another item makes the ranking read
// rank the named items here instead.
func TestReadScopedRanksHereForAnOlderWebTier(t *testing.T) {
	named, other := prItem(1), prItem(2)
	other.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonAssignee}
	now := time.Now()
	if worklist.BaselineScore(other, now).Rank <= worklist.BaselineScore(named, now).Rank {
		t.Fatal("fixture: the unnamed item must score higher")
	}
	sink := oldTier{threadless{&memSink{items: []worklist.WorkItem{named, other}}}}
	got, err := readScoped(context.Background(), Params{}, sink, worklist.Selection{Open: true, Top: 200}, []string{named.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != named.ID {
		t.Fatalf("read %d items, want %s alone", len(got), named.ID)
	}
}

// threadless is a sink whose one-item read (and its thread window) fails: an item
// refresh reads its items through selections naming them.
type threadless struct{ *memSink }

func (threadless) Item(context.Context, string, string) (worklist.WorkItem, bool, error) {
	return worklist.WorkItem{}, false, errors.New("an item refresh read a thread window")
}

// A scoped ranking read orders the items by baseline score even when all of them
// fit under its limit: ranking stops starting model calls near its deadline, so the
// item that matters most goes first.
func TestReadScopedRanksByBaseline(t *testing.T) {
	low, high := prItem(1), prItem(2)
	high.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested, worklist.ReasonAssignee}
	now := time.Now()
	if worklist.BaselineScore(high, now).Rank <= worklist.BaselineScore(low, now).Rank {
		t.Fatal("fixture: the second item must score higher")
	}
	sink := threadless{&memSink{items: []worklist.WorkItem{low, high, prItem(3)}}}
	got, err := readScoped(context.Background(), Params{}, sink, worklist.Selection{Open: true, Top: 200}, []string{low.ID, high.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != high.ID || got[1].ID != low.ID {
		t.Fatalf("read %+v, want the higher-scored item first and nothing unnamed", got)
	}
}

// Equal baseline scores keep the store's first-insertion order, as a full refresh's
// ranking does (worklist.Select), not the ID order a paged read returns: which item
// gets a model call at the limit must not depend on how the read was made.
func TestReadScopedBreaksTiesByInsertion(t *testing.T) {
	first, second := prItem(2), prItem(1) // stored #2 then #1; #1 sorts first by ID
	sink := threadless{&memSink{items: []worklist.WorkItem{first, second}}}
	got, err := readScoped(context.Background(), Params{}, sink, worklist.Selection{Open: true, Top: 1}, []string{second.ID, first.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != first.ID {
		var ids []string
		for _, it := range got {
			ids = append(ids, it.ID)
		}
		t.Fatalf("read %q, want %s, stored first", ids, first.ID)
	}
}

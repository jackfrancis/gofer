package agent

import (
	"context"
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

// addedServer answers a refresh whose searches return only #7, and reads each added
// item directly: issues maps a number to its JSON (state and fields), or to a status
// code to answer with instead. reads counts the direct reads per number.
func addedServer(t *testing.T, incomplete bool, issues map[int]any, reads map[int]int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case r.URL.Path == "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "review-requested:@me") {
				_, _ = w.Write([]byte(`{"items":[]}`))
				return
			}
			fmt.Fprintf(w, `{"incomplete_results":%v,"items":[{"number":7,"title":"T","html_url":"u","state":"open","repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"},"updated_at":"2026-11-30T10:00:00Z"}]}`, incomplete)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.Count(r.URL.Path, "/") == 5:
			var n int
			fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"), "%d", &n)
			mu.Lock()
			reads[n]++
			mu.Unlock()
			switch v := issues[n].(type) {
			case int:
				w.WriteHeader(v)
			case string:
				_, _ = w.Write([]byte(v))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
}

func addedPR(n int, at time.Time) worklist.WorkItem {
	it := prItem(n)
	it.AddedAt = at
	it.Signals.Reasons = []worklist.Reason{worklist.ReasonAdded}
	it.GitHub.IssueID = issueID(n) // recorded by Add Work
	return it
}

// addedBeforeClose is an add made before the update time issueJSON reports, as Add
// Work's must be for a close it reads to retire the item.
var addedBeforeClose = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// issueID is the GitHub issue ID the fixtures give number n.
func issueID(n int) int64 { return int64(1000 + n) }

func issueJSON(n int, state, extra string) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Added %d","html_url":"https://github.com/o/r/pull/%d","state":%q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"someone"},"pull_request":{"url":"x"%s},"updated_at":"2026-11-30T10:00:00Z"}`, issueID(n), n, n, n, state, extra)
}

// An added item the searches do not return is read directly: an open one stays on
// the radar with GitHub's fields and the "added" reason, a closed or gone one is
// retired, and one whose read fails otherwise is left as stored. A non-added item
// absent from the complete fetch is retired as before.
func TestRunIngestReadsAddedItems(t *testing.T) {
	added := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reads := map[int]int{}
	srv := addedServer(t, false, map[int]any{
		20: issueJSON(20, "open", ""),
		21: issueJSON(21, "closed", `,"merged_at":"2026-11-30T10:00:00Z"`),
		22: http.StatusNotFound,
		23: http.StatusInternalServerError,
	}, reads)
	defer srv.Close()
	thread := worklist.Message{Role: worklist.RoleUser, Content: "keep me"}
	open := addedPR(20, added)
	open.Thread = []worklist.Message{thread}
	sink := &memSink{items: []worklist.WorkItem{prItem(7), open, addedPR(21, added), addedPR(22, added), addedPR(23, added), prItem(24)}}

	if err := Run(context.Background(),
		Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, sink.items, "github:o/r#20")
	if !got.Meta.CompletedAt.IsZero() || got.GitHub.Title != "Added 20" || !got.AddedAt.Equal(added) || len(got.Thread) != 1 {
		t.Errorf("open added item: completed %v, title %q, added %v, thread %d", got.Meta.CompletedAt, got.GitHub.Title, got.AddedAt, len(got.Thread))
	}
	if !slices.Contains(got.Signals.Reasons, worklist.ReasonAdded) {
		t.Errorf("open added item lost its reason: %v", got.Signals.Reasons)
	}
	if got := itemByID(t, sink.items, "github:o/r#21"); got.Meta.CompletedAt.IsZero() || !got.GitHub.Merged || got.GitHub.State != "closed" {
		t.Errorf("a merged added item must be retired with its state: %+v %+v", got.Meta, got.GitHub)
	}
	if got := itemByID(t, sink.items, "github:o/r#22"); got.Meta.CompletedAt.IsZero() {
		t.Error("an added item GitHub no longer shows must be retired")
	}
	if got := itemByID(t, sink.items, "github:o/r#23"); !got.Meta.CompletedAt.IsZero() {
		t.Error("an added item whose read failed must be left as stored")
	}
	if got := itemByID(t, sink.items, "github:o/r#24"); got.Meta.CompletedAt.IsZero() {
		t.Error("an item that is not added must still be retired when it leaves a complete fetch")
	}
	if reads[7] != 0 {
		t.Errorf("an item the searches returned must not be read again directly (%d reads)", reads[7])
	}

	// Once retired, an added item is not read again.
	clear(reads)
	if err := Run(context.Background(),
		Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if reads[21] != 0 || reads[22] != 0 || reads[20] != 1 {
		t.Errorf("direct reads on the second refresh: %v", reads)
	}
}

// A partial fetch still retires an added item GitHub shows closed: that is GitHub's
// own answer, not an absence.
func TestRunIngestPartialFetchRetiresClosedAddedItem(t *testing.T) {
	srv := addedServer(t, true, map[int]any{21: issueJSON(21, "closed", "")}, map[int]int{})
	defer srv.Close()
	// Added before GitHub's close (issueJSON's updated_at): a close dated before the
	// add would contradict what Add Work read, and leave the item as stored.
	sink := &memSink{items: []worklist.WorkItem{prItem(7), addedPR(21, addedBeforeClose), prItem(24)}}
	if err := Run(context.Background(),
		Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, sink.items, "github:o/r#21"); got.Meta.CompletedAt.IsZero() {
		t.Error("a closed added item was not retired by a partial fetch")
	}
	if got := itemByID(t, sink.items, "github:o/r#24"); !got.Meta.CompletedAt.IsZero() {
		t.Error("a partial fetch retired an item by absence")
	}
}

// Another contributor's draft the owner added stays on the radar: the draft rule
// is for what the searches find, not for what the owner asked for by name.
func TestRunIngestKeepsAddedDraft(t *testing.T) {
	srv := addedServer(t, false, map[int]any{20: strings.Replace(issueJSON(20, "open", ""), `"state":"open"`, `"state":"open","draft":true`, 1)}, map[int]int{})
	defer srv.Close()
	sink := &memSink{items: []worklist.WorkItem{prItem(7), addedPR(20, time.Now())}}
	if err := Run(context.Background(),
		Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, sink.items, "github:o/r#20")
	if !got.Meta.CompletedAt.IsZero() || !got.GitHub.Draft {
		t.Errorf("added draft: completed %v, draft %v", got.Meta.CompletedAt, got.GitHub.Draft)
	}
}

// retireDrafts leaves an added item alone even when a search saw it as another
// contributor's draft; readAdded reads it.
func TestRetireDraftsSkipsAddedItems(t *testing.T) {
	d := prItem(20)
	d.GitHub.Draft = true
	stored := addedPR(20, time.Now())
	if out := retireDrafts(map[string]worklist.WorkItem{d.ID: d}, []worklist.WorkItem{stored}, time.Now()); len(out) != 0 {
		t.Errorf("retireDrafts touched an added item: %+v", out)
	}
}

// A refresh that read the stored items before the owner added one cannot retire
// it for being absent from the searches: the write lands after the add and is
// dropped, so the item stays on the radar and the next refresh reads it.
func TestRunIngestInFlightCannotRetireNewAdd(t *testing.T) {
	reads := map[int]int{}
	srv := addedServer(t, false, map[int]any{20: issueJSON(20, "open", "")}, reads)
	defer srv.Close()
	sink := &memSink{items: []worklist.WorkItem{prItem(7), prItem(20)}}
	sink.beforeIngest = func() {
		out, got := worklist.AddItem(sink.items, prItem(20), time.Now().UTC())
		if got != worklist.AddKept {
			t.Fatalf("setup: %v", got)
		}
		sink.put(out)
	}
	params := Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}
	if err := Run(context.Background(), params, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, sink.items, "github:o/r#20"); !got.OnRadar() || !got.IsAdded() {
		t.Fatalf("the in-flight refresh retired the new add: completed %v, added %v", got.Meta.CompletedAt, got.AddedAt)
	}
	if err := Run(context.Background(), params, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, sink.items, "github:o/r#20"); !got.OnRadar() || reads[20] != 1 {
		t.Errorf("next refresh: on radar %v, direct reads %d", got.OnRadar(), reads[20])
	}
}

// An added item a complete review-requested search returned as another
// contributor's draft keeps that request: the search observation is used as the
// hit, since a direct read cannot show a review request.
func TestRunIngestAddedDraftKeepsReviewRequest(t *testing.T) {
	draft := `{"number":7,"title":"D","html_url":"u","repository_url":"https://api.github.com/repos/o/r","user":{"login":"someone"},"draft":true,"state":"open","pull_request":{"url":"x"}}`
	reads := 0
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "review-requested:@me") {
				fmt.Fprintf(w, `{"items":[%s],"total_count":1}`, draft)
			} else {
				fmt.Fprint(w, `{"items":[],"total_count":0}`)
			}
		case "/repos/o/r/issues/7":
			reads++
			fmt.Fprint(w, draft)
		default:
			fmt.Fprint(w, "[]")
		}
	}))
	defer srv.Close()
	item := addedPR(7, time.Now())
	item.Signals.Reasons = append(item.Signals.Reasons, worklist.ReasonReviewRequested)
	sink := &memSink{items: []worklist.WorkItem{item}}
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, sink.items, item.ID)
	if !got.OnRadar() || !got.GitHub.Draft || !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) || !slices.Contains(got.Signals.Reasons, worklist.ReasonAdded) {
		t.Errorf("added draft: on radar %v, draft %v, reasons %v", got.OnRadar(), got.GitHub.Draft, got.Signals.Reasons)
	}
	if reads != 0 {
		t.Errorf("an added draft the searches saw was read again directly (%d)", reads)
	}
}

// At the limit, an added item a direct read finds closed frees its slot for an added
// item a search finds reopened in the same refresh, even when the write-back spans
// several chunks: retirements are written first.
func TestRunIngestClosureFreesSlotAcrossChunks(t *testing.T) {
	issues := map[int]any{100: issueJSON(100, "closed", "")}
	stored := []worklist.WorkItem{}
	for n := 100; n < 100+worklist.MaxAddedItems; n++ {
		if n != 100 {
			issues[n] = issueJSON(n, "open", "")
		}
		stored = append(stored, addedPR(n, addedBeforeClose))
	}
	reopened := addedPR(7, addedBeforeClose)
	reopened.GitHub.State = "closed"
	reopened.Meta.CompletedAt = time.Now()
	stored = append(stored, reopened)
	srv := addedServer(t, false, issues, map[int]int{})
	defer srv.Close()
	sink := &memSink{items: stored}
	if err := Run(context.Background(),
		Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	if got := itemByID(t, sink.items, "github:o/r#100"); got.Meta.CompletedAt.IsZero() {
		t.Fatal("setup: the closed added item was not retired")
	}
	if got := itemByID(t, sink.items, reopened.ID); !got.OnRadar() || !got.IsAdded() {
		t.Errorf("reopened added item: on radar %v, added %v", got.OnRadar(), got.IsAdded())
	}
}

// An added pull request gofer retired that a search now returns as another
// contributor's open draft is back on the radar: the observation is a hit of it.
func TestRunIngestSearchReopensRetiredAddedDraft(t *testing.T) {
	draft := `{"number":7,"title":"D","html_url":"u","repository_url":"https://api.github.com/repos/o/r","user":{"login":"someone"},"draft":true,"state":"open","updated_at":"2026-12-01T04:00:00Z","pull_request":{"url":"x"}}`
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/search/issues":
			if strings.Contains(r.URL.Query().Get("q"), "review-requested:@me") {
				fmt.Fprintf(w, `{"items":[%s],"total_count":1}`, draft)
			} else {
				fmt.Fprint(w, `{"items":[],"total_count":0}`)
			}
		case "/repos/o/r/issues/7":
			fmt.Fprint(w, draft)
		default:
			fmt.Fprint(w, "[]")
		}
	}))
	defer srv.Close()
	item := addedPR(7, time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC))
	item.GitHub.Draft = true
	item.GitHub.State = "closed"
	item.GitHub.UpdatedAt = time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	item.Meta.CompletedAt = item.GitHub.UpdatedAt
	sink := &memSink{items: []worklist.WorkItem{item}}
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
		t.Fatal(err)
	}
	got := itemByID(t, sink.items, item.ID)
	if !got.OnRadar() || !got.IsAdded() || !got.GitHub.Draft || !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) {
		t.Errorf("reopened added draft: on radar %v, added %v, state %q, reasons %v", got.OnRadar(), got.IsAdded(), got.GitHub.State, got.Signals.Reasons)
	}
}

// stateReader answers every direct read with an open-looking item in the given state.
type stateReader string

func (s stateReader) Item(_ context.Context, _, repo string, number int, _ string) (worklist.WorkItem, error) {
	it := prItem(number)
	it.GitHub.State = string(s)
	return it, nil
}

// A direct read retires an added item only on an explicit "closed": any other state
// leaves it as stored.
func TestReadAddedNeedsExplicitState(t *testing.T) {
	now := time.Now()
	for state, want := range map[string][3]int{"open": {1, 0, 0}, "closed": {0, 1, 0}, "": {0, 0, 1}, "locked": {0, 0, 1}} {
		got := readAdded(context.Background(), stateReader(state), "tok", "me", nil, nil, []worklist.WorkItem{addedPR(21, now)}, now)
		if have := [3]int{len(got.open), len(got.retired), got.unread}; have != want {
			t.Errorf("state %q: open/retired/unread %v, want %v", state, have, want)
		}
	}
}

// funcReader answers a direct read with what read returns.
type funcReader func(repo string, number int) worklist.WorkItem

func (f funcReader) Item(_ context.Context, _, repo string, number int, _ string) (worklist.WorkItem, error) {
	return f(repo, number), nil
}

// A closed added item retires with the body references its read parsed, but only
// when the answer is the same GitHub issue: a replacement at a reused path gives the
// stored item nothing, its references included.
func TestReadAddedClosedBodyRefs(t *testing.T) {
	now := time.Now()
	stored := addedPR(21, now)
	stored.GitHub.IssueID = 100
	stored.GitHub.BodyRefs = &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}}}
	read := func(id int64) funcReader {
		return func(repo string, number int) worklist.WorkItem {
			it := prItem(number)
			it.GitHub.IssueID, it.GitHub.State, it.GitHub.Title = id, "closed", "Replacement"
			it.GitHub.BodyRefs = &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 3}}}
			return it
		}
	}
	got := readAdded(context.Background(), read(100), "tok", "me", nil, nil, []worklist.WorkItem{stored}, now)
	if len(got.retired) != 1 || got.retired[0].GitHub.BodyRefs == nil || got.retired[0].GitHub.BodyRefs.Refs[0].Number != 3 {
		t.Fatalf("same issue: retired = %+v, want it with the read's body references", got.retired)
	}
	got = readAdded(context.Background(), read(200), "tok", "me", nil, nil, []worklist.WorkItem{stored}, now)
	if len(got.retired) != 1 {
		t.Fatalf("replacement: retired = %+v, want the stored item retired", got.retired)
	}
	if r := got.retired[0]; r.GitHub.BodyRefs != nil || r.GitHub.Title == "Replacement" || r.GitHub.IssueID != 100 {
		t.Fatalf("replacement: retired = %+v, want nothing of the replacement on it", r.GitHub)
	}
	// A row stored with no identity (before Add Work recorded one): no answer can be
	// shown to be the same issue, so none is copied onto it.
	legacy := stored
	legacy.GitHub.IssueID, legacy.Signals.OpenedAt = 0, time.Time{}
	got = readAdded(context.Background(), read(100), "tok", "me", nil, nil, []worklist.WorkItem{legacy}, now)
	if len(got.retired) != 1 || got.retired[0].GitHub.Title == "Replacement" || got.retired[0].GitHub.BodyRefs != nil {
		t.Fatalf("no identity: retired = %+v, want it retired with nothing copied", got.retired)
	}
}

// An existing pull request found to be another contributor's draft retires with the
// body references that draft result parsed, an empty list included.
func TestRetireDraftsKeepsReadBodyRefs(t *testing.T) {
	now := time.Now().UTC()
	stored := worklist.WorkItem{ID: "github:o/r#5", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 5, State: "open", UpdatedAt: now.Add(-time.Hour),
			BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}}}}}
	for _, refs := range [][]worklist.RefKey{{{Repo: "o/r", Number: 3}}, {}} {
		d := stored
		d.GitHub.Draft, d.GitHub.UpdatedAt = true, now
		d.GitHub.BodyRefs = &worklist.RefList{Refs: refs}
		out := retireDrafts(map[string]worklist.WorkItem{d.ID: d}, []worklist.WorkItem{stored}, now)
		if len(out) != 1 || out[0].Meta.CompletedAt.IsZero() || out[0].GitHub.BodyRefs == nil || !slices.Equal(out[0].GitHub.BodyRefs.Refs, refs) {
			t.Fatalf("draft naming %v: out = %+v, want it retired with those body references", refs, out)
		}
	}
}

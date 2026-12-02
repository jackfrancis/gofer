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
			fmt.Fprintf(w, `{"incomplete_results":%v,"items":[{"number":7,"title":"T","html_url":"u","state":"open","repository_url":"https://api.github.com/repos/o/r","pull_request":{"url":"x"}}]}`, incomplete)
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
	return it
}

func issueJSON(n int, state, extra string) string {
	return fmt.Sprintf(`{"number":%d,"title":"Added %d","html_url":"https://github.com/o/r/pull/%d","state":%q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"someone"},"pull_request":{"url":"x"%s},"updated_at":"2026-11-30T10:00:00Z"}`, n, n, n, state, extra)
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
	sink := &memSink{items: []worklist.WorkItem{prItem(7), addedPR(21, time.Now()), prItem(24)}}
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

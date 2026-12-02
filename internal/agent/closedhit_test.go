package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

var closedHitAt = time.Date(2026, 12, 2, 17, 5, 11, 0, time.UTC)

// closedHitServer answers the radar queries with #70, which the index still matches
// as open but whose payload says closed at closedHitAt (merged, when merged), and an
// open #80. The issue search is partial, and with it the whole fetch, so nothing is
// retired by absence.
func closedHitServer(t *testing.T, merged bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case r.URL.Path == "/search/issues":
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "is:issue"):
				_, _ = w.Write([]byte(`{"incomplete_results":true,"items":[]}`))
			case strings.Contains(q, "involves:@me"):
				mergedAt := "null"
				if merged {
					mergedAt = fmt.Sprintf("%q", closedHitAt.Format(time.RFC3339))
				}
				fmt.Fprintf(w, `{"total_count":2,"items":[
					{"number":70,"title":"T","html_url":"u","state":"closed","updated_at":%[1]q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"me"},"pull_request":{"url":"x","merged_at":%[2]s}},
					{"number":80,"title":"T","html_url":"u","state":"open","updated_at":%[1]q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"me"},"pull_request":{"url":"x"}}]}`,
					closedHitAt.Format(time.RFC3339), mergedAt)
			default:
				_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
			}
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
}

// A search hit whose payload says closed is retired, even by a partial refresh: it
// is positive evidence, as a confirmed close is. That holds over a stored copy that
// is open, and over one an earlier refresh stored from the same closed hit as open
// work (the same state at the same time, not retired). A pull request closed without
// merging, which GitHub's stored copy shows updated strictly later (reopened since),
// is left as stored (a merged one cannot reopen), and a closed hit with no stored row
// is stored retired, never on the radar.
func TestRunIngestRetiresClosedSearchHit(t *testing.T) {
	thread := worklist.Message{Role: worklist.RoleUser, Content: "ready?"}
	sameState := prItem(70, thread)
	sameState.GitHub.State, sameState.GitHub.Merged, sameState.GitHub.UpdatedAt = "closed", true, closedHitAt
	reopened := prItem(70, thread)
	reopened.GitHub.UpdatedAt = closedHitAt.Add(time.Hour)
	open := prItem(70, thread)
	open.GitHub.UpdatedAt = closedHitAt.Add(-time.Hour)

	cases := []struct {
		name    string
		stored  []worklist.WorkItem
		merged  bool
		retired bool
	}{
		{"stored open", []worklist.WorkItem{open, prItem(80)}, true, true},
		{"stored as open work from the closed hit", []worklist.WorkItem{sameState, prItem(80)}, true, true},
		{"closed unmerged, reopened since", []worklist.WorkItem{reopened, prItem(80)}, false, false},
		{"merged, a later open copy stored", []worklist.WorkItem{reopened, prItem(80)}, true, true},
		{"no stored row", []worklist.WorkItem{prItem(80)}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := closedHitServer(t, tc.merged)
			defer srv.Close()
			sink := &memSink{items: tc.stored}
			if err := Run(context.Background(),
				Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
				fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := itemByID(t, sink.items, "github:o/r#70")
			if retired := !got.Meta.CompletedAt.IsZero(); retired != tc.retired {
				t.Fatalf("retired=%v, want %v", retired, tc.retired)
			}
			if tc.retired && (got.GitHub.Merged != tc.merged || got.GitHub.State != "closed") {
				t.Errorf("retired with merged=%v state=%q, want the closed state the hit showed (merged=%v)", got.GitHub.Merged, got.GitHub.State, tc.merged)
			}
			if len(tc.stored) > 1 && len(got.Thread) != 1 {
				t.Errorf("thread has %d turns, want it kept", len(got.Thread))
			}
			if o := itemByID(t, sink.items, "github:o/r#80"); !o.Meta.CompletedAt.IsZero() {
				t.Error("the open #80 was retired")
			}
		})
	}
}

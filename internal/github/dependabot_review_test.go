package github

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

const depNone = `{"total_count":0,"items":[]}`

func depPage(hits ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"items":[%s]}`, len(hits), strings.Join(hits, ","))
}

// depFetch runs a fetch against get, with the viewer "me" and o/r public.
func depFetch(t *testing.T, get func(*http.Request) string) Fetch {
	t.Helper()
	c := NewClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.URL.Path == "/user":
			body = `{"login":"me"}`
		case r.URL.Path == "/repos/o/r":
			body = `{"id":42,"full_name":"o/r","private":false}`
		default:
			body = get(r)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}, "")
	f, err := c.FetchWorklistDetail(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The path reads that settle contested paths are bounded across the fetch, not per
// pass: the project the last unread path would show is never found, and the fetch
// that could not settle it is incomplete, so no update is retired by its absence.
func TestFetchWorklistPathReadsSharedAcrossPasses(t *testing.T) {
	hit := func(n, offset int) string {
		return fmt.Sprintf(`{"id":%d,"number":%d,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"someone"},"pull_request":{"url":"x"}}`, n+offset, n)
	}
	var involves, review []string
	for i := 1; i <= maxPathReads+1; i++ {
		involves = append(involves, hit(i, 100))
		review = append(review, hit(i, 200))
	}
	reads, bots := 0, 0
	f := depFetch(t, func(r *http.Request) string {
		q := r.URL.Query().Get("q")
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/"):
			reads++
			var n int
			fmt.Sscanf(r.URL.Path, "/repos/o/r/issues/%d", &n)
			h := hit(n, 100)
			if n <= maxPathReads {
				h = strings.ReplaceAll(strings.ReplaceAll(h, `"open"`, `"closed"`), "09:00:00", "09:01:00")
			}
			return h
		case strings.Contains(q, "is:pr is:open involves:"):
			return depPage(involves...)
		case strings.Contains(q, "review-requested:"):
			return depPage(review...)
		case strings.Contains(q, "author:app/dependabot"):
			bots++
			return depPage(hit(50, 300))
		}
		return depNone
	})
	if reads > maxPathReads || f.Complete && len(f.Items) > 0 && bots == 0 {
		t.Errorf("did %d direct reads (limit %d), %d bot searches, %d closed, %d open, complete=%t", reads, maxPathReads, bots, len(f.Closed), len(f.Items), f.Complete)
	}
}

// Which project an update belongs to is ingest's to judge (agent.dropProjectless,
// after its tie reads): the fetch reports every update, closed or open, naming those
// only the Dependabot search returned and the projects it searched, even when a
// newer Dependabot copy shows the project's only qualifying item closed.
func TestFetchWorklistReportsUpdatesForIngestToJudge(t *testing.T) {
	const bot1 = `{"id":11,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"body":"cc @me"}`
	const bot2 = `{"id":22,"number":2,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"}}`
	closed := strings.ReplaceAll(strings.ReplaceAll(bot1, `"open"`, `"closed"`), "09:00:00", "09:01:00")
	f := depFetch(t, func(r *http.Request) string {
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "is:pr is:open involves:"):
			return depPage(bot1)
		case strings.Contains(q, "author:app/dependabot"):
			return depPage(closed, bot2)
		}
		return depNone
	})
	var got []string
	for _, it := range f.Items {
		got = append(got, it.ID)
	}
	slices.Sort(got)
	if want := []string{"github:o/r#1", "github:o/r#2"}; !slices.Equal(got, want) {
		t.Fatalf("items %v, want %v", got, want)
	}
	if !f.DependabotOnly["github:o/r#2"] || f.DependabotOnly["github:o/r#1"] || len(f.DependabotOnly) != 1 {
		t.Errorf("DependabotOnly %v, want only #2", f.DependabotOnly)
	}
	if !f.DependabotSearched["o/r"] || len(f.DependabotSearched) != 1 {
		t.Errorf("DependabotSearched %v, want o/r", f.DependabotSearched)
	}
}

// Only the involves: pull request search says whether a pull request still
// involves the user: a partial issue search leaves that whole.
func TestFetchWorklistInvolvesCompleteIsThePullRequestSearch(t *testing.T) {
	for _, tc := range []struct {
		issues, pulls string
		want          bool
	}{
		{`{"total_count":0,"incomplete_results":true,"items":[]}`, depNone, true},
		{depNone, `{"total_count":0,"incomplete_results":true,"items":[]}`, false},
	} {
		f := depFetch(t, func(r *http.Request) string {
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "is:issue is:open involves:"):
				return tc.issues
			case strings.Contains(q, "is:pr is:open involves:"):
				return tc.pulls
			}
			return depNone
		})
		if f.InvolvesComplete != tc.want {
			t.Errorf("issues %s, pulls %s: InvolvesComplete %v, want %v", tc.issues, tc.pulls, f.InvolvesComplete, tc.want)
		}
	}
}

// What the payload proves comes from the copy that won: an older copy's assignment
// does not outlive a newer Dependabot copy without it.
func TestFetchWorklistNewerCopyDropsAssignment(t *testing.T) {
	const bot = `{"id":11,"number":1,"repository_url":"https://api.github.com/repos/o/r","state":"open","updated_at":"2026-12-01T09:00:00Z","user":{"login":"dependabot[bot]"},"pull_request":{"url":"x"},"assignees":[{"login":"me"}]}`
	unassigned := strings.ReplaceAll(strings.ReplaceAll(bot, `[{"login":"me"}]`, `[]`), "09:00:00", "09:01:00")
	f := depFetch(t, func(r *http.Request) string {
		q := r.URL.Query().Get("q")
		switch {
		case strings.Contains(q, "is:pr is:open involves:"):
			return depPage(bot)
		case strings.Contains(q, "author:app/dependabot"):
			return depPage(unassigned)
		}
		return depNone
	})
	if len(f.Items) != 1 {
		t.Fatal(len(f.Items))
	}
	it := f.Items[0]
	if slices.Contains(it.Signals.Reasons, worklist.ReasonAssignee) {
		t.Errorf("retained stale assignment at %s: %v", it.GitHub.UpdatedAt, it.Signals.Reasons)
	}
}

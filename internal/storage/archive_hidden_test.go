package storage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/webui"
	"github.com/jackfrancis/gofer/internal/worklist"
)

type hiddenArchiveSession struct{}

func (hiddenArchiveSession) CurrentUser(*http.Request) *session.User {
	return &session.User{ID: "owner", Provider: "github", Login: "me"}
}

type hiddenArchiveFinder struct{ issue ghcomment.Issue }

func (f hiddenArchiveFinder) FindWork(context.Context, string, string, int) (ghcomment.Issue, error) {
	return f.issue, nil
}

type hiddenArchivePipeline struct {
	webui.Pipeline
	refresh func() error
}

func (p hiddenArchivePipeline) Refresh(context.Context, string) error { return p.refresh() }

// A and B have both held the path at different times. The user has A's legacy
// archive page open (keyed by type and creation time). Clicking its actual Hide
// control changes that row's owner state, although a later refresh has already moved
// the thread to the ID-keyed archive. The next return must restore the thread from
// the row that holds it, and the hidden flag apart, so no later archiving overwrites
// the only copy. Real handlers and real transactional stores throughout.
// (Reproduced in the PR #82 review.)
func TestHidingALegacyArchiveKeepsTheDiscussion(t *testing.T) {
	for name, store := range worklistImpls(t) {
		t.Run(name, func(t *testing.T) {
			const owner = "owner"
			const key = "github:o/r#7"
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			a := worklist.WorkItem{ID: key, Source: "github", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, State: "open", Title: "A", UpdatedAt: at.Add(time.Hour)}, Signals: worklist.Signals{OpenedAt: at}, Thread: []worklist.Message{{ID: "saved", Role: worklist.RoleUser, Content: "Original A"}}, ThreadReadThrough: "saved"}
			if err := store.Upsert(ctx, owner, a); err != nil {
				t.Fatal(err)
			}
			legacy := worklist.ArchivedID(a)
			b := a
			b.Thread = nil
			b.ThreadReadThrough = ""
			b.GitHub.IssueID = 202
			b.GitHub.Title = "B"
			b.GitHub.AtPath = true
			b.Signals.OpenedAt = at.Add(time.Minute)
			write := func(it worklist.WorkItem) error {
				return store.Update(ctx, owner, func(rows []worklist.WorkItem) ([]worklist.WorkItem, error) {
					return worklist.MergeRunItems(rows, []worklist.WorkItem{it}), nil
				})
			}
			refreshB := func() {
				t.Helper()
				if err := write(b); err != nil {
					t.Fatal(err)
				}
			}
			current := a
			current.Thread = nil
			current.ThreadReadThrough = ""
			current.GitHub.IssueID = 101
			current.GitHub.AtPath = true
			current.GitHub.Relocate = true
			h := webui.New(hiddenArchiveSession{}, store, hiddenArchivePipeline{refresh: func() error { return write(current) }}, nil, false, nil)
			h.UseWorkFinder(hiddenArchiveFinder{ghcomment.Issue{ID: 101, Repo: "o/r", Number: 7, Title: "A", State: "open", PullRequest: true, CreatedAt: at, UpdatedAt: a.GitHub.UpdatedAt}})
			post := func(path string, data url.Values, fn http.HandlerFunc) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(data.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				rec := httptest.NewRecorder()
				fn(rec, req)
				if rec.Code != http.StatusSeeOther {
					t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
				}
			}
			addA := func() { t.Helper(); post("/items/add", url.Values{"ref": {"o/r#7"}}, h.AddWork) }
			refreshB()
			page := httptest.NewRecorder()
			h.Thread(page, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(legacy), nil))
			if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/items/hide"`) || !strings.Contains(page.Body.String(), `name="id" value="`+legacy+`"`) || !strings.Contains(page.Body.String(), "Original A") {
				t.Fatal("fixture: thread and Hide control not available on the original archive page", page.Code)
			}
			addA()
			refreshB()
			post("/items/hide", url.Values{"id": {legacy}, "hidden": {"true"}, "back": {"thread"}}, h.HideItem)
			old, ok, err := store.Get(ctx, owner, legacy)
			if err != nil || !ok || !old.IsHidden() {
				t.Fatal("fixture: hide did not apply", ok, err)
			}
			t.Logf("legacy archive is hidden, turns=%d", len(old.Thread))
			addA()
			refreshB()
			all, err := store.List(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			var rows []string
			for _, it := range all {
				rows = append(rows, fmt.Sprintf("%s(turns=%d)", it.ID, len(it.Thread)))
				for _, m := range it.Thread {
					if m.ID == "saved" && m.Content == "Original A" {
						n++
					}
				}
			}
			if n != 1 {
				t.Errorf("saved discussion exists on %d rows, want 1: %v", n, rows)
			}
		})
	}
}

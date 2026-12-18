package webui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/vault"
	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestParseWorkRef(t *testing.T) {
	for _, tc := range []struct {
		in   string
		repo string
		n    int
	}{
		{"https://github.com/kubernetes/kubernetes/pull/12345", "kubernetes/kubernetes", 12345},
		{"  https://github.com/o/r/issues/7#issuecomment-1  ", "o/r", 7},
		{"https://github.com/o/r/pull/7/files?w=1", "o/r", 7},
		{"http://www.github.com/o/r.go/pull/7", "o/r.go", 7},
		{"github.com/o/r/issues/9", "o/r", 9},
		{"o/r#42", "o/r", 42},
		{"https://github.com/o/r/pulls/3", "o/r", 3},
	} {
		repo, n, ok := parseWorkRef(tc.in)
		if !ok || repo != tc.repo || n != tc.n {
			t.Errorf("%q: %q %d %v, want %q %d", tc.in, repo, n, ok, tc.repo, tc.n)
		}
	}
	for _, in := range []string{
		"", "o/r", "o/r#", "o/r#0", "o/r#07", "o/r#-1", "o/r#x", "#5", "o#5", "../r#5", "o/r/x#5",
		"https://gitlab.com/o/r/issues/1", "https://github.com/o/r", "https://github.com/o/r/commit/abc",
		"https://github.com/o/r/issues/", "https://github.com.evil/o/r/issues/1", "javascript:alert(1)",
		"o/r#99999999999", strings.Repeat("a", 600) + "/r#1",
	} {
		if repo, n, ok := parseWorkRef(in); ok {
			t.Errorf("%q parsed as %q %d", in, repo, n)
		}
	}
}

type fakeFinder struct {
	issue ghcomment.Issue
	err   error
	asked []string
}

func (f *fakeFinder) FindWork(_ context.Context, userID, repo string, number int) (ghcomment.Issue, error) {
	f.asked = append(f.asked, userID+" "+repo)
	return f.issue, f.err
}

func addHandler(store worklist.Store, f WorkFinder, pipe Pipeline, now time.Time) *Handler {
	h := &Handler{sessions: fakeSessions{&session.User{ID: "github:1", Provider: "github", Login: "me"}}, store: store, pipeline: pipe, now: func() time.Time { return now }}
	h.UseWorkFinder(f)
	return h
}

func postAdd(h *Handler, ref string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/add", strings.NewReader(url.Values{"ref": {ref}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.AddWork(rec, req)
	return rec
}

func TestAddWork(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := worklist.NewMemoryStore()
	store.Seed("github:1", worklist.WorkItem{ID: "github:o/r#1", Source: "github", Type: worklist.TypeIssue,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, State: "open"}})
	f := &fakeFinder{issue: ghcomment.Issue{Repo: "Kube/Kube", Number: 5, Title: "Fix", State: "open", PullRequest: true,
		Author: "me", AuthorAvatar: "https://avatars.githubusercontent.com/u/9?v=4", Labels: []ghcomment.IssueLabel{{Name: "bug", Color: "D73A4A"}}}}
	pipe := &recordPipeline{}
	h := addHandler(store, f, pipe, now)

	rec := postAdd(h, "https://github.com/kube/kube/pull/5", "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc.Path != "/" || loc.Query().Get("add") != "new" || loc.Query().Get("ref") != "Kube/Kube#5" {
		t.Errorf("redirect %q", loc)
	}
	if len(f.asked) != 1 || f.asked[0] != "github:1 kube/kube" {
		t.Errorf("asked %v", f.asked)
	}
	if pipe.followUps+pipe.refreshed != 1 {
		t.Errorf("a new item must ask for one refresh; %d follow-ups, %d refreshes", pipe.followUps, pipe.refreshed)
	}
	it, ok, _ := store.Get(context.Background(), "github:1", "github:Kube/Kube#5")
	if !ok {
		t.Fatal("the item was not stored")
	}
	if !it.AddedAt.Equal(now) || !it.Meta.AwaitingRefresh || it.GitHub.URL != "https://github.com/Kube/Kube/pull/5" ||
		it.GitHub.AuthorAvatarPath() != "u/9" || it.GitHub.LabelColor("bug") != "d73a4a" || it.Type != worklist.TypePullRequest {
		t.Errorf("stored item: %+v", it)
	}
	if got := it.Signals.Reasons; len(got) != 2 || got[0] != worklist.ReasonAdded || got[1] != worklist.ReasonAuthor {
		t.Errorf("reasons %v", got)
	}

	// The same item again changes nothing and asks for no refresh.
	rec = postAdd(h, "Kube/Kube#5", "Sec-Fetch-Site", "same-origin")
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("add") != "already" || pipe.followUps+pipe.refreshed != 1 {
		t.Errorf("again: %q, %d refreshes", loc, pipe.followUps+pipe.refreshed)
	}

	// An item already on the radar is kept there, with no refresh.
	f.issue = ghcomment.Issue{Repo: "o/r", Number: 1, State: "open"}
	rec = postAdd(h, "o/r#1", "Sec-Fetch-Site", "same-origin")
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("add") != "kept" || pipe.followUps+pipe.refreshed != 1 {
		t.Errorf("kept: %q", loc)
	}
	if it, _, _ := store.Get(context.Background(), "github:1", "github:o/r#1"); !it.IsAdded() {
		t.Error("an item on the radar was not marked added")
	}
}

func TestAddWorkRefusals(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		ref     string
		issue   ghcomment.Issue
		err     error
		headers []string
		code    string
		status  int
	}{
		{name: "invalid", ref: "not a link", code: "invalid"},
		{name: "closed", ref: "o/r#2", issue: ghcomment.Issue{Repo: "o/r", Number: 2, State: "closed"}, code: "closed"},
		{name: "private", ref: "o/r#2", err: ghcomment.ErrNotPublic, code: "notfound"},
		{name: "missing", ref: "o/r#2", err: ghcomment.ErrIssueNotFound, code: "notfound"},
		{name: "signin", ref: "o/r#2", err: vault.ErrSignInRequired, code: "signin"},
		{name: "ratelimited", ref: "o/r#2", err: &ghcomment.RateLimitError{}, code: "ratelimited"},
		{name: "error", ref: "o/r#2", err: errors.New("boom"), code: "error"},
		{name: "cross-site", ref: "o/r#2", headers: []string{"Sec-Fetch-Site", "cross-site"}, status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := worklist.NewMemoryStore()
			pipe := &recordPipeline{}
			h := addHandler(store, &fakeFinder{issue: tc.issue, err: tc.err}, pipe, now)
			rec := postAdd(h, tc.ref, tc.headers...)
			if tc.status != 0 {
				if rec.Code != tc.status {
					t.Fatalf("status %d, want %d", rec.Code, tc.status)
				}
			} else if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("add") != tc.code {
				t.Errorf("redirect %q, want add=%s", loc, tc.code)
			}
			if items, _ := store.List(context.Background(), "github:1"); len(items) != 0 || pipe.followUps+pipe.refreshed != 0 {
				t.Errorf("a refused add stored %d items and refreshed %d times", len(items), pipe.followUps+pipe.refreshed)
			}
		})
	}
}

// The radar offers Add Work between the filters and the count, shows the outcome,
// and refills the box after a failure.
func TestWorklistAddWorkForm(t *testing.T) {
	out := renderPage(t, pageData{View: "worklist", AddWorkEnabled: true})
	form := strings.Index(out, `action="/items/add"`)
	count := strings.Index(out, `class="zz-count"`)
	if form < 0 || count < form || !strings.Contains(out, ">Add Work</button>") {
		t.Fatalf("Add Work form missing or after the count:\n%s", out)
	}
	if out := renderPage(t, pageData{View: "worklist"}); strings.Contains(out, `action="/items/add"`) {
		t.Error("Add Work shown while disabled")
	}

	notice, failed, refill := addWorkNotice(url.Values{"add": {"notfound"}, "ref": {"o/r#2"}})
	if !failed || refill != "o/r#2" || !strings.Contains(notice, "o/r#2") {
		t.Errorf("failure notice %q %v %q", notice, failed, refill)
	}
	out = renderPage(t, pageData{View: "worklist", AddWorkEnabled: true, AddWorkNotice: notice, AddWorkFailed: failed, AddWorkRef: refill})
	if !strings.Contains(out, `value="o/r#2"`) || !strings.Contains(out, "zz-addwork-note--failed") {
		t.Errorf("failed add not shown:\n%s", out)
	}
	if notice, failed, refill := addWorkNotice(url.Values{"add": {"new"}, "ref": {"o/r#2"}}); failed || refill != "" || !strings.HasPrefix(notice, "Added o/r#2") {
		t.Errorf("success notice %q %v %q", notice, failed, refill)
	}
	if notice, _, _ := addWorkNotice(url.Values{"add": {"bogus"}}); notice != "" {
		t.Errorf("unknown outcome %q", notice)
	}
}

// Add Work stores the item's identity from GitHub's answer (its issue ID and
// creation time), so a later read at the same path can tell a replacement from it.
func TestAddedItemRecordsIdentity(t *testing.T) {
	created := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	it := addedItem(ghcomment.Issue{ID: 77, Repo: "o/r", Number: 5, State: "open", CreatedAt: created}, "me")
	if it.GitHub.IssueID != 77 || !it.Signals.OpenedAt.Equal(created) {
		t.Fatalf("added item identity = %d, %v; want 77, %v", it.GitHub.IssueID, it.Signals.OpenedAt, created)
	}
	out, _ := worklist.AddItem(nil, it, time.Now())
	if len(out) != 1 || out[0].GitHub.IssueID != 77 || !out[0].Signals.OpenedAt.Equal(created) {
		t.Fatalf("stored = %+v, want the identity kept", out)
	}
}

// After an add that put an item on the radar, the radar pins it above the ranked
// list for that page, in place of the notice, and shows it once; an add of an item
// already stored keeps the notice and links its thread.
func TestAddWorkPinsTheAddedItem(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ranked := func(repo string, n int, rank float64) worklist.WorkItem {
		return worklist.WorkItem{ID: worklist.GitHubItemID(repo, n), Source: "github", Type: worklist.TypeIssue,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: "item " + strconv.Itoa(n), State: "open"},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: rank, Urgency: rank}}
	}
	added := worklist.WorkItem{ID: "github:x/y#3", Source: "github", Type: worklist.TypeIssue,
		GitHub:  worklist.GitHubRef{Repo: "x/y", Number: 3, Title: "just added", State: "open"},
		Signals: worklist.Signals{Reasons: []worklist.Reason{worklist.ReasonAdded}},
		Meta:    worklist.Metadata{AwaitingRefresh: true}, AddedAt: now}
	hidden := ranked("o/r", 4, 0.3)
	hidden.Meta = worklist.Metadata{HiddenAt: now}
	store := worklist.NewMemoryStore()
	store.Seed("u1", ranked("o/r", 1, 0.9), ranked("o/r", 2, 0.5), added, hidden)
	h := New(fakeSessions{&session.User{ID: "u1", Provider: "github", Login: "me"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	h.UseWorkFinder(&fakeFinder{})
	get := func(query string, cookies ...*http.Cookie) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.Index(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /?%s: status %d", query, rec.Code)
		}
		return rec.Body.String()
	}
	pinQuery := url.Values{"add": {"new"}, "ref": {"x/y#3"}}.Encode()
	group := `data-key="group-github:x/y#3"`

	body := get(pinQuery)
	pin, first := strings.Index(body, `data-key="pinned"`), strings.Index(body, `data-key="group-github:o/r#1"`)
	if pin < 0 || first < 0 || pin > first || strings.Count(body, group) != 1 || strings.Index(body, group) < pin {
		t.Fatalf("the added item is not pinned once above the ranked list:\n%s", body)
	}
	if strings.Contains(body, "Added x/y#3 to your radar") {
		t.Error("the pinned item replaces the notice")
	}
	if !strings.Contains(body, "3 items on your radar") {
		t.Error("the count must still include the pinned ranked item")
	}
	if !strings.Contains(body, `data-member-title="just added"`) {
		t.Error("an item the filters select is still a work session member")
	}

	// The filters leave it out: still pinned, but no bulk action's to take.
	body = get(pinQuery, filterCookie("o/r"))
	if strings.Count(body, group) != 1 || !strings.Contains(body, "though your filters leave it out") {
		t.Fatalf("an added item outside the filters is not pinned:\n%s", body)
	}
	if strings.Contains(body, `data-member-title="just added"`) || !strings.Contains(body, "2 of 3 items on your radar") {
		t.Error("an added item outside the filters must not count as shown or as a work session member")
	}

	// A plain visit shows it in its place, unpinned.
	if body = get(""); strings.Contains(body, `data-key="pinned"`) || strings.Count(body, group) != 1 {
		t.Errorf("a plain visit pins nothing:\n%s", body)
	}

	// An item already stored keeps the notice, which links its thread.
	for _, tc := range []struct{ code, ref, id string }{
		{"already", "o/r#2", "github:o/r#2"},
		{"kept", "o/r#1", "github:o/r#1"},
		{"hidden", "o/r#4", "github:o/r#4"},
	} {
		body = get(url.Values{"add": {tc.code}, "ref": {tc.ref}}.Encode())
		link := `<a href="/items/thread?id=` + url.QueryEscape(tc.id) + `">Open its gofer thread</a>`
		if strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, tc.ref) || !strings.Contains(body, link) {
			t.Errorf("%s: want the notice with %s, no pin:\n%s", tc.code, link, body)
		}
	}

	// An added item the radar no longer lists keeps the notice alone.
	body = get(url.Values{"add": {"new"}, "ref": {"o/r#9"}}.Encode())
	if strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, "Added o/r#9 to your radar") || strings.Contains(body, "Open its gofer thread") {
		t.Errorf("an item not listed: want the notice alone:\n%s", body)
	}
}

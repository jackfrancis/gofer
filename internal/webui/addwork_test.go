package webui

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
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
		GitHub:  worklist.GitHubRef{IssueID: 303, Repo: "x/y", Number: 3, Title: "just added", State: "open"},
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
	pinQuery := addQuery("new", "x/y#3", "gh-303").Encode()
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
	if !strings.Contains(body, `data-member-title="just added"`) || !strings.Contains(body, `data-pin-scope="in"`) {
		t.Error("an item the filters select is still a work session member")
	}
	if !strings.Contains(body, `data-search-title="just added" data-search-keep`) {
		t.Error("the title search must count the pinned item but never hide it: it confirms the add")
	}

	// The filters leave it out: still pinned, but no bulk action's to take.
	body = get(pinQuery, filterCookie("o/r"))
	if strings.Count(body, group) != 1 || !strings.Contains(body, "though your filters leave it out") || !strings.Contains(body, `data-pin-scope="out"`) {
		t.Fatalf("an added item outside the filters is not pinned:\n%s", body)
	}
	if strings.Contains(body, `data-member-title="just added"`) || !strings.Contains(body, "2 of 3 items on your radar") {
		t.Error("an added item outside the filters must not count as shown or as a work session member")
	}

	// A plain visit shows it in its place, unpinned; so does a query that does not
	// say which GitHub item was added.
	for _, q := range []string{"", url.Values{"add": {"new"}, "ref": {"x/y#3"}}.Encode()} {
		if body = get(q); strings.Contains(body, `data-key="pinned"`) || strings.Count(body, group) != 1 {
			t.Errorf("%q pins nothing:\n%s", q, body)
		}
	}

	// An item already stored keeps the notice, which links its thread.
	for _, tc := range []struct{ code, ref, id string }{
		{"already", "o/r#2", "github:o/r#2"},
		{"kept", "o/r#1", "github:o/r#1"},
		{"hidden", "o/r#4", "github:o/r#4"},
	} {
		body = get(addQuery(tc.code, tc.ref, "gh-99").Encode())
		link := `<a href="/items/thread?id=` + url.QueryEscape(tc.id) + `&amp;item=gh-99">Open its gofer thread</a>`
		if strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, tc.ref) || !strings.Contains(body, link) {
			t.Errorf("%s: want the notice with %s, no pin:\n%s", tc.code, link, body)
		}
	}

	// An added item the radar no longer lists keeps the notice alone.
	body = get(addQuery("new", "o/r#9", "gh-9").Encode())
	if strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, "Added o/r#9 to your radar") || strings.Contains(body, "Open its gofer thread") {
		t.Errorf("an item not listed: want the notice alone:\n%s", body)
	}
}

// A path names where an item is, not which: once GitHub puts another item at the
// path (a run's write-back replaced the added one), the add's redirect pins nothing
// and links nothing, leaving its notice alone.
func TestAddWorkPinFollowsTheItemNotThePath(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := worklist.NewMemoryStore()
	h := New(fakeSessions{&session.User{ID: "github:1", Provider: "github", Login: "me"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	f := &fakeFinder{issue: ghcomment.Issue{ID: 101, Repo: "o/r", Number: 1, Title: "Added issue", State: "open"}}
	h.UseWorkFinder(f)
	h.now = func() time.Time { return now }
	get := func(loc string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.Index(rec, httptest.NewRequest(http.MethodGet, loc, nil))
		return rec.Body.String()
	}
	loc := postAdd(h, "o/r#1", "Sec-Fetch-Site", "same-origin").Header().Get("Location")
	if u, _ := url.Parse(loc); u.Query().Get(addedKey) != "gh-101" {
		t.Fatalf("the redirect does not name the GitHub item added: %q", loc)
	}
	if !strings.Contains(get(loc), `data-key="pinned"`) {
		t.Fatal("the add's redirect pins nothing")
	}
	again := postAdd(h, "o/r#1", "Sec-Fetch-Site", "same-origin").Header().Get("Location")
	notice := get(again)
	m := regexp.MustCompile(`<a href="([^"]+)">Open its gofer thread</a>`).FindStringSubmatch(notice)
	if m == nil {
		t.Fatalf("adding it again links nothing:\n%s", notice)
	}
	link := html.UnescapeString(m[1])
	thread := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.Thread(rec, httptest.NewRequest(http.MethodGet, link, nil))
		return rec
	}
	if rec := thread(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Added issue") {
		t.Fatalf("the notice's link %s does not open the added item's thread: %d", link, rec.Code)
	}

	replacement := worklist.WorkItem{ID: "github:o/r#1", Source: "github", Type: worklist.TypeIssue,
		GitHub: worklist.GitHubRef{IssueID: 202, Repo: "o/r", Number: 1, Title: "A different issue", State: "open",
			AtPath: true, UpdatedAt: now.Add(time.Hour)}}
	if err := store.Update(context.Background(), "github:1", func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		return worklist.MergeRunItems(cur, []worklist.WorkItem{replacement}), nil
	}); err != nil {
		t.Fatal(err)
	}
	// The replacement has a reply its owner has not read.
	if err := store.Update(context.Background(), "github:1", func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for _, it := range cur {
			if it.ID == "github:o/r#1" {
				it.Thread = []worklist.Message{
					{ID: "u1", Role: worklist.RoleUser, Content: "why?", At: now},
					{ID: "r1", ReplyTo: "u1", Role: worklist.RoleAgent, Content: "Because.", At: now},
				}
				return []worklist.WorkItem{it}, nil
			}
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if it, _, _ := store.Get(context.Background(), "github:1", "github:o/r#1"); it.GitHub.IssueID != 202 || !it.HasUnreadReply() {
		t.Fatalf("setup: no replacement with an unread reply at the path: %+v", it)
	}
	if body := get(loc); strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, "Added o/r#1 to your radar") {
		t.Errorf("the add's redirect pins the item now at its path:\n%s", body)
	}
	if body := get(again); strings.Contains(body, "Open its gofer thread") {
		t.Errorf("the notice links the thread of the item now at its path:\n%s", body)
	}
	// A page rendered before the replacement still holds the link (a background swap
	// keeps a focused one): following it opens nothing and marks nothing read.
	if rec := thread(); rec.Code != http.StatusSeeOther || strings.Contains(rec.Body.String(), "A different issue") {
		t.Errorf("the notice's old link opens the thread of the item now at its path: %d", rec.Code)
	}
	if it, _, _ := store.Get(context.Background(), "github:1", "github:o/r#1"); !it.HasUnreadReply() {
		t.Errorf("the notice's old link marked the replacement's reply read (%q)", it.ThreadReadThrough)
	}
	// A thread link naming no item, as every other link does, still opens it.
	rec := httptest.NewRecorder()
	h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape("github:o/r#1"), nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "A different issue") {
		t.Errorf("a plain thread link no longer opens the item at its path: %d", rec.Code)
	}
}

// The pinned item is part of what the page shows: a page whose only item in the
// filters is the pinned waiting one is not empty of them, a filtered-out pin's
// read-only references keep their label colors, and its refresh returns to it.
func TestAddWorkPinUnderFilters(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, b := refFixture()
	a.AddedAt, a.GitHub.IssueID, a.Meta = now, 101, worklist.Metadata{AwaitingRefresh: true}
	b.ID, b.GitHub.Repo, b.GitHub.URL = "github:x/y#2", "x/y", "https://github.com/x/y/pull/2"
	b.Meta = worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5}
	store := worklist.NewMemoryStore()
	pipe := browserItemPipe{browserPipe{&recordPipeline{}, 1, false}}
	h := New(fakeSessions{&session.User{ID: "u1", Provider: "github", Login: "me"}}, store, pipe, reconnectProviders{}, true, nil)
	h.UseWorkFinder(&fakeFinder{})
	h.UseCommenter(&fakeCommenter{enabled: true, connected: true})
	pinQuery := addQuery("new", "o/r#1", "gh-101")
	get := func(loc string, cookie *http.Cookie) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, loc, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.Index(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", loc, rec.Code)
		}
		return rec.Body.String()
	}

	t.Run("the only waiting item in the filters", func(t *testing.T) {
		wait := waitingPR(a.ID, now.Add(-time.Hour))
		wait.Source, wait.GitHub.Number, wait.GitHub.IssueID, wait.AddedAt = "github", 1, 101, now
		store.Seed("u1", wait, b)
		body := get("/?"+pinQuery.Encode(), filterCookie("o/r"))
		if !strings.Contains(body, `data-key="pinned"`) || !strings.Contains(body, "Waiting PR") {
			t.Fatalf("setup: the waiting item is not pinned:\n%s", body)
		}
		if strings.Contains(body, "No items in the selected projects") || !strings.Contains(body, "needs you right now") {
			t.Errorf("the empty state ignores the pinned waiting item:\n%s", body)
		}
	})

	store.Seed("u1", a, b)
	body := get("/?"+pinQuery.Encode(), filterCookie("x/y"))
	if !strings.Contains(body, `data-pin-scope="out"`) || !strings.Contains(body, "ghl-d73a4a") {
		t.Fatalf("setup: no filtered-out pin with a colored reference:\n%s", body)
	}
	t.Run("its references' label colors", func(t *testing.T) {
		if !strings.Contains(body, LabelStylesheetPath+"?c=d73a4a") {
			t.Errorf("a pinned reference's label has no stylesheet:\n%s", body)
		}
	})
	t.Run("its refresh returns to it", func(t *testing.T) {
		_, sec, _ := strings.Cut(body, `data-key="pinned"`)
		_, form, ok := strings.Cut(sec, `action="/items/refresh-item">`)
		if !ok {
			t.Fatal("the pinned row offers no refresh")
		}
		form, _, _ = strings.Cut(form, "</form>")
		fields := url.Values{}
		for _, m := range regexp.MustCompile(`name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
			fields.Add(m[1], html.UnescapeString(m[2]))
		}
		if fields.Get("id") != a.ID || fields.Get(addedKey) != "gh-101" {
			t.Fatalf("the pinned row's refresh form does not name the add: %v", fields)
		}
		back := (&itemHarness{h: h, t: t}).refresh(fields)
		dest, err := url.Parse(back)
		if err != nil || dest.Fragment != itemAnchor(a.ID) {
			t.Fatalf("refresh returns to %q", back)
		}
		if page := get(dest.RequestURI(), filterCookie("x/y")); !strings.Contains(page, `id="`+itemAnchor(a.ID)+`"`) {
			t.Errorf("refresh returns to %q, which does not show the row", back)
		}
	})
}

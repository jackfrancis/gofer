package webui

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// authorsFixture is a radar over two repositories whose authors overlap by login in
// different cases ("alice"/"Alice", only one copy carrying an avatar), with a bot
// author, one item of no recorded author, and one hidden item by an author no ranked
// item has.
func authorsFixture(t *testing.T) *Handler {
	t.Helper()
	item := func(repo string, n int, urgency float64, author, avatar string, labels ...string) worklist.WorkItem {
		return worklist.WorkItem{
			ID: "github:" + repo + "#" + strconv.Itoa(n), Source: "github", Type: worklist.TypeIssue,
			GitHub:  worklist.GitHubRef{Repo: repo, Number: n, Title: "t-" + strconv.Itoa(n), Author: author, AuthorAvatar: avatar},
			Signals: worklist.Signals{Labels: labels},
			Meta:    worklist.Metadata{Origin: worklist.OriginUser, Urgency: urgency, Rank: urgency},
		}
	}
	hidden := item("b/two", 6, 0.1, "carol", "u/3")
	hidden.Meta.HiddenAt = time.Now()
	store := worklist.NewMemoryStore()
	store.Seed("u1",
		item("a/one", 1, 0.9, "Alice", "", "bug"),
		item("b/two", 2, 0.8, "alice", "u/1", "docs"),
		item("a/one", 3, 0.7, "dependabot[bot]", "in/29110", "bug"),
		item("b/two", 4, 0.6, "", "", "bug"),
		item("a/one", 5, 0.5, "bob", "javascript:alert(1)"),
		hidden,
	)
	return New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
}

var authorTitles = []string{"t-1", "t-2", "t-3", "t-4", "t-5", "t-6"}

func postAuthorsRaw(h *Handler, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/authors", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.FilterAuthors(rec, req)
	return rec
}

// postAuthors submits the author filter and returns the cookie it set (nil for none).
func postAuthors(t *testing.T, h *Handler, form url.Values) *http.Cookie {
	t.Helper()
	rec := postAuthorsRaw(h, form)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("status = %d, location = %q; want 303 to /", rec.Code, rec.Header().Get("Location"))
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == authorsCookie {
			return c
		}
	}
	return nil
}

// authorCookie is the cookie FilterAuthors saves for u1 and the given author keys (""
// for "Unknown author").
func authorCookie(keys ...string) *http.Cookie {
	return &http.Cookie{Name: authorsCookie, Value: url.Values{"u": {"u1"}}.Encode() + "&" + encodeAuthors(authorSel(keys...))}
}

func authorSel(keys ...string) *authorSelection {
	sel := &authorSelection{logins: map[string]bool{}}
	for _, k := range keys {
		if k == "" {
			sel.none = true
		} else {
			sel.logins[k] = true
		}
	}
	return sel
}

// positions returns the needles found in page, in page order.
func positions(page string, needles ...string) []string {
	type hit struct {
		at     int
		needle string
	}
	var hits []hit
	for _, n := range needles {
		if i := strings.Index(page, n); i >= 0 {
			hits = append(hits, hit{i, n})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].at < hits[j].at })
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.needle
	}
	return out
}

// With no saved selection every item shows, and the checklist lists each author once,
// merged by login ignoring case, across projects and the hidden section, sorted, then
// "Unknown author". Each author carries their avatar's URL for avatar.js (from whichever
// copy has one), never an <img>, and an unusable stored avatar gives none.
func TestAuthorFilterDefaultsToAll(t *testing.T) {
	page := getIndexWith(t, authorsFixture(t))
	if got := order(page, authorTitles...); len(got) != len(authorTitles) {
		t.Fatalf("unfiltered radar shows %v", got)
	}
	for _, want := range []string{
		"Authors: All",
		`action="/items/authors"`,
		`name="author" value="alice" data-filter-author checked> <span class="zz-filter-name zz-filter-author" data-avatar="https://avatars.githubusercontent.com/u/1?s=40&amp;v=4">Alice</span> <span class="zz-filter-count">2</span>`,
		`name="author" value="dependabot[bot]" data-filter-author checked> <span class="zz-filter-name zz-filter-author" data-avatar="https://avatars.githubusercontent.com/in/29110?s=40&amp;v=4">dependabot[bot]</span>`,
		`name="author" value="bob" data-filter-author checked> <span class="zz-filter-name zz-filter-author">bob</span>`,
		`name="author" value="carol" data-filter-author checked`,
		`name="noauthor" value="1" data-filter-author checked> <span class="zz-filter-name zz-filter-none">Unknown author</span> <span class="zz-filter-count">1</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("default page lacks %q", want)
		}
	}
	if n := strings.Count(page, `name="author" value="alice"`); n != 1 {
		t.Errorf("alice offered %d times, want once", n)
	}
	if strings.Contains(page, "<img") || strings.Contains(page, "javascript:") {
		t.Error("avatars must reach the page only as data-avatar URLs on the avatar host")
	}
	got := positions(page, `value="alice"`, `value="bob"`, `value="carol"`, `value="dependabot[bot]"`, `name="noauthor"`)
	if strings.Join(got, ",") != `value="alice",value="bob",value="carol",value="dependabot[bot]",name="noauthor"` {
		t.Errorf("checklist order = %v", got)
	}
}

// A selection shows the selected authors' items, case-insensitively, in the full list's
// order, narrows the hidden section too, and lists the selected authors with avatars.
func TestAuthorFilterShowsSelectedAuthors(t *testing.T) {
	h := authorsFixture(t)
	c := postAuthors(t, h, url.Values{"author": {"ALICE", "carol"}})
	if c == nil || c.MaxAge <= 0 || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected a saved, HttpOnly, SameSite=Lax cookie, got %+v", c)
	}
	page := getIndexWith(t, h, c)
	if got := order(page, authorTitles...); strings.Join(got, ",") != "t-1,t-2,t-6" {
		t.Fatalf("radar shows %v, want t-1,t-2,t-6", got)
	}
	for _, want := range []string{
		"Authors: 2 of 5", "Show all authors", "2 of 5 items on your radar",
		`<ul class="zz-selected-projects zz-selected-authors" aria-label="Selected authors" data-scoped>`,
		`<span class="zz-filter-author" data-avatar="https://avatars.githubusercontent.com/u/3?s=40&amp;v=4">carol</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("filtered page lacks %q", want)
		}
	}

	unknown := getIndexWith(t, h, postAuthors(t, h, url.Values{"noauthor": {"1"}}))
	if got := order(unknown, authorTitles...); strings.Join(got, ",") != "t-4" {
		t.Fatalf("Unknown author shows %v, want t-4", got)
	}
}

// The author filter applies after the project and label filters: its checklist still
// offers every author on the radar, its counts follow those filters, and the radar
// shows only items all three select.
func TestAuthorFilterDownstreamOfProjectsAndLabels(t *testing.T) {
	page := getIndexWith(t, authorsFixture(t), filterCookie("a/one"), labelCookie("bug"), authorCookie("alice", "dependabot[bot]"))
	if got := order(page, authorTitles...); strings.Join(got, ",") != "t-1,t-3" {
		t.Fatalf("radar shows %v, want t-1,t-3", got)
	}
	for _, want := range []string{
		`value="alice" data-filter-author checked> <span class="zz-filter-name zz-filter-author" data-avatar="https://avatars.githubusercontent.com/u/1?s=40&amp;v=4">Alice</span> <span class="zz-filter-count">1</span>`,
		`value="carol" data-filter-author> <span class="zz-filter-name zz-filter-author" data-avatar="https://avatars.githubusercontent.com/u/3?s=40&amp;v=4">carol</span> <span class="zz-filter-count">0</span>`,
		"2 of 5 items on your radar",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// "Select all", checking every rendered option, and a selection naming authors not on
// the radar are handled as the label filter handles them; the cookie is bound to the
// account that saved it.
func TestAuthorFilterSelectAllSanitizeAndAccount(t *testing.T) {
	h := authorsFixture(t)
	if c := postAuthors(t, h, url.Values{"all": {"1"}}); c == nil || c.MaxAge >= 0 {
		t.Fatalf("Select all must delete the cookie, got %+v", c)
	}
	offered := encodeAuthors(authorSel("alice", "bob", "carol", "dependabot[bot]", ""))
	if c := postAuthors(t, h, url.Values{"author": {"alice", "bob", "carol", "dependabot[bot]"}, "noauthor": {"1"}, "offered": {offered}}); c == nil || c.MaxAge >= 0 {
		t.Fatalf("checking every rendered option must clear, got %+v", c)
	}
	c := postAuthors(t, h, url.Values{"author": {"bob", "mallory"}, "offered": {offered}})
	if c == nil || c.MaxAge <= 0 {
		t.Fatalf("a narrowed selection must stay saved, got %+v", c)
	}
	if v, _ := url.ParseQuery(c.Value); strings.Join(v["a"], ",") != "bob" || v.Get("u") != "u1" {
		t.Fatalf("saved %q, want bob for u1", c.Value)
	}
	other := &http.Cookie{Name: authorsCookie, Value: url.Values{"u": {"u2"}}.Encode() + "&" + encodeAuthors(authorSel("bob"))}
	if got := order(getIndexWith(t, h, other), authorTitles...); len(got) != len(authorTitles) {
		t.Fatalf("another account's cookie must be ignored, radar shows %v", got)
	}
	if !strings.Contains(getIndexWith(t, h, other), "Authors: All") {
		t.Fatal("another account's cookie must leave the filter at All")
	}

	var many []string
	for i := range 400 {
		many = append(many, "user-"+strconv.Itoa(i))
	}
	store := worklist.NewMemoryStore()
	var items []worklist.WorkItem
	for i, login := range many {
		items = append(items, worklist.WorkItem{ID: login, GitHub: worklist.GitHubRef{Repo: "o/r", Number: i + 1, Title: login, Author: login}})
	}
	store.Seed("u1", items...)
	big := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	rec := postAuthorsRaw(big, url.Values{"author": many[:399]})
	if loc := rec.Header().Get("Location"); loc != "/?authors="+projectsTooMany || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("an oversized selection must be refused, got %q with %v", loc, rec.Result().Cookies())
	}
}

// The bulk actions cover only the items whose authors the submitting page selected
// (form "authors"), never the cookie; a present but malformed field acts on nothing.
func TestBulkActionsFollowAuthorScope(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	opts := []ModelOption{{Value: "c0|default", Model: "default"}, {Value: "c1|alt", Model: "alt"}}
	by := func(it worklist.WorkItem, repo, author string) worklist.WorkItem {
		it = inRepo(it, repo)
		it.GitHub.Author = author
		return it
	}
	seed := func() *worklist.MemoryStore {
		store := worklist.NewMemoryStore()
		store.Seed("u1",
			by(worklist.WorkItem{ID: "new-alice-a", Type: worklist.TypePullRequest}, "a/one", "Alice"),
			by(worklist.WorkItem{ID: "new-alice-b", Type: worklist.TypePullRequest}, "b/two", "alice"),
			by(worklist.WorkItem{ID: "new-bob", Type: worklist.TypePullRequest}, "a/one", "bob"),
			by(worklist.WorkItem{ID: "new-none", Type: worklist.TypePullRequest}, "a/one", ""),
			by(reviewedByModel("rev-alice", "default", now), "a/one", "alice"),
			by(reviewedByModel("rev-bob", "default", now), "a/one", "bob"),
		)
		return store
	}
	for _, tc := range []struct {
		name           string
		form           url.Values
		review, second string
	}{
		{"alice", url.Values{"authors": {encodeAuthors(authorSel("alice"))}}, "new-alice-a,new-alice-b", "rev-alice"},
		{"alice in a/one", url.Values{"authors": {encodeAuthors(authorSel("alice"))}, "scope": {scopeOf("a/one")}}, "new-alice-a", "rev-alice"},
		{"unknown author", url.Values{"authors": {encodeAuthors(authorSel(""))}}, "new-none", ""},
		{"no author filter", url.Values{}, "new-alice-a,new-alice-b,new-bob,new-none", "rev-alice,rev-bob"},
		{"empty selection", url.Values{"authors": {"f=1"}}, "", ""},
		{"present but empty", url.Values{"authors": {""}}, "", ""},
		{"garbled", url.Values{"authors": {"%zz"}}, "", ""},
		{"unrecognized", url.Values{"authors": {"a=alice"}}, "", ""},
		{"repeated", url.Values{"authors": {encodeAuthors(authorSel("alice")), encodeAuthors(authorSel("bob"))}}, "", ""},
		{"empty login", url.Values{"authors": {"f=1&a="}}, "", ""},
		{"unknown key", url.Values{"authors": {"f=1&a=alice&l=bug"}}, "", ""},
	} {
		post := func(pipe *recordPipeline, path string, handle func(*Handler, http.ResponseWriter, *http.Request)) {
			h := &Handler{sessions: fakeSessions{&session.User{ID: "u1"}}, store: seed(), pipeline: pipe, convEnabled: true, options: opts, now: func() time.Time { return now }}
			form := url.Values{"choice": {"c1|alt"}}
			for k, v := range tc.form {
				form[k] = v
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(authorCookie("bob")) // another tab's filter: never consulted
			handle(h, httptest.NewRecorder(), req)
		}
		pipe := &recordPipeline{}
		post(pipe, "/items/review-all", (*Handler).ReviewAllPRs)
		got := append([]string(nil), pipe.reviewed...)
		sort.Strings(got)
		if strings.Join(got, ",") != tc.review {
			t.Errorf("%s: Review all PRs dispatched %v, want %q", tc.name, got, tc.review)
		}
		pipe = &recordPipeline{}
		post(pipe, "/items/second-opinion-all", (*Handler).SecondOpinionAllPRs)
		if got := strings.Join(pipe.secondOpinions, ","); got != tc.second {
			t.Errorf("%s: Get 2nd Opinion dispatched %q, want %q", tc.name, got, tc.second)
		}
	}
}

// The radar's bulk counts follow the author filter, and every bulk form posts the
// page's author selection, narrowed to the authors the checklist offers.
func TestBulkFormsCarryAuthorScope(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	mk := func(id, author string) worklist.WorkItem {
		it := inRepo(worklist.WorkItem{ID: id, Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Author: author}}, "a/one")
		it.Meta.Origin = worklist.OriginUser
		return it
	}
	store := worklist.NewMemoryStore()
	store.Seed("u1", mk("p1", "alice"), mk("p2", "alice"), mk("p3", "bob"))
	opts := []ModelOption{{Value: "c0|default", Model: "default"}, {Value: "c1|alt", Model: "alt"}}
	h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{false}, true, opts)
	h.now = func() time.Time { return now }

	page := getIndexWith(t, h, authorCookie("alice", "gone-author"))
	if !strings.Contains(page, "Review all PRs (2)") {
		t.Error("Review all PRs should count only alice's PRs")
	}
	want := `<input type="hidden" name="authors" value="` + template.HTMLEscapeString(encodeAuthors(authorSel("alice"))) + `">`
	if n := strings.Count(page, want); n != 2 { // one Review all PRs form per model
		t.Errorf("found %d bulk forms carrying %q, want 2", n, want)
	}
	if strings.Contains(page, `name="scope"`) || strings.Contains(page, `name="labels"`) {
		t.Error("with no project or label filter the forms carry no project or label scope")
	}
	if !strings.Contains(page, "Bulk actions still cover every item by the selected authors, including the ones it hides") {
		t.Error("the title search's scope note should name the author scope")
	}
}

// A single-author radar hides the author menu, unless a selection is saved; when only
// hidden items match, the empty state names every active filter.
func TestAuthorFilterReachableAndEmptyState(t *testing.T) {
	one := []worklist.WorkItem{{ID: "i1", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "t", Author: "alice"}}}
	if out := renderPage(t, pageData{View: "worklist", Items: one, Authors: authorOptions(one, one, nil)}); strings.Contains(out, "/items/authors") {
		t.Fatal("a radar with a single author option should not show the author filter")
	}
	store := worklist.NewMemoryStore()
	store.Seed("u1", one...)
	h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	if page := getIndexWith(t, h, authorCookie("alice")); !strings.Contains(page, "Authors: 1 of 1") || !strings.Contains(page, "Show all authors") {
		t.Fatal("a saved author selection must keep the filter reachable")
	}

	page := getIndexWith(t, authorsFixture(t), authorCookie("carol"))
	if !strings.Contains(page, "No ranked items match the selected authors; only hidden ones do.") {
		t.Error("expected the hidden-only wording for the author filter")
	}
	page = getIndexWith(t, authorsFixture(t), filterCookie("b/two"), labelCookie("docs"), authorCookie("carol"))
	if !strings.Contains(page, "No items match the selected projects, labels and authors.") {
		t.Error("expected the wording naming all three filters")
	}
}

func TestMatchedFilters(t *testing.T) {
	for _, tc := range []struct {
		p, l, a bool
		want    string
	}{
		{false, true, false, "labels"},
		{true, true, false, "projects and labels"},
		{false, false, true, "authors"},
		{false, true, true, "labels and authors"},
		{true, false, true, "projects and authors"},
		{true, true, true, "projects, labels and authors"},
	} {
		d := pageData{ProjectsFiltered: tc.p, LabelsFiltered: tc.l, AuthorsFiltered: tc.a}
		if got := d.MatchedFilters(); got != tc.want {
			t.Errorf("%+v: MatchedFilters = %q, want %q", tc, got, tc.want)
		}
	}
}

// authorMenu is the author filter's form in page, or "" when the page has none.
func authorMenu(page string) string {
	i := strings.Index(page, `action="/items/authors"`)
	if i < 0 {
		return ""
	}
	j := strings.Index(page[i:], "</form>")
	return page[i : i+j]
}

// "Select all" starts from the options the checklist renders, not from whether a filter
// is saved: once a deselected author's last item leaves the radar, every remaining
// option is checked, and so is "Select all". With an option unchecked, or no option at
// all, it is not.
func TestAuthorFilterSelectAllFollowsRenderedOptions(t *testing.T) {
	mk := func(n int, author string) worklist.WorkItem {
		return worklist.WorkItem{ID: "i" + strconv.Itoa(n), GitHub: worklist.GitHubRef{Repo: "o/r", Number: n, Title: "t-" + strconv.Itoa(n), Author: author}}
	}
	store := worklist.NewMemoryStore()
	store.Seed("u1", mk(1, "alice"), mk(2, "carol"))
	h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	const checked = "data-filter-all disabled checked"

	// bob was deselected, and his last item has since left the radar.
	page := getIndexWith(t, h, authorCookie("alice", "carol"))
	if !strings.Contains(page, "Authors: 2 of 2") || !strings.Contains(authorMenu(page), checked) {
		t.Error(`with every rendered author checked, "Select all" must start checked`)
	}
	page = getIndexWith(t, h, authorCookie("alice"))
	if !strings.Contains(page, "Authors: 1 of 2") || strings.Contains(authorMenu(page), checked) {
		t.Error(`with an author unchecked, "Select all" must start unchecked`)
	}
	out := renderPage(t, pageData{View: "worklist", AuthorsFiltered: true})
	if menu := authorMenu(out); menu == "" || strings.Contains(menu, checked) {
		t.Error(`with no options the menu stays reachable and "Select all" must not start checked`)
	}
}

// The filter menus share one <details> name, so opening one closes the others: on
// narrow screens they open in the same spot, where a menu left open would sit on top of
// the next one and take its taps.
func TestFilterMenusAreExclusive(t *testing.T) {
	page := getIndexWith(t, authorsFixture(t), labelCookie("bug"))
	for _, action := range []string{"/items/projects", "/items/labels", "/items/authors"} {
		i := strings.Index(page, `action="`+action+`"`)
		if i < 0 {
			t.Fatalf("page lacks the %s menu", action)
		}
		open := strings.LastIndex(page[:i], "<details")
		if !strings.HasPrefix(page[open:], `<details class="zz-menu zz-filter" name="zz-filter" data-key=`) {
			t.Errorf("the %s menu's <details> must carry name=\"zz-filter\"", action)
		}
	}
}

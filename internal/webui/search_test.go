package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// The radar renders the title search (hidden until search.js reveals it) and tags every
// row it filters, in the ranked, waiting and hidden sections alike, with its title.
func TestRadarSearchTagsEveryRow(t *testing.T) {
	now := time.Now()
	hidden := worklist.WorkItem{ID: "gone", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 3, Title: "Hidden PR"}, Meta: worklist.Metadata{HiddenAt: now}}
	store := worklist.NewMemoryStore()
	store.Seed("u1",
		worklist.WorkItem{ID: "mine", Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: `Fix "quotes" & <tags>`}},
		waitingPR("waiting", now.Add(-time.Hour)),
		hidden,
	)
	h := New(fakeSessions{&session.User{ID: "u1"}}, store, &recordPipeline{}, reconnectProviders{}, true, nil)
	h.now = func() time.Time { return now }
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	out := rec.Body.String()

	for _, want := range []string{
		`<script src="/static/search.js" defer></script>`,
		`<form class="zz-search" role="search" data-search hidden>`,
		`data-search-input`,
		`<span data-search-count hidden></span>`,
		`data-search-empty hidden`,
		// The title is attribute-escaped, never raw markup.
		`<div class="zz-item" data-search-title="Fix &#34;quotes&#34; &amp; &lt;tags&gt;">`,
		`<div class="zz-item" data-search-title="Waiting PR">`,
		`<div class="zz-item zz-item--hidden" data-search-title="Hidden PR">`,
		`<span class="zz-section-count" data-search-section-count>1</span>`,
		`<h2 class="zz-hidden-head" id="zz-hidden-head" data-search-section-count>Hidden (1)</h2>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("radar lacks %q", want)
		}
	}
	if n := strings.Count(out, "data-search-section>"); n != 2 {
		t.Errorf("%d searchable sections, want 2 (waiting, hidden)", n)
	}
}

// With nothing on the radar there is nothing to search, so no box is shown.
func TestRadarSearchAbsentWhenEmpty(t *testing.T) {
	h := New(fakeSessions{&session.User{ID: "u1"}}, worklist.NewMemoryStore(), &recordPipeline{}, reconnectProviders{}, true, nil)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if out := rec.Body.String(); strings.Contains(out, "data-search-input") {
		t.Fatalf("an empty radar renders the search box:\n%s", out)
	}
}

// The search is a view only: it never changes what a bulk form posts. Its box sits in
// a form with no action or fields of its own, so nothing about it reaches the server,
// and the bulk forms carry no trace of it.
func TestRadarSearchPostsNothing(t *testing.T) {
	page := getIndex(t, projectsFixture(t), nil)
	i := strings.Index(page, `<form class="zz-search"`)
	if i < 0 {
		t.Fatal("no search form")
	}
	form := page[i : i+strings.Index(page[i:], "</form>")]
	if strings.Contains(form, "action=") || strings.Contains(form, "name=") {
		t.Fatalf("the search form must submit nothing:\n%s", form)
	}
}

// search.js is served from /static (the CSP's script-src 'self'), and keeps an item
// checked for a bulk comment visible, so a comment never goes to a row the search hid.
func TestSearchScriptServed(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Handler{}).Static().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/search.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/search.js = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"data-search-title", "[data-comment-item]", "r.box && r.box.checked", "form.hidden = false"} {
		if !strings.Contains(body, want) {
			t.Errorf("search.js lacks %q", want)
		}
	}
}

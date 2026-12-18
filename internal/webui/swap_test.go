package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/session"
)

// The radar is updated by a background swap (reload.js): the body names the view, so
// a render of anything else falls back to a full reload; the menus are keyed, so an
// open one is matched with its own new render; the title search and the bulk comment
// box are islands no swap replaces, and the comment's one-time key is the field a
// swap may refresh in it, except on a comment offered back (its key binds the kept
// draft's batch).
func TestRadarSwapMarkup(t *testing.T) {
	data := pageData{
		View: "worklist", WatchRefresh: true, RefreshDone: 2, PollSecs: 3, IdlePollSecs: 30,
		Projects:         []ProjectOption{{Name: "a/one", Selected: true}, {Name: "b/two", Selected: true}},
		SelectedProjects: 2,
		CommentEnabled:   true, CommentConnected: true, CommentKey: "k1",
	}
	out := renderPage(t, data)
	for _, want := range []string{
		`<body data-view="worklist" data-scope=`,
		// A filter menu shows what the bulk forms cover: holding it defers a change of
		// selection as holding a bulk form does.
		`data-key="filter-projects" data-scoped>`,
		`<details class="zz-compose" data-compose data-swap-keep>`,
		`<input type="hidden" name="key" value="k1" data-swap-sync>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("radar lacks %q", want)
		}
	}

	data.Comment = &commentView{Body: "/assign @a"} // nothing posted: offered back
	if out := renderPage(t, data); !strings.Contains(out, `<input type="hidden" name="key" value="k1">`) {
		t.Error("a comment offered back must keep its key through a swap")
	}

	if out := renderPage(t, pageData{View: "processing"}); !strings.Contains(out, `<body data-view="processing">`) {
		t.Error("every view names itself on the body")
	}
	// The account the page belongs to, so a swap never morphs one account's radar
	// (its search, checked rows, comment box) into another's.
	data.User = &session.User{ID: "github:42"}
	if out := renderPage(t, data); !strings.Contains(out, `<body data-view="worklist" data-account="github:42" data-scope=`) {
		t.Error("the radar does not name its account")
	}
}

// The body carries the selection every bulk form posts, and each bulk form is marked,
// so a swap never leaves a held bulk form posting another selection than the page
// shows (reload.js defers the swap while one is held).
func TestRadarSwapScope(t *testing.T) {
	data := pageData{View: "worklist", ConvEnabled: true, ReviewCount: 2, ResetCount: 3, SecondOpinionMode: "auto", SecondOpinionCount: 1}
	out := renderPage(t, data)
	if !strings.Contains(out, `data-scope="||"`) {
		t.Error("an unfiltered radar's scope is not every project, label and author")
	}
	for _, action := range []string{"/items/review-all", "/items/second-opinion-all", "/items/reset-conversations"} {
		if !strings.Contains(out, `<form method="post" action="`+action+`" data-scoped>`) {
			t.Errorf("the %s form is not marked as scoped", action)
		}
	}
	data.ProjectsFiltered, data.ProjectScope = true, "a%2Fone"
	data.LabelsFiltered, data.LabelScope = true, "bug"
	if out := renderPage(t, data); !strings.Contains(out, `data-scope="p:a%2Fone|l:bug|"`) {
		t.Error("the scope does not name the selection the bulk forms post")
	}
}

// A comment offered back checks its rows again only on a visit: on the radar's
// background read, the page's own checked rows are the only recipients.
func TestRadarSwapReadChecksNoRows(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: try again."}
	h := commentFixture(t, c)
	rec := post(h, commentForm(h, "/lgtm", "github:a/one#1"))
	loc := rec.Header().Get("Location")
	if page := radar(t, h, loc); !strings.Contains(page, `data-repo="a/one" checked`) {
		t.Fatalf("the visit does not check the comment's row again:\n%s", page)
	}
	req := httptest.NewRequest(http.MethodGet, loc, nil)
	req.Header.Set(swapHeader, "1")
	w := httptest.NewRecorder()
	h.Index(w, req)
	if strings.Contains(w.Body.String(), `data-repo="a/one" checked`) {
		t.Error("the background read checks a row the page did not")
	}
}

// The radar's background read is not a visit: a comment kept through reconnecting
// stays kept for the next visit, which offers it as before.
func TestRadarSwapReadKeepsDraft(t *testing.T) {
	c := &fakeCommenter{enabled: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/assign @a", "github:b/two#2")
	post(h, form)
	c.connected = true

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(swapHeader, "1")
	rec := httptest.NewRecorder()
	h.Index(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "/assign @a") {
		t.Fatalf("the background read took the kept comment (%d)", rec.Code)
	}
	if page := radar(t, h, "/"); !strings.Contains(page, ">/assign @a</textarea>") || !strings.Contains(page, `name="key" value="`+form.Get("key")+`"`) {
		t.Error("the visit after a background read does not offer the kept comment")
	}
}

// reload.js swaps the radar in place and reloads only elsewhere or when the render
// cannot be morphed; the scripts that bind to rows pick up a swap's new ones.
func TestRadarSwapScripts(t *testing.T) {
	read := func(name string) string {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	reload := read("reload.js")
	for _, want := range []string{
		`(view === "worklist" || view === "thread")`,
		// A render of another view (a thread whose item went redirects to the radar)
		// is never morphed in.
		`doc.body.getAttribute("data-view") !== view`,
		`new DOMParser().parseFromString(html, "text/html")`,
		`new Event("gofer:swapped")`,
		`"[data-swap-keep]"`,
		`"[data-swap-sync]"`,
		`querySelectorAll("noscript")`,
		`"X-Gofer-Swap": "1"`, // the server keeps what only a visit takes
		// Another account's radar is never morphed into: the page reloads.
		`doc.body.getAttribute("data-account")`, `return "account";`,
		// What the user holds is kept whole: a row (its checkbox carries the revision
		// the row shows) or a form (a submitter's label, action and fields together).
		`return el.closest(".zz-item") || el.closest("form") || el;`,
		// A form matches only one posting to the same action, never another action's.
		`(n.getAttribute("action") || "")`,
		// The id attribute, never a form's control named "id".
		`var id = n.getAttribute("id");`,
		// A held row the render moved to another section moves with it.
		`n.setAttribute("data-swap-held"`,
		// The view anchors to item rows, never the sections around them.
		`var ROWS = ".zz-item[id], .zz-item[data-key], .zz-chat > [data-key]";`,
		// A label stylesheet that failed to load is dropped; the working one stays.
		`resolve(false);`, `link.remove();`,
		// A bulk form held across a change of selection defers the whole swap.
		`scopeOf(doc) !== scopeOf(document) && scopedHeld()`, `if (due && !(deferred && deferred())) {`,
		// The Add Work notice is never held: a swap takes the render's, focus or not.
		`!a.closest("[data-swap-follow]")`,
		// So does a held pinned added item across a change of whether the filters select it.
		`pinScopeOf(doc) !== pinScopeOf(document) && pinHeld()`,
		// Checked again right before the swap, after the stylesheet loaded.
		`if (leaving || mustWait(doc) || pressing()) {`,
		// A comment checkbox holds its row only while checked.
		`isChanged(c) && !c.matches("[data-comment-item]")`,
		// A section the render left out keeps only its held rows.
		`prune(o);`,
		// Each row a pruned section keeps is tracked on its own.
		"} else if (isHeld(c)) {\n        retire(keep(c));",
		// The body (account, bulk selection) describes the render on screen.
		`syncAttrs(document.body, doc.body);`,
		// Catch up as soon as anything held is released.
		`return heldBack.some(function (h) {`,
	} {
		if !strings.Contains(reload, want) {
			t.Errorf("reload.js lacks %s", want)
		}
	}
	for _, name := range []string{"search.js", "projects.js", "avatar.js"} {
		if !strings.Contains(read(name), `addEventListener("gofer:swapped"`) {
			t.Errorf("%s ignores a swap's new rows", name)
		}
	}
}

// watchingTag is the refresh watcher as a page that watches a refresh loads it. A
// thread always loads reload.js, for its background swap, but watches a refresh only
// with these attributes (data-watch="0" otherwise).
const watchingTag = `src="/static/reload.js" data-done=`

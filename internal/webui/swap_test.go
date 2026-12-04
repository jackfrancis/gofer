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
		`<body data-view="worklist">`,
		`data-key="filter-projects"`,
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
	if out := renderPage(t, data); !strings.Contains(out, `<body data-view="worklist" data-account="github:42">`) {
		t.Error("the radar does not name its account")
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
		`getAttribute("data-view") === "worklist"`,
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
		`var ROWS = ".zz-item[id], .zz-item[data-key]";`,
		// A label stylesheet that failed to load is dropped; the working one stays.
		`resolve(false);`, `link.remove();`,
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

package webui

import (
	"strings"
	"testing"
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
		`out.push(c.closest(".zz-item") || c)`, // a checked row stays as rendered, with its revision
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

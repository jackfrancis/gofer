package webui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The Discuss thread's background read (reload.js's swap, X-Gofer-Swap) marks nothing
// read: the page may keep that render off screen for a while, or drop it. It names the
// newest reply it holds instead, for the page to acknowledge once it shows it.
func TestThreadSwapReadMarksNothing(t *testing.T) {
	high, low := readFixture()
	store := worklist.NewMemoryStore()
	store.Seed("u1", high, low)
	h := readHandler(store)

	req := httptest.NewRequest(http.MethodGet, "/items/thread?id="+low.ID, nil)
	req.Header.Set(swapHeader, "1")
	rec := httptest.NewRecorder()
	h.Thread(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("swap read = %d", rec.Code)
	}
	if got := stored(t, store, low.ID); got.ThreadReadThrough != "" {
		t.Fatalf("the background read acknowledged %q", got.ThreadReadThrough)
	}
	if !strings.Contains(rec.Body.String(), `<div class="zz-chat" data-read-through="r1">`) {
		t.Errorf("the render does not name the reply it shows:\n%s", rec.Body.String())
	}

	// A visit still marks it: without script, delivering the page is the receipt.
	openThread(t, h, low.ID)
	if got := stored(t, store, low.ID); got.ThreadReadThrough != "r1" {
		t.Fatalf("the visit did not acknowledge the reply, cursor = %q", got.ThreadReadThrough)
	}
}

// POST /items/thread/read is the page's own receipt after a swap: same-origin and
// URL-encoded only, and it moves the cursor only to an agent turn the thread holds.
func TestThreadReadReceipt(t *testing.T) {
	post := func(h *Handler, body, site, ctype string) int {
		req := httptest.NewRequest(http.MethodPost, "/items/thread/read", strings.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ThreadRead(rec, req)
		return rec.Code
	}
	form := func(id, seen string) string { return url.Values{"id": {id}, "seen": {seen}}.Encode() }
	const urlenc = "application/x-www-form-urlencoded"

	for name, tc := range map[string]struct {
		body, site, ctype string
		code              int
	}{
		"cross-site":      {form("github:o/r#2", "r1"), "cross-site", urlenc, http.StatusForbidden},
		"not URL-encoded": {`{"id":"github:o/r#2","seen":"r1"}`, "same-origin", "application/json", http.StatusUnsupportedMediaType},
		"a user turn":     {form("github:o/r#2", "u1"), "same-origin", urlenc, http.StatusNoContent},
		"an unknown turn": {form("github:o/r#2", "nope"), "same-origin", urlenc, http.StatusNoContent},
		"another item":    {form("github:o/r#1", "r1"), "same-origin", urlenc, http.StatusNoContent},
		"no turn named":   {form("github:o/r#2", ""), "same-origin", urlenc, http.StatusNoContent},
	} {
		high, low := readFixture()
		store := worklist.NewMemoryStore()
		store.Seed("u1", high, low)
		if code := post(readHandler(store), tc.body, tc.site, tc.ctype); code != tc.code {
			t.Errorf("%s: status %d, want %d", name, code, tc.code)
		}
		if got := stored(t, store, low.ID); got.ThreadReadThrough != "" {
			t.Errorf("%s: the receipt moved the cursor to %q", name, got.ThreadReadThrough)
		}
	}

	high, low := readFixture()
	store := worklist.NewMemoryStore()
	store.Seed("u1", high, low)
	h := readHandler(store)
	if code := post(h, form(low.ID, "r1"), "same-origin", urlenc); code != http.StatusNoContent {
		t.Fatalf("receipt = %d", code)
	}
	if got := stored(t, store, low.ID); got.ThreadReadThrough != "r1" || got.HasUnreadReply() {
		t.Fatalf("the receipt did not acknowledge the reply, cursor = %q", got.ThreadReadThrough)
	}

	signedOut := New(fakeSessions{nil}, store, &recordPipeline{}, nil, true, nil)
	if code := post(signedOut, form(low.ID, "r1"), "same-origin", urlenc); code != http.StatusForbidden {
		t.Errorf("signed out: status %d", code)
	}

	// A write that failed says so, so the page sends the receipt again: on an idle
	// thread nothing else would.
	high, low = readFixture()
	mem := worklist.NewMemoryStore()
	mem.Seed("u1", high, low)
	failing := readHandler(failingStore{mem})
	if code := post(failing, form(low.ID, "r1"), "same-origin", urlenc); code != http.StatusServiceUnavailable {
		t.Errorf("failed write: status %d, want 503", code)
	}
}

// The thread is swapped like the radar: reload.js is on every thread (watching a
// refresh only when one concerns it), each turn is keyed, the pending cue too, and
// the composer is an island no swap replaces, whose comment key follows the render
// only while no comment is offered back.
func TestThreadSwapMarkup(t *testing.T) {
	_, low := readFixture()
	data := pageData{View: "thread", Item: low, ConvEnabled: true, ReplyPending: true, RefreshSecs: 3, ReadThrough: "r1",
		ThreadComment: &threadCommentData{Offered: true, Key: "k1", Repo: "o/r"}}
	out := renderPage(t, data)
	for _, want := range []string{
		`<script src="/static/reload.js" data-watch="0" defer></script>`,
		`<script src="/static/thread.js" data-refresh-secs="3" defer></script>`,
		`<div class="zz-chat" data-read-through="r1">`,
		`<div class="zz-msg zz-msg--user" data-key="turn-u1">`,
		`<div class="zz-msg zz-msg--agent" data-key="turn-r1">`,
		`data-key="pending" role="status"`,
		`id="zz-thread-comment" data-repo="o/r" data-swap-keep>`,
		`<input type="hidden" name="key" value="k1" data-swap-sync>`,
		// The revision Approve PR approves, the button and its hint follow the render
		// while the composer is untouched.
		`<input type="hidden" name="item" value="" data-swap-sync>`,
		`<span class="zz-swap-slot" data-swap-slot="approve"></span>`,
		// The item the page is about: a swap never morphs another item's thread into
		// it, and a question sent once another holds the ID is refused.
		`data-thread-item="` + worklist.Identity(low) + ` o/r#2"`,
		`<input type="hidden" name="item_key" value="` + worklist.Identity(low) + `">`,
		`<div class="zz-swap-slot" data-swap-slot="approve-hint"></div>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("thread lacks %q", want)
		}
	}
	data.ThreadComment.Body = "/lgtm"
	if out := renderPage(t, data); !strings.Contains(out, `<input type="hidden" name="key" value="k1">`) ||
		!strings.Contains(out, `<input type="hidden" name="item" value="">`) {
		t.Error("a comment offered back must keep its key and revision through a swap")
	}
	// A hidden turn keeps its key, so hiding or unhiding it updates it in place.
	low.Thread[1].Hidden = true
	data.Item = low
	if out := renderPage(t, data); !strings.Contains(out, `<div class="zz-hidden" data-key="turn-r1">`) {
		t.Error("a hidden turn is not keyed")
	}
}

// The scripts the thread's swap relies on: thread.js asks for a swap rather than
// reloading, reload.js sends the receipt, and copy.js wires a swap's new buttons.
func TestThreadSwapScripts(t *testing.T) {
	read := func(name string) string {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for name, wants := range map[string][]string{
		"thread.js": {`window.goferSwap()`, `addEventListener("gofer:swapped"`},
		"reload.js": {`window.goferSwap = swap;`, `fetch("/items/thread/read"`, `!byDataKey(document, "turn-" + seen)`,
			// What the page watches follows the render.
			`syncAttrs(cur, s);`, `readConfig();`,
			// A failed receipt is sent again on its own timer; the status poll keeps
			// its time through swaps; an untouched island's slots follow the render.
			`sendReceipt(id, seen, tries + 1)`, `if (!statusTimer || due < statusDue)`, `[data-swap-slot]`},
		"copy.js":    {`addEventListener("gofer:swapped", wireCopyButtons)`, `btn.goferCopyWired`},
		"comment.js": {`function approveButton()`, `addEventListener("gofer:swapped", updateApprove)`},
	} {
		src := read(name)
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s lacks %s", name, want)
			}
		}
	}
}

// A question names the GitHub item it was written about (item_key): sent once another
// item holds the thread's ID, it is refused and offered back to copy, never added to
// the other item's conversation. The same item, or a page from before the field, posts.
func TestThreadPostRefusesAnotherItem(t *testing.T) {
	high, low := readFixture()
	low.GitHub.IssueID = 200
	store := worklist.NewMemoryStore()
	store.Seed("u1", high, low)
	h := readHandler(store)
	before := len(low.Thread)

	written := low
	written.GitHub.IssueID = 100 // the item on screen when the message was written
	rec := postThread(h, url.Values{"id": {low.ID}, "content": {"Is it safe?"}, "item_key": {worklist.Identity(written)}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Is it safe?") || !strings.Contains(rec.Body.String(), "did not send it") {
		t.Fatalf("another item: status %d, body:\n%s", rec.Code, rec.Body.String())
	}
	if got := stored(t, store, low.ID); len(got.Thread) != before {
		t.Fatalf("the question was added to the other item's conversation: %d turns", len(got.Thread))
	}

	// A replacement the owner hid is still another item: the message comes back too,
	// not a redirect that drops it.
	hiddenStore := worklist.NewMemoryStore()
	hiddenLow := low
	hiddenLow.Meta.HiddenAt = readNow
	hiddenStore.Seed("u1", high, hiddenLow)
	rec = postThread(readHandler(hiddenStore), url.Values{"id": {low.ID}, "content": {"Is it safe?"}, "item_key": {worklist.Identity(written)}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Is it safe?") {
		t.Fatalf("hidden replacement: status %d, body:\n%s", rec.Code, rec.Body.String())
	}

	for i, key := range []string{worklist.Identity(low), ""} {
		if rec := postThread(h, url.Values{"id": {low.ID}, "content": {"Is it safe?"}, "item_key": {key}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("item_key %q: status %d", key, rec.Code)
		}
		if got := stored(t, store, low.ID); len(got.Thread) != before+i+1 {
			t.Fatalf("item_key %q: %d turns, want %d", key, len(got.Thread), before+i+1)
		}
	}
}

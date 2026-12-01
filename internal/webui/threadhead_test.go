package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// threadHead is the thread page's header: the item's row, up to the conversation.
func threadHead(t *testing.T, out string) string {
	t.Helper()
	i, j := strings.Index(out, `class="zz-thread-head"`), strings.Index(out, `class="zz-chat"`)
	if i < 0 || j < i {
		t.Fatalf("no thread header before the conversation:\n%s", out)
	}
	return out[i:j]
}

// The Discuss page opens with the item exactly as its radar row shows it (priority,
// waiting badge, GitHub labels in their colors, review button, CI, rank bar, axes and
// rationale), without the radar's own controls: no comment checkbox and no Discuss
// button. Its Hide returns to the thread.
func TestThreadHeaderIsTheRadarRow(t *testing.T) {
	a := strings.Repeat("a", 40)
	pr := worklist.WorkItem{ID: "github:o/r#1", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Number: 1, Repo: "o/r", Title: "A PR", URL: "https://github.com/o/r/pull/1", Author: "alice",
			LabelColors: map[string]string{"kind/bug": "d73a4a"},
			MyReview:    worklist.NewReviewMark(a, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), a),
			CI:          &worklist.CISummary{Passed: 2}},
		Signals: worklist.Signals{Labels: []string{"kind/bug", "legacy"}},
		Meta:    worklist.Metadata{Priority: "high", Rank: 0.8, Relevance: 0.9, Impact: 0.5, Engagement: 0.4, Urgency: 0.7, Rationale: "Review requested."},
	}
	radar := renderPage(t, pageData{View: "worklist", Items: []worklist.WorkItem{pr}, ConvEnabled: true, CommentConnected: true})
	thread := renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true, User: &session.User{ID: "u1"}})
	head := threadHead(t, thread)
	for _, want := range []string{
		`>A PR</a>`, "zz-reviewed", `<span>o/r #1</span>`, `title="Opened by alice"`,
		`<span class="Label zz-priority Label--danger">high</span>`,
		`<span class="Label zz-ghlabel ghl-d73a4a">kind/bug</span><span class="Label zz-ghlabel">legacy</span>`,
		`<li class="zz-ci-pass">`, `<div class="zz-bar"><span class="zz-w-80"></span></div>`,
		`Relevance <b>`, `Urgency <b>`, `<div class="zz-rationale">Review requested.</div>`,
		`name="back" value="thread"`, `>Hide</button>`,
	} {
		if !strings.Contains(head, want) {
			t.Errorf("thread header lacks %s:\n%s", want, head)
		}
		if want != `name="back" value="thread"` && !strings.Contains(radar, want) {
			t.Errorf("radar row lacks %s, so the two differ", want)
		}
	}
	for _, not := range []string{"zz-select", "zz-discuss", "data-search-title", `class="zz-rev"`} {
		if strings.Contains(head, not) {
			t.Errorf("thread header carries the radar's own %s:\n%s", not, head)
		}
	}
	if !strings.Contains(radar, "zz-select") || !strings.Contains(radar, "zz-discuss") || strings.Contains(radar, `name="back" value="thread"`) {
		t.Error("the radar row keeps its own controls and returns to the radar")
	}

	pr.Meta = worklist.Metadata{AwaitingRefresh: true}
	if head := threadHead(t, renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true})); !strings.Contains(head, "Waiting for the next refresh") || strings.Contains(head, "zz-bar") {
		t.Errorf("an item awaiting its refresh says so in place of a score:\n%s", head)
	}
}

// A hidden item's thread opens with its hidden-section row: greyscale, uncolored
// labels, no score, and Unhide back to the thread.
func TestThreadHeaderHiddenItem(t *testing.T) {
	pr := worklist.WorkItem{ID: "github:o/r#1", Type: worklist.TypePullRequest,
		GitHub:  worklist.GitHubRef{Number: 1, Repo: "o/r", Title: "A PR", LabelColors: map[string]string{"kind/bug": "d73a4a"}},
		Signals: worklist.Signals{Labels: []string{"kind/bug"}},
		Meta:    worklist.Metadata{HiddenAt: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)},
	}
	head := threadHead(t, renderPage(t, pageData{View: "thread", Item: pr, ItemHidden: true, Assistant: true}))
	for _, want := range []string{`zz-item zz-item--hidden`, `<span class="Label zz-ghlabel">kind/bug</span>`, `name="hidden" value="false"`, `name="back" value="thread"`, ">Unhide</button>", "Hidden from your radar until you unhide it"} {
		if !strings.Contains(head, want) {
			t.Errorf("hidden thread header lacks %s:\n%s", want, head)
		}
	}
	for _, not := range []string{"zz-priority", "zz-bar", "ghl-", "data-search-title"} {
		if strings.Contains(head, not) {
			t.Errorf("hidden thread header carries %s:\n%s", not, head)
		}
	}
}

// The handler scores the item as the radar does at read time (worklist.Resolve), so
// the two show one rank, and links the stylesheet for its labels' colors.
func TestThreadScoresLikeTheRadar(t *testing.T) {
	high, _ := readFixture()
	high.GitHub.LabelColors = map[string]string{"kind/bug": "d73a4a"}
	high.Signals.Labels = []string{"kind/bug"}
	store := worklist.NewMemoryStore()
	store.Seed("u1", high) // stored unscored
	h := readHandler(store)

	want := worklist.Rescore(high, readNow)
	if want.Priority == "" {
		t.Fatal("fixture should score")
	}
	head := threadHead(t, openThread(t, h, high.ID))
	if !strings.Contains(head, ">"+string(want.Priority)+"</span>") || strings.Contains(head, ">unranked</span>") {
		t.Errorf("thread header should show the radar's priority %q:\n%s", want.Priority, head)
	}
	if body := openThread(t, h, high.ID); !strings.Contains(body, `<link rel="stylesheet" href="/labels.css?c=d73a4a">`) {
		t.Error("thread page should link its labels' colors")
	}
}

// A retired item's thread stays reachable. Its header keeps the GitHub details but
// shows no gofer judgment: the radar leaves the item out, so it has no priority,
// waiting badge or score there, whatever Rescore would compute.
func TestThreadHeaderRetiredItemIsUnranked(t *testing.T) {
	closed := waitingPR("github:o/r#9", time.Now().Add(-48*time.Hour))
	closed.GitHub.State = "closed"
	closed.GitHub.LabelColors = map[string]string{"kind/bug": "d73a4a"}
	closed.Signals.Labels = []string{"kind/bug"}
	closed.Meta = worklist.Metadata{Priority: "medium", Rank: 0.5, Rationale: "Old reason.", CompletedAt: time.Now()}
	head := threadHead(t, renderPage(t, pageData{View: "thread", Item: closed, ConvEnabled: true}))
	for _, want := range []string{">Waiting PR</a>", "<span>o/r #9</span>", `ghl-d73a4a">kind/bug`, "No longer on your radar, so not ranked", ">Hide</button>"} {
		if !strings.Contains(head, want) {
			t.Errorf("retired thread header lacks %s:\n%s", want, head)
		}
	}
	for _, not := range []string{"zz-priority", "zz-waiting-badge", "zz-item--waiting", "zz-bar", "zz-axes", "Old reason."} {
		if strings.Contains(head, not) {
			t.Errorf("retired thread header shows %s:\n%s", not, head)
		}
	}
}

// A waiting item's row is drawn muted wherever it appears: the state is on the row,
// not on the radar's section around it.
func TestThreadHeaderWaitingItemIsMuted(t *testing.T) {
	item := waitingPR("github:o/r#9", time.Now().Add(-48*time.Hour))
	head := threadHead(t, renderPage(t, pageData{View: "thread", Item: item, ConvEnabled: true}))
	if !strings.Contains(head, `class="zz-item zz-item--waiting"`) || !strings.Contains(head, "zz-waiting-badge") {
		t.Errorf("a waiting item's thread header is drawn as the radar's waiting row:\n%s", head)
	}
	css, err := staticFS.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".zz-item--waiting { background:", ".zz-item--waiting .zz-bar span {"} {
		if !strings.Contains(string(css), want) {
			t.Errorf("app.css lacks %q", want)
		}
	}
	if strings.Contains(string(css), ".zz-waiting .zz-item") {
		t.Error("the waiting look must not depend on the radar's section")
	}
}

// After Unhide the thread shows "Waiting for the next refresh". It watches the
// refresh as the radar does (reload.js, version read before the item), so the open
// page reloads once a run ends, and offers a reload link without script. An item not
// awaiting a refresh does not watch.
func TestThreadWatchesTheRefreshItAwaits(t *testing.T) {
	ctx := context.Background()
	item := pr(1, "Unhidden PR")
	item.Meta.AwaitingRefresh = true
	mem := worklist.NewMemoryStore()
	mem.Seed(owner, item, pr(2, "Plain PR"))
	x := newHarness(t, mem)
	x.h.convEnabled = true
	thread := func(id string) string {
		rec := httptest.NewRecorder()
		x.h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+id, nil))
		return rec.Body.String()
	}

	page := thread(item.ID)
	w := x.watcherOf(page)
	if !strings.Contains(page, "Waiting for the next refresh<noscript> &middot; <a href=\"/items/thread?id=github%3Ao%2Fr%231\">Reload</a></noscript>") {
		t.Errorf("the awaiting header offers a reload link without script:\n%s", threadHead(t, page))
	}
	if strings.Contains(page, "http-equiv") {
		t.Errorf("the thread does not meta-refresh for the watch:\n%s", page)
	}
	if s := x.poll(w); s.Reload {
		t.Fatal("nothing ran yet")
	}
	x.d.set("Running")
	if n := ingest.NewRefresher(mem, x.ig, nil, time.Hour, nil).RefreshOnce(ctx); n != 1 {
		t.Fatalf("the tick dispatched %d runs", n)
	}
	x.d.set("Succeeded")
	if s := x.poll(w); !s.Reload {
		t.Fatalf("the open thread must reload once the refresh ends: %+v", s)
	}

	if plain := thread(pr(2, "").ID); strings.Contains(plain, "reload.js") {
		t.Error("a thread whose item awaits no refresh does not watch")
	}
}

// Both reloading scripts wait while any form control differs from what the page
// rendered (unsent text, a draft review's unchecked Approval box), except in a form
// marked data-reload-free (the title search, whose query is restored on load). reload.js
// saves the thread's place before reloading, and both stop once the page starts
// leaving, but not on a submit a form's own script cancelled (the title search's Enter).
func TestReloadScriptsKeepChoices(t *testing.T) {
	for _, name := range []string{"reload.js", "thread.js"} {
		b, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		js := string(b)
		for _, want := range []string{
			"return changed();", `c.form.hasAttribute("data-reload-free")`, "c.checked !== c.defaultChecked", "c.value !== c.defaultValue", "c.selectedIndex !== d",
			`addEventListener("beforeunload", leave)`, "if (!e.defaultPrevented)",
		} {
			if !strings.Contains(js, want) {
				t.Errorf("%s lacks %s", name, want)
			}
		}
		if strings.Contains(js, `addEventListener("submit", leave)`) {
			t.Errorf("%s stops polling on a cancelled submit", name)
		}
	}
	if b, _ := staticFS.ReadFile("static/reload.js"); !strings.Contains(string(b), `new Event("gofer:reload")`) {
		t.Error("reload.js does not let the thread save its place")
	}
	if b, _ := staticFS.ReadFile("static/thread.js"); !strings.Contains(string(b), `addEventListener("gofer:reload", save)`) {
		t.Error("thread.js does not save its place before reload.js reloads")
	}
	radar := renderPage(t, pageData{View: "worklist", Items: []worklist.WorkItem{pr(1, "A PR")}})
	if !strings.Contains(radar, `<form class="zz-search" role="search" data-search data-reload-free`) {
		t.Error("the title search's restored query must not hold the radar's reload")
	}
}

package webui

// Browser tests for the background swap (static/reload.js) of the radar and the
// Discuss thread. Each scenario renders a radar (or a thread, swapScenario.thread)
// before and after a refresh (or a reply landing) with the real handler, serves them
// with the page's real scripts, and runs headless Chrome on it. A scenario script,
// injected into the page, acts as the user would (focus, check, open a menu), asks
// for the refresh, and records what it finds; Go reads that back from the page Chrome
// dumps. Chrome runs with a virtual-time budget, so the scripts' waits and polls
// take no real time, and no Go dependency drives it (chrome_test.go runs it).
//
// Chrome or Chromium is found through GOFER_CHROME, then the usual names on PATH,
// then the macOS application. Without one the tests skip, unless
// GOFER_REQUIRE_BROWSER is set (make browser-test), when they fail.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/k8sorg"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

// chromePath is the browser the tests run, or "".
func chromePath() string {
	if p := os.Getenv("GOFER_CHROME"); p != "" {
		return p
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// browserPage is one render of the radar: its items, its project filter cookie
// (none for every project) and its owner.
type browserPage struct {
	items   []worklist.WorkItem
	cookie  *http.Cookie
	user    string
	members fakeMembers // the Kubernetes org roster this render reads; nil: the mark is off
	// lastRefresh, when set, is the scenario's lastRefresh for this render alone.
	lastRefresh time.Duration
	// settling says the render's refresh times may still change with no refresh in
	// flight (LastRefreshSettling), as the status poll then says too.
	settling bool
	// active says a refresh is in flight as this render reads it, and as the status
	// poll says while it is the current page.
	active bool
}

// swapScenario is a radar before and after a refresh, and what a user does across
// it. js is the body of an async function given T (swapHarness); it records each
// expectation with T.expect(name, ok). onReload runs instead if the page reloads.
type swapScenario struct {
	name          string
	before, after browserPage
	js            string
	onReload      string
	window        string // Chrome's window size, "1280,900" if empty
	// thread, when set, is the item whose Discuss thread the scenario renders (before
	// and after a reply lands, say) instead of the radar.
	thread string
	// commenter renders the pages (commenting connected, without Approve PR or
	// drafts, when nil).
	commenter Commenter
	// idlePoll is the refresh-status poll's idle interval in seconds ("1" if empty).
	idlePoll string
	// receiptFailures is how many read receipts the server fails (503) before it
	// takes one.
	receiptFailures int
	// status, when set, is a JS object {delay, body}: the page's refresh-status
	// answers arrive delay ms (page time) late, reading body. It is applied in the
	// page, since Chrome's virtual clock may not run while a request is pending.
	status string
	// itemRefresh offers each item's own refresh button (ItemRefresher).
	itemRefresh bool
	// lastRefresh, when set, is how long before the render the last whole refresh
	// started (RefreshHistory), for the refresh buttons' tooltips; with itemRefresh.
	lastRefresh time.Duration
	// lateSuccess renders the after page at the before page's refresh version, so
	// only its refresh times (each page's lastRefresh) differ, as when a success is
	// learned after its run counted as ended.
	lateSuccess bool
	// then, when set, is a third render, served after a second T.next().
	then *browserPage
	// sessions turns on work sessions (the box atop the radar), served by each
	// render's own handler.
	sessions bool
	// query is the radar's query string, as a redirect to it names it (Add Work's
	// outcome, say), which the page starts on and every render reads; none if empty.
	query string
}

// swapHarness is the scenario script's prologue. Results go on <html>, which no
// swap touches (a swap follows the body's attributes).
const swapHarness = `(function () {
  var results = {};
  var status = %STATUS%;
  if (status) {
    var realFetch = window.fetch;
    window.fetch = function (u, o) {
      var p = realFetch.call(window, u, o);
      if (String(u).indexOf("/items/refresh-status") !== 0) {
        return p;
      }
      return p.then(function () {
        return new Promise(function (r) {
          setTimeout(function () {
            r(new Response(JSON.stringify(status.body), { headers: { "Content-Type": "application/json" } }));
          }, status.delay);
        });
      });
    };
  }
  var swaps = 0, waiters = [];
  document.addEventListener("gofer:swapped", function () {
    swaps++;
    waiters.splice(0).forEach(function (f) { f(true); });
  });
  var T = window.T = {
    q: function (s) { return document.querySelector(s); },
    all: function (s) { return Array.prototype.slice.call(document.querySelectorAll(s)); },
    box: function (repo, n) { return document.querySelector('[aria-label="Select ' + repo + ' #' + n + ' for a comment"]'); },
    row: function (repo, n) { var b = T.box(repo, n); return b && b.closest(".zz-item"); },
    title: function (repo, n) { var r = T.row(repo, n); return r ? r.querySelector(".zz-title a").textContent : null; },
    next: function () { return fetch("/test/next"); },
    wait: function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); },
    swapped: function (ms) { return new Promise(function (r) { waiters.push(r); setTimeout(function () { r(false); }, ms); }); },
    swaps: function () { return swaps; },
    same: function () { return window.__same === 1; },
    noDupIds: function () {
      var seen = {};
      return T.all("[id]").every(function (e) { var i = e.getAttribute("id"); if (seen[i]) { return false; } seen[i] = 1; return true; });
    },
    anchor: function () {
      var r = T.all(".zz-item[id]").filter(function (e) { return e.getBoundingClientRect().bottom > 0; })[0];
      return r && { id: r.getAttribute("id"), top: r.getBoundingClientRect().top };
    },
    anchorKept: function (a) {
      var e = a && document.getElementById(a.id);
      return !!e && Math.abs(e.getBoundingClientRect().top - a.top) < 1;
    },
    scope: function (action) {
      var f = T.q('form[action="' + action + '"]');
      var s = f && f.querySelector("input[name=scope]");
      return f ? (s ? s.value : "*") : null;
    },
    turn: function (key) { return document.querySelector('[data-key="turn-' + key + '"]'); },
    receipts: function () { return fetch("/test/receipts").then(function (r) { return r.json(); }); },
    statusChecks: function () { return fetch("/test/status-checks").then(function (r) { return r.json(); }); },
    expect: function (name, ok) { results[name] = !!ok; },
  };
  var started = sessionStorage.getItem("gofer-test-started");
  sessionStorage.setItem("gofer-test-started", "1");
  (async function () {
    if (document.readyState !== "complete") {
      await new Promise(function (r) { window.addEventListener("load", r); });
    }
    try {
      if (started) {
        await (async function (T) { %ONRELOAD% })(T);
      } else {
        window.__same = 1;
        await (async function (T) { %SCENARIO% })(T);
      }
    } catch (e) {
      results["no script error: " + e] = false;
    }
    document.documentElement.setAttribute("data-test-result", JSON.stringify(results));
  })();
})();
`

// noReload is a scenario's onReload unless it expects one.
const noReload = `T.expect("the page is updated in place, never reloaded", false);`

var testResult = regexp.MustCompile(`data-test-result="([^"]*)"`)

// chromeAttempts is how many times a scenario runs Chrome before a crash fails it.
const chromeAttempts = 3

// runSwapScenario serves sc and runs Chrome on it, failing t on every expectation
// the scenario recorded as unmet. fixedAt is the time sc's items were built
// against: the handler's clock, however long the scenario waited to run. Only a Chrome that crashed before the scenario
// recorded its result is run again (on a fresh server): a result, met or not, is
// judged as it is, whatever Chrome did after writing it.
func runSwapScenario(t *testing.T, chrome string, fixedAt time.Time, sc swapScenario) {
	for attempt := 1; ; attempt++ {
		results, crash := swapAttempt(t, chrome, fixedAt, sc)
		if crash == nil {
			if len(results) == 0 {
				t.Fatal("the scenario checked nothing")
			}
			for name, ok := range results {
				if !ok {
					t.Errorf("%s: not so", name)
				}
			}
			return
		}
		if attempt == chromeAttempts {
			t.Fatalf("attempt %d of %d: %v", attempt, chromeAttempts, crash)
		}
		t.Logf("attempt %d of %d, running again: %v", attempt, chromeAttempts, crash)
	}
}

// swapAttempt serves sc and runs Chrome on it once, returning the results the
// scenario recorded, or why Chrome recorded none (it crashed or hung).
func swapAttempt(t *testing.T, chrome string, fixedAt time.Time, sc swapScenario) (map[string]bool, error) {
	// Two clocks. The items were built against fixedAt, so the handler judges them
	// at that time (a turn asked 10s before stays pending, whenever the scenario
	// runs). The refresh times the browser rewords against its own clock are
	// stamped from the real one, after the slot is taken, so waiting for Chrome
	// never ages them.
	slot := takeChromeSlot()
	defer slot.release()
	var revs []string       // each render's refresh times, named as RefreshStatus names them
	var handlers []*Handler // each render's handler, which serves its work session box
	render := func(p browserPage, done uint64) []byte {
		user := p.user
		if user == "" {
			user = "u1"
		}
		store := worklist.NewMemoryStore()
		store.Seed(user, p.items...)
		base := browserPipe{&recordPipeline{}, done, p.active}
		var pipe Pipeline = base
		if sc.itemRefresh {
			pipe = browserItemPipe{base}
			if last := cmp.Or(p.lastRefresh, sc.lastRefresh); last != 0 {
				at := time.Now().Add(-last)
				revs = append(revs, historyRev(at, nil))
				pipe = browserHistoryPipe{browserItemPipe{base}, at, p.settling}
			}
		}
		if sc.sessions {
			pipe = browserSessionPipe{base}
		}
		var opts []ModelOption // a work session's composer offers two models and Effort
		if sc.sessions {
			opts = []ModelOption{{Value: "c|m1", Label: "m1", Endpoint: "https://e", Model: "m1", Effort: true}, {Value: "c|m2", Label: "m2", Endpoint: "https://e", Model: "m2", Effort: true}}
		}
		h := New(fakeSessions{&session.User{ID: user, Provider: "github", Login: "octocat"}}, store,
			pipe, reconnectProviders{}, true, opts)
		h.UseWorkFinder(&fakeFinder{}) // Add Work is offered, as on a GitHub deployment
		if sc.sessions {
			h.UseWorkSessions(worksession.NewMemoryStore())
		}
		handlers = append(handlers, h)
		if sc.commenter != nil {
			h.UseCommenter(sc.commenter)
		} else {
			h.UseCommenter(&fakeCommenter{enabled: true, connected: true})
		}
		if p.members != nil {
			h.UseMemberships(p.members)
		}
		h.now = func() time.Time { return fixedAt }
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/"+queryOf(sc.query), nil)
		if sc.thread != "" {
			req = httptest.NewRequest(http.MethodGet, threadPath(sc.thread), nil)
		}
		if p.cookie != nil {
			req.AddCookie(p.cookie)
		}
		if sc.thread != "" {
			h.Thread(rec, req)
		} else {
			h.Index(rec, req)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("render: %d", rec.Code)
		}
		// Polls every second (virtual time), and the scenario script at the end of the
		// body, outside what a swap changes.
		idle := sc.idlePoll
		if idle == "" {
			idle = "1"
		}
		out := strings.Replace(rec.Body.String(), `data-idle-poll-secs="30"`, `data-idle-poll-secs="`+idle+`"`, 1)
		// Avatars come from this server (a fixture image), never GitHub's host, so a
		// scenario can count them without the network.
		out = strings.ReplaceAll(out, AvatarOrigin+"/", "/test/avatars/")
		return []byte(strings.Replace(out, "</body>", `<script src="/test/scenario.js"></script></body>`, 1))
	}
	afterDone := uint64(2)
	if sc.lateSuccess {
		afterDone = 1
	}
	pages := [][]byte{render(sc.before, 1), render(sc.after, afterDone)}
	current := []browserPage{sc.before, sc.after} // what the status poll describes, by version
	if sc.then != nil {
		pages = append(pages, render(*sc.then, 3))
		current = append(current, *sc.then)
	}
	onReload := sc.onReload
	if onReload == "" {
		onReload = noReload
	}
	status := sc.status
	if status == "" {
		status = "null"
	}
	script := strings.Replace(strings.Replace(swapHarness, "%SCENARIO%", sc.js, 1), "%ONRELOAD%", onReload, 1)
	script = strings.Replace(script, "%STATUS%", status, 1)

	var mu sync.Mutex
	version := 1
	var receipts []string // each read receipt the page sent, "id seen", failed or not
	statusChecks := 0
	assets := New(fakeSessions{nil}, worklist.NewMemoryStore(), &recordPipeline{}, reconnectProviders{}, false, nil)
	mux := http.NewServeMux()
	page := "GET /{$}"
	if sc.thread != "" {
		page = "GET /items/thread"
	}
	mux.HandleFunc("POST /items/thread/read", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		receipts = append(receipts, r.PostForm.Get("id")+" "+r.PostForm.Get("seen"))
		fail := len(receipts) <= sc.receiptFailures
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /test/receipts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(append([]string{}, receipts...))
	})
	mux.HandleFunc("GET /test/status-checks", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, statusChecks)
	})
	mux.HandleFunc(page, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		page := pages[version-1]
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})
	// A Hide or Unhide is the next render, reached as the real handler reaches it: a
	// redirect to the radar.
	mux.HandleFunc("POST /items/hide", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if version < len(pages) {
			version++
		}
		mu.Unlock()
		http.Redirect(w, r, radarReturn(r.FormValue("place")), http.StatusSeeOther)
	})
	mux.HandleFunc("GET /test/next", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if version < len(pages) {
			version++
		}
		mu.Unlock()
	})
	mux.HandleFunc("GET /sessions/panel", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := handlers[version-1]
		mu.Unlock()
		h.SessionPanel(w, r)
	})
	mux.HandleFunc("GET /test/scenario.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		w.Write([]byte(script))
	})
	mux.HandleFunc("GET /items/refresh-status", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := version
		statusChecks++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		done, _ := strconv.Atoi(r.URL.Query().Get("done"))
		reload, settling, active := v > done, false, current[v-1].active
		if sc.lateSuccess {
			// As RefreshStatus judges it: the page's refresh times against the current.
			reload = r.URL.Query().Has("history") && r.URL.Query().Get("history") != revs[v-1]
			settling = current[v-1].settling
		}
		fmt.Fprintf(w, `{"active":%t,"reload":%t,"settling":%t}`, active, reload, settling)
	})
	mux.Handle("GET /static/", assets.Static())
	mux.HandleFunc("GET /test/avatars/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(avatarPNG)
	})
	mux.HandleFunc("GET "+LabelStylesheetPath, func(w http.ResponseWriter, r *http.Request) {
		c := r.URL.Query().Get("c")
		switch {
		case strings.Contains(c, failingLabel):
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		case strings.Contains(c, slowLabel):
			time.Sleep(time.Second)
		}
		assets.LabelCSS(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	start := "/" + queryOf(sc.query)
	if sc.thread != "" {
		start = threadPath(sc.thread)
	}
	window := sc.window
	if window == "" {
		window = "1280,900"
	}
	out, stderr, err := runChrome(slot, chrome, "--headless", "--disable-gpu", "--no-first-run",
		"--no-default-browser-check", "--disable-extensions", "--window-size="+window,
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=60000", "--dump-dom", srv.URL+start)
	// The scenario sets its result once, when it is done, and Chrome dumps the page
	// before it shuts down: a result in the dump is the whole result, even when
	// Chrome's shutdown then failed (its teardown watchdog exits 2).
	m := testResult.FindSubmatch(out)
	if m == nil {
		if err != nil {
			return nil, fmt.Errorf("chrome: %v, with no result recorded; its stderr:\n%s", err, stderr)
		}
		t.Fatalf("the scenario recorded no result; page:\n%.2000s", out)
	}
	if err != nil {
		t.Logf("chrome: %v, after the scenario recorded its result", err)
	}
	var results map[string]bool
	if err := json.Unmarshal([]byte(html.UnescapeString(string(m[1]))), &results); err != nil {
		t.Fatalf("result: %v", err)
	}
	return results, nil
}

// queryOf is q as a URL's query, "?" and all, or "" for none.
func queryOf(q string) string {
	if q == "" {
		return ""
	}
	return "?" + q
}

// threadPath is the address of an item's Discuss thread.
func threadPath(id string) string { return "/items/thread?id=" + url.QueryEscape(id) }

// failingLabel and slowLabel are label colors whose stylesheet, in these tests,
// fails to load or loads slowly.
const (
	failingLabel = "badbad"
	slowLabel    = "abc123"
)

type browserPipe struct {
	*recordPipeline
	done   uint64
	active bool // a refresh is in flight as the render reads it
}

func (p browserPipe) LocalRefreshState(string) (uint64, bool) { return p.done, p.active }

// browserItemPipe offers each item's own refresh, none of them running.
type browserItemPipe struct{ browserPipe }

// The handler finds the item refresh by a type assertion, which a drifted signature
// would fail silently (no button rendered): hold the double to the interface.
var _ ItemRefresher = browserItemPipe{}

func (browserItemPipe) RefreshItem(context.Context, string, string) error { return nil }
func (browserItemPipe) LocalItemRefresh(string) []string                  { return nil }

// browserHistoryPipe is browserItemPipe that knows when the last whole refresh
// started.
type browserHistoryPipe struct {
	browserItemPipe
	at       time.Time
	settling bool // the times may still change with no refresh in flight
}

var _ RefreshHistory = browserHistoryPipe{}

func (p browserHistoryPipe) LastRefresh(string) (time.Time, map[string]time.Time) { return p.at, nil }

func (p browserHistoryPipe) LastRefreshSettling(string) bool { return p.settling }

// browserSessionPipe dispatches work session turns (nothing runs).
type browserSessionPipe struct{ browserPipe }

var _ SessionDispatcher = browserSessionPipe{}

func (browserSessionPipe) ConverseSession(context.Context, string, string, string, string, string) error {
	return nil
}
func (browserSessionPipe) SessionRunning(context.Context, string, string, string, bool) bool {
	return false
}

func (p browserPipe) RefreshState(context.Context, string) (uint64, bool, error) {
	return p.done, false, nil
}

func TestRadarSwapInBrowser(t *testing.T) {
	chrome := chromePath()
	if chrome == "" {
		if os.Getenv("GOFER_REQUIRE_BROWSER") != "" {
			t.Fatal("no Chrome or Chromium found (set GOFER_CHROME)")
		}
		t.Skip("no Chrome or Chromium found (set GOFER_CHROME to run the browser tests)")
	}
	now := time.Now()
	pr := func(repo string, n int, title string, rank float64, labels ...string) worklist.WorkItem {
		colors := map[string]string{}
		for _, l := range labels {
			colors[l] = map[string]string{"bug": "d73a4a", "oops": failingLabel, "slow": slowLabel}[l]
		}
		return worklist.WorkItem{
			ID: fmt.Sprintf("github:%s#%d", repo, n), Source: "github", Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: title, State: "open",
				URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n), LabelColors: colors},
			Signals: worklist.Signals{Labels: labels},
			// A thread, so Reset Conversations is offered.
			Thread: []worklist.Message{{Role: worklist.RoleUser, Content: "hi", At: now}},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: rank, Rationale: "r"},
		}
	}
	hidden := func(it worklist.WorkItem) worklist.WorkItem {
		worklist.HideItem(&it, now)
		return it
	}
	// hiddenRows is eight hidden PRs in repo, hidden a minute apart; all but shown,
	// which is on the radar (unhidden).
	hiddenRows := func(repo string, shown int) []worklist.WorkItem {
		var out []worklist.WorkItem
		for i := 1; i <= 8; i++ {
			it := pr(repo, i, fmt.Sprintf("Hidden %d", i), 0.2)
			if i != shown {
				worklist.HideItem(&it, now.Add(-time.Duration(i)*time.Minute))
			}
			out = append(out, it)
		}
		return out
	}
	closed := func(it worklist.WorkItem) worklist.WorkItem {
		it.GitHub.State = "closed"
		it.Meta.CompletedAt = now
		return it
	}
	waiting := func(n int, title string) worklist.WorkItem {
		it := waitingPR(fmt.Sprintf("github:o/b#%d", n), now.Add(-time.Hour))
		it.Source, it.GitHub.Repo, it.GitHub.Number, it.GitHub.Title, it.GitHub.State = "github", "o/b", n, title, "open"
		return it
	}
	// many is fourteen PRs across o/b and o/c, titled "PR <n> <gen>".
	many := func(gen string, extra ...worklist.WorkItem) []worklist.WorkItem {
		out := append([]worklist.WorkItem{}, extra...)
		for i := 1; i <= 14; i++ {
			out = append(out, pr([]string{"o/b", "o/c"}[i%2], i, fmt.Sprintf("PR %d %s", i, gen), 1-float64(i)/30, "bug"))
		}
		return out
	}
	// One path, two GitHub items: the original, and another item GitHub put at its
	// repository and number (the same row ID, another issue ID).
	heldOriginal := pr("o/b", 77, "Original at 77", 0.95, "bug")
	heldOriginal.GitHub.IssueID = 7701
	heldReplacement := pr("o/b", 77, "Replacement at 77", 0.95, "bug")
	heldReplacement.GitHub.IssueID = 7702
	without := func(items []worklist.WorkItem, id string) []worklist.WorkItem {
		var out []worklist.WorkItem
		for _, it := range items {
			if it.ID != id {
				out = append(out, it)
			}
		}
		return out
	}
	waits := func() []worklist.WorkItem {
		var out []worklist.WorkItem
		for i := 1; i <= 6; i++ {
			w := waiting(200+i, fmt.Sprintf("Waiting %d", i))
			w.Meta = worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5 - float64(i)/100}
			out = append(out, w)
		}
		return out
	}
	a1, b2, c3 := pr("o/a", 1, "A one", 0.9), pr("o/b", 2, "B two", 0.8), pr("o/c", 3, "C three", 0.7)
	unreviewed := pr("o/b", 1, "Only PR", 0.9)
	unreviewed.Thread = nil // so Review all PRs offers it
	// parent references o/r#9 (read-only: not on the radar); after the refresh it
	// references o/r#8 first too.
	parent := func(repo string, nums ...int) worklist.WorkItem {
		it := pr("o/r", 1, "Parent", 0.9)
		refs := &worklist.RefList{}
		for _, n := range nums {
			refs.Refs = append(refs.Refs, worklist.RefKey{Repo: repo, Number: n})
			it.GitHub.RefInfo = append(it.GitHub.RefInfo, worklist.RefSummary{Repo: repo, Number: n, Type: worklist.TypeIssue,
				Title: fmt.Sprintf("Context %d", n), State: "open"})
		}
		it.GitHub.CommentRefs = refs
		return it
	}
	moved := waiting(3, "PR 3 now waiting")
	moved.ID, moved.GitHub.Repo = "github:o/c#3", "o/c"
	moved.Meta = worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.98}
	newWait := waiting(300, "Waiting new")
	newWait.Meta = worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.99}

	// justAdded is an item Add Work put on the radar: awaiting its refresh, then
	// ranked (or waiting) once the refresh writes it back.
	justAdded := pr("o/x", 50, "Added one", 0)
	justAdded.Thread, justAdded.AddedAt, justAdded.GitHub.IssueID = nil, now, 5050
	justAdded.Meta = worklist.Metadata{AwaitingRefresh: true}
	addedRanked := pr("o/x", 50, "Added one", 0.1)
	addedRanked.AddedAt, addedRanked.GitHub.IssueID = now, 5050
	addedWaiting := waiting(50, "Added one")
	addedWaiting.ID, addedWaiting.GitHub.Repo, addedWaiting.AddedAt, addedWaiting.GitHub.IssueID = "github:o/x#50", "o/x", now, 5050
	addedWaiting.Meta = worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.4}
	addedQuery := addQuery("new", "o/x#50", "gh-5050").Encode()
	// An item already on the radar, which Add Work's notice links, and another GitHub
	// item put at its path since.
	noticed := pr("o/r", 1, "Original issue", 0.5)
	noticed.GitHub.IssueID, noticed.AddedAt = 101, now
	replacedAt := pr("o/r", 1, "Replacement issue", 0.5)
	replacedAt.GitHub.IssueID = 202
	noticeQuery := addQuery("already", "o/r#1", "gh-101").Encode()
	// The same added item, labeled bug (which the label filter selects), then docs.
	bugAdded, docsAdded := addedRanked, addedRanked
	bugAdded.Signals.Labels, docsAdded.Signals.Labels = []string{"bug"}, []string{"docs"}

	scenarios := []swapScenario{{
		name:   "an added item stays pinned once above the ranked list as its refresh lands",
		query:  addedQuery,
		before: browserPage{items: many("gen1", justAdded)},
		after:  browserPage{items: many("gen2", addedRanked)},
		js: `
			var pinned = function () { return T.q('[data-key="pinned"] [data-key="group-github:o/x#50"]'); };
			var first = function () { return document.querySelector("[data-key^='group-']"); };
			T.expect("the added item is pinned first", !!pinned() && first() === pinned());
			T.expect("it waits for its refresh", pinned().textContent.indexOf("Waiting for the next refresh") >= 0);
			T.expect("no notice beside it", !T.q(".zz-addwork-note"));
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("without reloading", T.same());
			T.expect("it stays pinned first", !!pinned() && first() === pinned());
			T.expect("it is shown once", document.querySelectorAll('[data-key="group-github:o/x#50"]').length === 1);
			T.expect("its ranking fills in", pinned().textContent.indexOf("Waiting for the next refresh") < 0 && !!pinned().querySelector(".zz-bar"));
			T.expect("the ranked list updates", !!T.q('[data-search-title="PR 1 gen2"]'));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "a title search counts the pinned added item but never hides it",
		query:  addedQuery,
		before: browserPage{items: many("gen1", justAdded)},
		after:  browserPage{items: many("gen2", addedRanked)},
		js: `
			var s = T.q("[data-search-input]");
			var search = function (q) { s.value = q; s.dispatchEvent(new Event("input")); };
			var count = function () { return T.q("[data-search-count]").textContent; };
			var shown = function () { var g = T.q('[data-key="pinned"] .zz-group'); return !!g && g.getClientRects().length > 0; };
			search("PR 1");
			T.expect("the search applies to the ranked rows", T.q('[data-search-title="PR 2 gen1"]').hidden);
			T.expect("the pinned item stays shown when it does not match", shown());
			T.expect("and is not counted", count().indexOf("Added one") < 0 && count() === T.all('[data-search-title^="PR 1"]').length + " items match your search");
			search("Added one");
			T.expect("a match on the pinned item alone counts it", count() === "1 item matches your search");
			T.expect("and says nothing about no matches", T.q("[data-search-empty]").hidden);
			search("zzz");
			T.expect("a search matching nothing still shows it", shown() && count() === "0 items match your search");
			search("Added one");
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("it stays shown and counted after the refresh", shown() && count() === "1 item matches your search" && T.q("[data-search-empty]").hidden);`,
	}, {
		name:     "a held pinned item waits for the swap that takes it out of the filters",
		query:    addedQuery,
		sessions: true,
		before:   browserPage{items: many("gen1", bugAdded), cookie: labelCookie("bug")},
		after:    browserPage{items: many("gen2", docsAdded), cookie: labelCookie("bug")},
		js: `
			T.expect("in the filters before", !!T.q('[data-key="pinned"] [data-member]') && !!T.q('[data-key="pinned"] [data-comment-item]'));
			var link = T.q('[data-key="pinned"] a.zz-discuss'); link.focus();
			await T.next();
			T.expect("no swap while the row is held", !(await T.swapped(3000)));
			T.expect("its checkbox is the render's still", !!T.q('[data-key="pinned"] [data-comment-item]'));
			link.blur();
			T.expect("the swap once it is let go", await T.swapped(8000));
			T.expect("now out of the filters", T.q('[data-key="pinned"]').getAttribute("data-pin-scope") === "out");
			T.expect("no checkbox", !T.q('[data-key="pinned"] [data-comment-item]'));
			T.expect("no work session member", !T.q('[data-key="pinned"] [data-member]'));
			await T.wait(2000);
			T.expect("the work session is not behind", !T.q('[data-session-panel][data-state="behind"]'));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "a focused notice link goes with a swap that finds another item at its path",
		query:  noticeQuery,
		before: browserPage{items: []worklist.WorkItem{noticed}},
		after:  browserPage{items: []worklist.WorkItem{replacedAt}},
		js: `
			var link = T.q(".zz-addwork-note a"); link.focus();
			T.expect("the notice links the thread", !!link && document.activeElement === link);
			await T.next();
			T.expect("the swap does not wait for the focus", await T.swapped(8000));
			T.expect("the replacement is on screen", T.title("o/r", 1) === "Replacement issue");
			T.expect("the notice no longer links a thread", !T.q(".zz-addwork-note a"));
			T.expect("the focus stays on the notice", document.activeElement === T.q(".zz-addwork-note"));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "a focused notice link stays focused across a swap that keeps it",
		query:  noticeQuery,
		before: browserPage{items: []worklist.WorkItem{noticed}},
		after:  browserPage{items: []worklist.WorkItem{noticed}},
		js: `
			var link = T.q(".zz-addwork-note a"); link.focus();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			var now = T.q(".zz-addwork-note a");
			T.expect("the notice still links the thread", !!now && now.getAttribute("href").indexOf("item=gh-101") >= 0);
			T.expect("and its link keeps the focus", document.activeElement === now);`,
	}, {
		name:   "an added item that turns out to be waiting stays pinned, not in Waiting on others",
		query:  addedQuery,
		before: browserPage{items: many("gen1", justAdded)},
		after:  browserPage{items: many("gen2", addedWaiting)},
		js: `
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("it stays pinned", !!T.q('[data-key="pinned"] [data-key="group-github:o/x#50"]'));
			T.expect("the Waiting section does not repeat it", !T.q('[data-key="waiting"] [data-key="group-github:o/x#50"]'));
			T.expect("it is shown once", document.querySelectorAll('[data-key="group-github:o/x#50"]').length === 1);
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "in place",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2", pr("o/b", 99, "Brand new", 0.99, "bug"))},
		js: `
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			T.q("details[data-compose]").open = true;
			var key = T.q("#zz-bulk-comment input[name=key]").value;
			window.scrollTo(0, 400); var a = T.anchor();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("without reloading", T.same());
			T.expect("a new item appears", !!T.q('[data-search-title="Brand new"]'));
			T.expect("rows update", T.title("o/c", 1) === "PR 1 gen2");
			T.expect("the search stays and applies to the new rows", s.value === "PR 1" && T.q('[data-search-title="PR 2 gen2"]').hidden && !T.q('[data-search-title="PR 1 gen2"]').hidden);
			T.expect("the open comment box stays open", T.q("details[data-compose]").open);
			T.expect("an untouched comment form takes the new render's key", T.q("#zz-bulk-comment input[name=key]").value !== key);
			T.expect("the row on screen keeps its place", T.anchorKept(a));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:     "the work session box follows the search and keeps typed text through a swap",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen2", pr("o/b", 99, "PR 1 brand new", 0.99, "bug"))},
		js: `
			var about = function (n) { return T.q("[data-session-box]").textContent.indexOf("about the " + n + " items") >= 0; };
			var search = function () { var i = T.q("[data-session-box] input[name=q]"); return i && i.value; };
			T.expect("the radar shows the box for its 14 items", about(14));
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1500);
			T.expect("the box follows the search", search() === "pr 1" && about(6));
			T.expect("its form names the search", T.q("[data-session-box] input[name=q]").value === "pr 1");
			var ta = T.q("[data-session-box] textarea"); ta.focus(); ta.value = "draft question";
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			await T.wait(2500);
			T.expect("the box keeps the typed text", T.q("[data-session-box] textarea").value === "draft question" && about(6));
			T.q("[data-session-box] textarea").value = ""; ta.blur();
			await T.wait(3000);
			T.expect("once the text is gone the box catches up with the refresh", about(7) && search() === "pr 1");
			T.expect("without reloading", T.same());
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:     "the work session box offers no composer about rows the page does not show yet",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen2", pr("o/b", 99, "PR 1 brand new", 0.99, "bug"))},
		js: `
			var box = T.q("[data-session-box]");
			var matching = function () {
				var q = T.q("[data-search-input]").value.trim().toLowerCase();
				return T.all("[data-member]").filter(function (el) { return !box.contains(el) && (!q || el.getAttribute("data-member-title").toLowerCase().indexOf(q) >= 0); }).length;
			};
			var about = function () { var m = box.textContent.match(/about the (\d+) items?/); return m ? +m[1] : -1; };
			var broken = false, sawBehind = false;
			new MutationObserver(function () {
				var p = T.q("[data-session-panel]");
				if (p && p.getAttribute("data-state") === "behind") { sawBehind = true; }
				if (box.querySelector("textarea[name=content]") && about() !== matching()) { broken = true; }
			}).observe(box, { childList: true, subtree: true });
			await T.next(); // gofer has a new matching item; the page does not show it yet
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(6000);
			T.expect("the box said the page was behind", sawBehind);
			T.expect("the radar was swapped in, and the box is about the rows it shows", matching() === 7 && about() === 7);
			T.expect("the box never offered a session about other rows than shown", !broken);
			T.expect("without reloading", T.same());`,
	}, {
		name:     "the work session box follows a filter a swap changed",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen2"), cookie: filterCookie("o/b")},
		js: `
			var about = function () { var m = T.q("[data-session-box]").textContent.match(/about the (\d+) items?/); return m ? +m[1] : -1; };
			T.expect("the box is about the 14 items of every project", about() === 14);
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			await T.wait(2000);
			var scope = T.q("[data-session-box] form[data-session-form] input[name=scope]");
			T.expect("the box was read again for the project the radar shows now", !!scope && about() === 7 && T.all("[data-member]").length === 7);
			T.expect("without reloading", T.same());`,
	}, {
		name:     "an unsent work session message survives a search that selects nothing",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "zzz"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			T.expect("the box waits while the user has typed", T.q("[data-session-box] textarea[name=content]").value === "keep me");
			T.q("[data-session-box] form[data-session-form]").requestSubmit();
			await T.wait(1500);
			var held = T.q("[data-session-unsent] textarea");
			T.expect("with no session to send it to, the text stays on screen, marked unsent", !T.q("[data-session-box] textarea[name=content]") && !!held && held.value === "keep me");
			s.value = ""; s.dispatchEvent(new Event("input"));
			await T.wait(1500);
			var back = T.q("[data-session-box] textarea[name=content]");
			T.expect("once a box can take it, the text goes back into the composer", !!back && back.value === "keep me" && !T.q("[data-session-unsent]"));
			T.expect("nothing was sent and the page stayed", T.same());`,
	}, {
		name:     "a held row of an item replaced at its path keeps the work session box from offering the replacement",
		sessions: true,
		before:   browserPage{items: many("gen1", heldOriginal)},
		after:    browserPage{items: many("gen2", heldReplacement)},
		js: `
			var cb = T.box("o/b", 77); cb.click(); // checked: the swap keeps its row whole
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			await T.wait(2500);
			T.expect("the held row still shows the original item", T.title("o/b", 77) === "Original at 77");
			var p = T.q("[data-session-panel]");
			T.expect("the box offers no session while the page shows the original", p.getAttribute("data-state") === "behind" && !T.q("[data-session-box] textarea[name=content]"));
			T.box("o/b", 77).click(); // let go
			T.expect("letting go catches up", await T.swapped(8000));
			await T.wait(2500);
			T.expect("then the box offers a session about the replacement the page shows", T.title("o/b", 77) === "Replacement at 77" && !!T.q("[data-session-box] textarea[name=content]"));
			T.expect("without reloading", T.same());`,
	}, {
		name:     "an edit made while the work session box is read again is kept",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "first";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // the box is read for the search first
			ta.value = "first, amended"; // typed while that read is out
			await T.wait(1500);
			var now = T.q("[data-session-box] textarea[name=content]");
			T.expect("the new box is about the search", T.q("[data-session-box]").textContent.indexOf("about the 6 items") >= 0);
			T.expect("it holds the text as it was when the read landed", !!now && now.value === "first, amended");
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "the work session box keeps the chosen model and effort through a refresh",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen2")},
		js: `
			var pick = function (name) { return T.q('[data-session-box] form[data-session-form] select[name="' + name + '"]'); };
			pick("choice").value = "c|m2"; pick("effort").value = "max";
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			await T.wait(2500);
			T.expect("the box was read again", T.q("[data-session-box]").textContent.indexOf("about the 14 items") >= 0);
			T.expect("it keeps the chosen model and effort", pick("choice").value === "c|m2" && pick("effort").value === "max");`,
	}, {
		name:     "the chosen model and effort stay with an unsent work session message",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var pick = function (name) { return T.q('[data-session-box] form[data-session-form] select[name="' + name + '"]'); };
			pick("choice").value = "c|m2"; pick("effort").value = "max";
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "zzz"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			T.q("[data-session-box] form[data-session-form]").requestSubmit();
			await T.wait(1500);
			T.expect("with no session to send it to, the text is held unsent", !pick("choice") && !!T.q("[data-session-unsent]"));
			s.value = ""; s.dispatchEvent(new Event("input"));
			await T.wait(1500);
			var back = T.q("[data-session-box] textarea[name=content]");
			T.expect("the text comes back into the composer", !!back && back.value === "keep me");
			T.expect("with the model and effort chosen for it", pick("choice").value === "c|m2" && pick("effort").value === "max");`,
	}, {
		name:     "a search changed while a send reads the work session box again is followed",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			// Hold the box's next read open until released, as a slow network would (a
			// pending fetch would stop the test's virtual clock; a held promise does not).
			var hold = false, release = null, orig = window.fetch;
			window.fetch = function (u, o) {
				if (hold && String(u).indexOf("/sessions/panel") >= 0) {
					hold = false;
					return new Promise(function (r) { release = function () { r(orig(u, o)); }; });
				}
				return orig(u, o);
			};
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "zzz"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			hold = true;
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // reads the box for "zzz", held
			s.value = "PR 1"; s.dispatchEvent(new Event("input")); // while that read is out
			await T.wait(5000); // every check the page has pending runs, and finds a read under way
			T.expect("the send's read was held open", !!release);
			release();
			await T.wait(2500);
			var now = T.q("[data-session-box] textarea[name=content]");
			T.expect("the box is about the search the page shows", T.q("[data-session-box]").textContent.indexOf("about the 6 items") >= 0);
			T.expect("with a composer holding the text", !!now && now.value === "keep me");
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "a deleted work session stops the box polling and says so",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			// Put a session's own page box in place, pending, for a session no longer
			// stored (deleted in another tab), and count the box's reads.
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0) { reads++; }
				return orig(u, o);
			};
			var box = T.q("[data-session-box]");
			box.innerHTML = '<section class="zz-session" data-session-panel data-mode="page" data-state="ready" data-id="0123456789abcdef0123456789abcdef" data-pending="1">' +
				'<div class="zz-msg zz-msg--agent zz-pending">Working on a reply</div>' +
				'<form data-session-form><textarea name="content"></textarea></form></section>';
			document.dispatchEvent(new Event("gofer:swapped")); // the box reads itself again
			await T.wait(12000);
			T.expect("the box read the session once and stopped", reads === 1);
			T.expect("it says the session was deleted, linking back", /was deleted/.test(box.textContent) && !!T.q('[data-session-box] a[href="/sessions"]') && !/Working on a reply/.test(box.textContent));`,
	}, {
		name:     "work sessions turned off take the radar box's Send away and keep the text",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			// The box's reads answer 404 from now on, as when work sessions are turned off.
			var orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0) { return Promise.resolve(new Response("", { status: 404 })); }
				return orig(u, o);
			};
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1000); // the box waits while the user has typed
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // the box is read for the search first
			await T.wait(1000);
			var box = T.q("[data-session-box]");
			T.expect("no Send is left to post into nothing", !T.q("[data-session-box] form[data-session-form]") && !T.q("[data-session-box] textarea[name=content]"));
			T.expect("the box says work sessions are not available", /not available/.test(box.textContent));
			var held = T.q("[data-session-unsent] textarea");
			T.expect("the text written there is kept to copy", !!held && held.value === "keep me");
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "a failed work session box read is tried again with nothing pending",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			// The box's first two reads fail (503: the search's own read, and the one
			// the search's debounce makes); later ones answer.
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0 && ++reads <= 2) {
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			var about = function (n) { return T.q("[data-session-box]").textContent.indexOf("about the " + n + " items") >= 0; };
			T.expect("the box starts about every row", about(14) && !T.q("[data-session-panel][data-pending]"));
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(6000);
			T.expect("the box was read again after the failures", reads >= 3);
			T.expect("and is about the search the page shows", about(6) && !!T.q("[data-session-box] textarea[name=content]"));`,
	}, {
		name:     "a Send's failed read of the work session box is tried again with the draft kept",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var about = function (n) { return T.q("[data-session-box]").textContent.indexOf("about the " + n + " items") >= 0; };
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1000); // no read while the user has typed
			// Send reads the box for the search first; that read fails once (503).
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0 && ++reads === 1) {
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			T.q("[data-session-box] form[data-session-form]").requestSubmit();
			await T.wait(5000);
			var now = T.q("[data-session-box] textarea[name=content]");
			T.expect("the read was tried again", reads >= 2);
			T.expect("the box is about the search the page shows", about(6));
			T.expect("with the draft still in the composer", !!now && now.value === "keep me");
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "a search update right after Send keeps Send's retry of the work session box",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var about = function (n) { return T.q("[data-session-box]").textContent.indexOf("about the " + n + " items") >= 0; };
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0 && ++reads === 1) {
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(100); // Send before the search's own (debounced) read
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // fails once
			await T.wait(6000);
			var now = T.q("[data-session-box] textarea[name=content]");
			T.expect("Send's read was tried again", reads >= 2);
			T.expect("the box is about the search the page shows", about(6));
			T.expect("with the draft still in the composer", !!now && now.value === "keep me");
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "a newer read of the work session box cancels the retry of an older one",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0 && ++reads === 1) {
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // fails: a retry in 2s
			await T.wait(200);
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // read again at once: it answers
			await T.wait(300);
			s.focus(); // the user goes back to the search
			await T.wait(5000);
			T.expect("no third read: the newer read took over from the retry (" + reads + " reads)", reads === 2);
			T.expect("focus stays in the search", document.activeElement === s);
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "a retry that replaces the work session box keeps the caret in the draft",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			var reads = 0, orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0 && ++reads === 1) {
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			var ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.value = "keep me here";
			var s = T.q("[data-search-input]"); s.value = "PR 1"; s.dispatchEvent(new Event("input"));
			await T.wait(1000);
			T.q("[data-session-box] form[data-session-form]").requestSubmit(); // fails: a retry in 2s
			await T.wait(200);
			ta = T.q("[data-session-box] textarea[name=content]"); ta.focus(); ta.setSelectionRange(5, 7); // back to editing, mid-draft
			await T.wait(4000);
			var now = T.q("[data-session-box] textarea[name=content]");
			T.expect("the retry replaced the box", reads >= 2 && T.q("[data-session-box]").textContent.indexOf("about the 6 items") >= 0);
			T.expect("the draft keeps the focus", !!now && document.activeElement === now && now.value === "keep me here");
			T.expect("and its selection (" + (now && now.selectionStart) + "-" + (now && now.selectionEnd) + ")", !!now && now.selectionStart === 5 && now.selectionEnd === 7);
			T.expect("nothing was sent", T.same());`,
	}, {
		name:     "failed reads of a pending work session back off without the reply poll",
		sessions: true,
		before:   browserPage{items: many("gen1")},
		after:    browserPage{items: many("gen1")},
		js: `
			// A session's own page box, a reply pending, whose every read fails (503).
			var at = [], orig = window.fetch;
			window.fetch = function (u, o) {
				if (String(u).indexOf("/sessions/panel") >= 0) {
					at.push(performance.now());
					return Promise.resolve(new Response("", { status: 503 }));
				}
				return orig(u, o);
			};
			T.q("[data-session-box]").innerHTML = '<section class="zz-session" data-session-panel data-mode="page" data-state="ready" data-id="0123456789abcdef0123456789abcdef" data-pending="1">' +
				'<div class="zz-msg zz-msg--agent zz-pending">Working on a reply</div></section>';
			document.dispatchEvent(new Event("gofer:swapped")); // the box reads itself
			await T.wait(15000);
			var gaps = [];
			for (var i = 1; i < at.length; i++) { gaps.push(Math.round((at[i] - at[i - 1]) / 1000)); }
			T.expect("reads back off 2s, 4s, 8s (gaps " + gaps.join(",") + ")", gaps.length === 3 && gaps[0] === 2 && gaps[1] === 4 && gaps[2] === 8);`,
	}, {
		name:   "a focused bulk button keeps its action",
		before: browserPage{items: []worklist.WorkItem{unreviewed, pr("o/b", 90, "Threaded", 0.2)}},
		after:  browserPage{items: []worklist.WorkItem{pr("o/b", 90, "Threaded", 0.2)}},
		js: `
			var b = T.q('form[action="/items/review-all"] button'); b.focus();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			var a = document.activeElement;
			T.expect("the focused button still reads Review all PRs and posts there", a === b && /Review all PRs/.test(a.textContent) && a.form.getAttribute("action") === "/items/review-all");
			var reset = T.q('form[action="/items/reset-conversations"]');
			T.expect("Reset Conversations stays its own form", !!reset && reset !== a.form);
			T.expect("the gone item is gone", !T.box("o/b", 1));
			b.blur();
			T.expect("letting go catches up", await T.swapped(8000));
			T.expect("the stale Review all PRs form goes", !T.q('form[action="/items/review-all"]'));`,
	}, {
		name:   "another account reloads",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2"), user: "u2"},
		js: `
			T.box("o/c", 1).click();
			T.q("details[data-compose]").open = true;
			await T.next();
			await T.wait(10000);
			T.expect("another account's radar reloads the page", false);`,
		onReload: `
			T.expect("another account's radar reloads the page", document.body.getAttribute("data-account") === "u2");
			T.expect("nothing checked carries over", T.all("[data-comment-item]:checked").length === 0);
			T.expect("the comment box is not kept", !T.q("details[data-compose]").open);`,
	}, {
		name:   "a held row and an edited filter stay whole",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2", pr("o/a", 50, "New project", 0.99, "bug"))},
		js: `
			var d = T.q('details[data-key="filter-projects"]'); d.open = true;
			d.querySelector('input[value="o/b"]').click(); d.open = false;
			var cb = T.box("o/b", 2); cb.focus(); var v = cb.value;
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("the focused row stays whole, its checkbox with its row", T.title("o/b", 2) === "PR 2 gen1" && T.box("o/b", 2).value === v && document.activeElement === cb);
			T.expect("other rows update", T.title("o/c", 1) === "PR 1 gen2");
			T.expect("the edited filter keeps each option with its label", T.all('details[data-key="filter-projects"] label.zz-filter-opt').every(function (l) {
				var n = l.querySelector(".zz-filter-name"), i = l.querySelector("input");
				return !n || n.textContent === i.value;
			}));
			T.expect("no filter option is duplicated", T.all('input[name=project][value="o/b"]').length === 1);
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "a focused Hide keeps its row",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2")},
		js: `
			var row = T.row("o/b", 4), hide = row.querySelector('form[action="/items/hide"] button'); hide.focus();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("the row stays, with one Hide", T.row("o/b", 4) === row && row.querySelectorAll('form[action="/items/hide"]').length === 1 && document.activeElement === hide);
			T.expect("one Hide per row", T.all('form[action="/items/hide"]').length === T.all(".zz-item").length);
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		// Hide reloads the radar (a redirect); the row after the hidden one opens where
		// the hidden one was, not the page's top.
		name:   "Hide keeps the radar's place",
		before: browserPage{items: append(many("gen1"), waits()...)},
		after:  browserPage{items: append(append(without(many("gen1"), "github:o/b#6"), hidden(pr("o/b", 6, "PR 6 gen1", 1-6.0/30, "bug"))), waits()...)},
		js: `
			var row = T.row("o/b", 6);
			window.scrollBy(0, row.getBoundingClientRect().top - 300);
			sessionStorage.setItem("gofer-test-top", String(row.getBoundingClientRect().top));
			sessionStorage.setItem("gofer-test-y", String(window.scrollY));
			T.expect("the page is scrolled", window.scrollY > 0);
			// click() is a click with no pointer (detail 0), as Enter or Space on the button.
			var hide = row.querySelector('form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var top = Number(sessionStorage.getItem("gofer-test-top"));
			T.expect("the item is hidden", !T.row("o/b", 6) && T.q('[data-key="hidden-github:o/b#6"]'));
			T.expect("the page is not at its top", window.scrollY > 0);
			T.expect("the next row is where the hidden one was", Math.abs(T.row("o/c", 7).getBoundingClientRect().top - top) < 1);
			var f = document.activeElement;
			T.expect("a keyboard Hide leaves focus on the next row's Hide", f && f.closest(".zz-item") === T.row("o/c", 7) && !!f.closest('form[action="/items/hide"]'));`,
	}, {
		// The post failed and the error page's "Try again" came back: nothing was
		// hidden, so the row itself stays where it was.
		name:   "a failed Hide keeps its row in place",
		before: browserPage{items: append(many("gen1"), waits()...)},
		after:  browserPage{items: append(many("gen1"), waits()...)},
		js: `
			var row = T.row("o/b", 6);
			window.scrollBy(0, row.getBoundingClientRect().top - 300);
			sessionStorage.setItem("gofer-test-top", String(row.getBoundingClientRect().top));
			row.querySelector('form[action="/items/hide"] button').dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var top = Number(sessionStorage.getItem("gofer-test-top"));
			T.expect("the row is still there, where it was", T.row("o/b", 6) && Math.abs(T.row("o/b", 6).getBoundingClientRect().top - top) < 1);
			T.expect("a pointer's Hide moves no focus", document.activeElement === document.body);`,
	}, {
		// A keyboard Hide of an attached reference failed and "Try again" came back:
		// focus goes back to that reference's own Hide, never its parent's.
		name:   "a failed Hide of a reference keeps focus on the reference",
		before: browserPage{items: append(many("gen1"), parent("o/c", 3))},
		after:  browserPage{items: append(many("gen1"), parent("o/c", 3))},
		js: `
			var copy = T.q('.zz-item--attached [aria-label="Select o/c #3 for a comment"]').closest(".zz-item");
			sessionStorage.setItem("gofer-test-row", copy.getAttribute("id"));
			var hide = copy.querySelector('form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var f = document.activeElement, row = f && f.closest(".zz-item");
			T.expect("focus is on the reference's own Hide", row && row.getAttribute("id") === sessionStorage.getItem("gofer-test-row") && !!f.closest('form[action="/items/hide"]'));
			T.expect("the place token is dropped from the address", location.search === "");`,
	}, {
		// A keyboard Hide of the reference between two others: it leaves the group, and
		// focus goes to the reference that moved into its place, not the parent's title
		// far above it.
		name:   "hiding a reference keeps focus near it",
		before: browserPage{items: append(many("gen1"), parent("o/c", 1, 3, 5))},
		after:  browserPage{items: append(append(without(many("gen1"), "github:o/c#3"), hidden(pr("o/c", 3, "PR 3 gen1", 1-3.0/30, "bug"))), parent("o/c", 1, 3, 5))},
		js: `
			var copy = function (n) { return T.q('.zz-item--attached [aria-label="Select o/c #' + n + ' for a comment"]').closest(".zz-item"); };
			sessionStorage.setItem("gofer-test-row", copy(5).getAttribute("id"));
			var hide = copy(3).querySelector('form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var f = document.activeElement, row = f && f.closest(".zz-item");
			T.expect("the reference is gone from the group", !T.q('.zz-item--attached [aria-label="Select o/c #3 for a comment"]'));
			T.expect("focus is on the next reference's title", row && row.getAttribute("id") === sessionStorage.getItem("gofer-test-row") && f.matches(".zz-title a"));`,
	}, {
		// The last ranked row's next row is the first hidden one: a keyboard Hide
		// leaves focus on its title, never on its Unhide, which a second Enter would
		// press.
		name:   "hiding the last ranked row keeps focus off Unhide",
		before: browserPage{items: append(many("gen1"), hiddenRows("o/h", 0)...)},
		after:  browserPage{items: append(append(without(many("gen1"), "github:o/b#14"), hidden(pr("o/b", 14, "PR 14 gen1", 1-14.0/30, "bug"))), hiddenRows("o/h", 0)...)},
		js: `
			var row = T.row("o/b", 14), units = T.all('[data-key^="group-"], [data-key^="hidden-"]'), group = row.closest(".zz-group");
			var next = units[units.indexOf(group) + 1];
			T.expect("the next row is a hidden one", next && next.getAttribute("data-key").indexOf("hidden-") === 0);
			sessionStorage.setItem("gofer-test-next", next.getAttribute("data-key"));
			var hide = row.querySelector('form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var f = document.activeElement, next = T.q('[data-key="' + sessionStorage.getItem("gofer-test-next") + '"]');
			T.expect("the item is hidden", !T.row("o/b", 14));
			T.expect("focus is on the next row's title, not its Unhide", next && f && next.contains(f) && f.matches(".zz-title a"));`,
	}, {
		// A keyboard Unhide failed and "Try again" came back: focus goes back to that
		// row's Unhide (a hidden row has no id), so Enter retries.
		name:   "a failed Unhide keeps focus on its Unhide",
		before: browserPage{items: append(many("gen1"), hiddenRows("o/h", 0)...)},
		after:  browserPage{items: append(many("gen1"), hiddenRows("o/h", 0)...)},
		js: `
			var hide = T.q('[data-key="hidden-github:o/h#3"] form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Unhide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var f = document.activeElement;
			T.expect("focus is on the row's own Unhide", f && f.closest('[data-key="hidden-github:o/h#3"]') && !!f.closest('form[action="/items/hide"]'));`,
	}, {
		// The search shows one item; hiding it leaves it the only row shown, in the
		// hidden section, and focus on its title rather than the page's top.
		name:   "hiding the only search match keeps focus on it",
		before: browserPage{items: append(many("gen1"), waits()...)},
		after:  browserPage{items: append(append(without(many("gen1"), "github:o/b#6"), hidden(pr("o/b", 6, "PR 6 gen1", 1-6.0/30, "bug"))), waits()...)},
		js: `
			var q = T.q("[data-search-input]"); q.value = "PR 6 gen1"; q.dispatchEvent(new Event("input", { bubbles: true }));
			var hide = T.row("o/b", 6).querySelector('form[action="/items/hide"] button'); hide.focus(); hide.click();
			await T.wait(10000);
			T.expect("Hide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var f = document.activeElement;
			T.expect("focus is on the hidden item's title", f && f.closest('[data-key="hidden-github:o/b#6"]') && f.matches(".zz-title a"));`,
	}, {
		// A Hide whose post the user stopped (here: never sent), then a later visit:
		// nothing is restored.
		name:   "a stopped Hide restores nothing on a later visit",
		before: browserPage{items: append(many("gen1"), waits()...)},
		after:  browserPage{items: append(many("gen1"), waits()...)},
		js: `
			var row = T.row("o/b", 6);
			window.scrollBy(0, row.getBoundingClientRect().top - 300);
			// A synthetic submit event runs the page's handlers but sends nothing.
			row.querySelector('form[action="/items/hide"]').dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
			location.href = "/?later=1";
			await T.wait(10000);
			T.expect("the radar is visited again", false);`,
		onReload: `
			await T.wait(100);
			T.expect("the radar opens at its top", window.scrollY === 0);`,
	}, {
		// Unhide, from the hidden section at the bottom, stays there too.
		name:   "Unhide keeps the radar's place",
		before: browserPage{items: append(append(many("gen1"), waits()...), hiddenRows("o/h", 0)...)},
		after:  browserPage{items: append(append(many("gen1"), waits()...), hiddenRows("o/h", 3)...)},
		js: `
			var rows = T.all(".zz-item--hidden"), row = T.q('[data-key="hidden-github:o/h#3"]'), next = rows[rows.indexOf(row) + 1];
			window.scrollBy(0, row.getBoundingClientRect().top - 300);
			sessionStorage.setItem("gofer-test-top", String(row.getBoundingClientRect().top));
			sessionStorage.setItem("gofer-test-next", next.getAttribute("data-key"));
			// The post takes a minute (Unhide waits on a refresh dispatch): the page's
			// clock reads a minute earlier while it submits than when it leaves.
			var real = Date.now; Date.now = function () { return real.call(Date) - 60000; };
			row.querySelector('form[action="/items/hide"] button').dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
			Date.now = real;
			await T.wait(10000);
			T.expect("Unhide reloads the radar", false);`,
		onReload: `
			await T.wait(100);
			var top = Number(sessionStorage.getItem("gofer-test-top"));
			var next = T.q('[data-key="' + sessionStorage.getItem("gofer-test-next") + '"]');
			T.expect("the item is back", !!T.row("o/h", 3) && !T.q('[data-key="hidden-github:o/h#3"]'));
			T.expect("the next hidden row is where the unhidden one was, however long the post took", next && Math.abs(next.getBoundingClientRect().top - top) < 1);
			T.expect("a pointer's Unhide moves no focus", document.activeElement === document.body);`,
	}, {
		name:   "a held row moves with its section",
		before: browserPage{items: append(many("gen1"), waits()...)},
		// The moved row and a new one land in Waiting above the row being read.
		after: browserPage{items: append(append(without(many("gen1"), "github:o/c#3"), newWait, moved), waits()...)},
		js: `
			T.box("o/c", 3).click(); document.activeElement.blur();
			var w = T.row("o/b", 203); window.scrollBy(0, w.getBoundingClientRect().top - 40);
			var a = T.anchor();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			var copies = T.all('[aria-label="Select o/c #3 for a comment"]');
			T.expect("the checked row moved, once, still checked", copies.length === 1 && copies[0].checked && !!copies[0].closest('[data-key="waiting"]'));
			T.expect("rows landed above the row being read", copies[0].getBoundingClientRect().top < T.row("o/b", 203).getBoundingClientRect().top);
			T.expect("the row being read keeps its place", T.anchorKept(a));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "a failed label stylesheet keeps the working one",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2", pr("o/b", 77, "Bad label", 0.99, "bug", "oops"))},
		js: `
			var before = T.all('link[href^="/labels.css"]').map(function (l) { return l.getAttribute("href"); });
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			var after = T.all('link[href^="/labels.css"]').map(function (l) { return l.getAttribute("href"); });
			T.expect("the working stylesheet stays and the failed one goes", after.length === 1 && after[0] === before[0]);`,
	}, {
		name:   "a held Reset waits for a narrower selection",
		before: browserPage{items: []worklist.WorkItem{a1, b2, c3}, cookie: filterCookie("o/b", "o/c")},
		after:  browserPage{items: []worklist.WorkItem{a1, b2, closed(c3)}, cookie: filterCookie("o/b", "o/c")},
		js: `
			var s0 = T.scope("/items/reset-conversations");
			T.q('form[action="/items/reset-conversations"] button').focus();
			await T.next(); await T.wait(5000);
			T.expect("the swap waits while Reset is held", T.swaps() === 0 && T.scope("/items/reset-conversations") === s0 && T.all(".zz-selected-projects li").length === 2);
			document.activeElement.blur();
			T.expect("letting go swaps", await T.swapped(8000));
			T.expect("Reset, the selected projects and the page agree", T.scope("/items/reset-conversations") === "p=o%2Fb" && T.all(".zz-selected-projects li").length === 1 && document.body.getAttribute("data-scope") === "p:p=o%2Fb||");`,
	}, {
		name:   "a held Reset waits through a slow stylesheet",
		before: browserPage{items: []worklist.WorkItem{a1, b2, c3}, cookie: filterCookie("o/b", "o/c")},
		after:  browserPage{items: []worklist.WorkItem{a1, pr("o/b", 2, "B two", 0.8, "slow"), closed(c3)}, cookie: filterCookie("o/b", "o/c")},
		js: `
			var s0 = T.scope("/items/reset-conversations"), caught = false;
			new MutationObserver(function () {
				if (!caught && T.q('link[href*="` + slowLabel + `"]')) {
					caught = true;
					T.q('form[action="/items/reset-conversations"] button').focus();
				}
			}).observe(document.head, { childList: true });
			await T.next(); await T.wait(6000);
			T.expect("Reset was taken while the stylesheet loaded", caught);
			T.expect("the swap waits, and drops the stylesheet it loaded", T.swaps() === 0 && T.scope("/items/reset-conversations") === s0 && !T.q('link[href*="` + slowLabel + `"]'));
			document.activeElement.blur();
			T.expect("letting go swaps", await T.swapped(8000));
			T.expect("Reset covers what the page shows", T.scope("/items/reset-conversations") === "p=o%2Fb" && T.all(".zz-selected-projects li").length === 1);`,
	}, {
		name:   "an open filter menu waits for a cleared filter",
		before: browserPage{items: []worklist.WorkItem{a1, b2, c3}, cookie: filterCookie("o/b")},
		after:  browserPage{items: []worklist.WorkItem{a1, b2, c3}},
		js: `
			var d = T.q('details[data-key="filter-projects"]'); d.open = true;
			await T.next(); await T.wait(5000);
			var summary = function () { return T.q('details[data-key="filter-projects"] summary').textContent.trim(); };
			T.expect("the swap waits while the menu is open", T.swaps() === 0 && /1 of 3/.test(summary()) && T.scope("/items/reset-conversations") === "p=o%2Fb");
			d.open = false; T.q('form[action="/items/reset-conversations"] button').focus();
			await T.wait(5000);
			T.expect("and while Reset is held", T.swaps() === 0 && /1 of 3/.test(summary()) && T.scope("/items/reset-conversations") === "p=o%2Fb");
			document.activeElement.blur();
			T.expect("letting go swaps", await T.swapped(8000));
			T.expect("the menu and Reset agree", /All/.test(summary()) && T.scope("/items/reset-conversations") === "*");`,
	}, {
		name: "a removed section keeps only its held row",
		before: browserPage{items: []worklist.WorkItem{pr("o/b", 10, "Ranked ten", 0.9), pr("o/b", 11, "Ranked eleven", 0.8),
			waiting(20, "Wait twenty"), waiting(21, "Wait twenty-one"), waiting(22, "Wait twenty-two")}},
		after: browserPage{items: []worklist.WorkItem{pr("o/b", 10, "Ranked ten", 0.9), pr("o/b", 11, "Ranked eleven", 0.8),
			closed(waiting(20, "Wait twenty")), pr("o/b", 21, "Twenty-one ranked now", 0.85), closed(waiting(22, "Wait twenty-two"))}},
		js: `
			T.box("o/b", 20).click(); document.activeElement.blur();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			var sec = T.q('[data-key="waiting"]');
			T.expect("the section keeps only the checked row", !!sec && sec.querySelectorAll(".zz-item").length === 1 && T.box("o/b", 20).checked);
			T.expect("the row that moved shows once", T.all('[aria-label="Select o/b #21 for a comment"]').length === 1);
			T.expect("the closed unchecked row goes", !T.box("o/b", 22));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name:   "released rows catch up on their own",
		before: browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8), pr("o/b", 32, "R three", 0.7)}},
		after:  browserPage{items: []worklist.WorkItem{closed(pr("o/b", 30, "R one", 0.9)), pr("o/b", 31, "R two gen2", 0.8), pr("o/b", 32, "R three gen2", 0.7)}},
		js: `
			T.box("o/b", 30).click(); T.box("o/b", 31).click(); document.activeElement.blur();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("both checked rows stay", !!T.box("o/b", 30) && T.box("o/b", 31).checked);
			T.box("o/b", 30).click(); document.activeElement.blur();
			T.expect("unchecking one catches it up", await T.swapped(8000));
			T.expect("it goes while the other stays checked", !T.box("o/b", 30) && T.box("o/b", 31).checked);`,
	}, {
		name:   "rows held in a removed section catch up on their own",
		before: browserPage{items: []worklist.WorkItem{pr("o/b", 10, "Ranked ten", 0.9), waiting(20, "Wait twenty"), waiting(21, "Wait twenty-one")}},
		after:  browserPage{items: []worklist.WorkItem{pr("o/b", 10, "Ranked ten", 0.9), closed(waiting(20, "Wait twenty")), closed(waiting(21, "Wait twenty-one"))}},
		js: `
			T.box("o/b", 20).click(); T.box("o/b", 21).click(); document.activeElement.blur();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("both held rows stay", !!T.box("o/b", 20) && !!T.box("o/b", 21));
			T.box("o/b", 20).click(); document.activeElement.blur();
			T.expect("unchecking one catches it up", await T.swapped(8000));
			T.expect("it goes while the other stays checked", !T.box("o/b", 20) && T.box("o/b", 21).checked);`,
	}, {
		name:   "a press, however long, holds the swap until it ends",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: append(without(many("gen2"), "github:o/c#1"), closed(pr("o/c", 1, "PR 1 gen2", 1-1.0/30)), pr("o/b", 98, "Slow label", 0.99, "slow"))},
		js: `
			var b1 = T.box("o/c", 1), row1 = T.row("o/c", 1), down = false;
			// Pressed while the swap is in flight: its render fetched, its stylesheet loading.
			new MutationObserver(function () {
				if (!down && T.q('link[href*="` + slowLabel + `"]')) {
					down = true;
					b1.dispatchEvent(new PointerEvent("pointerdown", { bubbles: true }));
				}
			}).observe(document.head, { childList: true });
			// Held well past any timeout: a long press is still a press.
			await T.next(); await T.wait(6000);
			T.expect("the press began while the swap was in flight", down);
			T.expect("nothing is swapped while pressed", T.swaps() === 0 && row1.isConnected);
			b1.dispatchEvent(new PointerEvent("pointerup", { bubbles: true })); b1.click();
			T.expect("the swap follows the release", await T.swapped(8000));
			T.expect("the tap checked the row it touched, and only it", b1.checked && T.all("[data-comment-item]:checked").length === 1);`,
	}, {
		name:   "a held selected-project link waits for another single project",
		before: browserPage{items: []worklist.WorkItem{a1, b2, c3}, cookie: filterCookie("o/a")},
		after:  browserPage{items: []worklist.WorkItem{a1, b2, c3}, cookie: filterCookie("o/b")},
		js: `
			var named = function () { return T.all(".zz-selected-projects li").map(function (l) { return l.textContent.trim(); }).join(","); };
			T.q(".zz-selected-projects a").focus();
			await T.next(); await T.wait(5000);
			T.expect("the swap waits while the list's link is held", T.swaps() === 0 && named() === "o/a" && T.scope("/items/reset-conversations") === "p=o%2Fa");
			T.q('form[action="/items/reset-conversations"] button').focus();
			await T.wait(5000);
			T.expect("and while Reset is held", T.swaps() === 0 && named() === "o/a" && T.scope("/items/reset-conversations") === "p=o%2Fa");
			document.activeElement.blur();
			T.expect("letting go swaps", await T.swapped(8000));
			T.expect("the list and Reset name the same project", named() === "o/b" && T.scope("/items/reset-conversations") === "p=o%2Fb");`,
	}, {
		name:   "no row on screen leaves the scroll alone",
		window: "1280,300",
		before: browserPage{items: many("gen1")},
		after:  browserPage{items: many("gen2", pr("o/b", 99, "Brand new", 0.99, "bug"))},
		js: `
			T.q("details[data-compose]").open = true;
			var ta = T.q("#zz-bulk-comment textarea"); ta.focus();
			window.scrollTo(0, 40);
			T.expect("scrolled, with the first row below the viewport", window.scrollY > 0 && T.q(".zz-item[id]").getBoundingClientRect().top >= window.innerHeight);
			var y = window.scrollY, at = ta.getBoundingClientRect().top;
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("the comment box being typed in stays put", window.scrollY === y && Math.abs(ta.getBoundingClientRect().top - at) < 1 && document.activeElement === ta);`,
	}, {
		name:   "a focused reference keeps its own row",
		before: browserPage{items: []worklist.WorkItem{parent("o/r", 9)}},
		after:  browserPage{items: []worklist.WorkItem{parent("o/r", 8, 9)}},
		js: `
			var refs = function () { return T.all(".zz-item--context .zz-meta > span:first-child").map(function (e) { return e.textContent.trim(); }).join(","); };
			T.expect("the reference shows", refs() === "o/r #9");
			var link = T.q(".zz-item--context .zz-title a"); link.focus();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("each reference shows once, in order", refs() === "o/r #8,o/r #9");
			T.expect("the focused link stays focused, on its own reference", document.activeElement === link && /Context 9/.test(link.textContent));`,
	}, {
		name: "a reference joining the radar stays one row",
		// The reference is written O/R; the tracked item's ID says o/r.
		before: browserPage{items: []worklist.WorkItem{parent("O/R", 9)}},
		after:  browserPage{items: []worklist.WorkItem{parent("O/R", 9), pr("o/r", 9, "Context 9 tracked", 0.5)}},
		js: `
			var inRefs = function () {
				return T.all('[data-key="group-github:o/r#1"] .zz-refs .zz-item').filter(function (r) { return /o\/r #9/i.test(r.querySelector(".zz-meta").textContent); });
			};
			var link = T.q(".zz-item--context .zz-title a"); link.focus();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("the parent shows the reference once", inRefs().length === 1);
			T.expect("the focused link stays focused", document.activeElement === link);
			link.blur();
			T.expect("letting go catches up", await T.swapped(8000));
			var rows = inRefs();
			T.expect("the reference is now its tracked copy, once", rows.length === 1 && !rows[0].classList.contains("zz-item--context") && !!rows[0].querySelector(".zz-discuss"));
			T.expect("and has its own row on the radar", !!T.q('[data-key="group-github:o/r#9"]'));
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		name: "membership helms follow the roster",
		// o/b#1's author stays a member, o/b#2's leaves, o/b#3's joins kubernetes-sigs.
		before: browserPage{items: authored(pr, "member", "leaver", "joiner"),
			members: fakeMembers{"member": {Org: k8sorg.Kubernetes, Complete: true}, "leaver": {Org: k8sorg.Kubernetes, Complete: true}}},
		after: browserPage{items: authored(pr, "member", "leaver", "joiner"),
			members: fakeMembers{"member": {Org: k8sorg.Kubernetes, Complete: true}, "joiner": {Org: k8sorg.Sigs, Complete: true}}},
		js: `
			var helm = function (n) { return T.all(".zz-author .zz-helm").filter(function (h) { return h.closest(".zz-item") === T.row("o/b", n); }); };
			var whole = function () {
				var helms = T.all(".zz-author > .zz-helm");
				return helms.length > 0 && helms.every(function (h) {
					return !h.parentNode.querySelector(":scope > .zz-avatar") && h.querySelectorAll(".zz-avatar").length === 1;
				}) && !T.q(".zz-helm .zz-helm");
			};
			await T.wait(200); // avatar.js adds the avatars after the load event
			T.expect("members show one helm each", helm(1).length === 1 && helm(2).length === 1 && helm(3).length === 0);
			T.expect("a member's avatar goes inside the helm, exactly once", whole());
			T.box("o/b", 1).click();
			await T.next();
			T.expect("a refresh swaps the radar", await T.swapped(8000));
			T.expect("the held member row keeps one helm", helm(1).length === 1);
			T.expect("a member who left loses the helm", helm(2).length === 0);
			T.expect("a new kubernetes-sigs member gets the lighter helm", helm(3).length === 1 && helm(3)[0].classList.contains("zz-helm--sigs"));
			await T.wait(500);
			T.expect("every member's avatar is inside its helm, exactly once", whole());
			T.expect("no id repeats", T.noDupIds());`,
	}, {
		// A refresh owed after a post can be reserved after the page rendered: the
		// render shows no item refresh, and a later poll names the items it covers.
		name:        "a status poll starts the buttons of the items an item refresh covers spinning",
		before:      browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8), pr("o/b", 32, "R three", 0.7)}},
		after:       browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8), pr("o/b", 32, "R three", 0.7)}},
		itemRefresh: true,
		status:      `{delay: 100, body: {active: true, reload: false, items: ["github:o/b#31", "github:o/b#32"]}}`,
		js: `
			var btn = function (n) {
				var f = T.q('input[name="id"][value="github:o/b#' + n + '"]');
				return f && f.form.querySelector("button[data-refresh-item]");
			};
			var spins = function (n) { return btn(n).classList.contains("zz-refresh--running"); };
			T.expect("each item offers its refresh", !!btn(30) && !!btn(31) && !!btn(32));
			T.expect("the render shows none running", !btn(30).disabled && !spins(31) && !spins(32));
			await T.wait(4000);
			T.expect("the items the poll names spin", spins(31) && spins(32));
			T.expect("the other does not", !spins(30));
			T.expect("every button is disabled", btn(30).disabled && btn(31).disabled && btn(32).disabled);
			T.expect("a spinning button says so", btn(31).title === "Refreshing this item from GitHub…" && btn(30).title === "A refresh from GitHub is already running");
			T.expect("without reloading", T.same());`,
	}, {
		name:        "the refresh buttons' tooltips say when the last refresh started, in the viewer's time",
		before:      browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8)}},
		after:       browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8)}},
		itemRefresh: true,
		lastRefresh: 2*time.Hour + 5*time.Minute,
		status:      `{delay: 100, body: {active: true, reload: false, items: ["github:o/b#31"]}}`,
		js: `
			var btn = function (n) {
				var f = T.q('input[name="id"][value="github:o/b#' + n + '"]');
				return f && f.form.querySelector("button[data-refresh-item]");
			};
			var all = T.q("button[data-refresh-all]");
			// The viewer's wording: the time without the server's " UTC".
			var note = /\nLast refresh: 2 hours ago \([^)]*[^C)]\)$/;
			T.expect("the render says it in UTC", / UTC\)$/.test(btn(30).title) && / UTC\)$/.test(all.title));
			all.dispatchEvent(new PointerEvent("pointerover", {bubbles: true}));
			btn(30).focus();
			T.expect("hover rewords the radar's Refresh", all.title.indexOf("Pull in newly created or updated work from GitHub\n") === 0 && note.test(all.title));
			T.expect("focus rewords an item's", btn(30).title.indexOf("Refresh this item from GitHub\n") === 0 && note.test(btn(30).title));
			all.title = "stale"; // as if the minute turned while it stayed hovered
			await T.wait(4000);
			T.expect("a poll rewords the radar's Refresh too", all.title.indexOf("Pull in newly created or updated work from GitHub\n") === 0 && note.test(all.title) && !all.disabled);
			T.expect("a poll keeps the note with the new state", btn(31).title.indexOf("Refreshing this item from GitHub…\n") === 0 && note.test(btn(31).title) &&
				btn(30).title.indexOf("A refresh from GitHub is already running\n") === 0 && note.test(btn(30).title));
			T.expect("without reloading", T.same());`,
	}, {
		name:        "a success learned after its run counted as ended reaches an open radar",
		before:      browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9)}, lastRefresh: 3 * time.Hour},
		after:       browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9)}, lastRefresh: 11 * time.Minute},
		itemRefresh: true,
		lateSuccess: true,
		js: `
			var all = T.q("button[data-refresh-all]");
			var first = all.getAttribute("data-last-refresh");
			all.focus(); // the swap keeps the focused toolbar form as it is
			await T.wait(2500);
			T.expect("polls with nothing new leave the page", T.swaps() === 0);
			T.next(); // the backend's late answer: the same version, newer times
			T.expect("a poll brings the new times in", await T.swapped(4000));
			T.expect("the focused Refresh keeps the focus", document.activeElement === all && T.q("button[data-refresh-all]") === all);
			T.expect("and takes the new time, unhovered", all.getAttribute("data-last-refresh") !== first && /\nLast refresh: 11 minutes ago \(/.test(all.title));
			var swaps = T.swaps();
			await T.wait(2500);
			T.expect("and stops asking once shown", T.swaps() === swaps);
			T.expect("without reloading", T.same());`,
	}, {
		name:        "a checked row the swap moves takes the new refresh time",
		before:      browserPage{items: []worklist.WorkItem{pr("o/b", 30, "R one", 0.9), pr("o/b", 31, "R two", 0.8)}, lastRefresh: 3 * time.Hour},
		after:       browserPage{items: []worklist.WorkItem{waiting(30, "R one waiting"), pr("o/b", 31, "R two", 0.8)}, lastRefresh: 11 * time.Minute},
		itemRefresh: true,
		lateSuccess: true,
		js: `
			var row = T.row("o/b", 30);
			T.box("o/b", 30).click(); document.activeElement.blur();
			T.next();
			T.expect("a poll brings the new times in", await T.swapped(4000));
			var btn = function (n) { return T.row("o/b", n).querySelector("button[data-refresh-item]"); };
			T.expect("the checked row moved, kept", T.row("o/b", 30) === row && T.box("o/b", 30).checked && !!row.closest('[data-key="waiting"]'));
			var all = T.q("button[data-refresh-all]").getAttribute("data-last-refresh");
			T.expect("its button says what the toolbar says", btn(30).getAttribute("data-last-refresh") === all && btn(31).getAttribute("data-last-refresh") === all);
			T.expect("in its tooltip too", /\nLast refresh: 11 minutes ago \(/.test(btn(30).title));`,
	}}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			runSwapScenario(t, chrome, now, sc)
		})
	}
}

// The Discuss thread is swapped like the radar: its poll for a pending reply brings the
// reply in without a page load, keeping the composer and anything held, stops once
// nothing is pending, and acknowledges the reply it put on screen.
func TestThreadSwapInBrowser(t *testing.T) {
	chrome := chromePath()
	if chrome == "" {
		if os.Getenv("GOFER_REQUIRE_BROWSER") != "" {
			t.Fatal("no Chrome or Chromium found (set GOFER_CHROME)")
		}
		t.Skip("no Chrome or Chromium found (set GOFER_CHROME to run the browser tests)")
	}
	now := time.Now()
	const id = "github:o/r#7"
	item := func(answered bool) []worklist.WorkItem {
		it := worklist.WorkItem{
			ID: id, Source: "github", Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, Title: "Seven", State: "open", URL: "https://github.com/o/r/pull/7", IssueID: 100},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5, Rationale: "r"},
			Thread: []worklist.Message{
				{ID: "u1", Role: worklist.RoleUser, Content: "What does it change?", At: now.Add(-time.Hour)},
				{ID: "r1", ReplyTo: "u1", Role: worklist.RoleAgent, Content: "The scheduler.", At: now.Add(-time.Hour)},
				// Asked moments ago: a reply is pending, so the page polls for it.
				{ID: "u2", Role: worklist.RoleUser, Content: "Is it safe?", At: now.Add(-10 * time.Second)},
			},
		}
		if answered {
			it.Thread = append(it.Thread, worklist.Message{ID: "r2", ReplyTo: "u2", Role: worklist.RoleAgent, Content: "Yes.", At: now})
		}
		return []worklist.WorkItem{it}
	}
	pending, answered := browserPage{items: item(false)}, browserPage{items: item(true)}
	settling := answered
	settling.lastRefresh, settling.settling = 3*time.Hour, true
	settled := answered
	settled.lastRefresh = 11 * time.Minute
	// A thread whose reply is pending while the lookup of an expired refresh settles,
	// then, once answered, during another refresh, then after it.
	settlingPending := pending
	settlingPending.lastRefresh, settlingPending.settling = 3*time.Hour, true
	refreshing := answered
	refreshing.lastRefresh, refreshing.active = 3*time.Hour, true
	refreshed := answered
	refreshed.lastRefresh = 3 * time.Hour

	// A pull request whose CI gofer read at head (none: gofer vouches for no revision),
	// for a GitHub account with Approve PR, its reply pending.
	const headA, headB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	atHead := func(head string, answered bool) browserPage {
		items := item(answered)
		if head != "" {
			items[0].GitHub.CI = &worklist.CISummary{SHA: head, Base: "main", Passed: 1}
		}
		return browserPage{items: items, user: "github:42"}
	}
	approver := func() Commenter {
		return &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	}

	// A drafted pull request (draftedThread: draft "a" offered) with a question
	// pending; once answered, a second draft ("a2") replaces it.
	drafted := func(redrafted, edited bool) browserPage {
		th := append(draftedThread(now.Add(-time.Hour)), worklist.Message{ID: "u3", Role: worklist.RoleUser, Content: "And the tests?", At: now.Add(-10 * time.Second)})
		if edited {
			// Edited in another tab: the same turn, another digest.
			e := *th[3].Draft
			e.Body, e.Edited = "- Add a test, please.", 1
			th[3].Draft = &e
			th = append(th, worklist.Message{ID: "r3", ReplyTo: "u3", Role: worklist.RoleAgent, Content: "Two are missing.", At: now})
		}
		if redrafted {
			b := *th[3].Draft
			b.Body = "- Add two tests."
			th = append(th,
				worklist.Message{ID: "r3", ReplyTo: "u3", Role: worklist.RoleAgent, Content: "Two are missing.", At: now},
				worklist.Message{ID: "d2", Role: worklist.RoleUser, Content: draftReviewPrompt, Kind: worklist.KindDraftReviewRequest, At: now, ReadRevKnown: true},
				worklist.Message{ID: "a2", ReplyTo: "d2", Role: worklist.RoleAgent, Content: "Drafted 2.", At: now, Draft: &b})
		}
		return browserPage{user: "github:42", items: []worklist.WorkItem{{
			ID: draftItemID, Source: "github", Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "fix", URL: "https://github.com/o/r/pull/1", State: "open"},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5, Rationale: "r"},
			Thread: th,
		}}}
	}

	// The first draft, claimed by a confirmation in another tab (its receipt shows in
	// place of the selection), then released when that confirmation sent nothing.
	claimed := drafted(false, false)
	claimed.items[0].Thread[3].DraftReceipt = &worklist.DraftReceipt{State: worklist.DraftCreating, At: now}
	released := drafted(false, false)
	// The question answered, the draft unchanged.
	draftAnswered := drafted(false, false)
	draftAnswered.items[0].Thread = append(draftAnswered.items[0].Thread, worklist.Message{ID: "r3", ReplyTo: "u3", Role: worklist.RoleAgent, Content: "Two are missing.", At: now})

	// The item awaits a refresh (after Unhide), so the thread watches one, while its
	// reply poll swaps every few seconds.
	awaiting := item(false)
	awaiting[0].Meta.AwaitingRefresh = true

	// Another GitHub item (an issue GitHub put at a reused path) now holds the ID.
	other := []worklist.WorkItem{{
		ID: id, Source: "github", Type: worklist.TypeIssue,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 7, Title: "Another", State: "open", URL: "https://github.com/o/r/issues/7", IssueID: 200},
		Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5, Rationale: "r"},
	}}

	custom := []swapScenario{{
		name:      "an untouched composer approves the revision the page shows",
		before:    atHead(headA, false),
		after:     atHead(headB, true),
		thread:    id,
		commenter: approver(),
		js: `
var item = T.q("#zz-thread-comment input[name=item]");
T.expect("the composer approves the head shown at first", item.value.indexOf("head=` + headA + `") >= 0);
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
item = T.q("#zz-thread-comment input[name=item]");
T.expect("an untouched composer approves the head the page shows now", item.value.indexOf("head=` + headB + `") >= 0);
var hint = T.q("[data-approve-hint]");
T.expect("Approve PR's hint names that head", !!hint && hint.textContent.indexOf("bbbbbbb") >= 0 && hint.textContent.indexOf("aaaaaaa") < 0);
var mode = T.q("[data-compose-mode]");
mode.value = "comment";
mode.dispatchEvent(new Event("change", { bubbles: true }));
var box = T.q("textarea[name=content]");
box.value = "lgtm";
box.dispatchEvent(new Event("input", { bubbles: true }));
var btn = T.q("[data-comment-approve]");
T.expect("Approve PR still shows as the comment asks for an approval", !!btn && !btn.hidden && !T.q("[data-approve-hint]").hidden);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "an empty composer with the focus still takes the revision the page shows",
		before:    atHead(headA, false),
		after:     atHead(headB, true),
		thread:    id,
		commenter: approver(),
		js: `
var box = T.q("textarea[name=content]");
box.focus();
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
T.expect("the box keeps the focus", box.isConnected && document.activeElement === box);
var item = T.q("#zz-thread-comment input[name=item]");
T.expect("the composer approves the head the page shows now", item.value.indexOf("head=` + headB + `") >= 0);
var hint = T.q("[data-approve-hint]");
T.expect("Approve PR's hint names that head", !!hint && hint.textContent.indexOf("bbbbbbb") >= 0);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "a composer holding an approval keeps the revision the user saw",
		before:    atHead(headA, false),
		after:     atHead(headB, true),
		thread:    id,
		commenter: approver(),
		js: `
var mode = T.q("[data-compose-mode]");
mode.value = "comment";
mode.dispatchEvent(new Event("change", { bubbles: true }));
var box = T.q("textarea[name=content]");
box.value = "/lgtm";
box.dispatchEvent(new Event("input", { bubbles: true }));
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
var item = T.q("#zz-thread-comment input[name=item]");
T.expect("the composer still approves the head the user saw", item.value.indexOf("head=` + headA + `") >= 0 && item.value.indexOf("` + headB + `") < 0);
var hint = T.q("[data-approve-hint]");
T.expect("and its hint still names it", !!hint && !hint.hidden && hint.textContent.indexOf("aaaaaaa") >= 0);
T.expect("Approve PR is still offered", !!T.q("[data-comment-approve]") && !T.q("[data-comment-approve]").hidden);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "an untouched composer drops Approve PR once gofer vouches for no revision",
		before:    atHead(headA, false),
		after:     atHead("", true),
		thread:    id,
		commenter: approver(),
		js: `
T.expect("Approve PR is offered at first", !!T.q("[data-comment-approve]") && !!T.q("[data-approve-hint]"));
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
T.expect("Approve PR and its hint are gone", !T.q("[data-comment-approve]") && !T.q("[data-approve-hint]"));
T.expect("the composer names no revision", T.q("#zz-thread-comment input[name=item]").value.indexOf("head=") < 0);
`,
	}, {
		name:      "a held draft selection stays with its own draft",
		before:    drafted(false, false),
		after:     drafted(true, false),
		thread:    draftItemID,
		commenter: &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}},
		js: `
var formA = T.q('form[action="/items/draft-review/create"]');
T.expect("the first draft is offered under its reply", !!formA && T.turn("a").contains(formA));
var cb = formA.querySelector("input[type=checkbox]");
cb.checked = !cb.checked;
cb.dispatchEvent(new Event("change", { bubbles: true }));
await T.next();
var ok = await T.swapped(15000);
T.expect("the second draft is swapped in", ok && !!T.turn("a2"));
T.expect("the held selection stays under the first draft's reply", formA.isConnected && T.turn("a").contains(formA) && formA.querySelector("input[name=msg]").value === "a");
var formB = T.turn("a2").querySelector('form[action="/items/draft-review/create"]');
T.expect("the second draft's reply offers its own selection", !!formB && formB !== formA && formB.querySelector("input[name=msg]").value === "a2");
T.expect("the first draft's selection can no longer be sent", formA.hasAttribute("data-swap-retired") && formA.querySelector("button[type=submit]").disabled);
T.expect("only the current draft's form is the anchor", T.all('[id="draft-review"]').length === 1 && T.all('[id="draft-review"]')[0] === formB);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "a held selection of a draft offered again is put back in service",
		before:    drafted(false, false),
		after:     claimed,
		then:      &released,
		thread:    draftItemID,
		commenter: &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}},
		js: `
var formA = T.q('form[action="/items/draft-review/create"]');
var cb = formA.querySelector("input[type=checkbox]");
cb.checked = !cb.checked;
cb.dispatchEvent(new Event("change", { bubbles: true }));
await T.next();
var ok = await T.swapped(15000);
T.expect("the claim's receipt is swapped in", ok && !!T.q(".zz-draft-receipt"));
T.expect("meanwhile the held selection is retired", formA.isConnected && formA.hasAttribute("data-swap-retired") && !formA.hasAttribute("id"));
await T.next();
var n = T.swaps();
for (var i = 0; i < 10 && (T.swaps() === n || T.q(".zz-draft-receipt")); i++) {
  await T.swapped(5000);
}
T.expect("the receipt is gone once the claim is released", !T.q(".zz-draft-receipt"));
T.expect("the selection is back in service", formA.isConnected && !formA.hasAttribute("data-swap-retired") && formA.getAttribute("id") === "draft-review" && !formA.querySelector("[data-swap-note]"));
T.expect("its buttons can be used again", Array.prototype.every.call(formA.querySelectorAll("button[type=submit]"), function (b) { return !b.disabled; }));
T.expect("it keeps what the user chose", cb.isConnected && formA.contains(cb) && cb.checked !== cb.defaultChecked);
T.expect("exactly one selection is offered", T.all('form[action="/items/draft-review/create"]').length === 1 && T.all('[id="draft-review"]').length === 1);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "text typed into the offered draft is kept, and still sends, across a swap",
		before:    drafted(false, false),
		after:     draftAnswered,
		thread:    draftItemID,
		commenter: &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}},
		js: `
var formA = T.q('form[action="/items/draft-review/create"]');
var box = formA.querySelector("textarea[name=body-0]");
T.expect("the draft's text is offered in a box to edit", !!box && box.value === "Rename x.");
box.focus();
box.value = "Rename x to count.";
box.dispatchEvent(new Event("input", { bubbles: true }));
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r3"));
T.expect("the typed text stays in its box", box.isConnected && formA.contains(box) && box.value === "Rename x to count.");
T.expect("the box keeps the focus", document.activeElement === box);
T.expect("the form is still the draft's, and can be sent", formA.isConnected && !formA.hasAttribute("data-swap-retired") && formA.getAttribute("id") === "draft-review" &&
  Array.prototype.every.call(formA.querySelectorAll("button[type=submit]"), function (b) { return !b.disabled; }));
T.expect("exactly one draft form is offered", T.all('form[action="/items/draft-review/create"]').length === 1);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:      "a held selection of a draft edited since is kept to see, not to send",
		before:    drafted(false, false),
		after:     drafted(false, true),
		thread:    draftItemID,
		commenter: &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}},
		js: `
var formA = T.q('form[action="/items/draft-review/create"]');
var cb = formA.querySelector("input[type=checkbox]");
cb.checked = !cb.checked;
cb.dispatchEvent(new Event("change", { bubbles: true }));
var box = formA.querySelector("textarea[name=summary-text]");
box.value = "My own summary.";
box.dispatchEvent(new Event("input", { bubbles: true }));
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r3"));
var forms = T.all('form[action="/items/draft-review/create"]');
var live = forms.filter(function (f) { return !f.hasAttribute("data-swap-retired"); });
T.expect("the held selection stays, as the user left it", formA.isConnected && cb.isConnected && cb.checked !== cb.defaultChecked);
T.expect("the typed text stays, to copy", box.isConnected && formA.contains(box) && box.value === "My own summary.");
T.expect("the edited draft's form shows its saved text", live.length === 1 && live[0].querySelector("textarea[name=summary-text]").value === "- Add a test, please.");
T.expect("it is marked as out of date, its buttons disabled", formA.hasAttribute("data-swap-retired") && !!formA.querySelector(".zz-stalled") &&
  Array.prototype.every.call(formA.querySelectorAll("button"), function (b) { return b.disabled; }));
T.expect("exactly one form can be sent: the edited draft's", live.length === 1 && live[0] !== formA && Array.prototype.every.call(live[0].querySelectorAll("button[type=submit]"), function (b) { return !b.disabled; }));
T.expect("only that form is the anchor", T.all('[id="draft-review"]').length === 1 && T.all('[id="draft-review"]')[0] === live[0]);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:   "another item at the thread's address is never morphed under unsent text",
		before: pending,
		after:  browserPage{items: other},
		thread: id,
		js: `
var title0 = T.q(".zz-title").textContent;
var box = T.q("textarea[name=content]");
box.value = "about the pull request";
box.dispatchEvent(new Event("input", { bubbles: true }));
await T.next();
await T.wait(12000);
T.expect("nothing of the other item's render is swapped in", T.swaps() === 0 && T.q(".zz-title").textContent === title0);
T.expect("the unsent text stays where it was written", box.isConnected && box.value === "about the pull request");
T.expect("the composer still names the item it was written about", T.q("input[name=item_key]").value === "` + worklist.Identity(item(false)[0]) + `");
`,
	}, {
		name:   "another account's render loads at once, even over unsent text",
		before: pending,
		after:  browserPage{items: other, user: "u2"},
		thread: id,
		js: `
var box = T.q("textarea[name=content]");
box.value = "about the pull request";
box.dispatchEvent(new Event("input", { bubbles: true }));
await T.next();
await T.wait(12000);
T.expect("the page reloads at once", false);
`,
		onReload: `T.expect("the reloaded page is the other account's", document.body.getAttribute("data-account") === "u2");`,
	}, {
		name:   "another item at the thread's address loads in full once nothing is held",
		before: pending,
		after:  browserPage{items: other},
		thread: id,
		js: `
await T.next();
await T.wait(12000);
T.expect("the page reloads instead of morphing", false);
`,
		onReload: `T.expect("the reloaded thread is the item there now", T.q(".zz-title").textContent.indexOf("Another") >= 0);`,
	}, {
		name:   "a status answer from a watch a later render ended changes nothing",
		before: browserPage{items: awaiting},
		after:  answered,
		thread: id,
		// The first check (at 1s) answers "a refresh is running" 6s late, after the
		// reply's render stopped watching.
		status:      `{delay: 6000, body: {active: true, reload: false}}`,
		itemRefresh: true,
		js: `
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
T.expect("the render watches no refresh", T.q('script[src="/static/reload.js"]').getAttribute("data-watch") === "0");
await T.wait(8000);
var b = T.q("button[data-refresh-item]");
T.expect("the thread offers the item's refresh", !!b);
T.expect("the item's refresh button stays enabled", !!b && !b.disabled);
`,
	}, {
		name:     "the refresh-status poll keeps its own time while the reply poll swaps",
		before:   browserPage{items: awaiting},
		after:    browserPage{items: awaiting},
		thread:   id,
		idlePoll: "5", // longer than the reply poll's 3s
		js: `
T.expect("the thread watches a refresh", T.q('script[src="/static/reload.js"]').getAttribute("data-watch") !== "0");
var n0 = await T.statusChecks();
await T.wait(16000);
var n = await T.statusChecks();
T.expect("the reply poll swapped meanwhile", T.swaps() >= 3);
T.expect("the status was still checked every 5s", n - n0 >= 2);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:        "an idle thread watches the lookup of an expired refresh until it settles",
		before:      settling,
		after:       settled,
		thread:      id,
		itemRefresh: true,
		lateSuccess: true,
		js: `
var btn = function () { return T.q("button[data-refresh-item]"); };
T.expect("the lookup is no refresh in flight", !!btn() && !btn().disabled);
var first = btn().getAttribute("data-last-refresh");
await T.wait(7000);
T.expect("the thread keeps polling while the lookup settles", (await T.statusChecks()) >= 2 && T.swaps() === 0);
T.next(); // the backend's answer: a success, with nothing left to ask
T.expect("a poll brings the time in", await T.swapped(5000));
T.expect("the button says it", btn().getAttribute("data-last-refresh") !== first && /\nLast refresh: 11 minutes ago \(/.test(btn().title));
var n = await T.statusChecks();
await T.wait(8000);
T.expect("then the thread stops polling", (await T.statusChecks()) === n);
T.expect("without reloading", T.same());
`,
	}, {
		name:        "a thread that stopped watching one refresh watches a later one",
		before:      settlingPending,
		after:       refreshing,
		then:        &refreshed,
		thread:      id,
		itemRefresh: true,
		js: `
var btn = function () { return T.q("button[data-refresh-item]"); };
await T.wait(4000);
var n = await T.statusChecks();
T.expect("the settled lookup's watch polled", n >= 1);
await T.wait(4000);
T.expect("and stopped", (await T.statusChecks()) === n);
T.next(); // the reply lands while another refresh runs
T.expect("the reply poll swaps it in", await T.swapped(8000));
T.expect("the button waits for that refresh", btn().disabled);
await T.wait(4000);
T.expect("the new watch polls", (await T.statusChecks()) > n);
T.next(); // that refresh ends
T.expect("a poll brings the end in", await T.swapped(8000));
T.expect("the button is free again", !btn().disabled);
T.expect("without reloading", T.same());
`,
	}}
	scenarios := []swapScenario{{
		name:            "a receipt the server failed is sent again without another swap",
		receiptFailures: 1,
		js: `
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
await T.wait(5000);
var rs = await T.receipts();
T.expect("the receipt is sent again after the failure", rs.length === 2 && rs[0] === "` + id + ` r2" && rs[1] === "` + id + ` r2");
await T.wait(10000);
T.expect("and not again once taken", (await T.receipts()).length === 2);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name:            "a receipt the server keeps failing is tried a bounded number of times",
		receiptFailures: 1000,
		js: `
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
await T.wait(45000);
T.expect("six tries, then it gives up", (await T.receipts()).length === 6);
`,
	}, {
		name: "a reply lands in place, the composer as the user left it",
		js: `
var box = T.q("textarea[name=content]");
var key = T.q("#zz-thread-comment input[name=key]");
var key0 = key.value;
box.focus();
box.value = "half a thought";
box.setSelectionRange(4, 4);
T.expect("a reply is pending at first", !!T.q('[data-key="pending"]') && !T.turn("r2"));
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
T.expect("the pending cue is gone", !T.q('[data-key="pending"]'));
T.expect("the composer keeps its text, focus and caret", box.isConnected && box.value === "half a thought" && document.activeElement === box && box.selectionStart === 4);
T.expect("a composer holding text keeps its comment key", key.isConnected && key.value === key0);
T.expect("the poll stops once nothing is pending", !T.q('script[src="/static/thread.js"]').hasAttribute("data-refresh-secs"));
await T.wait(500);
var rs = await T.receipts();
T.expect("the page acknowledges the reply it shows", rs.length === 1 && rs[0] === "` + id + ` r2");
var n = T.swaps();
await T.wait(10000);
T.expect("nothing polls once the reply landed", T.swaps() === n);
T.expect("the page is never loaded again", T.same());
`,
	}, {
		name: "a focused Hide keeps its place; an empty composer takes the new key",
		js: `
var key = T.q("#zz-thread-comment input[name=key]");
var key0 = key.value;
var hide = T.turn("r1").querySelector('form[action="/items/thread/hide"] button');
hide.focus();
await T.next();
var ok = await T.swapped(15000);
T.expect("the reply is swapped in", ok && !!T.turn("r2"));
T.expect("the focused Hide keeps its focus", hide.isConnected && document.activeElement === hide);
T.expect("an empty composer takes the render's comment key", key.isConnected && key.value !== "" && key.value !== key0);
var copy = T.turn("r2").querySelector(".zz-copy");
T.expect("the new reply's copy button is offered", !!copy && !copy.hidden);
T.expect("the page is never loaded again", T.same());
`,
	}}
	for i := range scenarios {
		scenarios[i].before, scenarios[i].after, scenarios[i].thread = pending, answered, id
	}
	for _, sc := range append(scenarios, custom...) {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			runSwapScenario(t, chrome, now, sc)
		})
	}
}

// authored is o/b#1, #2, ... by each login in turn, each with an avatar.
func authored(pr func(string, int, string, float64, ...string) worklist.WorkItem, logins ...string) []worklist.WorkItem {
	var out []worklist.WorkItem
	for i, login := range logins {
		it := pr("o/b", i+1, "By "+login, 0.9-float64(i)/10)
		it.GitHub.Author, it.GitHub.AuthorAvatar = login, fmt.Sprintf("u/%d", i+1)
		out = append(out, it)
	}
	return out
}

// avatarPNG is the scenarios' avatar: a 1x1 PNG.
var avatarPNG = func() []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		panic(err)
	}
	return buf.Bytes()
}()

package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

var _ ItemRefresher = (*ingest.Ingestor)(nil)

// specDispatcher records every submitted run's spec and reports each in the phase it
// is set to.
type specDispatcher struct {
	mu    sync.Mutex
	phase string
	specs []ingest.RunSpec
}

func (d *specDispatcher) Submit(_ context.Context, spec ingest.RunSpec) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.specs = append(d.specs, spec)
	return "run", nil
}

func (d *specDispatcher) Status(context.Context, string) (ingest.RunStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return ingest.RunStatus{Phase: d.phase}, nil
}

func (d *specDispatcher) set(phase string) {
	d.mu.Lock()
	d.phase = phase
	d.mu.Unlock()
}

func (d *specDispatcher) items() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, s := range d.specs {
		out = append(out, s.Parameters["item"])
	}
	return out
}

// itemHarness is a radar and thread over a real Ingestor, which implements
// ItemRefresher, and a controllable backend.
type itemHarness struct {
	t *testing.T
	d *specDispatcher
	h *Handler
}

func newItemHarness(t *testing.T, items ...worklist.WorkItem) *itemHarness {
	t.Helper()
	store := worklist.NewMemoryStore()
	store.Seed(owner, items...)
	d := &specDispatcher{phase: "Running"}
	ig := ingest.New(d, "", "", nil, "", "")
	return &itemHarness{t: t, d: d, h: New(fakeSessions{&session.User{ID: owner}}, store, ig, nil, true, nil)}
}

func (x *itemHarness) radar() string {
	rec := httptest.NewRecorder()
	x.h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec.Body.String()
}

func (x *itemHarness) thread(id string) string {
	rec := httptest.NewRecorder()
	x.h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(id), nil))
	if rec.Code != http.StatusOK {
		x.t.Fatalf("thread %s: %d", id, rec.Code)
	}
	return rec.Body.String()
}

// refresh posts an item's refresh form and returns where it redirects.
func (x *itemHarness) refresh(form url.Values) string {
	x.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/items/refresh-item", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	x.h.RefreshItem(rec, req)
	if rec.Code != http.StatusSeeOther {
		x.t.Fatalf("refresh-item: %d", rec.Code)
	}
	return rec.Header().Get("Location")
}

func ghItem(n int, title string) worklist.WorkItem {
	it := pr(n, title)
	it.Source = "github"
	return it
}

// Every item on the radar offers its own refresh. A click dispatches a run for that
// item alone and returns to its row; while it runs, that item's button spins and
// every refresh button is disabled (nothing else would start), and once it ends the
// page reloads (the refresh version moved).
func TestRadarItemRefresh(t *testing.T) {
	one, two := ghItem(1, "First PR"), ghItem(2, "Second PR")
	hidden := ghItem(3, "Hidden PR")
	hidden.Meta.HiddenAt = time.Now()
	x := newItemHarness(t, one, two, hidden)

	idle := x.radar()
	if n := strings.Count(idle, `action="/items/refresh-item"`); n != 2 {
		t.Fatalf("%d refresh buttons, want one per item on the radar (not the hidden one):\n%s", n, idle)
	}
	for _, want := range []string{
		`<input type="hidden" name="id" value="` + one.ID + `">`,
		`id="` + itemAnchor(one.ID) + `"`,
		"type=\"submit\" data-refresh-item title=\"Refresh this item from GitHub\nLast refresh: none finished yet\" data-last-refresh=\"\" aria-label=\"Refresh this item from GitHub\"><svg class=\"zz-sync-icon\"",
	} {
		if !strings.Contains(idle, want) {
			t.Errorf("idle radar lacks %q", want)
		}
	}
	if strings.Contains(idle, "zz-refresh--running") || strings.Contains(idle, `data-refresh-item disabled`) {
		t.Fatal("an idle radar shows a refresh running")
	}

	if loc := x.refresh(url.Values{"id": {one.ID}}); loc != "/#"+itemAnchor(one.ID) {
		t.Fatalf("redirect = %q, want the clicked row", loc)
	}
	if got := x.d.items(); len(got) != 1 || got[0] != one.ID {
		t.Fatalf("dispatched %v, want one run for %s", got, one.ID)
	}

	running := x.radar()
	if n := strings.Count(running, "zz-refresh--running"); n != 1 {
		t.Fatalf("%d spinning buttons, want the refreshed item's alone", n)
	}
	if n := strings.Count(running, `type="submit" data-refresh-item disabled title=`); n != 2 {
		t.Fatalf("%d disabled refresh buttons, want both while a refresh runs:\n%s", n, running)
	}
	if !strings.Contains(running, `title="Refreshing this item from GitHub…`) || !strings.Contains(running, `title="A refresh from GitHub is already running`) {
		t.Fatal("the buttons do not say why they are disabled")
	}
	// A second click (a stale tab) starts nothing while the first runs.
	x.refresh(url.Values{"id": {two.ID}})
	if got := x.d.items(); len(got) != 1 {
		t.Fatalf("dispatched %v while a refresh was in flight", got)
	}

	x.d.set("Succeeded")
	w := (&harness{t: t, h: x.h}).watcherOf(running)
	if s := (&harness{t: t, h: x.h}).poll(w); !s.Reload {
		t.Fatalf("the radar does not reload once the item refresh ended: %+v", s)
	}
	if after := x.radar(); strings.Contains(after, "zz-refresh--running") || strings.Contains(after, `data-refresh-item disabled`) {
		t.Fatal("the buttons stay busy after the refresh ended")
	}
}

// An item that is not on the radar is not refreshed: hidden, retired, or gone.
func TestRefreshItemRefusesOffRadar(t *testing.T) {
	hidden, retired := ghItem(1, "Hidden"), ghItem(2, "Retired")
	hidden.Meta.HiddenAt = time.Now()
	retired.Meta.CompletedAt = time.Now()
	x := newItemHarness(t, hidden, retired)
	for _, id := range []string{hidden.ID, retired.ID, "github:o/r#9", ""} {
		x.refresh(url.Values{"id": {id}})
	}
	if got := x.d.items(); len(got) != 0 {
		t.Fatalf("dispatched %v for items off the radar", got)
	}
	if loc := x.refresh(url.Values{}); loc != "/" {
		t.Fatalf("redirect without an item = %q", loc)
	}
}

// The thread page offers its item's refresh, returning to the thread. While that
// refresh runs it says so and watches for its end (reload.js, with a no-script
// fallback that asks the backend); idle, it does not watch, so nothing reloads a page
// with a message being written.
func TestThreadItemRefresh(t *testing.T) {
	one := ghItem(1, "First PR")
	x := newItemHarness(t, one)

	idle := x.thread(one.ID)
	for _, want := range []string{
		`action="/items/refresh-item"`,
		`<input type="hidden" name="back" value="thread">`,
		"title=\"Refresh this item from GitHub\nLast refresh: none finished yet\" data-last-refresh=\"\"",
	} {
		if !strings.Contains(idle, want) {
			t.Errorf("idle thread lacks %q", want)
		}
	}
	if strings.Contains(idle, watchingTag) || strings.Contains(idle, "data-refreshing") {
		t.Fatal("an idle thread watches for a refresh")
	}

	if loc := x.refresh(url.Values{"id": {one.ID}, "back": {"thread"}}); loc != "/items/thread?id="+url.QueryEscape(one.ID)+threadEnd {
		t.Fatalf("redirect = %q, want the thread", loc)
	}
	running := x.thread(one.ID)
	for _, want := range []string{
		`<span class="zz-refresh-note" data-refreshing role="status">Refreshing from GitHub…</span>`,
		"zz-refresh--running",
		`<script src="/static/reload.js" data-done="0" data-active="1"`,
		`<noscript><meta http-equiv="refresh" content="3; url=/items/thread?id=` + url.QueryEscape(one.ID) + `&amp;refresh=1"></noscript>`,
	} {
		if !strings.Contains(running, want) {
			t.Errorf("thread during its refresh lacks %q:\n%s", want, running)
		}
	}

	// The no-script fallback asks the backend, and stops once the run ended.
	x.d.set("Succeeded")
	rec := httptest.NewRecorder()
	x.h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(one.ID)+"&refresh=1", nil))
	if out := rec.Body.String(); strings.Contains(out, watchingTag) || strings.Contains(out, "zz-refresh--running") {
		t.Fatal("the fallback keeps watching after the refresh ended")
	}
}

// A hidden item's thread offers no refresh, and neither does any page whose pipeline
// cannot refresh one item.
func TestItemRefreshNotOffered(t *testing.T) {
	hidden := ghItem(1, "Hidden")
	hidden.Meta.HiddenAt = time.Now()
	x := newItemHarness(t, hidden)
	if strings.Contains(x.thread(hidden.ID), "/items/refresh-item") {
		t.Fatal("a hidden item's thread offers a refresh")
	}

	store := worklist.NewMemoryStore()
	store.Seed(owner, ghItem(2, "Open"))
	h := New(fakeSessions{&session.User{ID: owner}}, store, &recordPipeline{}, nil, true, nil)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(rec.Body.String(), "/items/refresh-item") {
		t.Fatal("a pipeline without ItemRefresher offers a refresh")
	}
}

// A thread with a reply pending and its item's refresh running has one no-script
// fallback for both: the thread itself, its query kept, without threadEnd, asking the
// backend whether the refresh ended (refreshCheck).
func TestThreadItemRefreshWithAPendingReply(t *testing.T) {
	one := ghItem(1, "First PR")
	one.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "hi", At: time.Now()}}
	x := newItemHarness(t, one)
	x.refresh(url.Values{"id": {one.ID}, "back": {"thread"}})

	rec := httptest.NewRecorder()
	x.h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(one.ID)+"&retry=refused", nil))
	out := rec.Body.String()
	fallback := `url=/items/thread?id=` + url.QueryEscape(one.ID) + `&amp;refresh=1&amp;retry=refused"`
	if n, all := strings.Count(out, fallback), strings.Count(out, `http-equiv="refresh"`); n != 1 || all != 1 {
		t.Fatalf("%d no-script refreshes (%d naming %s), want one covering both (reply poll, refresh watch):\n%s", all, n, fallback, out)
	}
	if !strings.Contains(out, `<script src="/static/thread.js" data-refresh-secs="3" defer></script>`) || !strings.Contains(out, `<script src="/static/reload.js"`) {
		t.Fatal("the thread must poll for its reply and watch its refresh")
	}
}

// afterList is a store whose List, once armed, runs then after reading: what lands
// between a page's read of its items and the rest of its render.
type afterList struct {
	worklist.Store
	then func()
}

func (s *afterList) List(ctx context.Context, owner string) ([]worklist.WorkItem, error) {
	items, err := s.Store.List(ctx, owner)
	if f := s.then; f != nil {
		s.then = nil
		f()
	}
	return items, err
}

// The thread reads the refresh state before its item, as the radar does: when the
// refresh's write lands and the run ends just after the item was read, the page shows
// the old item still watching, so it reloads; it never shows the old item as final.
// Shown with the no-script fallback, which asks the backend.
func TestThreadReadsRefreshStateBeforeTheItem(t *testing.T) {
	ctx := context.Background()
	one := ghItem(1, "Old title")
	mem := worklist.NewMemoryStore()
	mem.Seed(owner, one)
	store := &afterList{Store: mem}
	d := &specDispatcher{phase: "Running"}
	ig := ingest.New(d, "", "", nil, "", "")
	h := New(fakeSessions{&session.User{ID: owner}}, store, ig, nil, true, nil)
	if err := ig.RefreshItem(ctx, owner, one.ID); err != nil {
		t.Fatal(err)
	}
	store.then = func() {
		fresh := one
		fresh.GitHub.Title = "New title"
		if err := mem.Upsert(ctx, owner, fresh); err != nil {
			t.Error(err)
		}
		d.set("Succeeded")
	}
	rec := httptest.NewRecorder()
	h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(one.ID)+"&refresh=1", nil))
	out := rec.Body.String()
	if !strings.Contains(out, "Old title") {
		t.Fatalf("the render read the item after the write:\n%s", out)
	}
	if !strings.Contains(out, `<script src="/static/reload.js"`) || !strings.Contains(out, `refresh=1"></noscript>`) {
		t.Fatalf("the old item renders without a watch, so it never reloads:\n%s", out)
	}
}

// A refresh the backend certainly refused says so on the page it returns to, apart
// from the no-op while another refresh runs. (Reproduced in the PR #70 review.)
type refusingItemDispatcher struct{ specDispatcher }

func (*refusingItemDispatcher) Submit(context.Context, ingest.RunSpec) (string, error) {
	return "", ingest.ErrNotAccepted
}
func TestRefreshItemRefusedIsShown(t *testing.T) {
	one := ghItem(1, "One")
	st := worklist.NewMemoryStore()
	st.Seed(owner, one)
	ig := ingest.New(&refusingItemDispatcher{}, "", "", nil, "", "")
	h := New(fakeSessions{&session.User{ID: owner}}, st, ig, nil, true, nil)
	req := httptest.NewRequest(http.MethodPost, "/items/refresh-item", strings.NewReader(url.Values{"id": {one.ID}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.RefreshItem(rec, req)
	done, active := ig.LocalRefreshState(owner)
	if rec.Code == 303 && rec.Header().Get("Location") == "/#"+itemAnchor(one.ID) && !active && done == 0 {
		t.Errorf("definite refusal: got ordinary redirect %s, no active run, version %d", rec.Header().Get("Location"), done)
	}
	page := httptest.NewRecorder()
	h.Index(page, httptest.NewRequest(http.MethodGet, rec.Header().Get("Location"), nil))
	if !strings.Contains(page.Body.String(), "gofer could not start that refresh") {
		t.Fatal("the radar does not say the refresh was refused")
	}
	plain := httptest.NewRecorder()
	h.Index(plain, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(plain.Body.String(), "gofer could not start that refresh") {
		t.Fatal("the refusal shows on a plain radar")
	}
}

// An attached copy of an item on the radar offers the item's refresh, naming the
// copy, and the click returns to that copy (copyAnchor), the row a filter may leave
// as the only one of it on the page; the item refreshed is the same.
func TestAttachedCopyRefreshReturnsToIt(t *testing.T) {
	one, two := ghItem(1, "First PR"), ghItem(2, "Second PR")
	one.GitHub.Repo, two.GitHub.Repo = "o/r", "o/r"
	one.GitHub.BodyRefs = &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}}}
	x := newItemHarness(t, one, two)
	page := x.radar()
	for _, want := range []string{
		`id="` + copyAnchor(two.ID, one.ID) + `"`,
		`<input type="hidden" name="via" value="` + one.ID + `">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("radar lacks %q", want)
		}
	}
	if n := strings.Count(page, `id="`+itemAnchor(two.ID)+`"`); n != 1 {
		t.Errorf("the item's own anchor appears %d times, want once", n)
	}
	if loc := x.refresh(url.Values{"id": {two.ID}, "via": {one.ID}}); loc != "/#"+copyAnchor(two.ID, one.ID) {
		t.Fatalf("redirect = %q, want the copy clicked", loc)
	}
	if got := x.d.items(); len(got) != 1 || got[0] != two.ID {
		t.Fatalf("dispatched %v, want one run for %s", got, two.ID)
	}
}

// The refresh owed after a post to a few items refreshes those items alone: once
// its run is submitted, each posted item's button spins, the rest are disabled, and
// the run names exactly those items.
func TestPostRefreshSpinsThePostedItems(t *testing.T) {
	one, two, three := ghItem(1, "First PR"), ghItem(2, "Second PR"), ghItem(3, "Third PR")
	x := newItemHarness(t, one, two, three)
	x.h.refreshAfterPost(context.Background(), owner, []string{two.ID, one.ID})
	deadline := time.Now().Add(5 * time.Second)
	for {
		x.d.mu.Lock()
		n := len(x.d.specs)
		x.d.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the owed refresh was never submitted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	x.d.mu.Lock()
	params := x.d.specs[0].Parameters
	x.d.mu.Unlock()
	if want := one.ID + "," + two.ID; params[ingest.ItemsParam] != want {
		t.Fatalf("items = %q, want %q", params[ingest.ItemsParam], want)
	}
	running := x.radar()
	if n := strings.Count(running, "zz-refresh--running"); n != 2 {
		t.Fatalf("%d spinning buttons, want the two posted items'", n)
	}
	if n := strings.Count(running, `type="submit" data-refresh-item disabled title=`); n != 3 {
		t.Fatalf("%d disabled refresh buttons, want all three while the refresh runs", n)
	}
	// Each status poll names them too, so a page rendered before the run was reserved
	// starts them spinning.
	rec := httptest.NewRecorder()
	x.h.RefreshStatus(rec, httptest.NewRequest(http.MethodGet, "/items/refresh-status?done=0", nil))
	var st struct {
		Active bool     `json:"active"`
		Items  []string `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || !st.Active || !slices.Equal(st.Items, []string{one.ID, two.ID}) {
		t.Fatalf("status = %s (err %v), want the two items while active", rec.Body, err)
	}
	x.d.set("Succeeded")
	rec = httptest.NewRecorder()
	x.h.RefreshStatus(rec, httptest.NewRequest(http.MethodGet, "/items/refresh-status?done=0", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Active || st.Items == nil || len(st.Items) != 0 {
		t.Fatalf("status = %s (err %v), want no items once the run ended", rec.Body, err)
	}
}

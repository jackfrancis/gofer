package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// refreshButtonTitle is the tooltip of the refresh button the form for id carries
// on page, or of the radar's Refresh button for id "".
func refreshButtonTitle(t *testing.T, page, id string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)data-refresh-all title="([^"]*)"`)
	if id != "" {
		re = regexp.MustCompile(`(?s)name="id" value="` + regexp.QuoteMeta(id) + `">.*?data-refresh-item[^>]*?title="([^"]*)"`)
	}
	m := re.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no refresh button for %q", id)
	}
	return m[1]
}

// The refresh buttons' tooltips say when the last refresh started: the radar's
// Refresh the latest whole refresh, an item's button the later of that and its own
// refresh; none says so before any finished. Each carries the time for reload.js.
func TestRefreshTooltipsSayWhenLastRefreshed(t *testing.T) {
	ctx := context.Background()
	one, two := ghItem(1, "First PR"), ghItem(2, "Second PR")
	x := newItemHarness(t, one, two)
	ig := x.h.pipeline.(*ingest.Ingestor)
	const none = "Last refresh: none finished yet"

	page := x.radar()
	for _, id := range []string{"", one.ID, two.ID} {
		if got := refreshButtonTitle(t, page, id); !strings.HasSuffix(got, "\n"+none) {
			t.Fatalf("before any refresh, %q says %q", id, got)
		}
	}
	if !strings.Contains(page, `data-refresh-all title="Pull in newly created or updated work from GitHub`) || !strings.Contains(page, `data-last-refresh=""`) {
		t.Fatal("the radar's Refresh lost its tooltip or its time")
	}

	// An item's own refresh: its button says so, the others still say none.
	x.refresh(map[string][]string{"id": {one.ID}})
	x.d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	page = x.radar()
	if got := refreshButtonTitle(t, page, one.ID); !strings.Contains(got, "\nLast refresh: just now (") {
		t.Fatalf("the refreshed item says %q", got)
	}
	for _, id := range []string{"", two.ID} {
		if got := refreshButtonTitle(t, page, id); !strings.HasSuffix(got, "\n"+none) {
			t.Fatalf("an item refresh moved %q: %q", id, got)
		}
	}
	_, items := ig.LastRefresh(owner)
	if !strings.Contains(page, `data-last-refresh="`+refreshStamp(items[one.ID])+`"`) {
		t.Fatal("the refreshed item's button does not carry its time")
	}
	if got := refreshButtonTitle(t, x.thread(one.ID), one.ID); !strings.Contains(got, "\nLast refresh: just now (") {
		t.Fatalf("the item's thread says %q", got)
	}

	// A whole refresh: every button says so.
	x.d.set("Running")
	if err := ig.Refresh(ctx, owner); err != nil {
		t.Fatal(err)
	}
	x.d.set("Succeeded")
	if _, _, err := ig.RefreshState(ctx, owner); err != nil {
		t.Fatal(err)
	}
	page = x.radar()
	for _, id := range []string{"", one.ID, two.ID} {
		if got := refreshButtonTitle(t, page, id); !strings.Contains(got, "\nLast refresh: just now (") {
			t.Fatalf("after a whole refresh, %q says %q", id, got)
		}
	}
}

func TestLastRefreshNote(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 4, 0, 0, time.UTC)
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Time{}, "Last refresh: none finished yet"},
		{now.Add(-30 * time.Second), "Last refresh: just now (Dec 8, 15:03 UTC)"},
		{now.Add(-time.Minute), "Last refresh: 1 minute ago (Dec 8, 15:03 UTC)"},
		{now.Add(-59 * time.Minute), "Last refresh: 59 minutes ago (Dec 8, 14:05 UTC)"},
		{now.Add(-time.Hour), "Last refresh: 1 hour ago (Dec 8, 14:04 UTC)"},
		{now.Add(-47 * time.Hour), "Last refresh: 47 hours ago (Dec 6, 16:04 UTC)"},
		{now.Add(-72 * time.Hour), "Last refresh: 3 days ago (Dec 5, 15:04 UTC)"},
		{now.Add(time.Minute), "Last refresh: just now (Dec 8, 15:05 UTC)"}, // a clock behind the run's
	} {
		if got := lastRefreshNote(c.at, now); got != c.want {
			t.Errorf("lastRefreshNote(%v) = %q, want %q", c.at, got, c.want)
		}
	}
}

// lateHistory is an Ingestor whose last refresh times the test sets, as a success
// learned only after its run had counted as ended changes them while the refresh
// version stands.
type lateHistory struct {
	*ingest.Ingestor
	mu       sync.Mutex
	whole    time.Time
	settling bool
}

func (p *lateHistory) LastRefreshSettling(string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settling
}

func (p *lateHistory) LastRefresh(string) (time.Time, map[string]time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.whole, nil
}

// A status poll asks for the page when the last refresh times changed since its
// render, even with the refresh version unchanged, so an open tab says what a fresh
// render says; one from a page that named no times (rendered before they were named)
// is not reloaded for them.
func TestStatusPollReloadsForNewRefreshTimes(t *testing.T) {
	store := worklist.NewMemoryStore()
	store.Seed(owner, ghItem(1, "First PR"))
	p := &lateHistory{Ingestor: ingest.New(&specDispatcher{phase: "Running"}, "", "", nil, "", "")}
	h := New(fakeSessions{&session.User{ID: owner}}, store, p, nil, true, nil)
	render := func() (done, history string) {
		rec := httptest.NewRecorder()
		h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		m := regexp.MustCompile(`data-done="(\d+)"[^>]*data-history="([^"]+)"`).FindStringSubmatch(rec.Body.String())
		if m == nil {
			t.Fatal("the radar names no refresh times for its poll")
		}
		return m[1], m[2]
	}
	poll := func(q string) bool {
		rec := httptest.NewRecorder()
		h.RefreshStatus(rec, httptest.NewRequest(http.MethodGet, "/items/refresh-status?"+q, nil))
		var st struct {
			Reload bool `json:"reload"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st.Reload
	}
	done, history := render()
	q := "done=" + done + "&history=" + url.QueryEscape(history)
	if poll(q) {
		t.Fatal("reloaded with nothing changed")
	}
	p.mu.Lock()
	p.whole = time.Now().Add(-11 * time.Minute)
	p.mu.Unlock()
	if !poll(q) {
		t.Fatal("a late success left the open page saying what it rendered")
	}
	if poll("done=" + done) {
		t.Fatal("a page that named no times was reloaded for them")
	}
	done2, history2 := render()
	if done2 != done || history2 == history {
		t.Fatalf("render: done %s history %s, was %s %s", done2, history2, done, history)
	}
	if poll("done=" + done2 + "&history=" + url.QueryEscape(history2)) {
		t.Fatal("reloaded again after rendering the new times")
	}
}

// A thread watches no refresh while none runs, but while the backend is being asked
// how an expired run went (LastRefreshSettling) it watches that lookup: polling at
// the busy pace, stopping once idle, with nothing disabled and no no-script reload,
// and each poll says whether it has settled, so the page keeps asking until then.
func TestIdleThreadWatchesASettlingLookup(t *testing.T) {
	store := worklist.NewMemoryStore()
	item := ghItem(1, "First PR")
	store.Seed(owner, item)
	p := &lateHistory{Ingestor: ingest.New(&specDispatcher{phase: "Running"}, "", "", nil, "", ""), settling: true}
	h := New(fakeSessions{&session.User{ID: owner}}, store, p, nil, true, nil)
	thread := func() string {
		rec := httptest.NewRecorder()
		h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(item.ID), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("thread: %d", rec.Code)
		}
		return rec.Body.String()
	}
	poll := func() (settling bool) {
		rec := httptest.NewRecorder()
		h.RefreshStatus(rec, httptest.NewRequest(http.MethodGet, "/items/refresh-status?done=0", nil))
		var st struct {
			Active   bool `json:"active"`
			Settling bool `json:"settling"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Active {
			t.Fatalf("status %s (err %v): a settling lookup is not a refresh in flight", rec.Body, err)
		}
		return st.Settling
	}
	page := thread()
	tag := regexp.MustCompile(`<script src="/static/reload.js"[^>]*>`).FindString(page)
	for _, want := range []string{`data-done="0"`, `data-active="0"`, `data-poll-secs="3"`, `data-idle-poll-secs="3"`, `data-stop-idle="1"`, `data-history="`} {
		if !strings.Contains(tag, want) {
			t.Fatalf("the thread's watcher %q lacks %s", tag, want)
		}
	}
	if strings.Contains(page, `http-equiv="refresh"`) || strings.Contains(page, "data-refresh-item disabled") {
		t.Fatal("a settling lookup reloads without script or disables the button")
	}
	if !poll() {
		t.Fatal("the poll does not say the lookup is settling")
	}
	p.mu.Lock()
	p.settling = false
	p.mu.Unlock()
	if poll() {
		t.Fatal("the poll still says settling")
	}
	if tag := regexp.MustCompile(`<script src="/static/reload.js"[^>]*>`).FindString(thread()); !strings.Contains(tag, `data-watch="0"`) {
		t.Fatalf("a settled thread still watches: %q", tag)
	}
}

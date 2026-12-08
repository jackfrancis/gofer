package webui

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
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

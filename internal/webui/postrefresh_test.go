package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

var _ FollowUpItemsRefresher = (*ingest.Ingestor)(nil)

// recorder returns h's recording pipeline, with background work run inline.
func recorder(t *testing.T, h *Handler) *recordPipeline {
	t.Helper()
	h.background = func(f func()) { f() }
	p, ok := h.pipeline.(*recordPipeline)
	if !ok {
		t.Fatalf("pipeline is %T", h.pipeline)
	}
	return p
}

// A bulk comment that posted owes the owner a refresh ranking the items it posted
// to; one that posted nothing asks for none.
func TestCommentRefreshesAfterPosting(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true})
	p := recorder(t, h)
	posted(t, h, commentForm(h, "   ", "github:a/one#1"))
	if len(p.itemRefreshes)+p.followUps+p.refreshed != 0 {
		t.Fatalf("a comment that posted nothing asked for a refresh: %v, %d, %d", p.itemRefreshes, p.followUps, p.refreshed)
	}
	posted(t, h, commentForm(h, "ping", "github:a/one#1", "github:b/two#2"))
	if len(p.itemRefreshes) != 1 || !slices.Equal(p.itemRefreshes[0], []string{"github:a/one#1", "github:b/two#2"}) || p.followUps+p.refreshed != 0 {
		t.Fatalf("a posted comment asked for %v, %d follow-ups, %d refreshes; want one refresh of both items", p.itemRefreshes, p.followUps, p.refreshed)
	}
}

// Only the items the batch posted to (or may have) are named.
func TestCommentRefreshNamesPostedItems(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true, refuseAll: "rate limited", refuseAfter: 1})
	p := recorder(t, h)
	posted(t, h, commentForm(h, "ping", "github:a/one#1", "github:b/two#2"))
	if len(p.itemRefreshes) != 1 || !slices.Equal(p.itemRefreshes[0], []string{"github:a/one#1"}) {
		t.Fatalf("refreshes %v, want only the posted item", p.itemRefreshes)
	}
}

// Approve PR, which posts and approves, owes a refresh too.
func TestApproveRefreshesAfterPosting(t *testing.T) {
	h := approveFixture(t, &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}})
	p := recorder(t, h)
	posted(t, h, approveForm(h, "/lgtm", "github:a/one#1"))
	if len(p.itemRefreshes) != 1 || !slices.Equal(p.itemRefreshes[0], []string{"github:a/one#1"}) {
		t.Fatalf("Approve PR asked for %v, want one refresh of the item", p.itemRefreshes)
	}
}

// followUpPipeline hides recordPipeline's RefreshFollowUpItems; plainPipeline hides
// both follow-ups.
type (
	followUpPipeline struct {
		Pipeline
		FollowUpRefresher
	}
	plainPipeline struct{ Pipeline }
)

// A Pipeline that cannot owe a refresh for some items owes a whole one, in the
// background; one that cannot owe any gets a plain refresh.
func TestPostRefreshFallbacks(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true})
	rp := recorder(t, h)
	h.pipeline = followUpPipeline{rp, rp}
	posted(t, h, commentForm(h, "ping", "github:a/one#1"))
	if rp.followUps != 1 || rp.refreshed != 0 || len(rp.itemRefreshes) != 0 {
		t.Fatalf("got %d follow-ups, %d refreshes, %v; want one follow-up", rp.followUps, rp.refreshed, rp.itemRefreshes)
	}
	h.pipeline = plainPipeline{rp}
	posted(t, h, commentForm(h, "ping", "github:a/one#1"))
	if rp.refreshed != 1 || rp.followUps != 1 {
		t.Fatalf("got %d refreshes, %d follow-ups; want one plain refresh", rp.refreshed, rp.followUps)
	}
}

// Submitting a pending review owes a refresh of its pull request when it was, or
// may have been, submitted; a review found already submitted elsewhere, or a
// refusal, asks none.
func TestSubmitDraftReviewRefreshes(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		res  comment.SubmitResult
		want int
	}{
		"submitted": {comment.SubmitResult{Submitted: true, URL: submitLink}, 1},
		"unknown":   {comment.SubmitResult{Unknown: true, Error: "may have been submitted"}, 1},
		"gone":      {comment.SubmitResult{Gone: true, Error: "no longer pending"}, 0},
		"refused":   {comment.SubmitResult{Error: "summary was changed on GitHub"}, 0},
	} {
		c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: tc.res}
		h, _, _ := draftFixture(t, c, createdThread(at))
		p := recorder(t, h)
		postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin")
		if len(p.itemRefreshes) != tc.want || (tc.want > 0 && !slices.Equal(p.itemRefreshes[0], []string{draftItemID})) || p.followUps+p.refreshed != 0 {
			t.Errorf("%s: refreshes %v, %d follow-ups, %d plain; want %d of the pull request", name, p.itemRefreshes, p.followUps, p.refreshed, tc.want)
		}
	}
	// Refused before anything is sent (cross-site): no refresh.
	c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true}}
	h, _, _ := draftFixture(t, c, createdThread(at))
	p := recorder(t, h)
	postSubmit(h, submitForm(at), "Sec-Fetch-Site", "cross-site")
	if len(p.itemRefreshes) != 0 {
		t.Errorf("a refused submission asked for %v", p.itemRefreshes)
	}
}

// proberPipeline reports a fixed refresh state: local (LocalRefreshState), and from
// the backend (RefreshState).
type proberPipeline struct {
	*recordPipeline
	done                uint64
	active, backendLive bool
}

func (p proberPipeline) LocalRefreshState(string) (uint64, bool) { return p.done, p.active }
func (p proberPipeline) RefreshState(context.Context, string) (uint64, bool, error) {
	return p.done, p.backendLive, nil
}

// receiptPage renders the thread at query for createdThread(at) with its receipt
// marked submitted, over a pipeline reporting active locally and backendLive from
// the backend.
func receiptPage(t *testing.T, at time.Time, submitted string, query url.Values, active, backendLive bool) string {
	t.Helper()
	th := createdThread(at)
	th[3].DraftReceipt.Submitted = submitted
	h, p, _ := draftFixture(t, &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}}, th)
	h.pipeline = proberPipeline{recordPipeline: p, done: 7, active: active, backendLive: backendLive}
	rec := httptest.NewRecorder()
	h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?"+query.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("thread = %d", rec.Code)
	}
	return rec.Body.String()
}

// The thread a submitted review lands on (its receipt) watches the refresh the
// submission asked for while one is in flight, so the header catches up without a
// click; the same thread without that receipt, with one not submitted by gofer, or
// with no refresh in flight (a receipt revisited later), does not.
func TestSubmittedReceiptWatchesTheRefresh(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	receipt := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {strconv.FormatInt(at.UnixNano(), 10)}}
	const watcher = `src="/static/reload.js" data-done="7" data-active="1"`
	for _, mark := range []string{worklist.SubmittedApproved, worklist.SubmittedCommented} {
		out := receiptPage(t, at, mark, receipt, true, true)
		if !strings.Contains(out, watcher) {
			t.Errorf("%s: the receipt does not watch the refresh:\n%s", mark, out)
		}
		// It watches only the refresh its submission asked for: once none is in
		// flight (that one gave up), it stops rather than reload on a later one.
		if !strings.Contains(out, `data-stop-idle="1"`) {
			t.Errorf("%s: the receipt's watcher keeps polling when idle", mark)
		}
	}
	other := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {strconv.FormatInt(at.Add(time.Second).UnixNano(), 10)}}
	for name, tc := range map[string]struct {
		mark   string
		query  url.Values
		active bool
	}{
		"not submitted":       {"", receipt, true},
		"submitted elsewhere": {worklist.SubmittedElsewhere, receipt, true},
		"no receipt link":     {worklist.SubmittedApproved, url.Values{"id": {draftItemID}}, true},
		"another attempt":     {worklist.SubmittedApproved, other, true},
		"no refresh running":  {worklist.SubmittedApproved, receipt, false},
	} {
		out := receiptPage(t, at, tc.mark, tc.query, tc.active, tc.active)
		if strings.Contains(out, "/static/reload.js") || strings.Contains(out, "is refreshing this pull request") {
			t.Errorf("%s: the thread watches the refresh", name)
		}
	}
}

// Without script, a submitted receipt offers a Reload link while its refresh runs,
// back to the receipt, whose render asks the backend whether the refresh ended
// (refresh=1), so the link goes once it has.
func TestSubmittedReceiptNoScriptReload(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	receipt := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {strconv.FormatInt(at.UnixNano(), 10)}}
	out := receiptPage(t, at, worklist.SubmittedApproved, receipt, true, true)
	reload := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {receipt.Get("at")}, refreshCheck: {"1"}}
	// No fragment: once the page is at this URL, a link to it with one only scrolls.
	link := `<a href="/items/thread?` + strings.ReplaceAll(reload.Encode(), "&", "&amp;") + `">Reload</a>`
	if !strings.Contains(out, "<noscript><p class=\"zz-meta\">gofer is refreshing this pull request from GitHub. "+link) {
		t.Fatalf("no reload link %s on the receipt:\n%s", link, out)
	}
	// The reload asks the backend, which says the refresh ended though gofer had
	// not seen it end: neither the link nor the watcher.
	checked := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {receipt.Get("at")}, refreshCheck: {"1"}}
	if out := receiptPage(t, at, worklist.SubmittedApproved, checked, true, false); strings.Contains(out, "is refreshing this pull request") || strings.Contains(out, "/static/reload.js") {
		t.Fatal("the no-script reload still offers a reload once the backend says the refresh ended")
	}
}

// reload.js stops polling on an idle answer only when told to (a submitted receipt);
// the radar and an item awaiting its post-unhide refresh keep polling.
func TestReloadStopsIdleOnlyWhenTold(t *testing.T) {
	b, err := staticFS.ReadFile("static/reload.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{`getAttribute("data-stop-idle") === "1"`, "if (!active && stopIdle) {"} {
		if !strings.Contains(js, want) {
			t.Errorf("reload.js lacks %q", want)
		}
	}
	if out := renderPage(t, pageData{View: "worklist", WatchRefresh: true, RefreshDone: 3, PollSecs: 3, IdlePollSecs: 30}); !strings.Contains(out, "/static/reload.js") || strings.Contains(out, "data-stop-idle") {
		t.Error("the radar's watcher must keep polling when idle")
	}
}

// A comment or Approve PR posted from an item's thread (ADR 0013) owes a refresh of
// that item, as the radar's bulk comment does; a refused one asks none.
func TestThreadCommentRefreshesAfterPosting(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, p := threadCommentFixture(t, c)
	id := "github:a/one#1"
	threadPosted(t, h, threadCommentForm(t, h, id, "Thanks, this reads well."))
	if len(p.itemRefreshes) != 1 || !slices.Equal(p.itemRefreshes[0], []string{id}) {
		t.Fatalf("a thread comment asked for %v, want one refresh of %s", p.itemRefreshes, id)
	}
	form := threadCommentForm(t, h, id, "lgtm")
	form.Set("action", "approve")
	threadPosted(t, h, form)
	if len(p.itemRefreshes) != 2 || !slices.Equal(p.itemRefreshes[1], []string{id}) {
		t.Fatalf("a thread Approve PR asked for %v, want a second refresh of %s", p.itemRefreshes, id)
	}
	form = threadCommentForm(t, h, id, "nice work") // no approval words: refused
	form.Set("action", "approve")
	threadPosted(t, h, form)
	if len(p.itemRefreshes) != 2 {
		t.Fatalf("a refused thread Approve PR asked for a refresh: %v", p.itemRefreshes)
	}
}

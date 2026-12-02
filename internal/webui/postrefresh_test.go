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

var _ ItemRefresher = (*ingest.Ingestor)(nil)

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

// proberPipeline reports a fixed refresh state.
type proberPipeline struct {
	*recordPipeline
	done   uint64
	active bool
}

func (p proberPipeline) LocalRefreshState(string) (uint64, bool) { return p.done, p.active }
func (p proberPipeline) RefreshState(context.Context, string) (uint64, bool, error) {
	return p.done, p.active, nil
}

// The thread a submitted review lands on (its receipt) watches the refresh the
// submission asked for, so the header catches up without a click; the same thread
// without that receipt, or with one not submitted by gofer, does not.
func TestSubmittedReceiptWatchesTheRefresh(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	page := func(submitted string, query url.Values) string {
		th := createdThread(at)
		th[3].DraftReceipt.Submitted = submitted
		h, p, _ := draftFixture(t, &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}}, th)
		h.pipeline = proberPipeline{recordPipeline: p, done: 7, active: true}
		rec := httptest.NewRecorder()
		h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?"+query.Encode(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("thread = %d", rec.Code)
		}
		return rec.Body.String()
	}
	receipt := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {strconv.FormatInt(at.UnixNano(), 10)}}
	const watcher = `src="/static/reload.js" data-done="7" data-active="1"`
	for _, mark := range []string{worklist.SubmittedApproved, worklist.SubmittedCommented} {
		if out := page(mark, receipt); !strings.Contains(out, watcher) {
			t.Errorf("%s: the receipt does not watch the refresh:\n%s", mark, out)
		}
	}
	other := url.Values{"id": {draftItemID}, "receipt": {"a"}, "at": {strconv.FormatInt(at.Add(time.Second).UnixNano(), 10)}}
	for name, tc := range map[string]struct {
		mark  string
		query url.Values
	}{
		"not submitted":       {"", receipt},
		"submitted elsewhere": {worklist.SubmittedElsewhere, receipt},
		"no receipt link":     {worklist.SubmittedApproved, url.Values{"id": {draftItemID}}},
		"another attempt":     {worklist.SubmittedApproved, other},
	} {
		if out := page(tc.mark, tc.query); strings.Contains(out, "/static/reload.js") {
			t.Errorf("%s: the thread watches the refresh", name)
		}
	}
}

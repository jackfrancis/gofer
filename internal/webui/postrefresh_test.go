package webui

import (
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
)

// inlineRefresh makes h's background work run inline, so a test sees the refresh a
// post asked for once the handler returns, and returns h's recording pipeline.
func inlineRefresh(t *testing.T, h *Handler) *recordPipeline {
	t.Helper()
	h.background = func(f func()) { f() }
	p, ok := h.pipeline.(*recordPipeline)
	if !ok {
		t.Fatalf("pipeline is %T", h.pipeline)
	}
	return p
}

// A bulk comment that posted owes the owner a refresh; one that posted nothing asks
// for none.
func TestCommentRefreshesAfterPosting(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true})
	p := inlineRefresh(t, h)
	posted(t, h, commentForm(h, "   ", "github:a/one#1"))
	if p.followUps+p.refreshed != 0 {
		t.Fatalf("a comment that posted nothing asked for %d follow-ups, %d refreshes", p.followUps, p.refreshed)
	}
	posted(t, h, commentForm(h, "ping", "github:a/one#1", "github:b/two#2"))
	if p.followUps != 1 || p.refreshed != 0 {
		t.Fatalf("a posted comment asked for %d follow-ups, %d refreshes; want one follow-up", p.followUps, p.refreshed)
	}
}

// Approve PR, which posts and approves, owes a refresh too.
func TestApproveRefreshesAfterPosting(t *testing.T) {
	h := approveFixture(t, &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}})
	p := inlineRefresh(t, h)
	posted(t, h, approveForm(h, "/lgtm", "github:a/one#1"))
	if p.followUps != 1 {
		t.Fatalf("Approve PR asked for %d follow-ups, want 1", p.followUps)
	}
}

// plainPipeline hides recordPipeline's RefreshFollowUp.
type plainPipeline struct{ Pipeline }

// A Pipeline that cannot owe a refresh gets a plain one.
func TestPostRefreshWithoutFollowUp(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true})
	rp := inlineRefresh(t, h)
	h.pipeline = plainPipeline{rp}
	posted(t, h, commentForm(h, "ping", "github:a/one#1"))
	if rp.refreshed != 1 || rp.followUps != 0 {
		t.Fatalf("got %d refreshes, %d follow-ups; want one refresh", rp.refreshed, rp.followUps)
	}
}

// Submitting a pending review owes a refresh when it was, or may have been,
// submitted; a review found already submitted elsewhere, or a refusal, asks none.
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
		p := inlineRefresh(t, h)
		postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin")
		if p.followUps != tc.want || p.refreshed != 0 {
			t.Errorf("%s: %d follow-ups, %d refreshes; want %d follow-ups", name, p.followUps, p.refreshed, tc.want)
		}
	}
	// Refused before anything is sent (cross-site): no refresh.
	c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true}}
	h, _, _ := draftFixture(t, c, createdThread(at))
	p := inlineRefresh(t, h)
	postSubmit(h, submitForm(at), "Sec-Fetch-Site", "cross-site")
	if p.followUps != 0 {
		t.Errorf("a refused submission asked for %d follow-ups", p.followUps)
	}
}

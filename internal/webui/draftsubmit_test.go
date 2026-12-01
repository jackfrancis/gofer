package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// fakeSubmitCommenter also submits pending reviews.
type fakeSubmitCommenter struct {
	fakeReviewCommenter
	submitResult comment.SubmitResult
	submits      []comment.Submission
}

func (f *fakeSubmitCommenter) SubmitReview(_ context.Context, _ string, s comment.Submission) (comment.SubmitResult, error) {
	f.submits = append(f.submits, s)
	return f.submitResult, nil
}

const submitLink = "https://github.com/o/r/pull/1#pullrequestreview-77"

// createdThread is draftedThread with the draft approving and confirmed: a pending
// review created with the summary and the approval commands, claimed at `at`.
func createdThread(at time.Time) []worklist.Message {
	th := draftedThread(at)
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	th[3].DraftReceipt = &worklist.DraftReceipt{State: worklist.DraftCreated, URL: submitLink, Body: worklist.ReviewBody("- Add a test.", true), At: at}
	return th
}

func postSubmit(h *Handler, form url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/draft-review/submit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.SubmitDraftReview(rec, req)
	return rec
}

func submitForm(at time.Time) url.Values {
	return url.Values{"id": {draftItemID}, "msg": {"a"}, "at": {strconv.FormatInt(at.UnixNano(), 10)}}
}

// The receipt of a created review offers to submit it, as an approval when the owner
// kept the approval commands, only with a commenter that submits; once submitted it
// says so and offers nothing.
func TestThreadOffersSubmit(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	submits := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}}
	h, _, _ := draftFixture(t, submits, createdThread(at))
	page, _ := threadPage(t, h)
	if !strings.Contains(page, `action="/items/draft-review/submit"`) || !strings.Contains(page, ">Submit and approve</button>") || !strings.Contains(page, `name="at" value="`+strconv.FormatInt(at.UnixNano(), 10)+`"`) {
		t.Fatalf("no approve-and-submit form on the receipt:\n%s", page)
	}

	commentOnly := createdThread(at)
	commentOnly[3].DraftReceipt.Body = "- Add a test."
	h, _, _ = draftFixture(t, submits, commentOnly)
	if page, _ := threadPage(t, h); !strings.Contains(page, ">Submit review</button>") {
		t.Error("a review without the approval commands is not offered as a comment")
	}

	h, _, _ = draftFixture(t, &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, createdThread(at))
	if page, _ := threadPage(t, h); strings.Contains(page, "/items/draft-review/submit") || !strings.Contains(page, "Open pending review on GitHub") {
		t.Error("a commenter that cannot submit offered to, or lost the link to the review")
	}

	done := createdThread(at)
	done[3].DraftReceipt.Submitted = worklist.SubmittedApproved
	h, _, _ = draftFixture(t, submits, done)
	page, _ = threadPage(t, h)
	if strings.Contains(page, "/items/draft-review/submit") || !strings.Contains(page, "gofer submitted this review on GitHub as an approval") || strings.Contains(page, "Before you submit on GitHub") {
		t.Errorf("a submitted review's receipt:\n%s", page)
	}
}

// Submitting sends what the store holds (the receipt's body and review, the draft's
// pull request and approved revision), records it on the receipt and lands back on
// it; a replay sends nothing again.
func TestSubmitDraftReviewSendsTheStoredReview(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true, URL: submitLink}}
	th := createdThread(at)
	h, _, store := draftFixture(t, c, th)
	form := submitForm(at)
	form.Set("body", "injected")
	rec := postSubmit(h, form, "Sec-Fetch-Site", "same-origin")
	if len(c.submits) != 1 {
		t.Fatalf("status %d, submits %+v\n%s", rec.Code, c.submits, rec.Body.String())
	}
	got := c.submits[0]
	if got.Repo != "o/r" || got.Number != 1 || got.ReviewID != 77 || got.Body != th[3].DraftReceipt.Body || !got.Approve || got.Commit != draftCommit || got.BaseRef != "main" || got.Diff != draftDiff {
		t.Errorf("submitted %+v", got)
	}
	if loc, _ := receiptLocation(t, rec, false); !strings.Contains(loc, "receipt=a") {
		t.Errorf("Location %q", loc)
	}
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	if stored.Thread[3].DraftReceipt.Submitted != worklist.SubmittedApproved {
		t.Errorf("receipt %+v", stored.Thread[3].DraftReceipt)
	}
	if rec := postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusSeeOther || len(c.submits) != 1 {
		t.Errorf("replay: status %d, submits %d", rec.Code, len(c.submits))
	}
}

// Nothing is sent cross-site, for another attempt, or for a receipt with nothing to
// submit. A review no longer pending is recorded as such; a lost answer and a
// refusal record nothing, so the receipt still offers it.
func TestSubmitDraftReviewRefusalsAndOutcomes(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	newC := func(res comment.SubmitResult) *fakeSubmitCommenter {
		return &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: res}
	}
	c := newC(comment.SubmitResult{Submitted: true})
	h, _, _ := draftFixture(t, c, createdThread(at))
	if rec := postSubmit(h, submitForm(at), "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", rec.Code)
	}
	if rec := postSubmit(h, submitForm(at.Add(time.Second)), "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict {
		t.Errorf("another attempt: %d", rec.Code)
	}
	noLink := createdThread(at)
	noLink[3].DraftReceipt.URL = ""
	h2, _, _ := draftFixture(t, c, noLink)
	if rec := postSubmit(h2, submitForm(at), "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict {
		t.Errorf("no review id: %d", rec.Code)
	}
	if len(c.submits) != 0 {
		t.Fatalf("submitted %+v", c.submits)
	}

	for name, tc := range map[string]struct {
		res    comment.SubmitResult
		status int
		mark   string
	}{
		"gone":    {comment.SubmitResult{Gone: true, Error: "no longer pending"}, http.StatusSeeOther, worklist.SubmittedElsewhere},
		"unknown": {comment.SubmitResult{Unknown: true, Error: "may have been submitted"}, http.StatusOK, ""},
		"refused": {comment.SubmitResult{Error: "summary was changed on GitHub"}, http.StatusConflict, ""},
	} {
		c := newC(tc.res)
		h, _, store := draftFixture(t, c, createdThread(at))
		rec := postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin")
		if rec.Code != tc.status || (tc.res.Error != "" && tc.status != http.StatusSeeOther && !strings.Contains(rec.Body.String(), tc.res.Error)) {
			t.Errorf("%s: status %d\n%s", name, rec.Code, rec.Body.String())
		}
		stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
		if got := stored.Thread[3].DraftReceipt.Submitted; got != tc.mark {
			t.Errorf("%s: recorded %q, want %q", name, got, tc.mark)
		}
	}
	h, _, _ = draftFixture(t, newC(comment.SubmitResult{}), func() []worklist.Message {
		th := createdThread(at)
		th[3].DraftReceipt.Submitted = worklist.SubmittedElsewhere
		return th
	}())
	if page, _ := threadPage(t, h); !strings.Contains(page, "no longer pending on GitHub") || strings.Contains(page, "/items/draft-review/submit") {
		t.Error("a review found no longer pending still offers to submit")
	}
}

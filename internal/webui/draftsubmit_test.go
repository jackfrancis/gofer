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

// submitForm is the receipt's form for the attempt claimed at `at`, as rendered for
// an approval.
func submitForm(at time.Time) url.Values {
	return url.Values{"id": {draftItemID}, "msg": {"a"}, "at": {strconv.FormatInt(at.UnixNano(), 10)}, "event": {submitApprove}}
}

// The receipt of a created review offers to submit it, as an approval when the owner
// kept the approval commands, only with a commenter that submits; once submitted it
// says so and offers nothing.
func TestThreadOffersSubmit(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	submits := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}}
	h, _, _ := draftFixture(t, submits, createdThread(at))
	page, _ := threadPage(t, h)
	if !strings.Contains(page, `action="/items/draft-review/submit"`) || !strings.Contains(page, ">Submit and approve</button>") || !strings.Contains(page, `name="at" value="`+strconv.FormatInt(at.UnixNano(), 10)+`"`) || !strings.Contains(page, `name="event" value="approve"`) {
		t.Fatalf("no approve-and-submit form on the receipt:\n%s", page)
	}

	commentOnly := createdThread(at)
	commentOnly[3].DraftReceipt.Body = "- Add a test."
	h, _, _ = draftFixture(t, submits, commentOnly)
	if page, _ := threadPage(t, h); !strings.Contains(page, ">Submit review</button>") || !strings.Contains(page, `name="event" value="comment"`) {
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
	page, _ := threadPage(t, h)
	if !strings.Contains(page, "already submitted on GitHub") || strings.Contains(page, "/items/draft-review/submit") {
		t.Error("a review found already submitted still offers to submit")
	}
	// The saved text stays, to recover a summary GitHub's dialog dropped.
	if !strings.Contains(page, "The text gofer saved") || !strings.Contains(page, `aria-label="Copy the saved review summary"`) {
		t.Errorf("a review submitted elsewhere lost its saved text:\n%s", page)
	}
}

// A pending review the owner submitted on GitHub (their latest submitted review,
// as enrich read it, is later than the confirmation) is kept on the thread only as
// a record: nothing to submit, open as pending or paste, and a stale form's POST
// sends nothing and lands on that record. A review submitted before the
// confirmation changes nothing.
func TestReceiptRetiresAReviewSubmittedOnGitHub(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	seed := func(mark *worklist.ReviewMark) (*Handler, *fakeSubmitCommenter, worklist.Store) {
		c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true, URL: submitLink}}
		h, _, store := draftFixture(t, c, createdThread(at))
		it, _, _ := store.Get(context.Background(), "github:42", draftItemID)
		it.GitHub.MyReview = mark
		store.(*worklist.MemoryStore).Seed("github:42", it)
		return h, c, store
	}

	h, _, _ := seed(&worklist.ReviewMark{Commit: draftCommit, Head: draftCommit, At: at.Add(-time.Minute)})
	if page, _ := threadPage(t, h); !strings.Contains(page, ">Submit and approve</button>") || !strings.Contains(page, "Before you submit on GitHub") {
		t.Error("a review submitted before the confirmation retired the pending one")
	}

	h, c, store := seed(&worklist.ReviewMark{Commit: draftCommit, Head: draftCommit, At: at.Add(26 * time.Minute)})
	page, _ := threadPage(t, h)
	for _, gone := range []string{"/items/draft-review/submit", "Open pending review on GitHub", "Before you submit on GitHub", "Pending review created on GitHub", "draft the comments again"} {
		if strings.Contains(page, gone) {
			t.Errorf("a review submitted on GitHub still shows %q", gone)
		}
	}
	if !strings.Contains(page, "already submitted on GitHub") || !strings.Contains(page, "Open review on GitHub") || !strings.Contains(page, "The text gofer saved") {
		t.Errorf("a review submitted on GitHub lost its record:\n%s", page)
	}

	rec := postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusSeeOther || len(c.submits) != 0 {
		t.Errorf("a stale submit form: status %d, submits %+v", rec.Code, c.submits)
	}
	if loc, _ := receiptLocation(t, rec, false); !strings.Contains(loc, "receipt=a") {
		t.Errorf("Location %q", loc)
	}
	if stored, _, _ := store.Get(context.Background(), "github:42", draftItemID); stored.Thread[3].DraftReceipt.Submitted != "" {
		t.Errorf("the inferred submission was stored: %+v", stored.Thread[3].DraftReceipt)
	}
}

// A confirmed draft stored under older rules (DraftReview.Current) keeps a
// read-only receipt: no submit button, and the POST refuses it.
func TestSubmitRefusesAnOutdatedDraft(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true}}
	th := createdThread(at)
	th[3].Draft.Body = "- Add a test.\n/hold" // today's rules make the command line inert
	if th[3].Draft.Current() {
		t.Fatal("the fixture draft is current")
	}
	h, _, _ := draftFixture(t, c, th)
	if page, _ := threadPage(t, h); strings.Contains(page, "/items/draft-review/submit") || !strings.Contains(page, "Open pending review on GitHub") {
		t.Errorf("an outdated draft's receipt:\n%s", page)
	}
	if rec := postSubmit(h, submitForm(at), "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict || len(c.submits) != 0 {
		t.Errorf("status %d, submits %+v", rec.Code, c.submits)
	}
}

// GitHub refuses an author's approval: on the owner's own pull request (by stored
// author, or, for an item stored before authors, by the author reason) an approving
// review is offered, and submitted, as a comment, but its approval commands still go
// only with the revision the review read. A form rendered as "Submit and approve"
// before the author was known submits nothing.
func TestSubmitOwnPullRequestAsComment(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c := &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}, submitResult: comment.SubmitResult{Submitted: true}}
	byReason := createdThread(at)
	h, _, store := draftFixture(t, c, byReason)
	_ = store.Update(context.Background(), "github:42", func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		cur[0].Signals.Reasons = []worklist.Reason{worklist.ReasonAuthor}
		return cur, nil
	})
	if page, _ := threadPage(t, h); !strings.Contains(page, ">Submit review</button>") {
		t.Errorf("an own pull request known by its author reason offers an approval:\n%s", page)
	}

	h, _, store = draftFixture(t, c, createdThread(at))
	stale := submitForm(at) // rendered as "Submit and approve" before the author was known
	_ = store.Update(context.Background(), "github:42", func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		cur[0].GitHub.Author = "OctoCat"
		return cur, nil
	})
	if rec := postSubmit(h, stale, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict || len(c.submits) != 0 {
		t.Fatalf("a stale approve form: status %d, submits %+v", rec.Code, c.submits)
	}
	page, _ := threadPage(t, h)
	if !strings.Contains(page, ">Submit review</button>") || strings.Contains(page, "Submit and approve") || !strings.Contains(page, "does not let you approve your own pull request") {
		t.Errorf("own pull request:\n%s", page)
	}
	form := submitForm(at)
	form.Set("event", submitComment)
	postSubmit(h, form, "Sec-Fetch-Site", "same-origin")
	if len(c.submits) != 1 || c.submits[0].Approve || c.submits[0].Body != worklist.ReviewBody("- Add a test.", true) {
		t.Fatalf("submits %+v", c.submits)
	}
	if got := c.submits[0]; got.Commit != draftCommit || got.BaseRef != "main" || got.Diff != draftDiff {
		t.Errorf("the approval commands went without their revision: %+v", got)
	}
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	if stored.Thread[3].DraftReceipt.Submitted != worklist.SubmittedCommented {
		t.Errorf("recorded %q", stored.Thread[3].DraftReceipt.Submitted)
	}
}

// The result page a receipt link falls back to (the thread no longer offers that
// draft: commenting disconnected, say) says the review was submitted, never that it
// is still a draft only the owner sees.
func TestReceiptFallbackShowsSubmission(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for submitted, want := range map[string]string{
		worklist.SubmittedApproved:  "gofer submitted this review on GitHub as an approval",
		worklist.SubmittedElsewhere: "The text gofer saved",
	} {
		th := createdThread(at)
		th[3].DraftReceipt.Submitted = submitted
		h, _, _ := draftFixture(t, &fakeSubmitCommenter{fakeReviewCommenter: fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true}}}, th)
		rec := httptest.NewRecorder()
		h.Thread(rec, httptest.NewRequest(http.MethodGet, "/items/thread?id="+url.QueryEscape(draftItemID)+"&receipt=a&at="+strconv.FormatInt(at.UnixNano(), 10), nil))
		page := rec.Body.String()
		if !strings.Contains(page, "<h1>Review submitted</h1>") || !strings.Contains(page, want) || strings.Contains(page, "only you can see") {
			t.Errorf("%s: fallback page:\n%s", submitted, page)
		}
	}
}

package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/worklist"
)

func postEdit(h *Handler, form url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/draft-review/edit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.EditDraftReview(rec, req)
	return rec
}

// editLanding checks that a saved edit redirected to the thread's draft with the
// outcome named, and returns the page it lands on.
func editLanding(t *testing.T, h *Handler, rec *httptest.ResponseRecorder, outcome string) string {
	t.Helper()
	loc := rec.Header().Get("Location")
	target, frag, _ := strings.Cut(loc, "#")
	u, err := url.Parse(target)
	if rec.Code != http.StatusSeeOther || err != nil || u.Path != "/items/thread" || frag != draftAnchor || u.Query().Get("id") != draftItemID || u.Query().Get("draft_edit") != outcome {
		t.Fatalf("status %d, Location %q, want the thread's draft with draft_edit=%s\n%s", rec.Code, loc, outcome, rec.Body.String())
	}
	got := getThread(h, target)
	if got.Code != http.StatusOK {
		t.Fatalf("thread: status %d", got.Code)
	}
	return got.Body.String()
}

// The offered draft is one form: each comment and the summary is a checkbox with its
// stored text in a box to edit in place, naming the draft (msg, digest); Create posts
// it, Save edits posts it elsewhere; the approval is shown, not editable. There is no
// separate edit mode.
func TestThreadOffersDraftEditing(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, _ := draftFixture(t, c, th)
	page, _ := threadPage(t, h)
	for _, want := range []string{
		// The anchor id, and a key naming this draft (its turn and digest), so a background
		// swap never puts a held form of one draft under another's reply.
		`id="draft-review" data-key="draft-a-` + th[3].Draft.Digest() + `" data-swap-retire=`, `method="post" action="/items/draft-review/create"`,
		`<input type="hidden" name="sel" value="1">`, `name="msg" value="a"`, `name="digest" value="` + th[3].Draft.Digest() + `"`,
		`name="c" value="0" checked`, `name="body-0" rows="4" maxlength="4096" aria-label="Text of comment 1">Rename x.</textarea>`,
		`name="c" value="1" checked`, `name="body-1" rows="4" maxlength="4096" aria-label="Text of comment 2">Why remove this?</textarea>`,
		`name="summary" value="1" checked`, `name="summary-text" rows="4" maxlength="8192" aria-label="Text of the review summary">- Add a test.</textarea>`,
		`name="approve" value="1" checked`, "not editable", `formaction="/items/draft-review/edit"`, ">Save edits</button>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the offered draft lacks %s", want)
		}
	}
	if strings.Contains(page, "edit_draft") || strings.Contains(page, ">Edit text<") || strings.Contains(page, `name="body-2"`) {
		t.Errorf("the offered draft has a separate edit mode, or an approval box:\n%s", page)
	}
}

// A saved edit is what Create then sends: the stored draft, edited, with its
// anchors; a page rendered before the edit can neither create nor edit.
func TestEditedDraftIsWhatIsCreated(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}, result: comment.ReviewResult{Created: true, URL: "https://github.com/o/r/pull/1#pullrequestreview-9"}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, store := draftFixture(t, c, th)
	old := th[3].Draft.Digest()
	rec := postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "body-0": {"Rename x to count.\r\n"}, "body-1": {"Why remove this?"}, "summary-text": {"- Add a test, please."}, "path": {"evil"}},
		"Sec-Fetch-Site", "same-origin")
	page := editLanding(t, h, rec, draftEditSaved)
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	d := stored.Thread[3].Draft
	if d.Comments[0].Body != "Rename x to count." || d.Comments[0].Path != "a.go" || d.Body != "- Add a test, please." || d.Edited != 1 {
		t.Fatalf("stored draft = %+v", d)
	}
	for _, want := range []string{`aria-label="Text of comment 1">Rename x to count.</textarea>`, "as you edited it", `name="digest" value="` + d.Digest() + `"`, "Your edits are saved"} {
		if !strings.Contains(page, want) {
			t.Errorf("the thread after saving lacks %s", want)
		}
	}
	// The page rendered before the edit is out of date, for creating and for editing.
	if rec := postCreate(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "c": {"0"}}, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict || len(c.reviews) != 0 {
		t.Fatalf("a confirmation of the text before the edit: status %d, reviews %d", rec.Code, len(c.reviews))
	}
	if rec := postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "body-0": {"other"}}, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict {
		t.Fatalf("an edit of the text before the edit: status %d", rec.Code)
	}
	rec = postCreate(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {d.Digest()}, "c": {"0"}, "summary": {"1"}}, "Sec-Fetch-Site", "same-origin")
	if len(c.reviews) != 1 {
		t.Fatalf("status %d, reviews %+v\n%s", rec.Code, c.reviews, rec.Body.String())
	}
	rv := c.reviews[0]
	if len(rv.Comments) != 1 || rv.Comments[0].Body != "Rename x to count." || rv.Comments[0].Path != "a.go" || rv.Comments[0].Line != 3 || rv.Body != "- Add a test, please." {
		t.Errorf("review = %+v", rv)
	}
	// Confirmed: no more edits, and no box to edit.
	if rec := postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {d.Digest()}, "body-0": {"later"}}, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict {
		t.Errorf("an edit after confirming: status %d", rec.Code)
	}
	if page := getThread(h, "/items/thread?id="+url.QueryEscape(draftItemID)).Body.String(); strings.Contains(page, `formaction="/items/draft-review/edit"`) || strings.Contains(page, `name="body-0"`) {
		t.Error("a confirmed draft offers editing")
	}
}

// A command line typed into an edit is saved as code, and the thread says gofer
// adjusted the text; an edit that changes nothing says so; one leaving nothing is
// refused; and nothing is saved cross-site.
func TestDraftEditOutcomes(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, store := draftFixture(t, c, th)
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {th[3].Draft.Digest()}, "body-0": {"Fine.\n/lgtm"}}
	if rec := postEdit(h, form, "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site: status %d", rec.Code)
	}
	page := editLanding(t, h, postEdit(h, form, "Sec-Fetch-Site", "same-origin"), draftEditAdjusted)
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	d := stored.Thread[3].Draft
	if d.Comments[0].Body != "Fine.\n`/lgtm`" || !strings.Contains(page, "kept as code") {
		t.Fatalf("stored %q", d.Comments[0].Body)
	}
	page = editLanding(t, h, postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {d.Digest()}, "body-1": {"Why remove this?"}}, "Sec-Fetch-Site", "same-origin"), draftEditUnchanged)
	if !strings.Contains(page, "Nothing changed") {
		t.Error("an unchanged edit says nothing")
	}
	if rec := postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {d.Digest()}, "body-0": {""}, "body-1": {""}, "summary-text": {""}}, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "uncheck it instead") {
		t.Errorf("an edit leaving nothing: status %d", rec.Code)
	}
}

// threadWith requests the thread with query values q (the item added).
func threadWith(t *testing.T, h *Handler, q url.Values) string {
	t.Helper()
	q.Set("id", draftItemID)
	got := getThread(h, "/items/thread?"+q.Encode())
	if got.Code != http.StatusOK {
		t.Fatalf("thread: status %d", got.Code)
	}
	return got.Body.String()
}

// What the owner unchecked stays unchecked through Save edits: a save never checks
// the approval again, and a comment that survives an edit keeps its mark at its new
// position.
func TestDraftEditKeepsTheSelection(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, store := draftFixture(t, c, th)
	digest := th[3].Draft.Digest()
	// The form's Save edits, with comment 0 and the approval unchecked and nothing
	// changed: they stay unchecked.
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {digest}, "sel": {"1"}, "c": {"1"}, "summary": {"1"},
		"body-0": {"Rename x."}, "body-1": {"Why remove this?"}, "summary-text": {"- Add a test."}}
	page := editLanding(t, h, postEdit(h, form, "Sec-Fetch-Site", "same-origin"), draftEditUnchanged)
	if !strings.Contains(page, `name="approve" value="1">`) || strings.Contains(page, `name="approve" value="1" checked`) ||
		strings.Contains(page, `name="c" value="0" checked`) || !strings.Contains(page, `name="c" value="1" checked`) {
		t.Fatalf("an unchanged save checked again what was left out")
	}
	// Comment 0 removed: comment 1 moves up, still checked; the approval stays out.
	form.Set("body-0", "")
	page = editLanding(t, h, postEdit(h, form, "Sec-Fetch-Site", "same-origin"), draftEditSaved)
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	if len(stored.Thread[3].Draft.Comments) != 1 || !strings.Contains(page, `name="c" value="0" checked`) || strings.Contains(page, `name="approve" value="1" checked`) {
		t.Errorf("after removing a comment: %+v", stored.Thread[3].Draft.Comments)
	}
	// The summary unchecked and rewritten: it stays unchecked, as the owner left it.
	form = url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {stored.Thread[3].Draft.Digest()}, "sel": {"1"}, "c": {"0"}, "summary-text": {"New summary."}}
	page = editLanding(t, h, postEdit(h, form, "Sec-Fetch-Site", "same-origin"), draftEditSaved)
	if strings.Contains(page, `name="summary" value="1" checked`) || !strings.Contains(page, `>New summary.</textarea>`) {
		t.Errorf("a rewritten summary was checked again")
	}
}

// Create saves the text typed into the form before it creates: the review carries the
// edited text, from the stored draft, with each checked comment followed to its
// position after the edit (an emptied comment removed), and what was unchecked left
// out.
func TestCreateSavesInPlaceEdits(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}, result: comment.ReviewResult{Created: true, URL: "https://github.com/o/r/pull/1#pullrequestreview-9"}}
	th := append(draftedThread(time.Now().Add(-time.Hour))[:3], worklist.Message{})
	th[3] = draftedThread(time.Now().Add(-time.Hour))[3]
	th[3].Draft.Comments = append(th[3].Draft.Comments, worklist.DraftComment{Path: "a.go", Line: 7, Side: "RIGHT", Body: "And here."})
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, store := draftFixture(t, c, th)
	// Comment 0 emptied (removed), comment 1 reworded and checked, comment 2 unchecked,
	// the summary reworded, the approval unchecked.
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {th[3].Draft.Digest()}, "sel": {"1"}, "c": {"0", "1"}, "summary": {"1"},
		"body-0": {""}, "body-1": {"Why remove this line?\r\n"}, "body-2": {"And here."}, "summary-text": {"- Add a test, please."}}
	toThread(t, h, postCreate(h, form, "Sec-Fetch-Site", "same-origin"), false)
	if len(c.reviews) != 1 {
		t.Fatalf("reviews %+v", c.reviews)
	}
	rv := c.reviews[0]
	if len(rv.Comments) != 1 || rv.Comments[0].Body != "Why remove this line?" || rv.Comments[0].Path != "b.go" || rv.Comments[0].Line != 9 || rv.Comments[0].Side != "LEFT" ||
		rv.Body != "- Add a test, please." || rv.Diff != "" || rv.Patches["b.go"] != worklist.PatchDigest("pb") || len(rv.Patches) != 1 {
		t.Errorf("review = %+v", rv)
	}
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	d := stored.Thread[3].Draft
	if len(d.Comments) != 2 || d.Comments[0].Body != "Why remove this line?" || d.Edited != 1 || stored.Thread[3].DraftReceipt == nil || stored.Thread[3].DraftReceipt.Body != "- Add a test, please." {
		t.Errorf("stored draft %+v, receipt %+v", d, stored.Thread[3].DraftReceipt)
	}
}

// A form posted with its text as rendered creates the review as it stands, saving
// nothing: no edit is counted, and the digest the form names is the one claimed.
func TestCreateWithUntouchedTextSavesNothing(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}, result: comment.ReviewResult{Created: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Comments[0].Body = "Fine.\n`/lgtm`" // a command line made inert when drafted
	h, _, store := draftFixture(t, c, th)
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {th[3].Draft.Digest()}, "sel": {"1"}, "c": {"0", "1"}, "summary": {"1"},
		"body-0": {"Fine.\r\n`/lgtm`"}, "body-1": {"Why remove this?"}, "summary-text": {"- Add a test."}}
	toThread(t, h, postCreate(h, form, "Sec-Fetch-Site", "same-origin"), false)
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	if len(c.reviews) != 1 || len(c.reviews[0].Comments) != 2 || stored.Thread[3].Draft.Edited != 0 {
		t.Fatalf("reviews %+v, edited %d", c.reviews, stored.Thread[3].Draft.Edited)
	}
}

// When gofer would store other text than typed (a command line made inert), Create
// saves it and sends nothing: the thread shows the saved text to check, with the
// owner's selection, and says why; a Create from that page then sends it.
func TestCreateHoldsAnAdjustedEdit(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}, result: comment.ReviewResult{Created: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, store := draftFixture(t, c, th)
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {th[3].Draft.Digest()}, "sel": {"1"}, "c": {"0"}, "summary": {"1"},
		"body-0": {"Fine.\n/lgtm"}, "body-1": {"Why remove this?"}, "summary-text": {"- Add a test."}}
	page := editLanding(t, h, postCreate(h, form, "Sec-Fetch-Site", "same-origin"), draftEditHeld)
	if len(c.reviews) != 0 {
		t.Fatalf("an adjusted edit was sent: %+v", c.reviews)
	}
	stored, _, _ := store.Get(context.Background(), "github:42", draftItemID)
	d := stored.Thread[3].Draft
	for _, want := range []string{"Nothing was sent to GitHub yet", ">Fine.\n`/lgtm`</textarea>", `name="c" value="0" checked`, `name="digest" value="` + d.Digest() + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the held landing lacks %s", want)
		}
	}
	if strings.Contains(page, `name="c" value="1" checked`) || strings.Contains(page, `name="approve" value="1" checked`) || stored.Thread[3].DraftReceipt != nil {
		t.Errorf("the held landing checked again what was left out, or a claim was made")
	}
	form.Set("digest", d.Digest())
	form.Set("body-0", "Fine.\n`/lgtm`")
	toThread(t, h, postCreate(h, form, "Sec-Fetch-Site", "same-origin"), false)
	if len(c.reviews) != 1 || len(c.reviews[0].Comments) != 1 || c.reviews[0].Comments[0].Body != "Fine.\n`/lgtm`" || c.reviews[0].Body != "- Add a test." {
		t.Errorf("reviews %+v", c.reviews)
	}
}

// A Create whose edit cannot be saved creates nothing: one leaving nothing to send,
// and one from a page rendered before another tab's save.
func TestCreateRefusesAnUnsavableEdit(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}, result: comment.ReviewResult{Created: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, _ := draftFixture(t, c, th)
	old := th[3].Draft.Digest()
	rec := postCreate(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "c": {"0"}, "body-0": {""}, "body-1": {""}, "summary-text": {""}}, "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nothing was created") || len(c.reviews) != 0 {
		t.Fatalf("an edit leaving nothing: status %d, reviews %d", rec.Code, len(c.reviews))
	}
	editLanding(t, h, postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "body-0": {"Rename x to count."}}, "Sec-Fetch-Site", "same-origin"), draftEditSaved)
	rec = postCreate(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "c": {"0"}, "body-0": {"Rename x, please."}}, "Sec-Fetch-Site", "same-origin")
	if rec.Code != http.StatusConflict || len(c.reviews) != 0 {
		t.Fatalf("a stale page's Create: status %d, reviews %d", rec.Code, len(c.reviews))
	}
}

// The save's notice and selection describe the draft the redirect names: once another
// save changed the draft, reopening the old landing shows neither.
func TestDraftEditNoticeIsBoundToTheDraft(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, _ := draftFixture(t, c, th)
	page := threadWith(t, h, url.Values{"msg": {"a"}, "digest": {"0" + th[3].Draft.Digest()[1:]}, "draft_edit": {draftEditSaved}, "sel": {"1"}})
	if strings.Contains(page, "Your edits are saved") || !strings.Contains(page, `name="c" value="0" checked`) {
		t.Error("an outcome or selection for another draft revision was shown")
	}
	page = threadWith(t, h, url.Values{"msg": {"a"}, "digest": {th[3].Draft.Digest()}, "draft_edit": {draftEditSaved}})
	if !strings.Contains(page, "Your edits are saved") {
		t.Error("the outcome for this draft is not shown")
	}
}

// Without script, the thread offering an editable draft does not reload itself over
// unsaved text (pageData.HoldRefresh; the manual reload it offers instead is shown
// only where a refresh would run). While a reply is pending, the reply poll still
// reloads.
func TestDraftEditHoldsTheTimedRefresh(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, _ := draftFixture(t, c, th)
	if page := threadWith(t, h, url.Values{}); strings.Contains(page, `http-equiv="refresh"`) || !strings.Contains(page, `action="/items/draft-review/create"`) {
		t.Errorf("an offered draft:\n%s", page)
	}
	pending := append(draftedThread(time.Now().Add(-time.Hour)), worklist.Message{ID: "u", Role: worklist.RoleUser, Content: "And y?", At: time.Now()})
	h, _, _ = draftFixture(t, c, pending)
	if page := threadWith(t, h, url.Values{}); !strings.Contains(page, `http-equiv="refresh"`) || strings.Contains(page, "does not reload by itself") || !strings.Contains(page, `action="/items/draft-review/create"`) {
		t.Errorf("an offered draft with a reply pending:\n%s", page)
	}
}

// An edited draft leaves drafting open: an edit can remove a comment but not bring
// it back.
func TestEditedDraftCanBeRedrafted(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	h, _, _ := draftFixture(t, c, th)
	if page, _ := threadPage(t, h); strings.Contains(page, `action="/items/draft-review"`) {
		t.Fatal("the fixture's draft is not redundant")
	}
	postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {th[3].Draft.Digest()}, "body-0": {""}}, "Sec-Fetch-Site", "same-origin")
	if page, _ := threadPage(t, h); !strings.Contains(page, `action="/items/draft-review"`) {
		t.Error("after removing a comment, drafting again is not offered")
	}
}

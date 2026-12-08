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

// The selection links to the edit mode, which shows each comment's and the
// summary's stored text in a box, naming the draft as the selection does, and not
// the selection itself; the approval is shown, not editable.
func TestThreadOffersDraftEditing(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, _ := draftFixture(t, c, th)
	page, _ := threadPage(t, h)
	// The anchor id, and a key naming this draft (its turn and digest), so a background
	// swap never puts a held selection of one draft under another's reply.
	if !strings.Contains(page, `id="draft-review" data-key="draft-a-`+th[3].Draft.Digest()+`" data-swap-retire=`) || !strings.Contains(page, `method="post" action="/items/draft-review/create"`) || !strings.Contains(page, `<input type="hidden" name="sel" value="1">`) ||
		!strings.Contains(page, `formmethod="get" formaction="/items/thread#draft-review" name="edit_draft" value="1"`) {
		t.Fatalf("the selection offers no edit:\n%s", page)
	}
	page = threadWith(t, h, url.Values{"msg": {"a"}, "digest": {th[3].Draft.Digest()}, "edit_draft": {"1"}})
	for _, want := range []string{
		`data-key="draft-edit-a-` + th[3].Draft.Digest() + `" data-swap-retire=`, `method="post" action="/items/draft-review/edit"`, `name="msg" value="a"`, `name="digest" value="` + th[3].Draft.Digest() + `"`,
		`name="body-0" rows="4" maxlength="4096">Rename x.</textarea>`, `name="body-1" rows="4" maxlength="4096">Why remove this?</textarea>`,
		`name="summary-text" rows="4" maxlength="8192">- Add a test.</textarea>`, "Save edits", "not edited",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("edit mode lacks %s", want)
		}
	}
	if strings.Contains(page, `action="/items/draft-review/create"`) || strings.Contains(page, `name="body-2"`) {
		t.Errorf("edit mode shows the selection, or an approval box:\n%s", page)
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
	for _, want := range []string{`<pre class="zz-draft-text">Rename x to count.</pre>`, "as you edited it", `name="digest" value="` + d.Digest() + `"`, "Your edits are saved"} {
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
	// Confirmed: no more edits, and no edit mode.
	if rec := postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {d.Digest()}, "body-0": {"later"}}, "Sec-Fetch-Site", "same-origin"); rec.Code != http.StatusConflict {
		t.Errorf("an edit after confirming: status %d", rec.Code)
	}
	if page := getThread(h, "/items/thread?id="+url.QueryEscape(draftItemID)+"&edit_draft=1").Body.String(); strings.Contains(page, `action="/items/draft-review/edit"`) {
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

// What the owner unchecked stays unchecked through Edit text, Save edits and Cancel:
// an edit never checks the approval again, and a comment that survives an edit keeps
// its mark at its new position.
func TestDraftEditKeepsTheSelection(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, store := draftFixture(t, c, th)
	digest := th[3].Draft.Digest()
	// The selection form's Edit text: comment 0 and the approval unchecked.
	page := threadWith(t, h, url.Values{"msg": {"a"}, "digest": {digest}, "sel": {"1"}, "c": {"1"}, "summary": {"1"}, "edit_draft": {"1"}})
	for _, want := range []string{`name="sel" value="1"`, `<input type="hidden" name="c" value="1">`, `<input type="hidden" name="summary" value="1">`} {
		if !strings.Contains(page, want) {
			t.Errorf("edit mode does not carry the selection: lacks %s", want)
		}
	}
	if strings.Contains(page, `<input type="hidden" name="approve"`) || strings.Contains(page, `<input type="hidden" name="c" value="0">`) {
		t.Error("edit mode checks what was left out")
	}
	cancel := page[strings.Index(page, "Save edits"):]
	if i := strings.Index(cancel, ">Cancel</a>"); i < 0 || !strings.Contains(cancel[:i], "sel=1") || strings.Contains(cancel[:i], "approve=1") || !strings.Contains(cancel[:i], "c=1") {
		t.Errorf("Cancel does not keep the selection: %s", cancel[:min(len(cancel), 400)])
	}
	// Saved with no change: the approval is still unchecked.
	sel := url.Values{"sel": {"1"}, "c": {"1"}, "summary": {"1"}}
	form := url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {digest}, "body-0": {"Rename x."}}
	for k, v := range sel {
		form[k] = v
	}
	page = editLanding(t, h, postEdit(h, form, "Sec-Fetch-Site", "same-origin"), draftEditUnchanged)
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

// Without script, the thread does not reload itself while a draft is being edited,
// whatever it waits for: it offers a manual reload instead.
func TestDraftEditHoldsTheTimedRefresh(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := append(draftedThread(time.Now().Add(-time.Hour)), worklist.Message{ID: "u", Role: worklist.RoleUser, Content: "And y?", At: time.Now()})
	h, _, _ := draftFixture(t, c, th)
	if page := threadWith(t, h, url.Values{}); !strings.Contains(page, `http-equiv="refresh"`) {
		t.Fatal("a pending reply sets no refresh: the fixture is wrong")
	}
	page := threadWith(t, h, url.Values{"msg": {"a"}, "digest": {th[3].Draft.Digest()}, "edit_draft": {"1"}})
	if strings.Contains(page, `http-equiv="refresh"`) || !strings.Contains(page, "does not reload by itself while you edit") || !strings.Contains(page, `action="/items/draft-review/edit"`) {
		t.Errorf("edit mode with a pending reply:\n%s", page)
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

// Edit text from a stale tab (the draft was saved in another tab since) opens no
// editor on the newer revision, where its selection would be lost unseen: the thread
// says the draft changed and shows the selection as it stands. So does a request
// naming no draft.
func TestStaleEditRequestOpensNoEditor(t *testing.T) {
	c := &fakeReviewCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	th := draftedThread(time.Now().Add(-time.Hour))
	th[3].Draft.Approve, th[3].Draft.Diff = true, draftDiff
	h, _, _ := draftFixture(t, c, th)
	old := th[3].Draft.Digest()
	// Tab B saves a text change.
	editLanding(t, h, postEdit(h, url.Values{"id": {draftItemID}, "msg": {"a"}, "digest": {old}, "body-0": {"Rename x to count."}}, "Sec-Fetch-Site", "same-origin"), draftEditSaved)
	// Tab A, rendered before it, unchecked the approval and chooses Edit text.
	for _, q := range []url.Values{
		{"msg": {"a"}, "digest": {old}, "sel": {"1"}, "c": {"0", "1"}, "summary": {"1"}, "edit_draft": {"1"}},
		{"edit_draft": {"1"}},
	} {
		page := threadWith(t, h, q)
		if strings.Contains(page, `action="/items/draft-review/edit"`) || !strings.Contains(page, "This draft changed since") || !strings.Contains(page, `action="/items/draft-review/create"`) {
			t.Errorf("stale edit request %v: an editor opened, or no notice", q)
		}
	}
}

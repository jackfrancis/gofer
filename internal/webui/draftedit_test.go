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
	if !strings.Contains(page, `id="draft-review" method="post" action="/items/draft-review/create"`) || !strings.Contains(page, `edit_draft=1#draft-review">Edit text</a>`) {
		t.Fatalf("the selection offers no edit:\n%s", page)
	}
	got := getThread(h, "/items/thread?id="+url.QueryEscape(draftItemID)+"&edit_draft=1")
	page = got.Body.String()
	for _, want := range []string{
		`action="/items/draft-review/edit"`, `name="msg" value="a"`, `name="digest" value="` + th[3].Draft.Digest() + `"`,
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

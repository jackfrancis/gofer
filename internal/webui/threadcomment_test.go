package webui

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// threadCommentFixture is approveFixture with the assistant on, so the thread page
// shows its composer, and the pipeline it dispatches to.
func threadCommentFixture(t *testing.T, c Commenter) (*Handler, *recordPipeline) {
	t.Helper()
	h := approveFixture(t, c)
	p := &recordPipeline{}
	h.pipeline, h.convEnabled = p, true
	h.options = []ModelOption{{Value: "d", Label: "default", Endpoint: "e0", Model: "m0"}, {Value: "o", Label: "other", Endpoint: "e1", Model: "m1"}}
	return h, p
}

// threadOf renders the thread page at target.
func threadOf(t *testing.T, h *Handler, target string) string {
	t.Helper()
	rec := getThread(h, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("thread %s = %d %q", target, rec.Code, rec.Header().Get("Location"))
	}
	return rec.Body.String()
}

// threadURL is the thread page of item id.
func threadURL(id string) string { return "/items/thread?id=" + url.QueryEscape(id) }

// threadCommentForm is the thread composer's form in comment mode for item id, as the
// thread page renders it now.
func threadCommentForm(t *testing.T, h *Handler, id, body string) url.Values {
	t.Helper()
	it, ok, err := h.store.Get(context.Background(), commentOwner, id)
	if err != nil || !ok {
		t.Fatalf("no item %s", id)
	}
	return url.Values{"id": {id}, "mode": {composeComment}, "content": {body},
		"key": {h.newCommentKey(commentOwner, h.now())}, "item": {selectionValue(it)}}
}

// postThread posts form to POST /items/thread as the page's own form would.
func postThread(h *Handler, form url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/thread", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if header == nil {
		header = sameSite
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ThreadPost(rec, req)
	return rec
}

// threadPosted posts form and returns the thread page it is sent back to.
func threadPosted(t *testing.T, h *Handler, form url.Values) (string, string) {
	t.Helper()
	rec := postThread(h, form)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, threadURL(form.Get("id"))+"&comment=") || !strings.HasSuffix(loc, threadEnd) {
		t.Fatalf("post = %d %q\n%s", rec.Code, loc, rec.Body)
	}
	return threadOf(t, h, strings.TrimSuffix(loc, threadEnd)), loc
}

// storedThread is item id's stored thread.
func storedThread(t *testing.T, h *Handler, id string) []worklist.Message {
	t.Helper()
	it, _, _ := h.store.Get(context.Background(), commentOwner, id)
	return it.Thread
}

// The composer offers comment mode, above the box, only while commenting is
// connected; Approve PR only on a pull request whose revision gofer read, hidden
// until the comment asks for an approval.
func TestThreadCommentModeOffered(t *testing.T) {
	approving := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, _ := threadCommentFixture(t, approving)
	rec := getThread(h, threadURL("github:a/one#1"))
	page := rec.Body.String()
	for _, want := range []string{
		`id="zz-thread-comment"`, `name="mode" data-compose-mode`, `<option value="review" selected>Review</option>`,
		`<option value="comment">Comment</option>`, `name="key"`, `name="item"`, `data-review-only`, `data-comment-only hidden`,
		`/static/comment.js`, `data-repo="a/one"`, `name="action" value="approve" data-comment-approve hidden`,
		`data-approve-hint hidden`, "<code>0123456</code> against <code>main</code>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("thread lacks %s", want)
		}
	}
	if strings.Index(page, `data-compose-mode`) > strings.Index(page, `<textarea name="content"`) {
		t.Error("the mode picker is not above the box")
	}
	if rec.Header().Get("Referrer-Policy") != "same-origin" {
		t.Error("the comment form cannot send its Origin")
	}
	if issue := threadOf(t, h, threadURL("github:d/issue#6")); !strings.Contains(issue, `data-compose-mode`) || strings.Contains(issue, "data-comment-approve") {
		t.Error("an issue should take comments, never Approve PR")
	}

	for name, c := range map[string]Commenter{
		"not connected": &fakeCommenter{enabled: true},
		"disabled":      &fakeCommenter{},
	} {
		h, _ := threadCommentFixture(t, c)
		page := threadOf(t, h, threadURL("github:a/one#1"))
		if strings.Contains(page, "data-compose-mode") || strings.Contains(page, "comment.js") || strings.Contains(page, `name="key"`) {
			t.Errorf("%s: the thread offers comment mode", name)
		}
		if !strings.Contains(page, `<textarea name="content"`) {
			t.Errorf("%s: the composer is gone", name)
		}
	}
	plain, _ := threadCommentFixture(t, &fakeCommenter{enabled: true, connected: true})
	if page := threadOf(t, plain, threadURL("github:a/one#1")); !strings.Contains(page, "data-compose-mode") || strings.Contains(page, "data-comment-approve") {
		t.Error("a commenter that cannot approve offers Approve PR")
	}
}

// Send in comment mode posts the comment on the thread's item, dispatches no run,
// and records the comment in the thread as a turn that nothing waits on.
func TestThreadCommentPostsAndRecordsTurn(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, p := threadCommentFixture(t, c)
	id := "github:a/one#1"
	page, _ := threadPosted(t, h, threadCommentForm(t, h, id, "Thanks, this reads well.\n/assign @tallaxes"))
	if c.postCount() != 1 || len(c.posts[0]) != 1 || c.posts[0][0].ID != id || c.bodies[0] != "Thanks, this reads well.\n/assign @tallaxes" {
		t.Fatalf("posts = %+v %q", c.posts, c.bodies)
	}
	if len(p.converses) != 0 || len(p.turns) != 0 {
		t.Errorf("a comment dispatched a run: %v", p.turns)
	}
	th := storedThread(t, h, id)
	if len(th) != 1 || th[0].Role != worklist.RoleComment || th[0].ID == "" || th[0].Comment == nil ||
		th[0].Comment.URL != "https://github.com/a/one/pull/1#c" || th[0].Comment.Unknown || th[0].Comment.Approve {
		t.Fatalf("thread = %+v", th)
	}
	it, _, _ := h.store.Get(context.Background(), commentOwner, id)
	if it.ReplyPending(h.now(), reviewStaleAfter) || it.ReplyStalled(h.now().Add(10*reviewStaleAfter), reviewStaleAfter) {
		t.Error("a posted comment waits for a reply")
	}
	for _, want := range []string{"zz-msg--comment", "Thanks, this reads well.", "Commented on GitHub", "view comment"} {
		if !strings.Contains(page, want) {
			t.Errorf("thread lacks %q", want)
		}
	}
	for _, unwanted := range []string{"Working on a reply", "zz-comment-outcome", "hasn&rsquo;t responded"} {
		if strings.Contains(page, unwanted) {
			t.Errorf("thread shows %q", unwanted)
		}
	}
	// The composer goes back to Review, empty.
	if !strings.Contains(page, `<option value="review" selected>`) || !strings.Contains(page, `data-comment-placeholder="Your comment, posted on GitHub as you"></textarea>`) {
		t.Error("the composer was not reset")
	}
}

// Approve PR from the thread approves the revision the page showed, and the turn
// records the approval.
func TestThreadCommentApprove(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	form := threadCommentForm(t, h, id, "lgtm")
	form.Set("action", "approve")
	page, _ := threadPosted(t, h, form)
	if c.approvalCount() != 1 || len(c.approvals[0]) != 1 || c.approvals[0][0].Head != webHead || c.approvals[0][0].Base != "main" || c.accounts[0] != 42 {
		t.Fatalf("approvals = %+v accounts %v", c.approvals, c.accounts)
	}
	if c.postCount() != 0 {
		t.Error("Approve PR also posted through Post")
	}
	th := storedThread(t, h, id)
	if len(th) != 1 || th[0].Comment == nil || !th[0].Comment.Approve || !th[0].Comment.Approved || th[0].Comment.Commit != webHead {
		t.Fatalf("thread = %+v", th)
	}
	if !strings.Contains(page, "Approved at <code>0123456</code>") || !strings.Contains(page, "view review") {
		t.Errorf("thread lacks the approval:\n%s", page)
	}

	// A comment that does not ask for an approval is refused, and given back.
	form = threadCommentForm(t, h, id, "nice work")
	form.Set("action", "approve")
	page, _ = threadPosted(t, h, form)
	if c.approvalCount() != 1 || len(storedThread(t, h, id)) != 1 {
		t.Error("Approve PR without approval words posted")
	}
	if !strings.Contains(page, html.EscapeString(approveNeedsWords)) || !strings.Contains(page, ">nice work</textarea>") {
		t.Errorf("refusal not shown with the comment:\n%s", page)
	}
}

// An approval that did not happen is recorded as such on the turn.
func TestThreadCommentApprovalSkipped(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	c.results = func(ts []comment.Target) []comment.Result {
		return []comment.Result{{Target: ts[0], Posted: true, Approve: true, ApproveError: "Not approved: it has new commits."}}
	}
	h, _ := threadCommentFixture(t, c)
	form := threadCommentForm(t, h, "github:a/one#1", "/lgtm")
	form.Set("action", "approve")
	page, _ := threadPosted(t, h, form)
	th := storedThread(t, h, "github:a/one#1")
	if len(th) != 1 || th[0].Comment.Approved || th[0].Comment.ApproveNote != "Not approved: it has new commits." {
		t.Fatalf("thread = %+v", th[0].Comment)
	}
	if !strings.Contains(page, "Not approved: it has new commits.") {
		t.Error("the turn does not say the approval was skipped")
	}
}

// A comment GitHub may or may not have taken is recorded, marked unknown.
func TestThreadCommentUnknownRecorded(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	c.results = func(ts []comment.Target) []comment.Result {
		return []comment.Result{{Target: ts[0], Unknown: true, Approve: true, ApproveError: "Not approved: the comment may not have posted."}}
	}
	h, _ := threadCommentFixture(t, c)
	form := threadCommentForm(t, h, "github:a/one#1", "LGTM")
	form.Set("action", "approve")
	page, _ := threadPosted(t, h, form)
	th := storedThread(t, h, "github:a/one#1")
	if len(th) != 1 || !th[0].Comment.Unknown {
		t.Fatalf("thread = %+v", th)
	}
	if !strings.Contains(page, "it may not have posted") {
		t.Error("the turn does not say the comment may not have posted")
	}
}

// A comment that posted nothing records nothing, and comes back in the composer, in
// comment mode, with the reason.
func TestThreadCommentRefusedRefillsComposer(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: GitHub is rate limiting gofer."}
	h, _ := threadCommentFixture(t, c)
	page, _ := threadPosted(t, h, threadCommentForm(t, h, "github:a/one#1", "please rebase"))
	if th := storedThread(t, h, "github:a/one#1"); len(th) != 0 {
		t.Fatalf("a refused comment was recorded: %+v", th)
	}
	for _, want := range []string{"zz-comment-outcome", "GitHub is rate limiting gofer", ">please rebase</textarea>", `<option value="comment" selected>`, `data-comment-only>`} {
		if !strings.Contains(page, want) {
			t.Errorf("thread lacks %s", want)
		}
	}
}

// A thread's comment goes to its own item only: a form naming another, or more than
// one, posts nothing.
func TestThreadCommentOnlyItsItem(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	for name, items := range map[string][]string{
		"another item": selections("github:b/two#2"),
		"two items":    selections("github:a/one#1", "github:b/two#2"),
		"none":         nil,
	} {
		form := threadCommentForm(t, h, "github:a/one#1", "hi")
		form["item"] = items
		page, _ := threadPosted(t, h, form)
		if c.postCount() != 0 {
			t.Fatalf("%s: posted %+v", name, c.posts)
		}
		if !strings.Contains(page, html.EscapeString(badSelection)) {
			t.Errorf("%s: no refusal shown", name)
		}
	}
}

// A resubmitted comment posts once, and is recorded once.
func TestThreadCommentPostsOnce(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	form := threadCommentForm(t, h, "github:a/one#1", "/retest")
	threadPosted(t, h, form)
	page, loc := threadPosted(t, h, form)
	if !strings.Contains(loc, "&again=1") || !strings.Contains(page, "already sent, so nothing was posted again") {
		t.Errorf("resubmit = %q\n%s", loc, page)
	}
	if c.postCount() != 1 || len(storedThread(t, h, "github:a/one#1")) != 1 {
		t.Errorf("posts %d, turns %d", c.postCount(), len(storedThread(t, h, "github:a/one#1")))
	}
}

// A thread's comment posted after commenting was disconnected posts nothing and
// keeps nothing for the radar: the thread says why and gives the comment back.
func TestThreadCommentNotConnected(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	form := threadCommentForm(t, h, "github:a/one#1", "ping")
	c.connected = false
	rec := postThread(h, form)
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, threadURL("github:a/one#1")+"&comment=") {
		t.Fatalf("redirect = %q", loc)
	}
	page := threadOf(t, h, strings.TrimSuffix(loc, threadEnd))
	if !strings.Contains(page, threadNotConnected) || !strings.Contains(page, `<pre class="zz-comment-body">ping</pre>`) {
		t.Errorf("thread lacks the refusal:\n%s", page)
	}
	if _, kept := h.batches.takeDraft(commentOwner, h.now()); kept || c.postCount() != 0 {
		t.Error("a thread's comment was kept for the radar, or posted")
	}
}

// A cross-site post, or one that is not URL-encoded, posts nothing.
func TestThreadCommentChecksTheForm(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	if rec := postThread(h, threadCommentForm(t, h, "github:a/one#1", "x"), "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site = %d", rec.Code)
	}
	body := &strings.Builder{}
	body.WriteString("--b\r\nContent-Disposition: form-data; name=\"mode\"\r\n\r\ncomment\r\n--b\r\nContent-Disposition: form-data; name=\"id\"\r\n\r\ngithub:a/one#1\r\n--b--\r\n")
	req := httptest.NewRequest(http.MethodPost, "/items/thread", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ThreadPost(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("multipart = %d", rec.Code)
	}
	if c.postCount() != 0 {
		t.Error("posted")
	}
}

// Review mode, the default, is the question for the assistant it always was.
func TestThreadReviewModeUnchanged(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, p := threadCommentFixture(t, c)
	form := threadCommentForm(t, h, "github:a/one#1", "what changed?")
	form.Set("mode", composeReview)
	form.Set("choice", "o")
	rec := postThread(h, form)
	if rec.Code != http.StatusSeeOther || c.postCount() != 0 || len(p.converses) != 1 || p.converseModels[0] != "m1" {
		t.Fatalf("review = %d posts %d converses %v", rec.Code, c.postCount(), p.converses)
	}
	if th := storedThread(t, h, "github:a/one#1"); len(th) != 1 || th[0].Role != worklist.RoleUser {
		t.Errorf("thread = %+v", th)
	}
}

// A radar batch's outcome never shows on a thread, nor a thread's on the radar.
func TestThreadCommentOutcomeStaysOnItsPage(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: no."}
	h, _ := threadCommentFixture(t, c)
	_, loc := threadPosted(t, h, threadCommentForm(t, h, "github:a/one#1", "thread words"))
	key := loc[strings.Index(loc, "comment=")+len("comment=") : strings.Index(loc, threadEnd)]
	if page := radar(t, h, "/?comment="+key); strings.Contains(page, "thread words") {
		t.Error("the radar shows a thread's comment")
	}
	if page := threadOf(t, h, threadURL("github:b/two#2")+"&comment="+key); strings.Contains(page, "thread words") {
		t.Error("another thread shows the comment")
	}
}

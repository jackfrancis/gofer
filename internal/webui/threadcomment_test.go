package webui

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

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

// The composer offers comment mode, below the box, only while commenting is
// connected; Approve PR only on a pull request whose revision gofer read, hidden
// until the comment asks for an approval.
func TestThreadCommentModeOffered(t *testing.T) {
	approving := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, _ := threadCommentFixture(t, approving)
	rec := getThread(h, threadURL("github:a/one#1"))
	page := rec.Body.String()
	for _, want := range []string{
		`id="zz-thread-comment"`, `name="mode" data-compose-mode`, `<option value="review" selected>Send to Discussion Thread</option>`,
		`<option value="comment">Send to PR as Comment</option>`, `name="key"`, `name="item"`, `data-review-only`, `data-comment-only hidden`,
		`/static/comment.js`, `data-repo="a/one"`, `name="action" value="approve" data-comment-approve hidden`,
		`data-approve-hint hidden`, "<code>0123456</code> against <code>main</code>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("thread lacks %s", want)
		}
	}
	if box, picker := strings.Index(page, `<textarea name="content"`), strings.Index(page, `data-compose-mode`); box < 0 || picker < 0 {
		t.Errorf("box at %d, picker at %d: one is missing", box, picker)
	} else if picker < box {
		t.Error("the mode picker is not below the box")
	}
	if rec.Header().Get("Referrer-Policy") != "same-origin" {
		t.Error("the comment form cannot send its Origin")
	}
	if issue := threadOf(t, h, threadURL("github:d/issue#6")); !strings.Contains(issue, `<option value="comment">Send to Issue as Comment</option>`) || strings.Contains(issue, "data-comment-approve") {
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
	if it.ReplyPending(h.now(), worklist.StaleAfter(reviewStaleAfter)) || it.ReplyStalled(h.now().Add(10*reviewStaleAfter), worklist.StaleAfter(reviewStaleAfter)) {
		t.Error("a posted comment waits for a reply")
	}
	for _, want := range []string{"zz-msg--comment", "Thanks, this reads well.", "Commented on a/one #1 on GitHub", "view comment"} {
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
	if len(th) != 1 || th[0].Comment == nil || !th[0].Comment.Approve || !th[0].Comment.Approved || th[0].Comment.Commit != webHead || th[0].Comment.Base != "main" {
		t.Fatalf("thread = %+v", th)
	}
	if !strings.Contains(page, "Approved at <code>0123456</code> against <code>main</code>") || !strings.Contains(page, "view review") {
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
	// Once the item names another pull request, the turn says where the comment was
	// sent, never that it was posted there.
	moveItem(t, h, "github:a/one#1", "new/project", 10)
	page = threadOf(t, h, threadURL("github:a/one#1"))
	if !strings.Contains(page, "Sent to a/one #1, which is not the GitHub item") || strings.Contains(page, "Posted on a/one #1") {
		t.Errorf("thread of a moved item:\n%s", page)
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
		// Not put back ready to send, but there to copy.
		if strings.Contains(page, ">hi</textarea>") || !strings.Contains(page, `<pre class="zz-comment-body">hi</pre>`) {
			t.Errorf("%s: the comment is not there to copy, or is ready to send", name)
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

// moveItem changes item id's GitHub destination under the same ID, as a write-back can.
func moveItem(t *testing.T, h *Handler, id, repo string, n int) {
	t.Helper()
	err := h.store.Update(context.Background(), commentOwner, func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range cur {
			if cur[i].ID == id {
				cur[i].GitHub.Repo, cur[i].GitHub.Number = repo, n
				return cur[i : i+1], nil
			}
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A refused comment is never put back ready to send once its item names another
// GitHub item: the page shows it to copy, and the composer stays empty.
func TestThreadCommentRetryKeepsItsDestination(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: GitHub is rate limiting gofer."}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	rec := postThread(h, threadCommentForm(t, h, id, "/approve"))
	moveItem(t, h, id, "new/project", 10)
	page := threadOf(t, h, strings.TrimSuffix(rec.Header().Get("Location"), threadEnd))
	if strings.Contains(page, ">/approve</textarea>") || strings.Contains(page, `<option value="comment" selected>`) {
		t.Fatal("the comment was put back ready to send to the moved item")
	}
	for _, want := range []string{"You wrote this for a/one #1, but this item now points at new/project #10", `<pre class="zz-comment-body">/approve</pre>`, "aria-label=\"Message\""} {
		if !strings.Contains(page, want) {
			t.Errorf("thread lacks %s", want)
		}
	}
}

// The comment is recorded before it goes to GitHub, so a pod that exits mid-post
// leaves a record; a post GitHub refused removes it.
func TestThreadCommentMarkedBeforePosting(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	var during []worklist.Message
	c.onPost = func() { during = storedThread(t, h, id) }
	threadPosted(t, h, threadCommentForm(t, h, id, "first"))
	if len(during) != 1 || during[0].Role != worklist.RoleComment || during[0].Comment == nil || !during[0].Comment.Pending {
		t.Fatalf("while posting, the thread = %+v", during)
	}
	// Settled as a new turn (a new ID): what a model reads never changes under one it read.
	if th := storedThread(t, h, id); len(th) != 1 || th[0].ID == during[0].ID || th[0].Comment.Pending || th[0].Comment.URL == "" || th[0].Comment.Repo != "a/one" {
		t.Fatalf("settled thread = %+v", th)
	}

	c.refuseAll = "Not posted: no."
	during = nil
	threadPosted(t, h, threadCommentForm(t, h, id, "second"))
	if len(during) != 2 || !during[1].Comment.Pending {
		t.Fatalf("while posting, the thread = %+v", during)
	}
	if th := storedThread(t, h, id); len(th) != 1 {
		t.Errorf("a refused comment's record stayed: %+v", th)
	}
}

// A post whose item names another pull request by the time it returns is not
// recorded on it: the pending record goes, and the page says it is unrecorded.
func TestThreadCommentMovedWhilePosting(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	c.onPost = func() { moveItem(t, h, id, "new/project", 10) }
	page, _ := threadPosted(t, h, threadCommentForm(t, h, id, "on the old one"))
	if c.postCount() != 1 {
		t.Fatalf("posts = %d", c.postCount())
	}
	if th := storedThread(t, h, id); len(th) != 0 {
		t.Errorf("the old pull request's comment is in the new one's thread: %+v", th)
	}
	if !strings.Contains(page, "could not record it in this conversation") {
		t.Errorf("the page does not say the comment is unrecorded:\n%s", page)
	}
}

// A pending comment shows as being posted, with no Hide, which the server refuses
// too; one pending past the post's window says it was interrupted, and can be hidden.
func TestThreadPendingCommentShown(t *testing.T) {
	h, _ := threadCommentFixture(t, &fakeCommenter{enabled: true, connected: true})
	id := "github:a/one#1"
	live := worklist.Message{ID: "live", Role: worklist.RoleComment, Content: "posting now", Comment: &worklist.PostedComment{Pending: true}, At: time.Now()}
	old := worklist.Message{ID: "old", Role: worklist.RoleComment, Content: "interrupted", Comment: &worklist.PostedComment{Pending: true, Approve: true}, At: time.Now().Add(-time.Hour)}
	if ok, _ := worklist.AppendComment(context.Background(), h.store, commentOwner, id, worklist.CommentDestination{Repo: "a/one", Number: 1}, old); !ok {
		t.Fatal("seed")
	}
	if ok, _ := worklist.AppendComment(context.Background(), h.store, commentOwner, id, worklist.CommentDestination{Repo: "a/one", Number: 1}, live); !ok {
		t.Fatal("seed")
	}
	page := threadOf(t, h, threadURL(id))
	if !strings.Contains(page, "Posting on a/one #1 on GitHub&hellip;") || !strings.Contains(page, "interrupted while posting this and approving the pull request: it may or may not be on GitHub (a/one #1)") {
		t.Errorf("thread:\n%s", page)
	}
	if n := strings.Count(page, `name="msg" value="old"`); n != 1 || strings.Contains(page, `name="msg" value="live"`) {
		t.Errorf("Hide offered for old %d times, live %v", n, strings.Contains(page, `name="msg" value="live"`))
	}
	hide := func(key string) bool {
		req := httptest.NewRequest(http.MethodPost, "/items/thread/hide", strings.NewReader(url.Values{"id": {id}, "msg": {key}, "hidden": {"true"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		h.HideMessage(httptest.NewRecorder(), req)
		for _, m := range storedThread(t, h, id) {
			if m.ID == key {
				return m.Hidden
			}
		}
		return false
	}
	if hide("live") {
		t.Error("a comment in flight was hidden")
	}
	if !hide("old") {
		t.Error("an interrupted comment could not be hidden")
	}
	if page := threadOf(t, h, threadURL(id)); !strings.Contains(page, "<span>Comment hidden in gofer</span>") || strings.Contains(page, "still on GitHub") {
		t.Error("a hidden comment whose delivery is unknown is said to be on GitHub")
	}
	if !strings.Contains(page, "The comment stays on GitHub, and the assistant can still read it there") {
		t.Error("Hide does not say the comment stays readable on GitHub")
	}
}

// A post refused because the item was hidden meanwhile says so on the hidden item's
// read-only page, with the comment to copy.
func TestThreadCommentRefusalShownOnHiddenItem(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	form := threadCommentForm(t, h, id, "hello there")
	_ = h.store.Update(context.Background(), commentOwner, func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range cur {
			if cur[i].ID == id && worklist.HideItem(&cur[i], time.Now()) {
				return cur[i : i+1], nil
			}
		}
		return nil, nil
	})
	page, _ := threadPosted(t, h, form)
	if c.postCount() != 0 {
		t.Fatal("posted to a hidden item")
	}
	for _, want := range []string{"This item is hidden.", "zz-comment-outcome", `<pre class="zz-comment-body">hello there</pre>`, "hidden"} {
		if !strings.Contains(page, want) {
			t.Errorf("hidden thread lacks %s", want)
		}
	}
}

// Without script the page says what Comment does and offers Approve PR outright,
// which posts a comment whatever the picker says.
func TestThreadCommentWithoutScript(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, p := threadCommentFixture(t, c)
	page := threadOf(t, h, threadURL("github:a/one#1"))
	i := strings.Index(page, "<noscript>\n          <p class=\"zz-compose-hint\">With Send to PR as Comment chosen")
	if i < 0 {
		t.Fatalf("no no-script disclosure:\n%s", page)
	}
	ns := page[i : i+strings.Index(page[i:], "</noscript>")]
	if !strings.Contains(ns, `name="action" value="approve"`) || strings.Contains(ns, " hidden") || !strings.Contains(ns, "<code>0123456</code>") {
		t.Errorf("no-script block = %s", ns)
	}
	form := threadCommentForm(t, h, "github:a/one#1", "lgtm")
	form.Set("mode", composeReview)
	form.Set("action", "approve")
	threadPosted(t, h, form)
	if c.approvalCount() != 1 || len(p.converses) != 0 {
		t.Errorf("approvals %d, converses %v", c.approvalCount(), p.converses)
	}
}

// hookStore runs before before each Update reaches the store, and fails the
// Updates fail says to.
type hookStore struct {
	worklist.Store
	before func(n int) // n counts Updates from 1
	fail   func(n int) bool
	n      int
}

func (s *hookStore) Update(ctx context.Context, ownerID string, fn func([]worklist.WorkItem) ([]worklist.WorkItem, error)) error {
	s.n++
	if s.before != nil {
		s.before(s.n)
	}
	if s.fail != nil && s.fail(s.n) {
		return errors.New("store unavailable")
	}
	return s.Store.Update(ctx, ownerID, fn)
}

// hideStored hides item id in store, as the owner's Hide in another tab does.
func hideStored(t *testing.T, store worklist.Store, id string) {
	t.Helper()
	_ = store.Update(context.Background(), commentOwner, func(cur []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range cur {
			if cur[i].ID == id && worklist.HideItem(&cur[i], time.Now()) {
				return cur[i : i+1], nil
			}
		}
		return nil, nil
	})
}

// An item hidden after the post read it, but before its pending turn is written,
// takes no comment: nothing is posted, and nothing is recorded.
func TestThreadCommentHiddenBeforeTheWrite(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	inner := h.store
	h.store = &hookStore{Store: inner, before: func(n int) {
		if n == 1 { // the pending turn's write
			hideStored(t, inner, id)
		}
	}}
	page, _ := threadPosted(t, h, threadCommentForm(t, h, id, "late"))
	if c.postCount() != 0 {
		t.Fatal("posted to an item hidden before the write")
	}
	if th := storedThread(t, h, id); len(th) != 0 {
		t.Errorf("thread = %+v", th)
	}
	if !strings.Contains(page, "no longer on your radar") {
		t.Errorf("the page does not say why:\n%s", page)
	}
}

// A comment that GitHub refused whose pending turn cannot be removed is retried,
// then reported: the page says nothing was posted though the turn still shows.
func TestThreadCommentCleanupFailure(t *testing.T) {
	old := recordRetries
	recordRetries = []time.Duration{0, 0}
	defer func() { recordRetries = old }()
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: no."}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	hs := &hookStore{Store: h.store, fail: func(n int) bool { return n > 1 }}
	h.store = hs
	page, _ := threadPosted(t, h, threadCommentForm(t, h, id, "refused"))
	if hs.n != 4 {
		t.Errorf("writes = %d, want the pending turn and three removals", hs.n)
	}
	if !strings.Contains(page, "Nothing was posted on GitHub, but gofer could not clear its note") {
		t.Errorf("the page does not report the cleanup:\n%s", page)
	}
	if th := storedThread(t, h, id); len(th) != 1 || !th[0].IsPendingComment() {
		t.Errorf("thread = %+v", th)
	}
}

// A recorded comment names the GitHub item it went to, and says so once the item
// names another.
func TestThreadCommentNamesItsDestination(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h, _ := threadCommentFixture(t, c)
	id := "github:a/one#1"
	form := threadCommentForm(t, h, id, "/lgtm")
	form.Set("action", "approve")
	threadPosted(t, h, form)
	moveItem(t, h, id, "new/project", 10)
	page := threadOf(t, h, threadURL(id))
	if !strings.Contains(page, "Posted on a/one #1, which is not the GitHub item this conversation is about now.") || !strings.Contains(page, "Commented on a/one #1 on GitHub") {
		t.Errorf("thread:\n%s", page)
	}
	if th := storedThread(t, h, id); len(th) != 1 || th[0].Comment.Repo != "a/one" || th[0].Comment.Number != 1 {
		t.Errorf("thread = %+v", th)
	}
}

package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

type fakeCommenter struct {
	enabled, connected bool
	postErr            error
	refuseAll          string // targets refused with this reason, and no batch error
	refuseAfter        int    // with refuseAll: how many targets post before the refusals
	dropGrant          bool   // with refuseAll: the refusal is a confirmed 401, which deletes the grant
	onPost             func() // when set, Post calls it first (a write landing while GitHub is asked)

	mu       sync.Mutex
	posts    [][]comment.Target
	bodies   []string
	mentions []string // the repos the last Mentions call named
}

func (f *fakeCommenter) State(context.Context, string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled, f.connected
}

func (f *fakeCommenter) Post(_ context.Context, _ string, targets []comment.Target, body string) ([]comment.Result, error) {
	if f.onPost != nil {
		f.onPost()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postErr != nil {
		return nil, f.postErr
	}
	out := make([]comment.Result, len(targets))
	if f.refuseAll != "" {
		for i, t := range targets {
			if i < f.refuseAfter {
				out[i] = comment.Result{Target: t, Posted: true}
			} else {
				out[i] = comment.Result{Target: t, Error: f.refuseAll}
			}
		}
		if f.refuseAfter > 0 {
			f.posts = append(f.posts, targets[:f.refuseAfter])
		}
		if f.dropGrant {
			f.connected = false
		}
		return out, nil
	}
	f.posts = append(f.posts, targets)
	f.bodies = append(f.bodies, body)
	for i, t := range targets {
		out[i] = comment.Result{Target: t, Posted: true, CommentURL: t.URL + "#c"}
	}
	return out, nil
}

func (f *fakeCommenter) Mentions(_ context.Context, _ string, repos []string) (comment.Mentions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mentions = repos
	return comment.Mentions{Users: []comment.Mention{{Login: "tallaxes", Repos: len(repos)}}, Selected: len(repos), Checked: len(repos)}, nil
}

func (f *fakeCommenter) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

// commentFixture is a radar with two open items in different repos, plus a hidden
// one and a closed one, for a GitHub user.
func commentFixture(t *testing.T, c *fakeCommenter) *Handler {
	t.Helper()
	store := worklist.NewMemoryStore()
	item := func(repo string, n int) worklist.WorkItem {
		return worklist.WorkItem{
			ID: fmt.Sprintf("github:%s#%d", repo, n), Source: "github", Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: fmt.Sprintf("title-%d", n), URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n), State: "open"},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5},
		}
	}
	hidden := item("a/one", 3)
	hidden.Meta.HiddenAt = time.Now()
	closed := item("b/two", 4)
	closed.GitHub.State = "closed"
	closed.Meta.CompletedAt = time.Now()
	store.Seed("github:42", item("a/one", 1), item("b/two", 2), hidden, closed)
	h := New(fakeSessions{&session.User{ID: "github:42", Provider: "github", Login: "octocat"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	if c != nil {
		h.UseCommenter(c)
	}
	return h
}

func postComment(h *Handler, form url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/items/comment", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.Comment(rec, req)
	return rec
}

// commentOwner is the fixture's signed-in account.
const commentOwner = "github:42"

// commentForm is the radar's comment form for commentOwner, with a key the radar would mint
// now, checking the rows of ids (github:<repo>#<number>) as the radar renders them.
func commentForm(h *Handler, body string, ids ...string) url.Values {
	return url.Values{"key": {h.newCommentKey(commentOwner, h.now())}, "content": {body}, "item": selections(ids...)}
}

// selections are the checkbox values of the rows ids name, as the radar renders them.
func selections(ids ...string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		ref := strings.TrimPrefix(id, "github:")
		j := strings.LastIndex(ref, "#")
		n, _ := strconv.Atoi(ref[j+1:])
		out[i] = selectionValue(worklist.WorkItem{ID: id, Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: ref[:j], Number: n}})
	}
	return out
}

// sameSite is the fetch metadata a browser sends with the radar's own form.
var sameSite = []string{"Sec-Fetch-Site", "same-origin"}

func post(h *Handler, form url.Values) *httptest.ResponseRecorder {
	return postComment(h, form, sameSite...)
}

// radar renders the radar at target (the redirect a post answers with).
func radar(t *testing.T, h *Handler, target string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("radar %s = %d", target, rec.Code)
	}
	return rec.Body.String()
}

// posted posts form and returns the radar it is sent back to.
func posted(t *testing.T, h *Handler, form url.Values) string {
	t.Helper()
	rec := post(h, form)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/?comment=") {
		t.Fatalf("post = %d %q\n%s", rec.Code, loc, rec.Body)
	}
	return radar(t, h, loc)
}

// formKey extracts the key the radar's comment form carries.
func formKey(t *testing.T, page string) string {
	t.Helper()
	const marker = `name="key" value="`
	i := strings.Index(page, marker)
	if i < 0 {
		t.Fatalf("no comment key on the radar:\n%s", page)
	}
	rest := page[i+len(marker):]
	return rest[:strings.Index(rest, `"`)]
}

// The radar offers the bulk comment only to a user who connected the write grant,
// and a connect link to one who has not. Its form posts in one step.
func TestRadarCommentControls(t *testing.T) {
	page := func(c *fakeCommenter) string {
		rec := httptest.NewRecorder()
		commentFixture(t, c).Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		return rec.Body.String()
	}
	connected := page(&fakeCommenter{enabled: true, connected: true})
	for _, want := range []string{
		`id="zz-bulk-comment"`, `action="/items/comment"`, `form="zz-bulk-comment"`, `name="key"`,
		`data-repo="a/one"`, `/static/comment.js`, `action="/auth/github-write/disconnect"`, `>Post</button>`,
	} {
		if !strings.Contains(connected, want) {
			t.Errorf("connected radar lacks %s", want)
		}
	}
	if strings.Contains(connected, "Preview") {
		t.Error("the radar still offers a preview step")
	}
	notConnected := page(&fakeCommenter{enabled: true})
	if !strings.Contains(notConnected, `href="/auth/github-write/login"`) || strings.Contains(notConnected, `data-comment-item`) || strings.Contains(notConnected, `name="key"`) {
		t.Error("an unconnected user should get the connect link and no checkboxes")
	}
	for name, out := range map[string]string{"disabled": page(&fakeCommenter{}), "no commenter": page(nil)} {
		if strings.Contains(out, "github-write") || strings.Contains(out, "data-comment-item") || strings.Contains(out, "comment.js") {
			t.Errorf("%s: the radar shows commenting", name)
		}
	}
}

// Post posts to the selected items on the radar at once, skipping the rest, and the
// radar it returns to shows the results.
func TestCommentPostsAndShowsResultsOnRadar(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	page := posted(t, h, commentForm(h, "/assign @tallaxes", "github:a/one#1", "github:b/two#2", "github:a/one#3", "github:b/two#4", "github:x/y#9"))
	if c.postCount() != 1 || len(c.posts[0]) != 2 || c.posts[0][0].ID != "github:a/one#1" || c.posts[0][1].ID != "github:b/two#2" {
		t.Fatalf("posts = %+v", c.posts)
	}
	for _, want := range []string{"Posted 2 of 2", "/assign @tallaxes", "view comment", "hidden", "closed", "gone", `id="zz-bulk-comment"`, "Dismiss"} {
		if !strings.Contains(page, want) {
			t.Errorf("radar lacks %q", want)
		}
	}
	if strings.Contains(page, " checked aria-label") {
		t.Error("a posted comment's items are checked again")
	}
}

// A resubmitted form shows its results again and posts nothing more, even with
// another comment or items in it.
func TestCommentFormPostsOnce(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2")
	posted(t, h, form)
	form.Set("content", "/close")
	form.Add("item", "github:a/one#3")
	rec := post(h, form)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !strings.HasSuffix(loc, "&again=1") {
		t.Fatalf("resubmit = %d %q", rec.Code, loc)
	}
	page := radar(t, h, rec.Header().Get("Location"))
	if !strings.Contains(page, "Already posted: 2 of 2") || !strings.Contains(page, "/lgtm") {
		t.Errorf("resubmit radar:\n%s", page)
	}
	if c.postCount() != 1 {
		t.Errorf("a resubmit posted again: %d posts", c.postCount())
	}
	// Each radar render mints a fresh key, so the next comment posts.
	if k1, k2 := formKey(t, radar(t, h, "/")), formKey(t, radar(t, h, "/")); k1 == k2 || !validKey(h, k1) {
		t.Errorf("radar keys %q %q", k1, k2)
	}
}

func validKey(h *Handler, key string) bool {
	_, check := h.commentKeyIssued(key, commentOwner, h.now())
	return check == keyOK
}

// Concurrent submissions of one form (a double click) post once.
func TestCommentDoubleSubmitPostsOnce(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); post(h, form) }()
	}
	wg.Wait()
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// A key gofer refuses (from before a restart, expired, forged, or missing, as from
// an old preview page's confirm form) posts nothing, says gofer cannot tell what an
// earlier submission did, and offers the comment again.
func TestCommentStaleFormPostsNothing(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1")

	restarted := commentFixture(t, c) // a new process: another epoch
	expired := commentFixture(t, c)
	expired.epoch, expired.keySecret = h.epoch, h.keySecret
	expired.now = func() time.Time { return time.Now().Add(commentKeyTTL + time.Minute) }
	future := url.Values{"key": {h.newCommentKey(commentOwner, time.Now().Add(time.Hour))}, "content": {"/lgtm"}, "item": selections("github:a/one#1")}
	old := url.Values{"confirm": {"1"}, "nonce": {strings.Repeat("ab", 16)}}
	for name, tc := range map[string]struct {
		h    *Handler
		form url.Values
	}{
		"restart": {restarted, form}, "expired": {expired, form}, "future": {h, future}, "old confirm": {h, old},
		"malformed": {h, url.Values{"key": {"nope"}, "content": {"/lgtm"}, "item": selections("github:a/one#1")}},
	} {
		page := posted(t, tc.h, tc.form)
		if !strings.Contains(page, "whether an earlier submission") || !strings.Contains(page, "check the items on GitHub") {
			t.Errorf("%s: radar:\n%s", name, page)
		}
		// Review P1 (PR #60, round 3): a form whose account cannot be verified
		// (another process's, or unreadable) shows none of its text or selection.
		verified := name == "expired" || name == "future"
		if shown := strings.Contains(page, "/lgtm"); shown != verified {
			t.Errorf("%s: comment shown = %v, want %v", name, shown, verified)
		}
	}
	if c.postCount() != 0 {
		t.Errorf("posted %d times", c.postCount())
	}
	page := posted(t, expired, form)
	if !strings.Contains(page, "<details class=\"zz-compose\" data-compose open data-swap-keep>") || !strings.Contains(page, ">/lgtm</textarea>") ||
		!strings.Contains(page, `data-repo="a/one" checked`) || strings.Contains(page, `data-repo="b/two" checked`) {
		t.Errorf("the refused comment is not offered again:\n%s", page)
	}
}

// A batch's results are its owner's.
func TestCommentResultsAreTheOwners(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1")
	rec := post(h, form)
	h.sessions = fakeSessions{&session.User{ID: "github:7", Provider: "github"}}
	if page := radar(t, h, rec.Header().Get("Location")); strings.Contains(page, "/lgtm") || strings.Contains(page, "Posted 1") {
		t.Error("another user saw the results")
	}
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// Review P1 (PR #60): a form rendered for one account never posts as another, even
// when the browser signed in as an account that has the same item on its radar and
// a write grant. The comment is offered again, to post with an explicit Post.
func TestCommentKeyIsBoundToItsAccount(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	h.store.(*worklist.MemoryStore).Seed("github:7", worklist.WorkItem{
		ID: "github:a/one#1", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "a/one", Number: 1, Title: "title-1", URL: "https://github.com/a/one/pull/1", State: "open"},
		Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5},
	})
	form := commentForm(h, "/lgtm", "github:a/one#1") // rendered for github:42
	if _, check := h.commentKeyIssued(form.Get("key"), "github:7", h.now()); check != keyOtherAccount {
		t.Errorf("check for another account = %v", check)
	}
	h.sessions = fakeSessions{&session.User{ID: "github:7", Provider: "github", Login: "other"}}
	page := posted(t, h, form)
	if c.postCount() != 0 {
		t.Fatalf("posted as another account: %+v", c.posts)
	}
	if !strings.Contains(page, "signed in to gofer as another GitHub account") {
		t.Errorf("radar:\n%s", page)
	}
	// Review P1 (PR #60, round 2): none of the other account's text or selection
	// is shown to this one.
	if strings.Contains(page, "/lgtm") || strings.Contains(page, " checked aria-label") {
		t.Errorf("the other account's comment is shown:\n%s", page)
	}
	// Posting again from the radar the second account now sees is a fresh, explicit act.
	posted(t, h, url.Values{"key": {formKey(t, page)}, "content": {"/lgtm"}, "item": selections("github:a/one#1")})
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// Review P1 (PR #60): a checked row posts only to the repository and number it
// showed. A write-back that changed the item's GitHub fields under the same ID skips
// it instead of redirecting the comment.
func TestCommentPinsCheckedDestination(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	page := radar(t, h, "/")
	want := `value="` + template.HTMLEscapeString(selections("github:a/one#1")[0]) + `"`
	if !strings.Contains(page, want) {
		t.Fatalf("radar row lacks %s", want)
	}
	form := commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2")
	err := h.store.Update(context.Background(), commentOwner, func(items []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for _, it := range items {
			if it.ID == "github:a/one#1" {
				it.GitHub.Repo, it.GitHub.Number = "other/repo", 99
				return []worklist.WorkItem{it}, nil
			}
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	page = posted(t, h, form)
	if c.postCount() != 1 || len(c.posts[0]) != 1 || c.posts[0][0].Repo != "b/two" || c.posts[0][0].Number != 2 {
		t.Fatalf("posts = %+v", c.posts)
	}
	if !strings.Contains(page, "not the item you checked") {
		t.Errorf("results do not explain the skipped row:\n%s", page)
	}
}

// The comment's line breaks survive to the post.
func TestCommentKeepsLineBreaks(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	post(h, commentForm(h, "\n/assign @a\r\n/cc @b", "github:a/one#1"))
	if c.postCount() != 1 || c.bodies[0] != "\n/assign @a\n/cc @b" {
		t.Errorf("posted %q", c.bodies)
	}
}

// Review P1: Post works under gofer's referrer policy, which makes a form POST send
// "Origin: null"; the radar relaxes that policy for itself when it carries the form.
func TestCommentPostUnderNoReferrer(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("radar Referrer-Policy = %q, want same-origin", got)
	}
	if rec := postComment(h, commentForm(h, "/lgtm", "github:a/one#1"), "Sec-Fetch-Site", "same-origin", "Origin", "null"); rec.Code != http.StatusSeeOther {
		t.Fatalf("same-origin post with Origin: null = %d", rec.Code)
	}
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// A cross-site post is refused before anything is posted.
func TestCommentRefusesCrossSite(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	for _, hdr := range [][]string{
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site"},
		{"Sec-Fetch-Site", "none"},
		{"Origin", "https://evil.example"},
		{"Origin", "null"}, // without fetch metadata, an opaque origin proves nothing
	} {
		if rec := postComment(h, commentForm(h, "/lgtm", "github:a/one#1"), hdr...); rec.Code != http.StatusForbidden {
			t.Errorf("%v: status %d, want 403", hdr, rec.Code)
		}
	}
	if c.postCount() != 0 {
		t.Error("a cross-site post posted")
	}
}

// A form gofer cannot accept posts nothing; the radar says why and offers the
// comment and selection again.
func TestCommentRefusesBadForms(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	many := make([]string, comment.MaxTargets+1)
	for i := range many {
		many[i] = fmt.Sprintf("github:a/one#%d", i+100)
	}
	cases := map[string]struct {
		form url.Values
		want string
	}{
		"empty comment": {commentForm(h, "  \n ", "github:a/one#1"), "Write a comment first."},
		"no items":      {commentForm(h, "/lgtm"), "Select at least one item"},
		"too many":      {commentForm(h, "/lgtm", many...), "at most 50 items"},
		"too long":      {commentForm(h, strings.Repeat("x", maxMessageBytes+1), "github:a/one#1"), "too long"},
		"none eligible": {commentForm(h, "/lgtm", "github:a/one#3"), "None of the selected items"},
		"unreadable selection": {url.Values{"key": {h.newCommentKey(commentOwner, h.now())}, "content": {"/lgtm"}, "item": {"github:a/one#1"}},
			"could not read the selected items"},
	}
	for name, tc := range cases {
		page := posted(t, h, tc.form)
		if !strings.Contains(page, tc.want) {
			t.Errorf("%s: radar lacks %q", name, tc.want)
		}
	}
	page := posted(t, h, commentForm(h, "/lgtm", "github:a/one#3"))
	if !strings.Contains(page, ">/lgtm</textarea>") || !strings.Contains(page, "data-compose open") {
		t.Errorf("the refused comment is not offered again:\n%s", page)
	}
	req := httptest.NewRequest(http.MethodPost, "/items/comment", strings.NewReader("--x--"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	rec := httptest.NewRecorder()
	h.Comment(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("multipart: status %d", rec.Code)
	}
	if c.postCount() != 0 {
		t.Errorf("posted %d times", c.postCount())
	}
}

// A refused attempt keeps the selection checked on the radar it returns to.
func TestCommentRefusalKeepsSelection(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, postErr: comment.ErrNotConnected}
	h := commentFixture(t, c)
	page := posted(t, h, commentForm(h, "/lgtm", "github:a/one#1"))
	if !strings.Contains(page, "Connect commenting") {
		t.Errorf("radar:\n%s", page)
	}
	if !strings.Contains(page, `data-repo="a/one" checked`) || strings.Contains(page, `data-repo="b/two" checked`) {
		t.Error("the selection is not kept as it was")
	}
}

// Held batches are bounded: one that posted nothing is dropped first, and gofer
// refuses to post rather than forget a used key.
func TestCommentBatchesAreBounded(t *testing.T) {
	var b batches
	now := time.Now()
	until := now.Add(time.Hour)
	failed, mine, _ := b.claim("u", "failed", until, now)
	failed.view = commentView{Error: "x"}
	close(failed.done)
	if !mine {
		t.Fatal("first claim not mine")
	}
	for i := 1; i < maxRecords; i++ {
		bt, _, ok := b.claim("u", fmt.Sprint("k", i), until, now.Add(time.Duration(i)))
		if !ok {
			t.Fatalf("claim %d refused", i)
		}
		bt.view.Posted = 1
		close(bt.done)
	}
	if _, _, ok := b.claim("u", "next", until, now.Add(time.Hour/2)); !ok {
		t.Fatal("the batch that posted nothing was not dropped for a new one")
	}
	if b.lookup("u", "failed", now) != nil || b.lookup("u", "k1", now) == nil {
		t.Error("dropped the wrong batch")
	}
	if _, _, ok := b.claim("u", "more", until, now.Add(time.Hour/2)); ok {
		t.Error("a used key was forgotten to make room")
	}
	if _, _, ok := b.claim("u", "later", until, until.Add(time.Second)); !ok {
		t.Error("expired batches were not dropped")
	}
}

// A user who has not connected the write grant is sent to connect it.
func TestCommentNeedsConnection(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true})
	rec := post(h, commentForm(h, "/lgtm", "github:a/one#1"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?commenting=connect" {
		t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
}

// Suggestions are asked only for well-formed repository names.
func TestMentionsEndpoint(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	req := httptest.NewRequest(http.MethodGet, "/items/mentions?repo=a/one&repo=b/two&repo=../x&repo=bad", nil)
	rec := httptest.NewRecorder()
	h.Mentions(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var m comment.Mentions
	if err := json.NewDecoder(rec.Body).Decode(&m); err != nil || len(m.Users) != 1 || m.Users[0].Login != "tallaxes" {
		t.Fatalf("answer %+v, %v", m, err)
	}
	if len(c.mentions) != 2 || c.mentions[0] != "a/one" || c.mentions[1] != "b/two" {
		t.Errorf("asked for %v", c.mentions)
	}
	off := httptest.NewRecorder()
	commentFixture(t, &fakeCommenter{}).Mentions(off, httptest.NewRequest(http.MethodGet, "/items/mentions?repo=a/one", nil))
	if off.Code != http.StatusNotFound {
		t.Errorf("mentions with commenting off: %d", off.Code)
	}
}

// The refresh watcher never reloads away a selection.
func TestReloadKeepsSelection(t *testing.T) {
	b, err := staticFS.ReadFile("static/reload.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "[data-comment-item]:checked") {
		t.Error("reload.js does not wait while items are checked")
	}
}

// A result whose answer was lost is shown as unknown, not as failed or posted.
func TestCommentResultsShowUnknown(t *testing.T) {
	tgt := comment.Target{Repo: "a/one", Number: 1, Title: "t", URL: "https://github.com/a/one/pull/1"}
	out := renderPage(t, pageData{View: "worklist", CommentEnabled: true, CommentConnected: true, Comment: &commentView{
		Body: "/lgtm", Total: 2, Posted: 1, Unknown: 1,
		Results: []comment.Result{
			{Target: tgt, Posted: true},
			{Target: tgt, Unknown: true, Error: "Unknown: GitHub's answer was lost"},
		},
	}})
	if !strings.Contains(out, "Posted 1 of 2 (1 unknown)") || !strings.Contains(out, "zz-target-unknown") {
		t.Errorf("results:\n%s", out)
	}
}

// A batch still posting when the radar is reached says so.
func TestCommentResultsWhileRunning(t *testing.T) {
	h := commentFixture(t, &fakeCommenter{enabled: true, connected: true})
	key := h.newCommentKey(commentOwner, h.now())
	if _, _, ok := h.batches.claim(commentOwner, key, h.now().Add(time.Hour), h.now()); !ok {
		t.Fatal("claim refused")
	}
	if page := radar(t, h, "/?comment="+key); !strings.Contains(page, "still posting") {
		t.Errorf("radar:\n%s", page)
	}
	if page := radar(t, h, "/?comment="+h.newCommentKey(commentOwner, h.now())); !strings.Contains(page, "no longer holds the results") {
		t.Errorf("radar for unknown results:\n%s", page)
	}
}

// Review P2 (third round): the owner sees a used form's results without a live
// grant; only starting a batch needs one, and a refused start uses nothing.
func TestCommentReceiptNeedsNoGrant(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	done := commentForm(h, "/lgtm", "github:a/one#1")
	pending := commentForm(h, "/hold", "github:b/two#2")
	posted(t, h, done)

	c.connected = false // the grant died, or was disconnected
	rec := post(h, done)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/?comment=") {
		t.Fatalf("resubmit without a grant = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Review P2 (PR #60): the radar shows the receipt, not only the connect prompt.
	if page := radar(t, h, rec.Header().Get("Location")); !strings.Contains(page, "Already posted: 1 of 1") || !strings.Contains(page, "view comment") {
		t.Errorf("radar without a grant:\n%s", page)
	}
	rec = post(h, pending)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?commenting=connect" {
		t.Fatalf("new batch without a grant = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	c.connected = true
	radar(t, h, "/") // the kept draft comes back once; posting is still the user's act
	post(h, pending)
	if c.postCount() != 2 {
		t.Errorf("posts = %d; the refused start should have left its form to post", c.postCount())
	}
}

// Review P2 (PR #60): when GitHub refuses every target, the retry form says nothing
// was posted and shows each target's reason (a rate limit says when to try again).
func TestCommentAllRefusedShowsReasons(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: GitHub's rate limit; try again after 12:30."}
	h := commentFixture(t, c)
	page := posted(t, h, commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2"))
	for _, want := range []string{"Nothing was posted.", "try again after 12:30", "zz-target-fail", ">/lgtm</textarea>", "data-compose open"} {
		if !strings.Contains(page, want) {
			t.Errorf("radar lacks %q", want)
		}
	}
}

// Review P2 (PR #60): an unsent comment survives reconnecting commenting, and comes
// back to post with an explicit Post, once.
func TestCommentDraftSurvivesReconnect(t *testing.T) {
	c := &fakeCommenter{enabled: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/assign @a", "github:b/two#2")
	rec := post(h, form)
	if rec.Header().Get("Location") != "/?commenting=connect" {
		t.Fatalf("location %q", rec.Header().Get("Location"))
	}
	if page := radar(t, h, "/?commenting=connect"); strings.Contains(page, "/assign @a") {
		t.Error("the draft shows before commenting is connected")
	}
	c.connected = true
	page := radar(t, h, "/")
	for _, want := range []string{"Your comment is back", ">/assign @a</textarea>", `data-repo="b/two" checked`, "data-compose open", `name="key" value="` + form.Get("key") + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("radar after reconnecting lacks %q", want)
		}
	}
	if strings.Contains(radar(t, h, "/"), "/assign @a") {
		t.Error("the draft came back twice")
	}
	if c.postCount() != 0 {
		t.Error("the draft posted without Post")
	}
}

// A grant lost when the batch starts keeps the comment too: the radar shows the
// connect prompt and the reason, and the comment comes back after reconnecting.
func TestCommentGrantLostKeepsDraft(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, postErr: comment.ErrNotConnected}
	h := commentFixture(t, c)
	rec := post(h, commentForm(h, "/lgtm", "github:a/one#1"))
	c.connected, c.postErr = false, nil
	page := radar(t, h, rec.Header().Get("Location"))
	if !strings.Contains(page, "Connect commenting") || !strings.Contains(page, "/lgtm") {
		t.Errorf("radar without a grant:\n%s", page)
	}
	c.connected = true
	if page := radar(t, h, "/"); !strings.Contains(page, ">/lgtm</textarea>") {
		t.Errorf("the comment did not come back:\n%s", page)
	}
}

// flakyStore fails every read while fail is set.
type flakyStore struct {
	worklist.Store
	fail *atomic.Bool
}

func (s flakyStore) List(ctx context.Context, owner string) ([]worklist.WorkItem, error) {
	if s.fail.Load() {
		return nil, errors.New("down")
	}
	return s.Store.List(ctx, owner)
}

func (s flakyStore) Briefs(ctx context.Context, owner string, q worklist.BriefQuery) ([]worklist.WorkItem, error) {
	if s.fail.Load() {
		return nil, errors.New("down")
	}
	return s.Store.Briefs(ctx, owner, q)
}

// Review P2 (PR #60): when the worklist cannot be read on the way back, Try again
// keeps the outcome's URL, so the comment and selection return once it reads.
func TestCommentOutcomeSurvivesWorklistError(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	var fail atomic.Bool
	h.store = flakyStore{Store: h.store, fail: &fail}
	fail.Store(true)
	rec := post(h, commentForm(h, "/lgtm", "github:a/one#1"))
	loc := rec.Header().Get("Location")
	got := httptest.NewRecorder()
	h.Index(got, httptest.NewRequest(http.MethodGet, loc, nil))
	if got.Code != http.StatusBadGateway || !strings.Contains(got.Body.String(), `href="`+template.HTMLEscapeString(loc)+`"`) {
		t.Fatalf("error page %d does not retry %s:\n%s", got.Code, loc, got.Body)
	}
	fail.Store(false)
	if page := radar(t, h, loc); !strings.Contains(page, ">/lgtm</textarea>") || !strings.Contains(page, "could not read your worklist") {
		t.Errorf("radar after recovery:\n%s", page)
	}
}

// Review P1 (PR #60, round 2): only a verified, same-account form is kept through
// reconnecting. Another account's form, or a stale one that may already have
// posted, is refused (whether or not commenting is connected) and kept for nobody.
func TestCommentRefusedFormsKeepNoDraft(t *testing.T) {
	c := &fakeCommenter{enabled: true}
	h := commentFixture(t, c)
	foreign := url.Values{"key": {h.newCommentKey("github:7", h.now())}, "content": {"/from-seven"}, "item": selections("github:a/one#1")}
	stale := commentForm(commentFixture(t, c), "/from-before", "github:a/one#1") // another process
	rec := post(h, foreign)
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/?comment=") {
		t.Fatalf("foreign form while disconnected went to %q", loc)
	}
	if page := radar(t, h, rec.Header().Get("Location")); !strings.Contains(page, "another GitHub account") || strings.Contains(page, "/from-seven") {
		t.Errorf("foreign refusal:\n%s", page)
	}
	rec = post(h, stale)
	if page := radar(t, h, rec.Header().Get("Location")); !strings.Contains(page, "whether an earlier submission") || strings.Contains(page, "/from-before") {
		t.Errorf("stale refusal:\n%s", page)
	}
	c.connected = true
	if page := radar(t, h, "/"); strings.Contains(page, "/from-seven") || strings.Contains(page, "/from-before") || strings.Contains(page, "Your comment is back") {
		t.Errorf("a refused form was kept as a draft:\n%s", page)
	}
}

// Review P1 (PR #60, round 2): a row skipped because its destination changed is
// not checked again when the comment is offered again.
func TestCommentRefillKeepsPins(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: refused."}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2")
	err := h.store.Update(context.Background(), commentOwner, func(items []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for _, it := range items {
			if it.ID == "github:a/one#1" {
				it.GitHub.Repo, it.GitHub.Number = "other/repo", 99
				return []worklist.WorkItem{it}, nil
			}
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	page := posted(t, h, form)
	if !strings.Contains(page, "data-compose open") || !strings.Contains(page, `data-repo="b/two" checked`) {
		t.Fatalf("the comment is not offered again:\n%s", page)
	}
	if strings.Contains(page, `data-repo="other/repo" checked`) {
		t.Error("the row whose destination changed is checked again")
	}
}

// Review P2 (PR #60, round 2): the form a draft was kept from and the restored form
// share one key, so between them they post once, in either order.
func TestCommentDraftSharesItsFormsKey(t *testing.T) {
	t.Run("restored first", func(t *testing.T) {
		c := &fakeCommenter{enabled: true}
		h := commentFixture(t, c)
		form := commentForm(h, "/lgtm", "github:a/one#1")
		post(h, form)
		c.connected = true
		page := radar(t, h, "/")
		restored := url.Values{"key": {formKey(t, page)}, "content": {"/lgtm"}, "item": selections("github:a/one#1")}
		posted(t, h, restored)
		post(h, form) // the original tab
		if c.postCount() != 1 {
			t.Errorf("posts = %d", c.postCount())
		}
	})
	t.Run("original first", func(t *testing.T) {
		c := &fakeCommenter{enabled: true}
		h := commentFixture(t, c)
		form := commentForm(h, "/lgtm", "github:a/one#1")
		post(h, form)
		c.connected = true
		posted(t, h, form) // the original tab, after reconnecting
		if page := radar(t, h, "/"); strings.Contains(page, "Your comment is back") {
			t.Error("a draft already posted from its own form came back")
		}
		if c.postCount() != 1 {
			t.Errorf("posts = %d", c.postCount())
		}
	})
}

// Review P2 (PR #60, round 2): only the canonical spelling of a key is accepted, so
// one key never names two batches.
func TestCommentKeyIsCanonical(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1")
	posted(t, h, form)
	upper := url.Values{"key": {strings.ToUpper(form.Get("key"))}, "content": {"/lgtm"}, "item": form["item"]}
	if _, check := h.commentKeyIssued(upper.Get("key"), commentOwner, h.now()); check != keyUnverified {
		t.Errorf("uppercase key check = %v", check)
	}
	post(h, upper)
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// Review P2 (PR #60, round 2): a first write GitHub rejects with a confirmed 401
// (which deletes the grant) keeps the comment for after reconnecting, as long as
// nothing was posted.
func TestCommentRejectedGrantKeepsDraft(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: GitHub rejected the commenting grant.", dropGrant: true}
	h := commentFixture(t, c)
	rec := post(h, commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2"))
	if page := radar(t, h, rec.Header().Get("Location")); !strings.Contains(page, "rejected the commenting grant") {
		t.Errorf("receipt:\n%s", page)
	}
	c.connected, c.refuseAll = true, ""
	if page := radar(t, h, "/"); !strings.Contains(page, ">/lgtm</textarea>") || !strings.Contains(page, "Your comment is back") {
		t.Errorf("the comment did not come back:\n%s", page)
	}

	// A partial batch is never kept: posting it again would post twice.
	c2 := &fakeCommenter{enabled: true, connected: true, refuseAll: "Not posted: GitHub rejected the commenting grant.", refuseAfter: 1, dropGrant: true}
	h2 := commentFixture(t, c2)
	post(h2, commentForm(h2, "/partial", "github:a/one#1", "github:b/two#2"))
	c2.connected = true
	if page := radar(t, h2, "/"); strings.Contains(page, "/partial") {
		t.Error("a partial batch was kept as a draft")
	}
}

// Review P2 (PR #60, round 2): a page showing an outcome leaves a kept draft for
// the next plain radar.
func TestCommentOutcomePageKeepsDraft(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	older := post(h, commentForm(h, "/older", "github:a/one#1")).Header().Get("Location")
	c.connected = false
	post(h, commentForm(h, "/kept", "github:b/two#2"))
	c.connected = true
	if page := radar(t, h, older); !strings.Contains(page, "/older") || strings.Contains(page, "/kept") {
		t.Errorf("older receipt:\n%s", page)
	}
	if page := radar(t, h, "/"); !strings.Contains(page, ">/kept</textarea>") {
		t.Errorf("the draft was lost:\n%s", page)
	}
}

// Review P1 (PR #60, round 3): after a restart and an account switch, the old form's
// text never reaches the account now signed in.
func TestCommentRestartAndAccountSwitchShowsNothing(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	before := commentFixture(t, c)
	form := commentForm(before, "/secret note", "github:a/one#1") // account github:42, old process
	h := commentFixture(t, c)
	h.store.(*worklist.MemoryStore).Seed("github:7", worklist.WorkItem{
		ID: "github:a/one#1", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "a/one", Number: 1, Title: "title-1", URL: "https://github.com/a/one/pull/1", State: "open"},
		Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5},
	})
	h.sessions = fakeSessions{&session.User{ID: "github:7", Provider: "github", Login: "other"}}
	page := posted(t, h, form)
	if strings.Contains(page, "secret note") || strings.Contains(page, " checked aria-label") {
		t.Errorf("the old form's contents reached another account:\n%s", page)
	}
	if c.postCount() != 0 {
		t.Error("posted")
	}
}

// Review P2 (PR #60, round 3): a form resubmitted after its key expired still shows
// the results its batch left, while they are kept, and posts nothing.
func TestCommentExpiredKeyShowsItsReceipt(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	start := time.Now()
	h.now = func() time.Time { return start }
	form := commentForm(h, "/lgtm", "github:a/one#1")
	h.now = func() time.Time { return start.Add(commentKeyTTL - time.Minute) }
	posted(t, h, form)
	h.now = func() time.Time { return start.Add(commentKeyTTL + time.Minute) }
	rec := post(h, form)
	if loc := rec.Header().Get("Location"); !strings.HasSuffix(loc, "&again=1") {
		t.Fatalf("resubmit after expiry went to %q", loc)
	}
	if page := radar(t, h, rec.Header().Get("Location")); !strings.Contains(page, "Already posted: 1 of 1") {
		t.Errorf("radar:\n%s", page)
	}
	if c.postCount() != 1 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// Review P3 (PR #60, round 3): the advertised limits fit in one form: a 16 KiB
// comment of multi-byte characters and 50 selections in long-named repositories.
func TestCommentFormFitsItsLimits(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	repo := strings.Repeat("o", 39) + "/" + strings.Repeat("ü", 50) // 100 bytes of name
	ids := make([]string, comment.MaxTargets)
	for i := range ids {
		ids[i] = fmt.Sprintf("github:%s#%d", repo, 100000+i)
	}
	body := strings.Repeat("é", maxMessageBytes/2) // 16 KiB of two-byte characters
	form := commentForm(h, body, ids...)
	if n := len(form.Encode()); n <= 62464 {
		t.Fatalf("form is only %d bytes; the test no longer exercises the old cap", n)
	}
	rec := post(h, form)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/?comment=") {
		t.Fatalf("post = %d\n%s", rec.Code, rec.Body)
	}
	if bt := h.batches.lookup(commentOwner, form.Get("key"), h.now()); bt == nil || !strings.Contains(bt.view.Error, "None of the selected items") {
		t.Errorf("batch = %+v", bt) // read whole: refused only because no such items exist
	}
}

// Review P2 (PR #60, round 4): an oversized submission is refused without keeping a
// copy, in a receipt or a reconnect draft, and an oversized selection is unreadable.
func TestCommentRetainsNothingOverTheLimits(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	big := strings.Repeat("x", maxMessageBytes+1)
	form := commentForm(h, big, "github:a/one#1")
	page := posted(t, h, form)
	if !strings.Contains(page, "too long") || strings.Contains(page, "xxxxxxxx") {
		t.Errorf("radar:\n%s", page)
	}
	if bt := h.batches.lookup(commentOwner, form.Get("key"), h.now()); bt == nil || bt.view.Body != "" || len(bt.view.Selected) != 0 {
		t.Errorf("the receipt keeps the oversized input: %d body bytes, %d selections", len(bt.view.Body), len(bt.view.Selected))
	}
	expired := commentFixture(t, c)
	expired.epoch, expired.keySecret = h.epoch, h.keySecret
	expired.now = func() time.Time { return time.Now().Add(commentKeyTTL + time.Minute) }
	rec := post(expired, commentForm(h, big, "github:a/one#1"))
	if bt := expired.batches.lookup(commentOwner, strings.TrimPrefix(rec.Header().Get("Location"), "/?comment="), expired.now()); bt == nil || bt.view.Body != "" {
		t.Error("an expired form keeps its oversized comment")
	}

	c.connected = false
	post(h, commentForm(h, big, "github:a/one#1"))
	c.connected = true
	if _, ok := h.batches.takeDraft(commentOwner, h.now()); ok {
		t.Error("an oversized comment was kept as a draft")
	}

	long := url.Values{"id": {"github:a/one#1" + strings.Repeat("x", maxPinIDBytes)}, "repo": {"a/one"}, "n": {"1"}}.Encode()
	if pins, ok := parseSelections([]string{long}); ok || len(pins) != 0 {
		t.Errorf("an oversized selection was read: %v", pins)
	}
	repo := url.Values{"id": {"github:a/one#1"}, "repo": {strings.Repeat("r", maxPinRepoBytes+1)}, "n": {"1"}}.Encode()
	if _, ok := parseSelections([]string{repo}); ok {
		t.Error("an oversized repository was read")
	}
	if c.postCount() != 0 {
		t.Errorf("posts = %d", c.postCount())
	}
}

// within reports whether sub's bytes lie inside s's.
func within(sub, s string) bool {
	if len(sub) == 0 || len(s) == 0 {
		return false
	}
	p, b := uintptr(unsafe.Pointer(unsafe.StringData(sub))), uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return p >= b && p < b+uintptr(len(s))
}

// Review P2 (PR #60, round 5): what a receipt or draft keeps from the request is
// copied, so a short retained field never holds the whole request alive.
func TestCommentCopiesWhatItKeeps(t *testing.T) {
	v := selections("github:a/one#1")[0] + "&pad=" + strings.Repeat("p", 4096)
	pins, ok := parseSelections([]string{v})
	if !ok || len(pins) != 1 {
		t.Fatalf("pins %v ok %v", pins, ok)
	}
	if within(pins[0].ID, v) || within(pins[0].Repo, v) {
		t.Error("a selection keeps the request's buffer alive")
	}
	long := strings.Repeat("t", 64<<10)
	if cut := receiptText(long, maxReceiptTitle); len(cut) > maxReceiptTitle || within(cut, long) {
		t.Errorf("cut text: %d bytes, shares the original: %v", len(cut), within(cut, long))
	}
	if cut := receiptText(strings.Repeat("é", 200), 11); cut != "éééé…" {
		t.Errorf("cut on a character boundary = %q", cut)
	}
}

// Review P2 (PR #60, round 5): a receipt keeps bounded display fields whatever the
// stored item holds, and the outcome whole.
func TestCommentReceiptBoundsDisplayFields(t *testing.T) {
	c := &fakeCommenter{enabled: true, connected: true}
	h := commentFixture(t, c)
	huge := strings.Repeat("T", 256<<10)
	err := h.store.Update(context.Background(), commentOwner, func(items []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var out []worklist.WorkItem
		for _, it := range items {
			switch it.ID {
			case "github:a/one#1":
				it.GitHub.Title, it.GitHub.URL = huge, "https://github.com/a/one/pull/1?"+huge
				out = append(out, it)
			case "github:b/two#2":
				it.GitHub.URL = "javascript:alert(1)"
				out = append(out, it)
			case "github:a/one#3": // hidden: listed as skipped, by title
				it.GitHub.Title = huge
				out = append(out, it)
			}
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	form := commentForm(h, "/lgtm", "github:a/one#1", "github:b/two#2", "github:a/one#3")
	page := posted(t, h, form)
	if !strings.Contains(page, "Posted 2 of 2") {
		t.Errorf("radar:\n%.2000s", page)
	}
	bt := h.batches.lookup(commentOwner, form.Get("key"), h.now())
	if bt == nil || len(bt.view.Results) != 2 || bt.view.Total != 2 || bt.view.Posted != 2 {
		t.Fatalf("receipt = %+v", bt)
	}
	size := len(bt.view.Body) + len(bt.view.Error)
	for _, r := range bt.view.Results {
		size += len(r.ID) + len(r.Repo) + len(r.Title) + len(r.URL) + len(r.CommentURL) + len(r.Error)
		if len(r.Title) > maxReceiptTitle || len(r.URL) > maxReceiptURL || len(r.CommentURL) > maxReceiptURL {
			t.Errorf("unbounded result field: %d/%d/%d bytes", len(r.Title), len(r.URL), len(r.CommentURL))
		}
		if strings.HasPrefix(r.URL, "javascript:") {
			t.Error("a non-http link is kept")
		}
	}
	for _, sk := range bt.view.Skipped {
		size += len(sk.Label) + len(sk.Reason)
	}
	if size > 4<<10 {
		t.Errorf("the receipt keeps %d bytes of display text", size)
	}
}

// A row checked before another GitHub item was stored at its reused ID (a repository
// recreated or renamed onto the path) never resolves to that item: the row names the
// identity it was checked for, and the ID, repository and number alone still match.
// (Reproduced in the PR #70 review, without sending a comment.)
func TestCommentSelectionNeverFollowsAReplacement(t *testing.T) {
	h := commentFixture(t, nil)
	ctx := context.Background()
	old, found, err := h.store.Get(ctx, commentOwner, "github:a/one#1")
	if !found || err != nil {
		t.Fatal(found, err)
	}
	old.Signals.OpenedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old.GitHub.Title = "Previously checked PR"
	if err := h.store.Upsert(ctx, commentOwner, old); err != nil {
		t.Fatal(err)
	}
	pins, ok := parseSelections([]string{selectionValue(old)})
	if !ok {
		t.Fatal("bad form data")
	}
	next := old
	next.GitHub.Title = "Different replacement PR"
	next.Signals.OpenedAt = old.Signals.OpenedAt.AddDate(0, 1, 0)
	if err := h.store.Update(ctx, commentOwner, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		return worklist.MergeRunItems(current, []worklist.WorkItem{next}), nil
	}); err != nil {
		t.Fatal(err)
	}
	targets, skipped, err := h.pinnedTargets(ctx, commentOwner, pins)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) > 0 {
		t.Fatalf("the selection for %q resolved to %q", old.GitHub.Title, targets[0].Title)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "different item") {
		t.Fatalf("skipped = %+v; want the row skipped as a different item", skipped)
	}
	// Nor is the row checked again on the radar for the replacement.
	cur, _, _ := h.store.Get(ctx, commentOwner, old.ID)
	if pinMatches(pins[0], cur) {
		t.Fatal("the old row's pin matches the replacement")
	}
}

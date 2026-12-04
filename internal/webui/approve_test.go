package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// approvingCommenter is fakeCommenter with Approve PR (CommentApprover).
type approvingCommenter struct {
	fakeCommenter
	accounts  []int64
	approvals [][]comment.Target
	results   func([]comment.Target) []comment.Result // nil: every target posted and approved
}

func (f *approvingCommenter) CanApprove() bool { return true }

func (f *approvingCommenter) PostAndApprove(_ context.Context, _ string, account int64, targets []comment.Target, body string) ([]comment.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = append(f.accounts, account)
	f.approvals = append(f.approvals, targets)
	f.bodies = append(f.bodies, body)
	if f.results != nil {
		return f.results(targets), nil
	}
	out := make([]comment.Result, len(targets))
	for i, t := range targets {
		out[i] = comment.Result{Target: t, Posted: true, CommentURL: t.URL + "#c", Approve: true, Approved: true, ReviewURL: t.URL + "#pullrequestreview-1"}
	}
	return out, nil
}

func (f *approvingCommenter) approvalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.approvals)
}

// webHead is the head commit the fixture's pull requests' CI was read on.
const webHead = "0123456789abcdef0123456789abcdef01234567"

// approveFixture is a radar of someone else's pull requests a/one#1 and b/two#2,
// the user's own pull request c/mine#5 (by login), and an issue d/issue#6, for
// octocat (account 42); the pull requests' CI was read at webHead against main.
func approveFixture(t *testing.T, c Commenter) *Handler {
	t.Helper()
	store := worklist.NewMemoryStore()
	item := func(repo string, n int, typ worklist.ItemType, author string) worklist.WorkItem {
		it := worklist.WorkItem{
			ID: fmt.Sprintf("github:%s#%d", repo, n), Source: "github", Type: typ,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: fmt.Sprintf("title-%d", n), URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n), State: "open", Author: author},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5},
		}
		if typ == worklist.TypePullRequest {
			it.GitHub.CI = &worklist.CISummary{SHA: webHead, Base: "main", Passed: 1}
		}
		return it
	}
	store.Seed(commentOwner,
		item("a/one", 1, worklist.TypePullRequest, "someone"),
		item("b/two", 2, worklist.TypePullRequest, ""), // stored before authors were recorded
		item("c/mine", 5, worklist.TypePullRequest, "OctoCat"),
		item("d/issue", 6, worklist.TypeIssue, "someone"),
	)
	h := New(fakeSessions{&session.User{ID: commentOwner, Provider: "github", Login: "octocat"}}, store, &recordPipeline{}, reconnectProviders{false}, false, nil)
	h.UseCommenter(c)
	return h
}

// approveForm is Approve PR's form for the rows ids name, as the radar renders them
// for pull requests read at webHead against main.
func approveForm(h *Handler, body string, ids ...string) url.Values {
	form := commentForm(h, body, ids...)
	form["item"] = nil
	for _, id := range ids {
		if it, ok, err := h.store.Get(context.Background(), commentOwner, id); ok && err == nil {
			form.Add("item", selectionValue(it)) // the row as the radar renders it, identity included
			continue
		}
		ref := strings.TrimPrefix(id, "github:")
		j := strings.LastIndex(ref, "#")
		n, _ := strconv.Atoi(ref[j+1:])
		form.Add("item", selectionValue(worklist.WorkItem{ID: id, Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: ref[:j], Number: n, CI: &worklist.CISummary{SHA: webHead, Base: "main"}}}))
	}
	form.Set("action", "approve")
	return form
}

// The radar offers Approve PR, hidden until the comment asks for an approval, only
// with a commenter that can approve.
func TestRadarApproveButton(t *testing.T) {
	page := func(c Commenter) string {
		rec := httptest.NewRecorder()
		approveFixture(t, c).Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		return rec.Body.String()
	}
	approving := page(&approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}})
	for _, want := range []string{`name="action" value="approve" data-comment-approve hidden`, `data-approve-hint hidden`, ">Approve PR</button>"} {
		if !strings.Contains(approving, want) {
			t.Errorf("radar lacks %s", want)
		}
	}
	if plain := page(&fakeCommenter{enabled: true, connected: true}); strings.Contains(plain, "data-comment-approve") {
		t.Error("a commenter that cannot approve offers Approve PR")
	}
}

// Approve PR posts and approves through PostAndApprove, with the user's login, and
// the radar shows both outcomes for each pull request.
func TestApprovePostsAndApproves(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	page := posted(t, h, approveForm(h, "/lgtm\n/approve", "github:a/one#1", "github:b/two#2"))
	if c.approvalCount() != 1 || len(c.approvals[0]) != 2 || c.postCount() != 0 {
		t.Fatalf("approvals %+v, plain posts %d", c.approvals, c.postCount())
	}
	if c.accounts[0] != 42 {
		t.Fatalf("account = %d, want 42 (from github:42)", c.accounts[0])
	}
	for _, tg := range c.approvals[0] {
		if tg.Head != webHead || tg.Base != "main" {
			t.Fatalf("target %s carries %q against %q, want the row's %s against main", tg.ID, tg.Head, tg.Base, webHead)
		}
	}
	for _, want := range []string{"Posted 2 of 2, approved 2", "view comment", "Approved", "view review"} {
		if !strings.Contains(page, want) {
			t.Errorf("radar lacks %q", want)
		}
	}
}

// Post with an approving comment still only posts.
func TestPostWithApprovalWordsOnlyPosts(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	posted(t, h, commentForm(h, "/lgtm", "github:a/one#1"))
	if c.approvalCount() != 0 || c.postCount() != 1 {
		t.Fatalf("approvals %d, posts %d; want a plain post", c.approvalCount(), c.postCount())
	}
}

// Approve PR is refused, with nothing posted and the comment offered again, when the
// comment does not ask for an approval, when a checked item is the user's own pull
// request or an issue, or when the commenter cannot approve.
func TestApproveRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		c    Commenter
		body string
		ids  []string
		want []string
	}{
		"no words":        {nil, "/assign @x", []string{"github:a/one#1"}, []string{approveNeedsWords}},
		"cancelled":       {nil, "/lgtm cancel", []string{"github:a/one#1"}, []string{approveNeedsWords}},
		"issue":           {nil, "/lgtm", []string{"github:d/issue#6", "github:a/one#1"}, []string{"an issue, not a pull request"}},
		"cannot":          {&fakeCommenter{enabled: true, connected: true}, "/lgtm", []string{"github:a/one#1"}, []string{"cannot approve pull requests"}},
		"no-issue cancel": {nil, "/approve no-issue cancel", []string{"github:a/one#1"}, []string{approveNeedsWords}},
	} {
		t.Run(name, func(t *testing.T) {
			ac := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
			c := tc.c
			if c == nil {
				c = ac
			}
			h := approveFixture(t, c)
			page := posted(t, h, approveForm(h, tc.body, tc.ids...))
			if ac.approvalCount() != 0 || ac.postCount() != 0 {
				t.Fatal("something was posted")
			}
			if fc, ok := c.(*fakeCommenter); ok && fc.postCount() != 0 {
				t.Fatal("something was posted")
			}
			for _, want := range append(tc.want, `<details class="zz-compose" data-compose open data-swap-keep>`) {
				if !strings.Contains(page, want) {
					t.Errorf("radar lacks %q", want)
				}
			}
		})
	}
}

// A refused Approve PR comes back with its button shown, since the comment still
// asks for an approval.
func TestApproveRetryShowsButton(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	page := posted(t, h, approveForm(h, "LGTM", "github:d/issue#6"))
	if !strings.Contains(page, `value="approve" data-comment-approve title=`) || strings.Contains(page, "data-approve-hint hidden") {
		t.Errorf("the retried form hides Approve PR:\n%s", page)
	}
}

// Review P1: a row that named no head (gofer has not read the pull request's commit)
// cannot be approved, and nothing is posted.
func TestApproveNeedsShownHead(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	form := commentForm(h, "/lgtm", "github:a/one#1") // rows with no head
	form.Set("action", "approve")
	page := posted(t, h, form)
	if c.approvalCount() != 0 || c.postCount() != 0 {
		t.Fatal("something was posted")
	}
	if !strings.Contains(page, "latest commit") {
		t.Errorf("radar does not say why:\n%s", page)
	}
}

// The radar's checkbox carries the head its CI was read on and the base read with
// it, only when gofer can vouch for both, and the row shows them.
func TestApprovalRevision(t *testing.T) {
	pr := func(ci *worklist.CISummary, mark *worklist.ReviewMark) worklist.WorkItem {
		return worklist.WorkItem{Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{CI: ci, MyReview: mark}}
	}
	upper := strings.ToUpper(webHead)
	for name, tc := range map[string]struct {
		it   worklist.WorkItem
		want string
	}{
		"ci":         {pr(&worklist.CISummary{SHA: upper, Base: "main"}, nil), webHead + " main"},
		"mark agree": {pr(&worklist.CISummary{SHA: webHead, Base: "main"}, &worklist.ReviewMark{Head: webHead}), webHead + " main"},
		"no base":    {pr(&worklist.CISummary{SHA: webHead}, nil), " "},
		"bad base":   {pr(&worklist.CISummary{SHA: webHead, Base: "a b"}, nil), " "},
		"no ci":      {pr(nil, nil), " "},
		"contested":  {pr(&worklist.CISummary{SHA: webHead, Base: "main", Contested: true}, nil), " "},
		"stale":      {pr(&worklist.CISummary{SHA: webHead, Base: "main", Stale: true}, nil), " "},
		"not a sha":  {pr(&worklist.CISummary{SHA: "main", Base: "main"}, nil), " "},
		"mark other": {pr(&worklist.CISummary{SHA: webHead, Base: "main"}, &worklist.ReviewMark{Head: "fedcba9876543210fedcba9876543210fedcba98"}), " "},
		"issue":      {worklist.WorkItem{Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{CI: &worklist.CISummary{SHA: webHead, Base: "main"}}}, " "},
	} {
		head, base := approvalRevision(tc.it)
		if got := head + " " + base; got != tc.want {
			t.Errorf("%s: approvalRevision = %q, want %q", name, got, tc.want)
		}
	}
	rec := httptest.NewRecorder()
	approveFixture(t, &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}).Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "head="+webHead) || !strings.Contains(body, "base=main") {
		t.Error("the radar's checkboxes do not carry the revision")
	}
	if !strings.Contains(body, webHead[:7]+" &rarr; main") {
		t.Error("the radar does not show the revision Approve PR would approve")
	}
	for _, v := range []string{"id=x&repo=a%2Fb&n=1&head=main&base=main", "id=x&repo=a%2Fb&n=1&head=" + webHead, "id=x&repo=a%2Fb&n=1&base=main"} {
		if pins, ok := parseSelections([]string{v}); ok || len(pins) != 0 {
			t.Errorf("a malformed revision %q was accepted: %+v", v, pins)
		}
	}
}

// Review P2 (second round): a refill never re-checks a row whose revision changed
// since it was checked, so Approve PR cannot carry a commit the user did not see.
func TestRefillLeavesChangedRevisionUnchecked(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	form := approveForm(h, "/lgtm", "github:d/issue#6") // refused: an issue (no revision)
	form.Add("item", selectionValue(worklist.WorkItem{ID: "github:a/one#1", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "a/one", Number: 1, CI: &worklist.CISummary{SHA: "fedcba9876543210fedcba9876543210fedcba98", Base: "main"}}}))
	page := posted(t, h, form)
	if c.approvalCount() != 0 {
		t.Fatal("something was approved")
	}
	if strings.Contains(page, `checked aria-label="Select a/one #1`) {
		t.Error("a row checked at another commit came back checked")
	}
	if !strings.Contains(page, `checked aria-label="Select d/issue #6`) {
		t.Error("the unchanged row did not come back checked, so the refill was not exercised")
	}
	if !strings.Contains(page, "Not checked again") || !strings.Contains(page, "a/one #1") {
		t.Error("the box does not say which row was left unchecked")
	}
}

// Review P2 (third round): a plain Post's refill keeps its rows by destination, so a
// new commit never silently drops a row from a comment; only Approve PR's refill
// holds rows to their revision, and names the ones it leaves unchecked.
func TestRefillRows(t *testing.T) {
	pin := comment.Target{ID: "github:a/one#1", Key: string(worklist.TypePullRequest), Repo: "a/one", Number: 1, Head: webHead, Base: "main"}
	at := func(sha, base string) []worklist.WorkItem {
		return []worklist.WorkItem{{ID: pin.ID, Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: "a/one", Number: 1, CI: &worklist.CISummary{SHA: sha, Base: base}}}}
	}
	moved := "fedcba9876543210fedcba9876543210fedcba98"
	for name, tc := range map[string]struct {
		approve bool
		items   []worklist.WorkItem
		checked bool
	}{
		"post, unchanged":         {false, at(webHead, "main"), true},
		"post, pushed":            {false, at(moved, "main"), true},
		"post, retargeted":        {false, at(webHead, "release-1.0"), true},
		"approve, unchanged":      {true, at(webHead, "main"), true},
		"approve, pushed":         {true, at(moved, "main"), false},
		"approve, retargeted":     {true, at(webHead, "release-1.0"), false},
		"approve, item elsewhere": {true, nil, true}, // not on the radar: no row to check
	} {
		checked, unchecked := refillRows(&commentView{Selected: []comment.Target{pin}, Approve: tc.approve}, tc.items)
		if _, ok := checked[pin.ID]; ok != tc.checked {
			t.Errorf("%s: checked = %v, want %v", name, ok, tc.checked)
		}
		if named := len(unchecked) == 1 && unchecked[0] == "a/one #1"; named == tc.checked {
			t.Errorf("%s: unchecked = %q", name, unchecked)
		}
	}
}

// Review P3 (second round): the stored author's login does not refuse Approve PR; a
// login can be renamed or reused, so GitHub's check by account id decides.
func TestApproveLoginMatchIsAdvisory(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	h := approveFixture(t, c)
	posted(t, h, approveForm(h, "/lgtm", "github:a/one#1", "github:c/mine#5"))
	if c.approvalCount() != 1 || len(c.approvals[0]) != 2 {
		t.Fatalf("approvals %+v; want both sent on to GitHub's check", c.approvals)
	}
}

// Review P3: when a comment's outcome is unknown, the radar still says the approval
// was not attempted.
func TestApproveShowsUnattemptedApproval(t *testing.T) {
	c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
	c.results = func(targets []comment.Target) []comment.Result {
		out := make([]comment.Result, len(targets))
		for i, tg := range targets {
			out[i] = comment.Result{Target: tg, Unknown: true, Error: "Unknown: lost.", Approve: true, ApproveError: "Not approved: gofer cannot tell whether the comment posted, so it did not approve."}
		}
		return out
	}
	h := approveFixture(t, c)
	page := posted(t, h, approveForm(h, "/lgtm", "github:a/one#1"))
	if !strings.Contains(page, "so it did not approve") {
		t.Errorf("the radar hides the unattempted approval:\n%s", page)
	}
}

func TestGitHubAccount(t *testing.T) {
	for id, want := range map[string]int64{"github:42": 42, "github:": 0, "github:-1": 0, "github:042": 0, "github:4x": 0, "gitlab:42": 0} {
		got, ok := githubAccount(&session.User{ID: id, Provider: "github"})
		if got != want || ok != (want > 0) {
			t.Errorf("githubAccount(%q) = %d, %v; want %d", id, got, ok, want)
		}
	}
	if _, ok := githubAccount(&session.User{ID: "github:42", Provider: "google"}); ok {
		t.Error("an account from another provider")
	}
}

// Review P2 (fourth round): an Approve PR form refused before any batch ran (its key
// expired, or a selection could not be read) comes back as an Approve PR refill, so
// a row whose commit changed since is left unchecked and named, never re-checked at
// the new commit.
func TestApproveRefusedFormKeepsRevisionRefill(t *testing.T) {
	moved := selectionValue(worklist.WorkItem{ID: "github:a/one#1", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "a/one", Number: 1, CI: &worklist.CISummary{SHA: "fedcba9876543210fedcba9876543210fedcba98", Base: "main"}}})
	for name, tc := range map[string]struct {
		form func(h *Handler) url.Values
		want string
	}{
		"expired": {func(h *Handler) url.Values {
			form := approveForm(h, "/lgtm", "github:b/two#2")
			form.Set("key", h.newCommentKey(commentOwner, time.Now().Add(-commentKeyTTL-time.Minute)))
			form.Add("item", moved)
			return form
		}, "whether an earlier submission"},
		"unreadable": {func(h *Handler) url.Values {
			form := approveForm(h, "/lgtm", "github:b/two#2")
			form.Add("item", moved)
			form.Add("item", "n=x")
			return form
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := &approvingCommenter{fakeCommenter: fakeCommenter{enabled: true, connected: true}}
			h := approveFixture(t, c)
			page := posted(t, h, tc.form(h))
			if c.approvalCount() != 0 || c.postCount() != 0 {
				t.Fatal("something was posted")
			}
			if tc.want != "" && !strings.Contains(page, tc.want) {
				t.Fatalf("not the expected refusal:\n%s", page)
			}
			if strings.Contains(page, `checked aria-label="Select a/one #1`) {
				t.Error("a row checked at another commit came back checked")
			}
			if !strings.Contains(page, `checked aria-label="Select b/two #2`) {
				t.Error("the unchanged row did not come back checked, so the refill was not exercised")
			}
			if !strings.Contains(page, "Not checked again") || !strings.Contains(page, "a/one #1") {
				t.Error("the box does not say which row was left unchecked")
			}
		})
	}
}

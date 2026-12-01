package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// approvingCommenter is fakeCommenter with Approve PR (CommentApprover).
type approvingCommenter struct {
	fakeCommenter
	logins    []string
	approvals [][]comment.Target
}

func (f *approvingCommenter) CanApprove() bool { return true }

func (f *approvingCommenter) PostAndApprove(_ context.Context, _, login string, targets []comment.Target, body string) ([]comment.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins = append(f.logins, login)
	f.approvals = append(f.approvals, targets)
	f.bodies = append(f.bodies, body)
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

// approveFixture is a radar of someone else's pull requests a/one#1 and b/two#2,
// the user's own pull request c/mine#5, and an issue d/issue#6, for octocat.
func approveFixture(t *testing.T, c Commenter) *Handler {
	t.Helper()
	store := worklist.NewMemoryStore()
	item := func(repo string, n int, typ worklist.ItemType, author string) worklist.WorkItem {
		return worklist.WorkItem{
			ID: fmt.Sprintf("github:%s#%d", repo, n), Source: "github", Type: typ,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: fmt.Sprintf("title-%d", n), URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n), State: "open", Author: author},
			Meta:   worklist.Metadata{Origin: worklist.OriginUser, Rank: 0.5},
		}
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

func approveForm(h *Handler, body string, ids ...string) url.Values {
	form := commentForm(h, body, ids...)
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
	if c.logins[0] != "octocat" {
		t.Fatalf("login = %q", c.logins[0])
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
		"no words":  {nil, "/assign @x", []string{"github:a/one#1"}, []string{approveNeedsWords}},
		"cancelled": {nil, "/lgtm cancel", []string{"github:a/one#1"}, []string{approveNeedsWords}},
		"own":       {nil, "/lgtm", []string{"github:a/one#1", "github:c/mine#5"}, []string{"your own pull request", "another checked item cannot be approved"}},
		"issue":     {nil, "/lgtm", []string{"github:d/issue#6", "github:a/one#1"}, []string{"an issue, not a pull request"}},
		"cannot":    {&fakeCommenter{enabled: true, connected: true}, "/lgtm", []string{"github:a/one#1"}, []string{"cannot approve pull requests"}},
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
			for _, want := range append(tc.want, `<details class="zz-compose" data-compose open>`) {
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
	page := posted(t, h, approveForm(h, "LGTM", "github:c/mine#5"))
	if !strings.Contains(page, `value="approve" data-comment-approve title=`) || strings.Contains(page, "data-approve-hint hidden") {
		t.Errorf("the retried form hides Approve PR:\n%s", page)
	}
}

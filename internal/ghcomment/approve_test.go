package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// me is the signed-in user's GitHub account id in these tests.
const me = 1

// movedHead is a head other than reviewHead.
const movedHead = "fedcba9876543210fedcba9876543210fedcba98"

// pr7 is the identity the user checked Org/Public#7 for.
var pr7 = Expect{IssueID: 707}

// approveAPI serves a public pull request Org/Public#7 by the account author (issue
// 707, node PR_7), and records the approval mutation.
type approveAPI struct {
	issueID int64  // the issue's id; 0 = 707
	node    string // the pull request's node id; "" = PR_7, the issue's
	state   string
	author  int64
	head    string
	base    string // "" = main
	reviews []map[string]string
	scopes  string // X-OAuth-Scopes; "" = public_repo, "-" = none sent
	answer  int    // the mutation's status; 0 = 200
	reply   string // the mutation's body; "" = an APPROVED review
	posted  *struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	calls []string
}

func (a *approveAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch a.scopes {
		case "":
			w.Header().Set("X-OAuth-Scopes", "public_repo")
		case "-":
		default:
			w.Header().Set("X-OAuth-Scopes", a.scopes)
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		a.calls = append(a.calls, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/repos/org/public":
			_, _ = w.Write([]byte(`{"full_name":"Org/Public","private":false}`))
		case r.URL.Path == "/repos/Org/Public/issues/7" && r.Method == http.MethodGet:
			id := a.issueID
			if id == 0 {
				id = 707
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "node_id": "PR_7", "number": 7, "pull_request": map[string]any{}})
		case r.URL.Path == "/repos/Org/Public/pulls/7" && r.Method == http.MethodGet:
			base := a.base
			if base == "" {
				base = "main"
			}
			node := a.node
			if node == "" {
				node = "PR_7"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"node_id": node, "state": a.state, "head": map[string]any{"sha": a.head}, "base": map[string]any{"ref": base}, "user": map[string]any{"login": "renamed", "id": a.author}})
		case r.URL.Path == "/repos/Org/Public/pulls/7/reviews" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(a.reviews)
		case r.URL.Path == "/graphql" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&a.posted)
			if a.answer != 0 {
				w.WriteHeader(a.answer)
				_, _ = w.Write([]byte(`{"message":"Something went wrong"}`))
				return
			}
			reply := a.reply
			if reply == "" {
				reply = `{"data":{"addPullRequestReview":{"pullRequestReview":{"state":"APPROVED","url":"https://github.com/Org/Public/pull/7#pullrequestreview-9"}}}}`
			}
			_, _ = w.Write([]byte(reply))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Approvable accepts an open pull request another account opened, still at the
// head the user saw, on which the user has no pending review.
func TestApprovableAccepts(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead, reviews: []map[string]string{{"state": "COMMENTED"}}}
	node, err := New(api.server(t).URL, nil).Approvable(context.Background(), token, "org/public", 7, pr7, me, reviewHead, "main")
	if err != nil || node != "PR_7" {
		t.Fatalf("Approvable = %q, %v; want PR_7, nil", node, err)
	}
	// The issue (the identity check) follows the review pages, and the pull request is
	// read last, so a push, retarget or replacement while they are read is seen.
	if n := len(api.calls); n < 3 || api.calls[n-1] != "GET /repos/Org/Public/pulls/7" || api.calls[n-2] != "GET /repos/Org/Public/issues/7" || api.calls[n-3] != "GET /repos/Org/Public/pulls/7/reviews" {
		t.Fatalf("calls = %v; want the reviews, the issue, then the pull request last", api.calls)
	}
}

// Approvable refuses what GitHub would refuse, or what the user did not confirm. The
// author is compared by account id, whatever the login (the stub always answers
// "renamed").
func TestApprovableRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		api  approveAPI
		repo string
		want error
	}{
		"own":        {approveAPI{state: "open", author: me, head: reviewHead}, "org/public", ErrOwnPullRequest},
		"closed":     {approveAPI{state: "closed", author: 2, head: reviewHead}, "org/public", ErrNotOpen},
		"moved":      {approveAPI{state: "open", author: 2, head: movedHead}, "org/public", ErrHeadMoved},
		"retargeted": {approveAPI{state: "open", author: 2, head: reviewHead, base: "release-1.0"}, "org/public", ErrHeadMoved},
		"pending":    {approveAPI{state: "open", author: 2, head: reviewHead, reviews: []map[string]string{{"state": "PENDING"}}}, "org/public", ErrPendingExists},
		"scopes":     {approveAPI{state: "open", author: 2, head: reviewHead, scopes: "public_repo, repo"}, "org/public", ErrTokenScopes},
		"no scopes":  {approveAPI{state: "open", author: 2, head: reviewHead, scopes: "-"}, "org/public", ErrScopesUnknown},
		"issue":      {approveAPI{state: "open", author: 2, head: reviewHead}, "org/public#issue", ErrInvalidRepo},
		"changed":    {approveAPI{issueID: 808, state: "open", author: 2, head: reviewHead}, "org/public", ErrItemChanged},
		"replaced":   {approveAPI{node: "PR_8", state: "open", author: 2, head: reviewHead}, "org/public", ErrItemChanged},
	} {
		t.Run(name, func(t *testing.T) {
			api := tc.api
			_, err := New(api.server(t).URL, nil).Approvable(context.Background(), token, tc.repo, 7, pr7, me, reviewHead, "main")
			if !errors.Is(err, tc.want) {
				t.Fatalf("Approvable err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A row naming no identity is never approvable (ErrItemUnknown), whatever is there.
func TestApprovableNeedsIdentity(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead}
	if _, err := New(api.server(t).URL, nil).Approvable(context.Background(), token, "org/public", 7, Expect{}, me, reviewHead, "main"); !errors.Is(err, ErrItemUnknown) {
		t.Fatalf("Approvable with no identity err = %v, want ErrItemUnknown", err)
	}
}

// A number with no pull request (an issue) is ErrNotPullRequest; an unreadable head
// or author, an unknown account or no confirmed head is never approvable.
func TestApprovableNotPullRequest(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead}
	c := New(api.server(t).URL, nil)
	if _, err := c.Approvable(context.Background(), token, "org/public", 8, pr7, me, reviewHead, "main"); !errors.Is(err, ErrNotPullRequest) {
		t.Fatalf("Approvable on #8 err = %v, want ErrNotPullRequest", err)
	}
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, pr7, 0, reviewHead, "main"); err == nil {
		t.Fatal("Approvable ran with no account to compare the author against")
	}
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, pr7, me, "", "main"); err == nil {
		t.Fatal("Approvable ran with no confirmed head")
	}
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, pr7, me, reviewHead, ""); err == nil {
		t.Fatal("Approvable ran with no confirmed base branch")
	}
	api.author = 0
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, pr7, me, reviewHead, "main"); err == nil {
		t.Fatal("Approvable accepted a pull request with no author id")
	}
	api.author, api.head = 2, "main"
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, pr7, me, reviewHead, "main"); err == nil {
		t.Fatal("Approvable accepted a head that is not a commit SHA")
	}
}

// Approve submits an APPROVE review with no body, pinned to the commit, to the pull
// request's node (never by repository and number), and returns its link.
func TestApproveSubmitsApproval(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead}
	link, err := New(api.server(t).URL, nil).Approve(context.Background(), token, "org/public", "PR_7", reviewHead)
	if err != nil {
		t.Fatal(err)
	}
	if link != "https://github.com/Org/Public/pull/7#pullrequestreview-9" {
		t.Fatalf("link = %q", link)
	}
	if api.posted == nil || api.posted.Variables["id"] != "PR_7" || api.posted.Variables["commit"] != reviewHead || len(api.posted.Variables) != 2 {
		t.Fatalf("posted %+v; want the node and the head", api.posted)
	}
	if !strings.Contains(api.posted.Query, "addPullRequestReview") || !strings.Contains(api.posted.Query, "event: APPROVE") || strings.Contains(api.posted.Query, "body") {
		t.Fatalf("query %q; want an APPROVE review with no body", api.posted.Query)
	}
	if last := api.calls[len(api.calls)-1]; last != "POST /graphql" {
		t.Fatalf("last call %q", last)
	}
}

// Approve writes nothing without the scope check, or with no node or commit; a
// refusal is GitHub's, a server error is an unknown outcome, and a review GitHub did
// not record as approved is an error.
func TestApproveFailures(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead, scopes: "repo"}
	c := New(api.server(t).URL, nil)
	if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", reviewHead); !errors.Is(err, ErrTokenScopes) || api.posted != nil {
		t.Fatalf("Approve with widened scopes: err %v, posted %v", err, api.posted)
	}
	api.scopes = ""
	if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", "HEAD"); err == nil || api.posted != nil {
		t.Fatalf("Approve with no commit: err %v, posted %v", err, api.posted)
	}
	if _, err := c.Approve(context.Background(), token, "org/public", "", reviewHead); err == nil || api.posted != nil {
		t.Fatalf("Approve with no node: err %v, posted %v", err, api.posted)
	}
	api.reply = `{"data":{"addPullRequestReview":null},"errors":[{"type":"UNPROCESSABLE","message":"Can not approve your own pull request"}]}`
	var se *StatusError
	if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", reviewHead); !errors.As(err, &se) || se.Status != http.StatusUnprocessableEntity {
		t.Fatalf("Approve refused: err %v", err)
	}
	api.reply, api.answer = "", http.StatusBadGateway
	if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", reviewHead); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Approve with a 502: err %v, want ErrOutcomeUnknown", err)
	}
	api.answer, api.reply = 0, `{"data":{"addPullRequestReview":{"pullRequestReview":{"state":"COMMENTED"}}}}`
	if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", reviewHead); err == nil || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Approve with a review GitHub recorded as commented: err %v", err)
	}
	// An answer that does not say APPROVED is unknown, never approved.
	for _, reply := range []string{
		`{"data":{"addPullRequestReview":{"pullRequestReview":{"url":"https://github.com/Org/Public/pull/7#pullrequestreview-9"}}}}`,
		`{"data":{"addPullRequestReview":{"pullRequestReview":null}}}`,
		`{"data":{"addPullRequestReview":{"pullRequestReview":{"state":"APPRO`,
		`{"data":{"addPullRequestReview":null},"errors":[{"type":"INTERNAL","message":"boom"}]}`,
		`[]`,
	} {
		api.reply = reply
		if _, err := c.Approve(context.Background(), token, "org/public", "PR_7", reviewHead); !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("Approve answered %s: err %v, want ErrOutcomeUnknown", reply, err)
		}
	}
}

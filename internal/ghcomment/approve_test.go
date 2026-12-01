package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// me is the signed-in user's GitHub account id in these tests.
const me = 1

// movedHead is a head other than reviewHead.
const movedHead = "fedcba9876543210fedcba9876543210fedcba98"

// approveAPI serves a public pull request Org/Public#7 by the account author, and
// records the review POST.
type approveAPI struct {
	state   string
	author  int64
	head    string
	base    string // "" = main
	reviews []map[string]string
	scopes  string // X-OAuth-Scopes; "" = public_repo, "-" = none sent
	answer  int    // the POST's status; 0 = 200
	reply   string // the POST's body; "" = an APPROVED review
	posted  map[string]any
	calls   []string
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
		case r.URL.Path == "/repos/Org/Public/pulls/7" && r.Method == http.MethodGet:
			base := a.base
			if base == "" {
				base = "main"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": a.state, "head": map[string]any{"sha": a.head}, "base": map[string]any{"ref": base}, "user": map[string]any{"login": "renamed", "id": a.author}})
		case r.URL.Path == "/repos/Org/Public/pulls/7/reviews" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(a.reviews)
		case r.URL.Path == "/repos/Org/Public/pulls/7/reviews" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&a.posted)
			if a.answer != 0 {
				w.WriteHeader(a.answer)
				_, _ = w.Write([]byte(`{"message":"Can not approve your own pull request"}`))
				return
			}
			reply := a.reply
			if reply == "" {
				reply = `{"state":"APPROVED","html_url":"https://github.com/Org/Public/pull/7#pullrequestreview-9"}`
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
	if err := New(api.server(t).URL, nil).Approvable(context.Background(), token, "org/public", 7, me, reviewHead, "main"); err != nil {
		t.Fatalf("Approvable = %v; want nil", err)
	}
	// The pull request is read last, after the review pages, so a push or retarget
	// while they are read is seen.
	if n := len(api.calls); n < 2 || api.calls[n-1] != "GET /repos/Org/Public/pulls/7" || api.calls[n-2] != "GET /repos/Org/Public/pulls/7/reviews" {
		t.Fatalf("calls = %v; want the reviews, then the pull request last", api.calls)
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
	} {
		t.Run(name, func(t *testing.T) {
			api := tc.api
			err := New(api.server(t).URL, nil).Approvable(context.Background(), token, tc.repo, 7, me, reviewHead, "main")
			if !errors.Is(err, tc.want) {
				t.Fatalf("Approvable err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A number with no pull request (an issue) is ErrNotPullRequest; an unreadable head
// or author, an unknown account or no confirmed head is never approvable.
func TestApprovableNotPullRequest(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead}
	c := New(api.server(t).URL, nil)
	if err := c.Approvable(context.Background(), token, "org/public", 8, me, reviewHead, "main"); !errors.Is(err, ErrNotPullRequest) {
		t.Fatalf("Approvable on #8 err = %v, want ErrNotPullRequest", err)
	}
	if err := c.Approvable(context.Background(), token, "org/public", 7, 0, reviewHead, "main"); err == nil {
		t.Fatal("Approvable ran with no account to compare the author against")
	}
	if err := c.Approvable(context.Background(), token, "org/public", 7, me, "", "main"); err == nil {
		t.Fatal("Approvable ran with no confirmed head")
	}
	if err := c.Approvable(context.Background(), token, "org/public", 7, me, reviewHead, ""); err == nil {
		t.Fatal("Approvable ran with no confirmed base branch")
	}
	api.author = 0
	if err := c.Approvable(context.Background(), token, "org/public", 7, me, reviewHead, "main"); err == nil {
		t.Fatal("Approvable accepted a pull request with no author id")
	}
	api.author, api.head = 2, "main"
	if err := c.Approvable(context.Background(), token, "org/public", 7, me, reviewHead, "main"); err == nil {
		t.Fatal("Approvable accepted a head that is not a commit SHA")
	}
}

// Approve submits an APPROVE review with no body, pinned to the commit, on the
// canonical repository, and returns its link.
func TestApproveSubmitsApproval(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead}
	link, err := New(api.server(t).URL, nil).Approve(context.Background(), token, "org/public", 7, reviewHead)
	if err != nil {
		t.Fatal(err)
	}
	if link != "https://github.com/Org/Public/pull/7#pullrequestreview-9" {
		t.Fatalf("link = %q", link)
	}
	if api.posted["event"] != "APPROVE" || api.posted["commit_id"] != reviewHead {
		t.Fatalf("posted %v; want event APPROVE on the head", api.posted)
	}
	if _, ok := api.posted["body"]; ok || len(api.posted) != 2 {
		t.Fatalf("posted %v; want no body and nothing else", api.posted)
	}
	if last := api.calls[len(api.calls)-1]; last != "POST /repos/Org/Public/pulls/7/reviews" {
		t.Fatalf("last call %q", last)
	}
}

// Approve writes nothing without the scope check, or with no commit to pin; a
// refusal is GitHub's message, a server error is an unknown outcome, and a review
// GitHub did not record as approved is an error.
func TestApproveFailures(t *testing.T) {
	api := &approveAPI{state: "open", author: 2, head: reviewHead, scopes: "repo"}
	c := New(api.server(t).URL, nil)
	if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); !errors.Is(err, ErrTokenScopes) || api.posted != nil {
		t.Fatalf("Approve with widened scopes: err %v, posted %v", err, api.posted)
	}
	api.scopes = ""
	if _, err := c.Approve(context.Background(), token, "org/public", 7, "HEAD"); err == nil || api.posted != nil {
		t.Fatalf("Approve with no commit: err %v, posted %v", err, api.posted)
	}
	api.answer = http.StatusUnprocessableEntity
	var se *StatusError
	if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); !errors.As(err, &se) || se.Status != http.StatusUnprocessableEntity {
		t.Fatalf("Approve refused: err %v", err)
	}
	api.answer = http.StatusBadGateway
	if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Approve with a 502: err %v, want ErrOutcomeUnknown", err)
	}
	api.answer, api.reply = 0, `{"state":"COMMENTED"}`
	if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); err == nil || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Approve with a review GitHub recorded as commented: err %v", err)
	}
	// A 200 that does not say APPROVED is unknown, never approved.
	for _, reply := range []string{`{"html_url":"https://github.com/Org/Public/pull/7#pullrequestreview-9"}`, `{"state":"APPRO`, `[]`} {
		api.reply = reply
		if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("Approve answered %s: err %v, want ErrOutcomeUnknown", reply, err)
		}
	}
}

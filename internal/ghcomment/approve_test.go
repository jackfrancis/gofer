package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// approveAPI serves a public pull request Org/Public#7 by author, and records the
// review POST.
type approveAPI struct {
	state   string
	author  string
	head    string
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
			_ = json.NewEncoder(w).Encode(map[string]any{"state": a.state, "head": map[string]any{"sha": a.head}, "user": map[string]any{"login": a.author}})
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

// Approvable returns the head of an open pull request someone else opened, on which
// the user has no pending review.
func TestApprovableReturnsHead(t *testing.T) {
	api := &approveAPI{state: "open", author: "someone", head: reviewHead, reviews: []map[string]string{{"state": "COMMENTED"}}}
	head, err := New(api.server(t).URL, nil).Approvable(context.Background(), token, "org/public", 7, "me")
	if err != nil || head != reviewHead {
		t.Fatalf("Approvable = %q, %v; want the head", head, err)
	}
}

// Approvable refuses what GitHub would refuse, or what the user could not mean.
func TestApprovableRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		api  approveAPI
		repo string
		want error
	}{
		"own":       {approveAPI{state: "open", author: "ME", head: reviewHead}, "org/public", ErrOwnPullRequest},
		"closed":    {approveAPI{state: "closed", author: "someone", head: reviewHead}, "org/public", ErrNotOpen},
		"pending":   {approveAPI{state: "open", author: "someone", head: reviewHead, reviews: []map[string]string{{"state": "PENDING"}}}, "org/public", ErrPendingExists},
		"scopes":    {approveAPI{state: "open", author: "someone", head: reviewHead, scopes: "public_repo, repo"}, "org/public", ErrTokenScopes},
		"no scopes": {approveAPI{state: "open", author: "someone", head: reviewHead, scopes: "-"}, "org/public", ErrScopesUnknown},
		"issue":     {approveAPI{state: "open", author: "someone", head: reviewHead}, "org/public#issue", ErrInvalidRepo},
	} {
		t.Run(name, func(t *testing.T) {
			api := tc.api
			_, err := New(api.server(t).URL, nil).Approvable(context.Background(), token, tc.repo, 7, "me")
			if !errors.Is(err, tc.want) {
				t.Fatalf("Approvable err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A number with no pull request (an issue) is ErrNotPullRequest, and an unreadable
// head is never approvable.
func TestApprovableNotPullRequest(t *testing.T) {
	api := &approveAPI{state: "open", author: "someone", head: reviewHead}
	c := New(api.server(t).URL, nil)
	if _, err := c.Approvable(context.Background(), token, "org/public", 8, "me"); !errors.Is(err, ErrNotPullRequest) {
		t.Fatalf("Approvable on #8 err = %v, want ErrNotPullRequest", err)
	}
	api.head = "main"
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, "me"); err == nil {
		t.Fatal("Approvable accepted a head that is not a commit SHA")
	}
	if _, err := c.Approvable(context.Background(), token, "org/public", 7, ""); err == nil {
		t.Fatal("Approvable ran with no login to compare the author against")
	}
}

// Approve submits an APPROVE review with no body, pinned to the commit, on the
// canonical repository, and returns its link.
func TestApproveSubmitsApproval(t *testing.T) {
	api := &approveAPI{state: "open", author: "someone", head: reviewHead}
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
	api := &approveAPI{state: "open", author: "someone", head: reviewHead, scopes: "repo"}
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
	if _, err := c.Approve(context.Background(), token, "org/public", 7, reviewHead); err == nil {
		t.Fatal("Approve accepted a review GitHub recorded as commented")
	}
}

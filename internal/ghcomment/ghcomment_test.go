package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const token = "gho_secret_token"

// fakeAPI serves the three calls the client makes, against a small set of repos.
type fakeAPI struct {
	srv        *httptest.Server
	posted     atomic.Int32
	postedTo   atomic.Value // string: the node ID the last comment was addressed to
	postedBody atomic.Value
	assignees  int // how many assignees each public repo has
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{assignees: 3}
	f.postedTo.Store("")
	f.postedBody.Store("")
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-OAuth-Scopes", "public_repo") // as GitHub sends for a classic token
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		switch {
		case r.URL.Path == "/repos/Org/Public" || r.URL.Path == "/repos/org/public":
			_, _ = w.Write([]byte(`{"full_name":"Org/Public","private":false}`))
		case r.URL.Path == "/repos/org/private":
			_, _ = w.Write([]byte(`{"full_name":"org/private","private":true}`))
		case r.URL.Path == "/repos/org/moved":
			w.Header().Set("Location", f.srv.URL+"/repositories/1")
			w.WriteHeader(http.StatusMovedPermanently)
		case r.URL.Path == "/repos/org/locked":
			_, _ = w.Write([]byte(`{"full_name":"org/locked","private":false}`))
		case r.URL.Path == "/repos/org/locked/issues/1" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"id":102,"node_id":"I_locked_1","number":1,"created_at":"2026-01-01T00:00:00Z"}`))
		case strings.Contains(r.URL.Path, "/comments"):
			t.Errorf("a comment was addressed by repository and number: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		case r.URL.Path == "/graphql" && r.Method == http.MethodPost:
			var q struct {
				Query     string            `json:"query"`
				Variables map[string]string `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&q)
			switch q.Variables["id"] {
			case "I_public_7":
				f.posted.Add(1)
				f.postedTo.Store(q.Variables["id"])
				f.postedBody.Store(q.Variables["body"])
				_, _ = w.Write([]byte(`{"data":{"addComment":{"commentEdge":{"node":{"url":"https://github.com/Org/Public/issues/7#issuecomment-1"}}}}}`))
			case "I_locked_1":
				_, _ = w.Write([]byte(`{"data":{"addComment":null},"errors":[{"type":"FORBIDDEN","message":"Unable to create comment because issue is locked."}]}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"addComment":null},"errors":[{"type":"NOT_FOUND","message":"Could not resolve to a node."}]}`))
			}
		case r.URL.Path == "/repos/Org/Public/issues/7" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"id":101,"node_id":"I_public_7","number":7,"created_at":"2026-01-01T00:00:00Z","pull_request":{"url":"x"}}`))
		case r.URL.Path == "/repos/Org/Public/assignees":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			var out []map[string]string
			for i := (page - 1) * per; i < page*per && i < f.assignees; i++ {
				out = append(out, map[string]string{"login": fmt.Sprintf("user%d", i)})
			}
			if out == nil {
				out = []map[string]string{}
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) client() *Client { return New(f.srv.URL, f.srv.Client().Transport) }

func noToken(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), token) {
		t.Errorf("error carries the token: %v", err)
	}
}

// A comment goes to the item the check confirmed, addressed by its node ID (GraphQL
// addComment), with the body as given, and the answer is the new comment's link.
func TestCommentPostsToCanonicalRepo(t *testing.T) {
	f := newFakeAPI(t)
	link, err := f.client().Comment(context.Background(), token, "org/public", 7, Expect{IssueID: 101}, "/assign @someone")
	if err != nil {
		t.Fatal(err)
	}
	if link != "https://github.com/Org/Public/issues/7#issuecomment-1" {
		t.Errorf("link = %q", link)
	}
	if got := f.postedTo.Load(); got != "I_public_7" {
		t.Errorf("posted to %q", got)
	}
	if got := f.postedBody.Load(); got != "/assign @someone" {
		t.Errorf("posted body %q", got)
	}
}

// Nothing is posted to a repository that is private, missing, redirected or misnamed.
func TestCommentRefusesAnythingButPublic(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client()
	for repo, want := range map[string]error{
		"org/private": ErrNotPublic,
		"org/missing": ErrNotPublic,
		"org/../x":    ErrInvalidRepo,
		"org":         ErrInvalidRepo,
	} {
		_, err := c.Comment(context.Background(), token, repo, 1, Expect{}, "hi")
		if !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", repo, err, want)
		}
		noToken(t, err)
	}
	_, err := c.Comment(context.Background(), token, "org/moved", 1, Expect{}, "hi")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusMovedPermanently {
		t.Errorf("redirect: err = %v, want a 301 StatusError (not followed)", err)
	}
	if strings.Contains(fmt.Sprint(err), "/repositories/1") {
		t.Errorf("the redirect's Location reached the error: %v", err)
	}
	if f.posted.Load() != 0 {
		t.Errorf("posted %d comments", f.posted.Load())
	}
}

// GitHub's 401 is ErrUnauthorized; a refusal keeps GitHub's message.
func TestCommentErrors(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client()
	_, err := c.Comment(context.Background(), "gho_dead", "org/public", 7, Expect{}, "hi")
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("dead token: %v", err)
	}
	_, err = c.Comment(context.Background(), token, "org/locked", 1, Expect{IssueID: 102}, "hi")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusForbidden || !strings.Contains(se.Message, "locked") {
		t.Errorf("locked: %v", err)
	}
	noToken(t, err)
	if _, err := c.Comment(context.Background(), token, "org/public", 7, Expect{}, ""); err == nil {
		t.Error("posted an empty comment")
	}
	if _, err := c.Comment(context.Background(), token, "org/public", 0, Expect{}, "hi"); err == nil {
		t.Error("posted without an issue number")
	}
}

// Assignees are paged until a short page, and cut (complete=false) at the bound.
func TestAssignees(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client()
	logins, complete, err := c.Assignees(context.Background(), token, "org/public")
	if err != nil || !complete || len(logins) != 3 {
		t.Fatalf("assignees = %v, %v, %v", logins, complete, err)
	}
	f.assignees = 150
	logins, complete, err = c.Assignees(context.Background(), token, "org/public")
	if err != nil || !complete || len(logins) != 150 {
		t.Fatalf("two pages: %d, %v, %v", len(logins), complete, err)
	}
	f.assignees = 100*MaxAssigneePages + 1
	logins, complete, err = c.Assignees(context.Background(), token, "org/public")
	if err != nil || complete || len(logins) != 100*MaxAssigneePages {
		t.Fatalf("over the bound: %d, %v, %v", len(logins), complete, err)
	}
	if _, _, err := c.Assignees(context.Background(), token, "org/private"); !errors.Is(err, ErrNotPublic) {
		t.Errorf("private repo assignees: %v", err)
	}
}

// postServer answers the public check and the item check (issue 1, id 1), then
// answers the comment POST (GraphQL) with respond.
func postServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-OAuth-Scopes", "public_repo")
		if r.Method == http.MethodGet {
			if strings.HasSuffix(r.URL.Path, "/issues/1") {
				_, _ = w.Write([]byte(`{"id":1,"node_id":"I_1","number":1}`))
				return
			}
			_, _ = w.Write([]byte(`{"full_name":"o/r","private":false}`))
			return
		}
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, srv.Client().Transport)
}

// Review P2: rate limits are told apart from permission denials.
func TestRateLimits(t *testing.T) {
	cases := map[string]struct {
		status  int
		headers map[string]string
		body    string
		limited bool
		after   time.Duration
	}{
		"429 with Retry-After":    {429, map[string]string{"Retry-After": "120"}, `{}`, true, 2 * time.Minute},
		"secondary limit":         {403, nil, `{"message":"You have exceeded a secondary rate limit."}`, true, 0},
		"primary limit exhausted": {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)}, `{"message":"API rate limit exceeded"}`, true, time.Hour},
		"plain permission denial": {403, nil, `{"message":"Must have push access"}`, false, 0},
	}
	for name, tc := range cases {
		c := postServer(t, func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range tc.headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		})
		_, err := c.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi")
		var rl *RateLimitError
		if errors.As(err, &rl) != tc.limited {
			t.Errorf("%s: err = %v, rate limited = %v", name, err, tc.limited)
			continue
		}
		if tc.limited && (rl.RetryAfter < tc.after-time.Minute || rl.RetryAfter > tc.after+time.Minute) {
			t.Errorf("%s: retry after %s, want about %s", name, rl.RetryAfter, tc.after)
		}
	}
}

// Review P2: a gateway error or a connection lost after the request was sent is an
// unknown outcome, and so is a GraphQL 200 whose body is lost: GraphQL answers a
// refusal with a 200 too, so only a body naming the comment says it was posted.
func TestPostOutcomes(t *testing.T) {
	lostBody := postServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":`)) // then the connection closes short
	})
	if _, err := lostBody.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi"); !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("200 with a lost body: %v, want ErrOutcomeUnknown", err)
	}

	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway} {
		gateway := postServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if _, err := gateway.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi"); !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%d on a POST: %v, want ErrOutcomeUnknown", status, err)
		}
	}

	dropped := postServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // the request arrived; the answer never does
		}
	})
	if _, err := dropped.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi"); !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("connection dropped after the POST: %v, want ErrOutcomeUnknown", err)
	}

	// Nothing sent: a definite failure, not unknown.
	never := New("http://127.0.0.1:1", nil)
	if _, err := never.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi"); err == nil || errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("unreachable host: %v, want a definite failure", err)
	}
}

// An organization's OAuth App access restriction is recognized, with the organization
// it names, so the user can be told what to do instead of a cut-off message.
func TestAppRestricted(t *testing.T) {
	const msg = "Although you appear to have the correct authorization credentials, the `kubernetes` organization has enabled OAuth App access restrictions, meaning that data access to third-parties is limited. For more information on these restrictions, including how to enable this app, visit https://docs.github.com/articles/restricting-access-to-your-organization-s-data/"
	srv := postServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		b, _ := json.Marshal(map[string]string{"message": msg})
		_, _ = w.Write(b)
	})
	_, err := srv.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi")
	var ar *AppRestrictedError
	if !errors.As(err, &ar) || ar.Org != "kubernetes" {
		t.Fatalf("err = %v, want AppRestrictedError for kubernetes", err)
	}
	// GraphQL can report the restriction inside a 200 instead of a 403.
	gql := postServer(t, func(w http.ResponseWriter, _ *http.Request) {
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"addComment": nil}, "errors": []map[string]string{{"type": "FORBIDDEN", "message": msg}}})
		_, _ = w.Write(b)
	})
	if _, err := gql.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi"); !errors.As(err, &ar) || ar.Org != "kubernetes" {
		t.Fatalf("GraphQL refusal: err = %v, want AppRestrictedError for kubernetes", err)
	}
	if e := appRestricted(http.StatusForbidden, "Resource not accessible by personal access token"); e != nil {
		t.Errorf("an unrelated 403 was read as an app restriction: %v", e)
	}
	if e := appRestricted(http.StatusForbidden, "the org has enabled OAuth App access restrictions"); e == nil || e.Org != "" {
		t.Errorf("no organization named: %+v", e)
	}
}

// Every write first checks the token's scopes as GitHub reports them on the request
// before it: a token widened beyond public_repo after it was connected writes
// nothing. A read (assignees, with the read credential) does not check, and a token
// GitHub reports no scopes for is not refused here.
func TestWritesRefuseWidenedScopes(t *testing.T) {
	scopeServer := func(t *testing.T, scopes *string, posted *atomic.Int32) *Client {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if scopes != nil {
				w.Header().Set("X-OAuth-Scopes", *scopes)
			}
			switch {
			case r.Method == http.MethodPost:
				posted.Add(1)
				_, _ = w.Write([]byte(`{"data":{"addComment":{"commentEdge":{"node":{"url":"https://github.com/o/r/issues/1#c"}}}}}`))
			case strings.HasSuffix(r.URL.Path, "/issues/1"):
				_, _ = w.Write([]byte(`{"id":1,"node_id":"I_1","number":1}`))
			case strings.HasSuffix(r.URL.Path, "/assignees"):
				_, _ = w.Write([]byte(`[{"login":"a"}]`))
			default:
				_, _ = w.Write([]byte(`{"full_name":"o/r","private":false}`))
			}
		}))
		t.Cleanup(srv.Close)
		return New(srv.URL, srv.Client().Transport)
	}
	str := func(s string) *string { return &s }
	for name, tc := range map[string]struct {
		scopes *string
		ok     bool
	}{
		"exactly public_repo": {str("public_repo"), true},
		"widened":             {str("public_repo, repo"), false},
		"other scope":         {str("repo"), false},
		"no header":           {nil, false},
	} {
		var posted atomic.Int32
		c := scopeServer(t, tc.scopes, &posted)
		_, err := c.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi")
		// No header is unknown, never a yes: refused as ErrScopesUnknown, which says
		// nothing against the credential.
		want := ErrTokenScopes
		if tc.scopes == nil {
			want = ErrScopesUnknown
		}
		if tc.ok != (err == nil) || (!tc.ok && (!errors.Is(err, want) || posted.Load() != 0)) {
			t.Errorf("%s: err = %v, posted %d", name, err, posted.Load())
		}
		rv := Review{Commit: "0123456789abcdef0123456789abcdef01234567", BaseRef: "main", Body: "x"}
		if _, err := c.PendingReview(context.Background(), token, "o/r", 1, rv); !tc.ok && !errors.Is(err, want) {
			t.Errorf("%s: review err = %v", name, err)
		}
		if _, _, err := c.Assignees(context.Background(), token, "o/r"); err != nil {
			t.Errorf("%s: a read checked write scopes: %v", name, err)
		}
	}
}

// A comment goes only to the item the user chose: the issue at the repository and
// number is read first, and another one there (a reused path) gets nothing written.
// GitHub's issue ID decides when known, else the creation time and type.
func TestCommentChecksTheItem(t *testing.T) {
	pr, issue := true, false
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		want Expect
		ok   bool
	}{
		{"same issue id", Expect{IssueID: 101}, true},
		{"another issue id", Expect{IssueID: 202}, false},
		{"same creation and type", Expect{CreatedAt: jan, PullRequest: &pr}, true},
		{"another creation time", Expect{CreatedAt: jan.AddDate(0, 1, 0), PullRequest: &pr}, false},
		{"another type", Expect{CreatedAt: jan, PullRequest: &issue}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t)
			_, err := f.client().Comment(context.Background(), token, "org/public", 7, tc.want, "hi")
			if posted := f.posted.Load() == 1; posted != tc.ok || (tc.ok && err != nil) || (!tc.ok && !errors.Is(err, ErrItemChanged)) {
				t.Fatalf("posted=%v err=%v; want posted=%v", posted, err, tc.ok)
			}
		})
	}
}

// The type alone identifies nothing: a row stored before identities were recorded
// names only "pull_request", and any PR at that number would match it. Nothing is
// read or written for it. (Reproduced in the PR #70 review.)
func TestCommentRefusesAnUnidentifiedItem(t *testing.T) {
	f := newFakeAPI(t)
	pr := true
	for _, want := range []Expect{{PullRequest: &pr}, {}} {
		if _, err := f.client().Comment(context.Background(), token, "org/public", 7, want, "hi"); !errors.Is(err, ErrItemUnknown) {
			t.Errorf("%+v: err = %v, want ErrItemUnknown", want, err)
		}
	}
	if f.posted.Load() != 0 {
		t.Fatal("posted to an item gofer could not identify")
	}
}

// A GraphQL refusal arrives as a 200 with errors: a rate limit is a RateLimitError,
// a permission refusal a 403, and anything else keeps GitHub's message. None is
// posted.
func TestCommentGraphQLRefusals(t *testing.T) {
	for _, tc := range []struct {
		typ    string
		check  func(error) bool
		status int
	}{
		{"RATE_LIMITED", func(err error) bool { var rl *RateLimitError; return errors.As(err, &rl) }, 0},
		{"FORBIDDEN", nil, http.StatusForbidden},
		{"UNPROCESSABLE", nil, http.StatusUnprocessableEntity},
	} {
		c := postServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"addComment":null},"errors":[{"type":"` + tc.typ + `","message":"refused: ` + tc.typ + `"}]}`))
		})
		_, err := c.Comment(context.Background(), token, "o/r", 1, Expect{IssueID: 1}, "hi")
		var se *StatusError
		switch {
		case tc.check != nil && !tc.check(err):
			t.Errorf("%s: err = %v", tc.typ, err)
		case tc.check == nil && (!errors.As(err, &se) || se.Status != tc.status || !strings.Contains(se.Message, tc.typ)):
			t.Errorf("%s: err = %v, want status %d with GitHub's message", tc.typ, err, tc.status)
		}
	}
}

// graphQLOutcome decides a 200's outcome from its body: posted only when the created
// comment is named, not posted only on a definite refusal, a rate limit (with the
// wait the headers ask for) whatever its error type, and unknown otherwise, so a
// mutation that may have committed is never offered for a retry that could post it
// twice. (Reproduced in the PR #70 review.)
func TestGraphQLOutcome(t *testing.T) {
	wait := make(http.Header)
	wait.Set("Retry-After", "75")
	for _, tc := range []struct {
		name, body string
		hdr        http.Header
		check      func(link string, err error) bool
	}{
		{"posted", `{"data":{"addComment":{"commentEdge":{"node":{"url":"https://github.com/o/r/issues/1#c"}}}}}`, nil,
			func(link string, err error) bool { return err == nil && link == "https://github.com/o/r/issues/1#c" }},
		{"internal error", `{"data":{"addComment":null},"errors":[{"type":"INTERNAL","path":["addComment"],"message":"Something went wrong"}]}`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		{"partial, no comment", `{"data":{"addComment":{"commentEdge":null}},"errors":[{"type":"INTERNAL","path":["addComment","commentEdge"],"message":"Failed to resolve"}]}`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		{"no errors, no comment", `{"data":{"addComment":null}}`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		{"unknown type during execution", `{"data":{"addComment":null},"errors":[{"type":"SERVICE_UNAVAILABLE","path":["addComment"],"message":"try later"}]}`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		{"secondary limit as FORBIDDEN", `{"data":{"addComment":null},"errors":[{"type":"FORBIDDEN","message":"You have exceeded a secondary rate limit."}]}`, wait,
			func(_ string, err error) bool {
				var rl *RateLimitError
				return errors.As(err, &rl) && rl.RetryAfter == 75*time.Second
			}},
		{"RATE_LIMITED", `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`, wait,
			func(_ string, err error) bool {
				var rl *RateLimitError
				return errors.As(err, &rl) && rl.RetryAfter == 75*time.Second
			}},
		{"refused before execution", `{"errors":[{"message":"Parse error on \"}\""}]}`, nil,
			func(_ string, err error) bool {
				var se *StatusError
				return errors.As(err, &se) && !errors.Is(err, ErrOutcomeUnknown)
			}},
		{"not found", `{"data":{"addComment":null},"errors":[{"type":"NOT_FOUND","path":["addComment"],"message":"Could not resolve to a node"}]}`, nil,
			func(_ string, err error) bool {
				var se *StatusError
				return errors.As(err, &se) && se.Status == http.StatusNotFound
			}},
		{"unreadable", `{"data":`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		// Data present, even null, means execution began: an untyped error there does
		// not show the mutation never ran. (Reproduced in the PR #70 review.)
		{"untyped error, data null", `{"data":null,"errors":[{"message":"Something went wrong while executing your query."}]}`, nil,
			func(_ string, err error) bool { return errors.Is(err, ErrOutcomeUnknown) }},
		// A rate limit while reading back a comment the mutation returned: unknown, and
		// still a rate limit, so the batch stops and waits. (Reproduced in the PR #70
		// review.)
		{"rate limit after the mutation returned", `{"data":{"addComment":{"commentEdge":null}},"errors":[{"type":"RATE_LIMITED","path":["addComment","commentEdge"],"message":"Rate limit exceeded"}]}`, wait,
			func(_ string, err error) bool {
				var rl *RateLimitError
				return errors.Is(err, ErrOutcomeUnknown) && errors.As(err, &rl) && rl.RetryAfter == 75*time.Second
			}},
	} {
		link, err := graphQLOutcome([]byte(tc.body), tc.hdr, time.Now(), "addComment", createdComment)
		if !tc.check(link, err) {
			t.Errorf("%s: link %q, err %v", tc.name, link, err)
		}
	}
}

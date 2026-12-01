package comment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/ghcomment"
)

// A deterministic transport that never opens a socket. A mock GraphQL success
// receipt is prearranged for the selected subject; every review write is blocked.
type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func stubResponse(r *http.Request, body string) *http.Response {
	h := make(http.Header)
	h.Set("X-OAuth-Scopes", "public_repo")
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}
func identityTarget(repo string, issue int64) Target {
	return Target{ID: "github:" + repo + "#1", Key: fmt.Sprintf("gh-%d", issue), Repo: repo, Number: 1, PullRequest: true, Head: testHead, Base: "main"}
}

func TestPostAndApproveApprovesTheCommentedPullRequest(t *testing.T) {
	// The two PRs share a Git revision, as two public forks can, but have different immutable IDs.
	live := int64(101)
	checkedComment := ""
	var approvalFor int64
	transport := stubTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r":
			return stubResponse(r, `{"full_name":"o/r","private":false}`), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			return stubResponse(r, `[]`), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1":
			return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","number":1,"state":"open","head":{"sha":%q},"base":{"ref":"main"},"user":{"id":7}}`, 1000+live, live, testHead)), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/1":
			return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","number":1,"pull_request":{}}`, live, live)), nil
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				return nil, err
			}
			if !strings.Contains(q.Query, "addComment") {
				return nil, errors.New("no review writes in this transport")
			}
			checkedComment = q.Variables["id"]
			live = 202
			return stubResponse(r, `{"data":{"addComment":{"commentEdge":{"node":{"url":"https://github.com/o/r/pull/1#issuecomment-1"}}}}}`), nil
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			approvalFor = live
			return nil, errors.New("review write blocked by local test transport")
		default:
			return nil, fmt.Errorf("no fixture for %s %s", r.Method, r.URL.Path)
		}
	})
	svc := New(&fakeCreds{}, ghcomment.New("https://fixture.invalid", transport))
	svc.spacing = 0
	_, err := svc.PostAndApprove(context.Background(), "owner", 42, []Target{identityTarget("o/r", 101)}, "LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if checkedComment != "PR101" {
		t.Fatalf("precondition: comment was addressed to %q", checkedComment)
	}
	if approvalFor != 0 && approvalFor != 101 {
		t.Fatalf("comment was addressed to %s but the approval request targeted PR%d (same head/base); transport blocked it", checkedComment, approvalFor)
	}
}

func TestPostAndApprovePreflightChecksEveryIdentity(t *testing.T) {
	// Both preflighted PR revisions exist, but the second row has already been replaced. No writes may start in an all-target preflight failure.
	var writes []string
	transport := stubTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" {
			writes = append(writes, r.URL.Path)
			return nil, errors.New("all writes blocked by local test transport")
		}
		for i, repo := range []string{"o/one", "o/two"} {
			live := []int64{101, 303}[i]
			base := "/repos/" + repo
			switch r.URL.Path {
			case base:
				return stubResponse(r, fmt.Sprintf(`{"full_name":%q,"private":false}`, repo)), nil
			case base + "/pulls/1/reviews":
				return stubResponse(r, `[]`), nil
			case base + "/pulls/1":
				return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","state":"open","head":{"sha":%q},"base":{"ref":"main"},"user":{"id":7}}`, 1000+live, live, testHead)), nil
			case base + "/issues/1":
				return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","number":1,"pull_request":{}}`, live, live)), nil
			}
		}
		return nil, fmt.Errorf("no fixture for %s %s", r.Method, r.URL.Path)
	})
	svc := New(&fakeCreds{}, ghcomment.New("https://fixture.invalid", transport))
	svc.spacing = 0
	_, err := svc.PostAndApprove(context.Background(), "owner", 42, []Target{identityTarget("o/one", 101), identityTarget("o/two", 202)}, "LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) > 0 {
		t.Fatalf("preflight let batch start despite second PR id 303 != selected 202: attempted %v (blocked)", writes)
	}
}

// Canned responses and the existing fake service only. No transport in this test opens a socket.
func TestPostAndApproveUnknownRateLimitedApprovalStopsTheBatch(t *testing.T) {
	ctx := context.Background()
	rt := stubTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/a/one":
			return stubResponse(r, `{"full_name":"a/one","private":false}`), nil
		case r.Method == "POST" && r.URL.Path == "/graphql":
			resp := stubResponse(r, `{"data":{"addPullRequestReview":{"pullRequestReview":null}},"errors":[{"type":"RATE_LIMITED","path":["addPullRequestReview","pullRequestReview"],"message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", "75")
			return resp, nil
		default:
			return nil, fmt.Errorf("no fixture for %s %s", r.Method, r.URL.Path)
		}
	})
	_, approvalErr := ghcomment.New("https://fixture.invalid", rt).Approve(ctx, "test", "a/one", "node-a", testHead)
	var rl *ghcomment.RateLimitError
	if !errors.Is(approvalErr, ghcomment.ErrOutcomeUnknown) || !errors.As(approvalErr, &rl) || rl.RetryAfter != 75*time.Second {
		t.Fatalf("receipt fixture did not produce both unknown and rate-limited: %v", approvalErr)
	}
	gh := &approveGH{approveFail: map[string]error{"a/one": approvalErr}}
	s := newTestService(&fakeCreds{}, gh)
	out, err := s.PostAndApprove(ctx, "u", me, approveTargets("a/one", "b/two"), "LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if !out[0].ApproveUnknown {
		t.Fatal("first receipt lost its unknown status")
	}
	if out[1].Posted || out[1].Approved || !strings.HasPrefix(out[1].Error, "Not attempted:") {
		t.Fatalf("after the first approval returned unknown + Retry-After: 75, second target posted=%v approved=%v error=%q; operations=%v", out[1].Posted, out[1].Approved, out[1].Error, gh.ops)
	}
}

// The first preflight and the comment agree on a node. A later eligible PR has
// another node but matches the legacy selection tuple. The in-memory transport
// gives the simulated comment a receipt and blocks all review write attempts.
func TestPostAndApproveHoldsALegacyRowToItsVerifiedNode(t *testing.T) {
	const created = "2025-01-01T10:00:00Z"
	live := 101
	commentNode := ""
	reviewNode := ""
	rt := stubTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r":
			return stubResponse(r, `{"full_name":"o/r","private":false}`), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			return stubResponse(r, `[]`), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/1":
			return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","number":1,"created_at":%q,"pull_request":{}}`, live, live, created)), nil
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1":
			return stubResponse(r, fmt.Sprintf(`{"id":%d,"node_id":"PR%d","number":1,"state":"open","head":{"sha":%q},"base":{"ref":"main"},"user":{"id":7}}`, 1000+live, live, testHead)), nil
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				return nil, err
			}
			if strings.Contains(q.Query, "addComment") {
				commentNode = q.Variables["id"]
				live = 202
				return stubResponse(r, `{"data":{"addComment":{"commentEdge":{"node":{"url":"https://github.com/o/r/pull/1#issuecomment-1"}}}}}`), nil
			}
			if strings.Contains(q.Query, "addPullRequestReview") {
				reviewNode = q.Variables["id"]
				return nil, errors.New("review not executed by local test transport")
			}
			fallthrough
		default:
			return nil, fmt.Errorf("no fixture for %s %s", r.Method, r.URL.Path)
		}
	})
	svc := newTestService(&fakeCreds{}, ghcomment.New("https://fixture.invalid", rt))
	target := Target{ID: "github:o/r#1", Key: "pull_request-" + created, Repo: "o/r", Number: 1, PullRequest: true, Head: testHead, Base: "main"}
	_, err := svc.PostAndApprove(context.Background(), "u", me, []Target{target}, "LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if commentNode != "PR101" {
		t.Fatalf("precondition: comment node=%q", commentNode)
	}
	if reviewNode != "" && reviewNode != commentNode {
		t.Fatalf("legacy row originally verified and commented on %s; approval addressed to %s", commentNode, reviewNode)
	}
}

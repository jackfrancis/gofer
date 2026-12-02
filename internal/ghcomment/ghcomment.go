// Package ghcomment is the web tier's only GitHub client (ADR 0009, ADR 0010, ADR
// 0012, Add Work). It does exactly seven things, each on a public repository only:
//
//   - check a repository is public (GET /repos/{repo}), using the canonical name
//     GitHub answers with for the call that follows;
//   - post a comment on an issue or pull request (POST /repos/{repo}/issues/{n}/comments);
//   - list a repository's assignable users (GET /repos/{repo}/assignees), for the
//     bulk comment box's @-mention suggestions;
//   - read one issue or pull request (GET /repos/{repo}/issues/{n}, issue.go), with
//     the user's read credential, for Add Work to confirm it before storing it;
//   - create a PENDING review on a pull request from the owner's confirmed draft
//     (review.go): read the pull request and its reviews, then POST the review with
//     no event, so GitHub keeps it a draft until the user submits it;
//   - submit that pending review on the owner's click on its receipt (SubmitReview):
//     read it still pending with the confirmed body, then POST its event with that
//     body again;
//   - approve a pull request after the user's comment on it posted, when they chose
//     the bulk comment's Approve PR (approve.go): read the user's reviews and the
//     pull request, then POST an APPROVE review with no body, pinned to the head
//     the user saw. These two are the only reviews gofer submits.
//
// It follows no redirect at all (it calls the transport directly, so no Location
// reaches an error) and never puts a token in an error or a log.
package ghcomment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Bounds.
const (
	// MaxBodyBytes is the most a posted comment may hold; GitHub's own limit is
	// 65536 characters.
	MaxBodyBytes = 65536
	// MaxAssigneePages bounds how many pages (of 100) of assignees are read per
	// repository: a very large organisation's list is cut, and the result says so.
	MaxAssigneePages = 5
	maxResponseBytes = 1 << 20
	requestTimeout   = 15 * time.Second
)

// Errors a caller distinguishes.
var (
	// ErrUnauthorized is GitHub's 401: the token is dead or revoked.
	ErrUnauthorized = errors.New("github rejected the credential")
	// ErrNotPublic means the repository is private, or GitHub would not show it.
	ErrNotPublic = errors.New("repository is not public")
	// ErrInvalidRepo means the name is not a plain owner/name.
	ErrInvalidRepo = errors.New("not a repository name")
	// ErrOutcomeUnknown means a POST was sent but gofer cannot tell whether GitHub
	// acted on it: the answer was lost (timeout, dropped connection) or was a server
	// error (5xx), which GitHub or a gateway can give after the write happened. A
	// retry could post a duplicate.
	ErrOutcomeUnknown = errors.New("github may or may not have acted on the request")
)

// RateLimitError is GitHub refusing because of a primary or secondary rate limit
// (429, or 403 with rate-limit signals). RetryAfter is how long GitHub asked gofer to
// wait, when it said (Retry-After, or X-RateLimit-Reset with none remaining).
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("github: rate limited; retry after %s", e.RetryAfter.Round(time.Second))
	}
	return "github: rate limited"
}

// AppRestrictedError is GitHub refusing because the organization that owns the
// repository restricts OAuth apps it has not approved ("OAuth App access
// restrictions"), and has not approved gofer's commenting app. Org is the
// organization GitHub named, when it did. A personal access token is not subject to
// this restriction (ADR 0011).
type AppRestrictedError struct {
	Org string
}

func (e *AppRestrictedError) Error() string {
	if e.Org != "" {
		return "github: the " + e.Org + " organization restricts OAuth app access"
	}
	return "github: the organization restricts OAuth app access"
}

// appRestricted recognizes GitHub's OAuth App access restriction refusal (a 403) and
// the organization it names in backticks.
func appRestricted(status int, message string) *AppRestrictedError {
	if status != http.StatusForbidden || !strings.Contains(message, "OAuth App access restrictions") {
		return nil
	}
	e := &AppRestrictedError{}
	if i := strings.Index(message, "`"); i >= 0 {
		if j := strings.Index(message[i+1:], "`"); j > 0 && j <= 100 {
			e.Org = message[i+1 : i+1+j]
		}
	}
	return e
}

// StatusError is any other non-success answer, with GitHub's message when it gave
// one (never a token, never a URL).
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("github: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("github: status %d", e.Status)
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// ValidRepo reports whether repo is a plain owner/name.
func ValidRepo(repo string) bool {
	if !repoName.MatchString(repo) {
		return false
	}
	owner, name, _ := strings.Cut(repo, "/")
	return owner != "." && owner != ".." && name != "." && name != ".."
}

// Client calls GitHub's REST API.
type Client struct {
	base      string
	transport http.RoundTripper
}

// New returns a client for base (e.g. https://api.github.com). A nil transport uses
// http.DefaultTransport.
func New(base string, transport http.RoundTripper) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &Client{base: strings.TrimRight(base, "/"), transport: transport}
}

// PublicRepo checks that repo is public and returns its canonical owner/name.
func (c *Client) PublicRepo(ctx context.Context, token, repo string) (string, error) {
	return c.publicRepo(ctx, token, repo, false)
}

// ErrTokenScopes means the write credential now carries scopes other than exactly
// public_repo, as GitHub reported them on the request before a write. GitHub lets a
// classic personal access token's scopes be edited after gofer checked it (ADR
// 0011), so the scope gofer saw at connection is not a lasting limit: every write
// checks it again, and nothing is written with a token that has more.
var ErrTokenScopes = errors.New("the commenting token's scopes are no longer exactly public_repo")

// ErrScopesUnknown means GitHub's answer to the request before a write carried no
// X-OAuth-Scopes, so gofer could not confirm the credential is still limited to
// public_repo. Nothing is written; it says nothing about the credential itself, which
// is kept.
var ErrScopesUnknown = errors.New("github did not report the commenting credential's scopes")

// writeRepo is PublicRepo for the request that precedes a write: it also checks the
// token's scopes as GitHub reports them (X-OAuth-Scopes, which GitHub sends for the
// classic OAuth and personal access tokens gofer writes with). It refuses when they
// are not exactly public_repo (ErrTokenScopes), and when the header is missing
// (ErrScopesUnknown): an answer that does not say is never taken as a yes.
func (c *Client) writeRepo(ctx context.Context, token, repo string) (string, error) {
	return c.publicRepo(ctx, token, repo, true)
}

func (c *Client) publicRepo(ctx context.Context, token, repo string, write bool) (string, error) {
	if !ValidRepo(repo) {
		return "", ErrInvalidRepo
	}
	body, hdr, err := c.doHeader(ctx, token, http.MethodGet, "/repos/"+repo, nil, http.StatusOK, maxResponseBytes)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone) {
			return "", ErrNotPublic
		}
		return "", err
	}
	var meta struct {
		FullName string `json:"full_name"`
		Private  *bool  `json:"private"`
	}
	if err := json.Unmarshal(body, &meta); err != nil || meta.Private == nil || !ValidRepo(meta.FullName) {
		return "", errors.New("github: could not confirm the repository is public")
	}
	if *meta.Private {
		return "", ErrNotPublic
	}
	if write {
		v, ok := hdr[http.CanonicalHeaderKey("X-OAuth-Scopes")]
		switch {
		case !ok:
			return "", ErrScopesUnknown
		case !onlyPublicRepo(strings.Join(v, ",")):
			return "", ErrTokenScopes
		}
	}
	return meta.FullName, nil
}

// onlyPublicRepo reports whether a scopes header lists exactly public_repo.
func onlyPublicRepo(header string) bool {
	var scopes []string
	for _, s := range strings.Split(header, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	return len(scopes) == 1 && scopes[0] == "public_repo"
}

// ErrItemChanged reports that the issue or pull request at a write's repository and
// number is no longer the one the user chose (Expect): the path was reused. Nothing
// was written.
var ErrItemChanged = errors.New("github serves another item at that repository and number")

// ErrItemUnknown reports a write whose item gofer cannot identify (Expect carries no
// issue ID or creation time): a row from before identities were recorded. Nothing was
// written; a refresh records the identity, and the user selects the item again.
var ErrItemUnknown = errors.New("gofer cannot confirm which item the write is for")

// Expect names the GitHub item a write is for, so a reused repository path and number
// never redirect it to another: GitHub's immutable issue ID when known, else the
// item's creation time, and whether it is a pull request when known. The type alone
// identifies nothing: an Expect with neither an issue ID nor a creation time is
// refused (ErrItemUnknown). NodeID, when set, is the node an earlier check of this
// write's batch verified (Approvable), which the item must still have: a creation
// time can be shared by a replacement, a node ID never.
type Expect struct {
	IssueID     int64
	CreatedAt   time.Time
	PullRequest *bool
	NodeID      string
}

// checkItem reads issue number in the public repository canon and returns its node
// ID, the address of the write that follows (addComment), unless it is not the item
// want names (ErrItemChanged) or want names none (ErrItemUnknown). A read that fails
// is returned as is: nothing is written on an unconfirmed item.
func (c *Client) checkItem(ctx context.Context, token, canon string, number int, want Expect) (string, error) {
	if want.IssueID == 0 && want.CreatedAt.IsZero() {
		return "", ErrItemUnknown
	}
	raw, err := c.do(ctx, token, http.MethodGet, "/repos/"+canon+"/issues/"+strconv.Itoa(number), nil, http.StatusOK)
	if err != nil {
		return "", err
	}
	var got struct {
		ID          int64           `json:"id"`
		NodeID      string          `json:"node_id"`
		CreatedAt   time.Time       `json:"created_at"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return "", fmt.Errorf("github: decode issue: %w", err)
	}
	isPR := len(got.PullRequest) > 0 && string(got.PullRequest) != "null"
	switch {
	case want.IssueID != 0 && got.ID != want.IssueID,
		want.IssueID == 0 && !got.CreatedAt.Equal(want.CreatedAt),
		want.PullRequest != nil && *want.PullRequest != isPR,
		want.NodeID != "" && got.NodeID != want.NodeID:
		return "", ErrItemChanged
	case got.NodeID == "":
		return "", errors.New("github: the item has no node id to address the comment to")
	}
	return got.NodeID, nil
}

// Comment posts body as a new comment on issue or pull request number in repo, after
// checking repo is public and that the item there is the one want names (checkItem),
// and returns the new comment's web URL. The comment is addressed to the item that
// passed the check, by its node ID (addComment), never by the repository and number
// again, which a reuse in between could point at another item.
func (c *Client) Comment(ctx context.Context, token, repo string, number int, want Expect, body string) (string, error) {
	if number <= 0 {
		return "", errors.New("github: no issue number")
	}
	if body == "" || len(body) > MaxBodyBytes {
		return "", fmt.Errorf("github: a comment must be 1 to %d bytes", MaxBodyBytes)
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return "", err
	}
	node, err := c.checkItem(ctx, token, canon, number, want)
	if err != nil {
		return "", err
	}
	return c.addComment(ctx, token, node, body)
}

// addCommentMutation adds a comment to the issue or pull request with node ID $id.
const addCommentMutation = `mutation($id: ID!, $body: String!) { addComment(input: {subjectId: $id, body: $body}) { commentEdge { node { url } } } }`

// addComment posts body as a comment on the issue or pull request with node ID node,
// through GitHub's GraphQL API, and returns its web URL. GraphQL answers with a 200
// whatever happened, so the outcome is read from the body (graphQLOutcome): posted
// only when the answer names the created comment, not posted only on a definite
// refusal, and otherwise unknown (ErrOutcomeUnknown), as is a 200 whose body was lost
// or cannot be read. A retry after an unknown outcome could post a duplicate.
func (c *Client) addComment(ctx context.Context, token, node, body string) (string, error) {
	payload, err := json.Marshal(map[string]any{"query": addCommentMutation, "variables": map[string]string{"id": node, "body": body}})
	if err != nil {
		return "", err
	}
	resp, hdr, err := c.doHeader(ctx, token, http.MethodPost, "/graphql", payload, http.StatusOK, maxResponseBytes)
	if errors.Is(err, errBodyLost) {
		return "", ErrOutcomeUnknown
	}
	if err != nil {
		return "", err
	}
	return graphQLOutcome(resp, hdr, time.Now(), "addComment", createdComment)
}

// createdComment reads an addComment payload: done when it names the created
// comment, unknown otherwise.
func createdComment(payload json.RawMessage) (link string, done bool, err error) {
	var p struct {
		CommentEdge *struct {
			Node *struct {
				URL string `json:"url"`
			} `json:"node"`
		} `json:"commentEdge"`
	}
	if json.Unmarshal(payload, &p) != nil || p.CommentEdge == nil || p.CommentEdge.Node == nil {
		return "", false, nil
	}
	return p.CommentEdge.Node.URL, true, nil
}

// graphQLError is one entry of a GraphQL answer's errors list. Whether the mutation
// ran is told by the answer's data entry, not by Path (graphQLOutcome).
type graphQLError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Path    []any  `json:"path"`
}

// graphQLOutcome reads the answer to a mutation whose payload is the data entry
// field, which created reads (createdComment, approvedReview):
//   - the payload names what was written (created says done): written, with its link
//     when it is an https URL; created's error, for a write in an unwanted state;
//   - a payload that does not: unknown (ErrOutcomeUnknown), since the mutation
//     returned and the write may exist; joined with a RateLimitError when a rate
//     limit (below) is why the rest could not be read, so the batch still stops and
//     waits;
//   - a rate limit (type RATE_LIMITED, or a message naming one, whatever the type, as
//     GitHub's secondary limits arrive as FORBIDDEN), with no payload: a
//     RateLimitError, with the wait the headers ask for, which stops a batch;
//   - a definite refusal: a typed one (FORBIDDEN, NOT_FOUND, UNPROCESSABLE), or any
//     error when the answer has no data entry at all, which GraphQL omits only when
//     the request was refused before execution began: not written, worded as the
//     REST client's errors are;
//   - anything else (INTERNAL, an unknown type, an untyped execution error with data
//     present, even null, no errors): ErrOutcomeUnknown, since the mutation may have
//     committed.
func graphQLOutcome(raw []byte, hdr http.Header, now time.Time, field string, created func(json.RawMessage) (string, bool, error)) (string, error) {
	var out struct {
		Data   json.RawMessage `json:"data"` // nil when the answer has no data entry; "null" when it is null
		Errors []graphQLError  `json:"errors"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", ErrOutcomeUnknown
	}
	var data map[string]json.RawMessage
	if len(out.Data) > 0 {
		if err := json.Unmarshal(out.Data, &data); err != nil {
			return "", ErrOutcomeUnknown
		}
	}
	if payload := data[field]; len(payload) > 0 && string(payload) != "null" {
		link, done, err := created(payload)
		if err != nil {
			return "", err
		}
		if done {
			if u, perr := url.Parse(link); perr != nil || u.Scheme != "https" {
				link = "" // written, but no link worth showing
			}
			return link, nil
		}
		// The mutation returned, but not what it wrote: it may exist.
		if rl := graphQLRateLimit(out.Errors, hdr, now); rl != nil {
			return "", errors.Join(ErrOutcomeUnknown, rl)
		}
		return "", ErrOutcomeUnknown
	}
	if rl := graphQLRateLimit(out.Errors, hdr, now); rl != nil {
		return "", rl
	}
	executed := out.Data != nil // a data entry, even null, means execution began
	for _, e := range out.Errors {
		if err := graphQLRefusal(e, executed); err != nil {
			return "", err
		}
	}
	return "", ErrOutcomeUnknown
}

// graphQLRateLimit is the RateLimitError errs report (type RATE_LIMITED, or a
// message naming a rate limit), with the wait hdr asks for, or nil.
func graphQLRateLimit(errs []graphQLError, hdr http.Header, now time.Time) *RateLimitError {
	for _, e := range errs {
		if e.Type == "RATE_LIMITED" || strings.Contains(strings.ToLower(e.Message), "rate limit") {
			return &RateLimitError{RetryAfter: retryAfter(hdr, now)}
		}
	}
	return nil
}

// graphQLRefusal words a definite refusal as the REST client's errors, so the caller
// words it the same way, or returns nil for an error that does not say nothing was
// written. executed says the answer had a data entry: execution began, so an untyped
// error is no proof the mutation did not run.
func graphQLRefusal(e graphQLError, executed bool) error {
	m := e.Message
	if len(m) > 200 {
		m = m[:200]
	}
	switch e.Type {
	case "FORBIDDEN":
		// An organization's OAuth App restriction can arrive here as well as on a
		// REST 403: worded the same way either way.
		if ar := appRestricted(http.StatusForbidden, e.Message); ar != nil {
			return ar
		}
		return &StatusError{Status: http.StatusForbidden, Message: m}
	case "NOT_FOUND":
		return &StatusError{Status: http.StatusNotFound, Message: m}
	case "UNPROCESSABLE":
		return &StatusError{Status: http.StatusUnprocessableEntity, Message: m}
	}
	if !executed {
		// No data entry: refused before execution began (parse, validation), so
		// nothing was written.
		return &StatusError{Status: http.StatusUnprocessableEntity, Message: m}
	}
	return nil
}

// Assignees lists the logins that can be assigned in repo (public only), up to
// MaxAssigneePages pages. complete is false when the list was cut.
func (c *Client) Assignees(ctx context.Context, token, repo string) (logins []string, complete bool, err error) {
	canon, err := c.PublicRepo(ctx, token, repo)
	if err != nil {
		return nil, false, err
	}
	for page := 1; page <= MaxAssigneePages; page++ {
		body, err := c.do(ctx, token, http.MethodGet, "/repos/"+canon+"/assignees?per_page=100&page="+strconv.Itoa(page), nil, http.StatusOK)
		if err != nil {
			return nil, false, err
		}
		var users []struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}
		if err := json.Unmarshal(body, &users); err != nil {
			return nil, false, errors.New("github: unreadable assignee list")
		}
		for _, u := range users {
			if u.Login != "" {
				logins = append(logins, u.Login)
			}
		}
		if len(users) < 100 {
			return logins, true, nil
		}
	}
	return logins, false, nil
}

// errBodyLost is a response with the wanted status whose body could not be read.
// do returns what it read with it.
var errBodyLost = errors.New("github: response body lost")

// do sends one request and returns the body of a response with status want. Any
// redirect is an error: the client follows none. For a POST, an error after the
// request was written, or any server error (5xx), is ErrOutcomeUnknown; an error
// before it was written is a definite failure.
func (c *Client) do(ctx context.Context, token, method, path string, payload []byte, want int) ([]byte, error) {
	return c.doLimit(ctx, token, method, path, payload, want, maxResponseBytes)
}

// errTooLarge is a wanted response longer than the caller's limit.
var errTooLarge = errors.New("github: response too large")

// doLimit is do, reading at most limit bytes of the response: a wanted response
// longer than that is errTooLarge, never a truncated body.
func (c *Client) doLimit(ctx context.Context, token, method, path string, payload []byte, want, limit int) ([]byte, error) {
	data, _, err := c.doHeader(ctx, token, method, path, payload, want, limit)
	return data, err
}

// doHeader is doLimit, also returning a wanted response's headers.
func (c *Client) doHeader(ctx context.Context, token, method, path string, payload []byte, want, limit int) ([]byte, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) },
	})
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, nil, errors.New("github: could not build the request")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gofer")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	post := method == http.MethodPost
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		// A transport error can quote the URL; the path is not secret, but keep the
		// error to its kind.
		if post && wrote.Load() {
			return nil, nil, ErrOutcomeUnknown
		}
		if ctx.Err() != nil {
			return nil, nil, errors.New("github: request timed out")
		}
		return nil, nil, errors.New("github: request failed")
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	switch {
	case resp.StatusCode == want:
		if rerr != nil {
			return data, resp.Header, errBodyLost
		}
		if len(data) > limit {
			if post {
				return nil, resp.Header, errBodyLost // the write happened; only its answer is unreadable
			}
			return nil, nil, errTooLarge
		}
		return data, resp.Header, nil
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, nil, ErrUnauthorized
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, nil, &StatusError{Status: resp.StatusCode, Message: "redirected; gofer follows no redirect"}
	case post && resp.StatusCode >= 500:
		// A server error does not say the write was rolled back: GitHub (or a
		// gateway in front of it) can fail after it acted.
		return nil, nil, ErrOutcomeUnknown
	}
	var msg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &msg)
	if rl := rateLimit(resp, msg.Message, time.Now()); rl != nil {
		return nil, nil, rl
	}
	if ar := appRestricted(resp.StatusCode, msg.Message); ar != nil {
		return nil, nil, ar
	}
	m := msg.Message
	if len(m) > 200 {
		m = m[:200]
	}
	return nil, nil, &StatusError{Status: resp.StatusCode, Message: m}
}

// rateLimit reads GitHub's rate-limit signals from a refusal: 429; or 403 with no
// requests remaining, a Retry-After, or a message naming a rate limit (the secondary
// limits on content creation). It returns nil for any other answer.
func rateLimit(resp *http.Response, message string, now time.Time) *RateLimitError {
	limited := resp.StatusCode == http.StatusTooManyRequests
	if resp.StatusCode == http.StatusForbidden {
		limited = resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			resp.Header.Get("Retry-After") != "" ||
			strings.Contains(strings.ToLower(message), "rate limit")
	}
	if !limited {
		return nil
	}
	return &RateLimitError{RetryAfter: retryAfter(resp.Header, now)}
}

// retryAfter is how long GitHub's headers ask gofer to wait: Retry-After, or the
// time to X-RateLimit-Reset when none remain; 0 when they say nothing.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if d := time.Unix(reset, 0).Sub(now); d > 0 {
				return d
			}
		}
	}
	return 0
}

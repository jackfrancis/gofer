package comment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/auth"
	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
)

type fakeCreds struct {
	writeErr error
	// disconnectAfter, when > 0, makes WriteCredential answer "sign-in required"
	// from that call on (a disconnect mid-batch).
	disconnectAfter int
	// reconnectAfter, when > 0, answers a grant of another version from that call
	// on (disconnected and connected again mid-batch).
	reconnectAfter int
	writeCalls     int
	readErr        error
	rejected       []string
	widened        []string // WriteScopesChanged calls
	widenDeletes   bool     // WriteScopesChanged reports gofer's copy deleted
	readCalls      int
	mu             sync.Mutex
}

func (f *fakeCreds) CommentingState(context.Context, string) auth.CommentingState {
	return auth.CommentingState{Enabled: true, Connected: f.writeErr == nil}
}

func (f *fakeCreds) WriteCredential(context.Context, string) (vault.Credential, error) {
	f.mu.Lock()
	f.writeCalls++
	disconnected := f.disconnectAfter > 0 && f.writeCalls > f.disconnectAfter
	reconnected := f.reconnectAfter > 0 && f.writeCalls > f.reconnectAfter
	f.mu.Unlock()
	if reconnected {
		return vault.Credential{Provider: auth.WriteProvider, AccessToken: "new-token", Version: "v2"}, nil
	}
	if disconnected {
		return vault.Credential{}, vault.ErrSignInRequired
	}
	if f.writeErr != nil {
		return vault.Credential{}, f.writeErr
	}
	return vault.Credential{Provider: auth.WriteProvider, AccessToken: "write-token", Version: "v1"}, nil
}

func (f *fakeCreds) WriteRejected(_ context.Context, _, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejected = append(f.rejected, version)
}

func (f *fakeCreds) WriteScopesChanged(_ context.Context, _, version string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.widened = append(f.widened, version)
	return f.widenDeletes
}

func (f *fakeCreds) Credential(_ context.Context, _, provider string, _ auth.VendRequest) (vault.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	if provider != "github" {
		return vault.Credential{}, vault.ErrNotFound
	}
	if f.readErr != nil {
		return vault.Credential{}, f.readErr
	}
	return vault.Credential{Provider: "github", AccessToken: "read-token"}, nil
}

type fakeGH struct {
	mu        sync.Mutex
	posts     []string // repo#number, in order
	tokens    map[string]string
	fail      map[string]error // repo -> error
	assignees map[string][]string
	fetches   map[string]int
}

func (g *fakeGH) Comment(_ context.Context, token, repo string, number int, _ ghcomment.Expect, _ string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tokens == nil {
		g.tokens = map[string]string{}
	}
	g.tokens["comment"] = token
	if err := g.fail[repo]; err != nil {
		return "", err
	}
	g.posts = append(g.posts, repo)
	return "https://github.com/" + repo + "/issues/1#c", nil
}

func (g *fakeGH) Assignees(_ context.Context, token, repo string) ([]string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tokens == nil {
		g.tokens = map[string]string{}
	}
	g.tokens["assignees"] = token
	if g.fetches == nil {
		g.fetches = map[string]int{}
	}
	g.fetches[repo]++
	if err := g.fail[repo]; err != nil {
		return nil, false, err
	}
	return g.assignees[repo], true, nil
}

func targets(repos ...string) []Target {
	out := make([]Target, len(repos))
	for i, r := range repos {
		out[i] = Target{ID: r, Repo: r, Number: 1}
	}
	return out
}

// Every target is posted, in order, with the write grant; a failure on one does not
// stop the others.
func TestPostPostsEachTarget(t *testing.T) {
	gh := &fakeGH{fail: map[string]error{"b/locked": &ghcomment.StatusError{Status: http.StatusForbidden, Message: "issue is locked"}}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/locked", "c/three"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 2 || gh.posts[0] != "a/one" || gh.posts[1] != "c/three" {
		t.Errorf("posts = %v", gh.posts)
	}
	if gh.tokens["comment"] != "write-token" {
		t.Errorf("posted with %q, not the write grant", gh.tokens["comment"])
	}
	if !res[0].Posted || res[1].Posted || !res[2].Posted || res[1].Error != "Not posted: GitHub refused: issue is locked" {
		t.Errorf("results = %+v", res)
	}
}

// A 401 reports the grant as rejected and attempts nothing more.
func TestPostStopsOnUnauthorized(t *testing.T) {
	creds := &fakeCreds{}
	gh := &fakeGH{fail: map[string]error{"b/two": ghcomment.ErrUnauthorized}}
	s := newTestService(creds, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/two", "c/three"), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 1 {
		t.Errorf("posts after a 401: %v", gh.posts)
	}
	if res[2].Posted || res[2].Error == "" {
		t.Errorf("the target after a 401 = %+v", res[2])
	}
	if len(creds.rejected) != 1 || creds.rejected[0] != "v1" {
		t.Errorf("rejected = %v", creds.rejected)
	}
}

// Without a usable write grant nothing is attempted.
func TestPostNotConnected(t *testing.T) {
	gh := &fakeGH{}
	s := newTestService(&fakeCreds{writeErr: vault.ErrSignInRequired}, gh)
	if _, err := s.Post(context.Background(), "u", targets("a/one"), "hi"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v", err)
	}
	if len(gh.posts) != 0 {
		t.Error("posted without a grant")
	}
}

// Suggestions are ranked by how many repositories can assign each login, read with
// the read credential, and a failed repository is reported, not fatal.
func TestMentionsRankAcrossRepos(t *testing.T) {
	gh := &fakeGH{
		assignees: map[string][]string{
			"a/one": {"alice", "Bob", "carol"},
			"b/two": {"bob", "carol"},
		},
		fail: map[string]error{"c/down": errors.New("boom")},
	}
	s := newTestService(&fakeCreds{}, gh)
	m, err := s.Mentions(context.Background(), "u", []string{"a/one", "b/two", "c/down", "A/One"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Selected != 3 || m.Checked != 2 || len(m.Failed) != 1 || m.Failed[0] != "c/down" {
		t.Errorf("selected=%d checked=%d failed=%v", m.Selected, m.Checked, m.Failed)
	}
	// Every count is against the three selected repositories; the one that failed
	// is unknown for everyone, never counted as assignable.
	want := []Mention{{"Bob", 2, 1}, {"carol", 2, 1}, {"alice", 1, 1}}
	if len(m.Users) != len(want) {
		t.Fatalf("users = %+v", m.Users)
	}
	for i := range want {
		if m.Users[i] != want[i] {
			t.Errorf("users[%d] = %+v, want %+v", i, m.Users[i], want[i])
		}
	}
	if gh.tokens["assignees"] != "read-token" {
		t.Errorf("read assignees with %q, not the read credential", gh.tokens["assignees"])
	}
	if gh.fetches["a/one"] != 1 {
		t.Errorf("a duplicate repository was fetched %d times", gh.fetches["a/one"])
	}
}

// A repository's list is reused within the TTL and read again after it; a failure
// is not cached.
func TestMentionsCache(t *testing.T) {
	gh := &fakeGH{assignees: map[string][]string{"a/one": {"alice"}}, fail: map[string]error{}}
	creds := &fakeCreds{}
	s := newTestService(creds, gh)
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	_, _ = s.Mentions(ctx, "u", []string{"a/one"})
	_, _ = s.Mentions(ctx, "u", []string{"a/one"})
	if gh.fetches["a/one"] != 1 {
		t.Errorf("fetches within the TTL = %d, want 1", gh.fetches["a/one"])
	}
	if creds.readCalls != 1 {
		t.Errorf("read credential vended %d times, want 1 (none for a cached list)", creds.readCalls)
	}
	now = now.Add(assigneeTTL + time.Minute)
	_, _ = s.Mentions(ctx, "u", []string{"a/one"})
	if gh.fetches["a/one"] != 2 {
		t.Errorf("fetches after the TTL = %d, want 2", gh.fetches["a/one"])
	}
	gh.fail["b/two"] = errors.New("boom")
	_, _ = s.Mentions(ctx, "u", []string{"b/two"})
	_, _ = s.Mentions(ctx, "u", []string{"b/two"})
	if gh.fetches["b/two"] != 2 {
		t.Errorf("a failure was cached: fetches = %d", gh.fetches["b/two"])
	}
}

// With no usable read credential, suggestions say sign-in is required.
func TestMentionsSignInRequired(t *testing.T) {
	s := newTestService(&fakeCreds{readErr: vault.ErrSignInRequired}, &fakeGH{})
	if _, err := s.Mentions(context.Background(), "u", []string{"a/one"}); !errors.Is(err, vault.ErrSignInRequired) {
		t.Errorf("err = %v", err)
	}
}

func newTestService(creds Credentials, gh GitHub) *Service {
	s := New(creds, gh)
	s.spacing = 0
	return s
}

// Review P2: a rate limit stops the batch; the rest are left unattempted.
func TestPostStopsOnRateLimit(t *testing.T) {
	gh := &fakeGH{fail: map[string]error{"a/one": &ghcomment.RateLimitError{RetryAfter: 10 * time.Minute}}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/two", "c/three"), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 0 {
		t.Errorf("posted after a rate limit: %v", gh.posts)
	}
	for i, r := range res {
		if r.Posted || r.Error == "" {
			t.Errorf("result %d = %+v", i, r)
		}
	}
	if res[1].Error[:len("Not attempted")] != "Not attempted" || !strings.Contains(res[0].Error, "10m") {
		t.Errorf("errors = %q / %q", res[0].Error, res[1].Error)
	}
}

// Review P2: a post whose answer was lost is unknown, not "not posted", and the
// batch carries on.
func TestPostUnknownOutcome(t *testing.T) {
	gh := &fakeGH{fail: map[string]error{"a/one": ghcomment.ErrOutcomeUnknown}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/two"), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if !res[0].Unknown || res[0].Posted || !strings.HasPrefix(res[0].Error, "Unknown") {
		t.Errorf("lost answer = %+v", res[0])
	}
	if !res[1].Posted {
		t.Errorf("the next target = %+v", res[1])
	}
}

// Posts are spaced apart, and a cancelled batch stops waiting.
func TestPostSpacing(t *testing.T) {
	gh := &fakeGH{}
	s := New(&fakeCreds{}, gh)
	s.spacing = 30 * time.Millisecond
	start := time.Now()
	if _, err := s.Post(context.Background(), "u", targets("a/one", "b/two", "c/three"), "hi"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 60*time.Millisecond {
		t.Errorf("three posts took %s; want at least two spacings", d)
	}
	s.spacing = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res, _ := s.Post(ctx, "u", targets("a/one", "b/two"), "hi")
	if !res[0].Posted || res[1].Posted || res[1].Error == "" {
		t.Errorf("results after the deadline = %+v", res)
	}
}

// Review P2: a cut list or a repository past the cap is unknown, not "cannot assign".
func TestMentionsCoverage(t *testing.T) {
	gh := &fakeGH{assignees: map[string][]string{}}
	var repos []string
	for i := 0; i < MaxMentionRepos+2; i++ {
		r := fmt.Sprintf("o/r%d", i)
		repos = append(repos, r)
		gh.assignees[r] = []string{"alice"}
	}
	s := newTestService(&fakeCreds{}, &truncating{fakeGH: gh, cut: "o/r0"})
	m, err := s.Mentions(context.Background(), "u", append(repos, "o/r1"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Selected != MaxMentionRepos+2 || m.Unchecked != 2 || len(m.Truncated) != 1 || m.Checked != MaxMentionRepos-1 {
		t.Fatalf("coverage = %+v", m)
	}
	if len(m.Users) != 1 || m.Users[0].Repos != MaxMentionRepos || m.Users[0].Unknown != 2 {
		t.Errorf("alice = %+v; want found in every checked repo, unknown in the two unchecked", m.Users)
	}
}

// truncating reports one repository's list as cut.
type truncating struct {
	*fakeGH
	cut string
}

func (g *truncating) Assignees(ctx context.Context, token, repo string) ([]string, bool, error) {
	l, _, err := g.fakeGH.Assignees(ctx, token, repo)
	return l, repo != g.cut, err
}

// Review P2 (second round): a disconnect mid-batch stops the remaining posts, even
// though the batch holds a copy of the token GitHub may not yet have revoked.
func TestPostStopsWhenDisconnected(t *testing.T) {
	gh := &fakeGH{}
	s := newTestService(&fakeCreds{disconnectAfter: 2}, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/two", "c/three"), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 2 {
		t.Errorf("posts = %v; want two, then stop", gh.posts)
	}
	if res[2].Posted || !strings.Contains(res[2].Error, "disconnected") {
		t.Errorf("the post after the disconnect = %+v", res[2])
	}
}

// Review P2 (third round): a batch never carries on under a grant it did not start
// with (disconnected and connected again between two posts).
func TestPostStopsWhenReconnected(t *testing.T) {
	gh := &fakeGH{}
	s := newTestService(&fakeCreds{reconnectAfter: 2}, gh)
	res, err := s.Post(context.Background(), "u", targets("a/one", "b/two", "c/three"), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 2 || gh.tokens["comment"] != "write-token" {
		t.Errorf("posts = %v with %q; want two, both under the starting grant", gh.posts, gh.tokens["comment"])
	}
	if res[2].Posted || !strings.Contains(res[2].Error, "reconnected") {
		t.Errorf("the post after the reconnect = %+v", res[2])
	}
}

// roundTrip is an http.RoundTripper from a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A checked row names the GitHub item it was checked for (Target.Key): when GitHub now
// serves another issue at its repository and number, before gofer has refreshed,
// nothing is written. The transport refuses every write, so no comment can be sent.
// (Reproduced in the PR #70 review.)
func TestPostNeverWritesToAnotherItem(t *testing.T) {
	var paths []string
	wrote := false
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet {
			wrote = true
			return nil, errors.New("write blocked by the test transport")
		}
		var payload string
		switch r.URL.Path {
		case "/repos/o/r":
			payload = `{"id":12,"full_name":"o/r","private":false}`
		case "/repos/o/r/issues/1":
			payload = `{"id":202,"number":1,"html_url":"https://github.com/o/r/pull/1","pull_request":{"url":"x"}}`
		default:
			return nil, fmt.Errorf("no fixture for %s", r.URL.Path)
		}
		h := make(http.Header)
		h.Set("X-OAuth-Scopes", "public_repo")
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
	})
	svc := New(&fakeCreds{}, ghcomment.New("https://fixture.invalid", transport))
	res, err := svc.Post(context.Background(), "owner", []Target{{ID: "github:o/r#1", Key: "gh-101", Repo: "o/r", Number: 1}}, "A note for the selected item")
	if err != nil {
		t.Fatal(err)
	}
	if wrote {
		t.Fatalf("wrote to issue 202 for a row checked as 101: %v", paths)
	}
	if len(res) != 1 || res[0].Posted || !strings.Contains(res[0].Error, "different item") {
		t.Fatalf("result = %+v; want not posted, a different item", res)
	}
}

// A row that names only the item's type (stored before identities were recorded)
// identifies nothing: it is refused before anything is read, with words that say how
// to fix it. (Reproduced in the PR #70 review.)
func TestPostRefusesATypeOnlySelection(t *testing.T) {
	var calls []string
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/repos/o/r" {
			h := make(http.Header)
			h.Set("X-OAuth-Scopes", "public_repo")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{"full_name":"o/r","private":false}`)), Request: r}, nil
		}
		return nil, errors.New("only the public check may be made")
	})
	svc := New(&fakeCreds{}, ghcomment.New("https://fixture.invalid", transport))
	res, err := svc.Post(context.Background(), "owner", []Target{{ID: "github:o/r#1", Key: "pull_request", Repo: "o/r", Number: 1}}, "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Posted || !strings.Contains(res[0].Error, "select it again") {
		t.Fatalf("result = %+v", res)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %v; want only the public check", calls)
	}
}

// An outcome GitHub left unknown because it rate-limited the read of the comment the
// mutation returned is unknown for that target (never offered as a retry that could
// post twice), and the rest of the batch waits as for any rate limit.
func TestPostUnknownRateLimitedStopsTheBatch(t *testing.T) {
	gh := &fakeGH{fail: map[string]error{"a/one": errors.Join(ghcomment.ErrOutcomeUnknown, &ghcomment.RateLimitError{RetryAfter: 2 * time.Minute})}}
	s := New(&fakeCreds{}, gh)
	s.spacing = 0
	res, err := s.Post(context.Background(), "u", []Target{
		{ID: "1", Key: "gh-1", Repo: "a/one", Number: 1},
		{ID: "2", Key: "gh-2", Repo: "b/two", Number: 2},
	}, "hi")
	if err != nil {
		t.Fatal(err)
	}
	if !res[0].Unknown || res[0].Posted {
		t.Fatalf("first: %+v; want unknown", res[0])
	}
	if res[1].Posted || !strings.Contains(res[1].Error, "rate-limiting") || len(gh.posts) != 0 {
		t.Fatalf("second: %+v, posts %v; want not attempted, rate-limited", res[1], gh.posts)
	}
}

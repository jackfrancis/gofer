package comment

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/ghcomment"
)

const testHead = "0123456789abcdef0123456789abcdef01234567"

// approveGH is fakeGH that also approves, recording every write in order.
type approveGH struct {
	fakeGH
	ops         []string            // "comment repo" / "approve repo@head", in order
	notApprove  map[string]error    // repo -> Approvable's refusal
	approveFail map[string]error    // repo -> Approve's error
	checked     []string            // repos Approvable read
	logins      map[string]struct{} // logins Approvable compared against
}

func (g *approveGH) Comment(ctx context.Context, token, repo string, number int, body string) (string, error) {
	link, err := g.fakeGH.Comment(ctx, token, repo, number, body)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err == nil {
		g.ops = append(g.ops, "comment "+repo)
	}
	return link, err
}

func (g *approveGH) Approvable(_ context.Context, _, repo string, _ int, login string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checked = append(g.checked, repo)
	if g.logins == nil {
		g.logins = map[string]struct{}{}
	}
	g.logins[login] = struct{}{}
	if err := g.notApprove[repo]; err != nil {
		return "", err
	}
	return testHead, nil
}

func (g *approveGH) Approve(_ context.Context, _, repo string, _ int, commit string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.approveFail[repo]; err != nil {
		return "", err
	}
	g.ops = append(g.ops, "approve "+repo+"@"+commit)
	return "https://github.com/" + repo + "/pull/1#pullrequestreview-1", nil
}

func TestApprovalWords(t *testing.T) {
	for body, want := range map[string]bool{
		"/lgtm":                         true,
		"LGTM, thanks!":                 true,
		"/approve":                      true,
		"/lgtm\n/approve":               true,
		"Approved.":                     true,
		"looks good":                    false,
		"":                              false,
		"/lgtm cancel":                  false,
		"  /LGTM   Cancel  ":            false,
		"/approve cancel":               false,
		"/lgtm\n/approve cancel":        false,
		"/remove-lgtm":                  false,
		"/remove-approve":               false,
		"/assign @someone\n/lgtm":       true,
		"please do not cancel: /lgtm":   true,
		"/lgtm\r\n/approve cancel\r\n":  false,
		"/approve no-issue":             true,
		"we cancel the /lgtm next week": true,
	} {
		if got := ApprovalWords(body); got != want {
			t.Errorf("ApprovalWords(%q) = %v, want %v", body, got, want)
		}
	}
}

// Each pull request gets the comment and then, once it posted, an approval pinned
// to the head checked first; every check runs before anything is posted.
func TestPostAndApproveCommentsThenApproves(t *testing.T) {
	gh := &approveGH{}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/one", "b/two"), "/lgtm\n/approve")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"comment a/one", "approve a/one@" + testHead, "comment b/two", "approve b/two@" + testHead}
	if !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	if !reflect.DeepEqual(gh.checked, []string{"a/one", "b/two"}) {
		t.Fatalf("checked = %v", gh.checked)
	}
	if _, ok := gh.logins["me"]; !ok || len(gh.logins) != 1 {
		t.Fatalf("Approvable compared against %v, want me", gh.logins)
	}
	for _, r := range res {
		if !r.Approve || !r.Posted || !r.Approved || r.ReviewURL == "" || r.ApproveError != "" {
			t.Fatalf("result %+v; want posted and approved", r)
		}
	}
	if gh.tokens["comment"] != "write-token" {
		t.Fatalf("posted with %q, want the write grant", gh.tokens["comment"])
	}
}

// One pull request that cannot be approved refuses the whole batch: nothing is
// posted or approved, and each target says why.
func TestPostAndApproveRefusesMixed(t *testing.T) {
	gh := &approveGH{notApprove: map[string]error{"b/mine": ghcomment.ErrOwnPullRequest}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/one", "b/mine", "c/three"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.ops) != 0 || len(gh.posts) != 0 {
		t.Fatalf("wrote %v; want nothing", gh.ops)
	}
	if len(gh.checked) != 3 {
		t.Fatalf("checked %v; want every target checked, to say why for each", gh.checked)
	}
	if !strings.Contains(res[1].Error, "your own pull request") {
		t.Fatalf("refused target: %q", res[1].Error)
	}
	for _, i := range []int{0, 2} {
		if res[i].Posted || !strings.Contains(res[i].Error, "another selected pull request cannot be approved") {
			t.Fatalf("other target %d: %+v", i, res[i])
		}
	}
	for _, r := range res {
		if r.Posted || r.Unknown || r.Approved || r.ApproveError == "" {
			t.Fatalf("result %+v; want nothing posted or approved", r)
		}
	}
}

// A 401 while checking stops the checks, nothing is posted, and the grant is
// reported rejected.
func TestPostAndApproveCheckUnauthorized(t *testing.T) {
	gh := &approveGH{notApprove: map[string]error{"a/one": ghcomment.ErrUnauthorized}}
	creds := &fakeCreds{}
	s := newTestService(creds, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.ops) != 0 || len(gh.checked) != 1 || len(creds.rejected) != 1 {
		t.Fatalf("ops %v, checked %v, rejected %v", gh.ops, gh.checked, creds.rejected)
	}
	if !strings.HasPrefix(res[1].Error, "Not attempted:") {
		t.Fatalf("second target: %q", res[1].Error)
	}
}

// A comment that did not certainly post is not followed by an approval; the batch
// goes on to the next target.
func TestPostAndApproveSkipsApprovalWithoutComment(t *testing.T) {
	gh := &approveGH{fakeGH: fakeGH{fail: map[string]error{
		"a/lost":   ghcomment.ErrOutcomeUnknown,
		"b/locked": &ghcomment.StatusError{Status: 403, Message: "locked"},
	}}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/lost", "b/locked", "c/ok"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment c/ok", "approve c/ok@" + testHead}; !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	if !res[0].Unknown || res[0].Approved || !strings.Contains(res[0].ApproveError, "cannot tell whether the comment posted") {
		t.Fatalf("unknown comment: %+v", res[0])
	}
	if res[1].Posted || res[1].Approved || !strings.Contains(res[1].ApproveError, "comment was not posted") {
		t.Fatalf("refused comment: %+v", res[1])
	}
	if !res[2].Approved {
		t.Fatalf("third: %+v", res[2])
	}
}

// An approval's lost answer is unknown, never "not approved"; a rate limit on an
// approval stops the rest of the batch.
func TestPostAndApproveApprovalFailures(t *testing.T) {
	gh := &approveGH{approveFail: map[string]error{
		"a/lost":    ghcomment.ErrOutcomeUnknown,
		"b/limited": &ghcomment.RateLimitError{},
	}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/lost", "b/limited", "c/later"), "/approve")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment a/lost", "comment b/limited"}; !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	if !res[0].Posted || !res[0].ApproveUnknown || res[0].Approved {
		t.Fatalf("lost approval: %+v", res[0])
	}
	if !res[1].Posted || res[1].Approved || !strings.Contains(res[1].ApproveError, "rate-limiting") {
		t.Fatalf("rate-limited approval: %+v", res[1])
	}
	if res[2].Posted || !strings.HasPrefix(res[2].Error, "Not attempted:") || !strings.HasPrefix(res[2].ApproveError, "Not approved:") {
		t.Fatalf("after the stop: %+v", res[2])
	}
}

// A disconnect between a target's comment and its approval stops the approval: the
// grant is read again before every write.
func TestPostAndApproveRereadsGrantBeforeApproval(t *testing.T) {
	gh := &approveGH{}
	// Call 1 starts the batch; call 2 is the read before the first approval.
	s := newTestService(&fakeCreds{disconnectAfter: 1}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment a/one"}; !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	if !res[0].Posted || res[0].Approved || !strings.Contains(res[0].ApproveError, "disconnected") {
		t.Fatalf("first: %+v", res[0])
	}
	if res[1].Posted {
		t.Fatalf("second posted after the disconnect")
	}
}

// A comment that does not ask for an approval is refused before anything, and a
// client that cannot approve offers no Approve PR.
func TestPostAndApproveRefusals(t *testing.T) {
	gh := &approveGH{}
	s := newTestService(&fakeCreds{}, gh)
	if _, err := s.PostAndApprove(context.Background(), "u", "me", targets("a/one"), "/lgtm cancel"); !errors.Is(err, ErrNoApproval) {
		t.Fatalf("err = %v, want ErrNoApproval", err)
	}
	if len(gh.checked) != 0 || len(gh.ops) != 0 {
		t.Fatal("a refused comment reached GitHub")
	}
	if !s.CanApprove() {
		t.Fatal("CanApprove is false with an approving client")
	}
	plain := newTestService(&fakeCreds{}, &fakeGH{})
	if plain.CanApprove() {
		t.Fatal("CanApprove is true without an approving client")
	}
	if _, err := plain.PostAndApprove(context.Background(), "u", "me", targets("a/one"), "/lgtm"); !errors.Is(err, ErrApprovalUnsupported) {
		t.Fatalf("err = %v, want ErrApprovalUnsupported", err)
	}
	if _, err := newTestService(&fakeCreds{writeErr: ErrNotConnected}, gh).PostAndApprove(context.Background(), "u", "me", targets("a/one"), "/lgtm"); err == nil {
		t.Fatal("no error without a write grant")
	}
}

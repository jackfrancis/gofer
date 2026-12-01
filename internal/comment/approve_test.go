package comment

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/ghcomment"
)

const testHead = "0123456789abcdef0123456789abcdef01234567"

// me is the signed-in user's GitHub account id in these tests.
const me = 42

// approveTargets is targets, each at testHead against main as the radar showed it.
func approveTargets(repos ...string) []Target {
	out := targets(repos...)
	for i := range out {
		out[i].Key = "gh-" + strconv.Itoa(100+i)
		out[i].Head, out[i].Base = testHead, "main"
	}
	return out
}

// approveGH is fakeGH that also approves, recording every write in order.
type approveGH struct {
	fakeGH
	ops         []string           // "check repo" / "comment repo" / "approve repo@head", in order
	notApprove  map[string]error   // repo -> Approvable's refusal
	recheckFail map[string]error   // repo -> Approvable's refusal from its second check on
	postedFail  map[string]error   // repo -> Approvable's refusal once its comment posted
	approveFail map[string]error   // repo -> Approve's error
	checked     []string           // repos Approvable read
	accounts    map[int64]bool     // accounts Approvable compared against
	heads       map[string]bool    // head@base pairs Approvable was asked to confirm
	wants       []ghcomment.Expect // identities Approvable was asked to verify, in order
}

func (g *approveGH) Comment(ctx context.Context, token, repo string, number int, want ghcomment.Expect, body string) (string, error) {
	link, err := g.fakeGH.Comment(ctx, token, repo, number, want, body)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err == nil {
		g.ops = append(g.ops, "comment "+repo)
	}
	return link, err
}

// Approvable verifies, and answers the node "node:<repo>", which Approve requires.
func (g *approveGH) Approvable(_ context.Context, _, repo string, _ int, want ghcomment.Expect, account int64, head, base string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	again := false
	for _, r := range g.checked {
		again = again || r == repo
	}
	g.checked = append(g.checked, repo)
	g.ops = append(g.ops, "check "+repo)
	if g.accounts == nil {
		g.accounts, g.heads = map[int64]bool{}, map[string]bool{}
	}
	g.accounts[account], g.heads[head+"@"+base] = true, true
	g.wants = append(g.wants, want)
	if err := g.notApprove[repo]; err != nil {
		return "", err
	}
	if err := g.recheckFail[repo]; err != nil && again {
		return "", err
	}
	for _, op := range g.ops {
		if err := g.postedFail[repo]; err != nil && op == "comment "+repo {
			return "", err
		}
	}
	return "node:" + repo, nil
}

func (g *approveGH) Approve(_ context.Context, _, repo, node, commit string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if node != "node:"+repo {
		return "", errors.New("approval addressed to a node Approvable did not verify")
	}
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
		"/approve no-issue cancel":      false,
		"/APPROVE Cancelled":            false,
		"/lgtm please cancel":           false,
		"/approve\n/lgtm\n/approve no-issue CANCEL": false,
		"/lgtm\n/approve, cancel":                   true, // "/approve," is not the approve command
		"/hold cancel":                              true,
		"/HOLD Cancel":                              true,
		"Ready now.\n/hold cancel\n":                true,
		"/hold":                                     false,
		"/hold cancelled? not yet":                  true,  // a substring, like "lgtm" and "approve"
		"/hold  cancel":                             false, // the words must be adjacent
		"/hold cancel\n/lgtm cancel":                false, // a cancel line still withholds it
	} {
		if got := ApprovalWords(body); got != want {
			t.Errorf("ApprovalWords(%q) = %v, want %v", body, got, want)
		}
	}
}

// Each pull request is checked before anything is posted, then in turn checked again,
// commented on and, once the comment posted, approved at the head the radar showed.
func TestPostAndApproveCommentsThenApproves(t *testing.T) {
	gh := &approveGH{}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm\n/approve")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"check a/one", "check b/two",
		"check a/one", "comment a/one", "check a/one", "approve a/one@" + testHead,
		"check b/two", "comment b/two", "check b/two", "approve b/two@" + testHead}
	if !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	// Every check, the batch's first included, verifies the identity the row was
	// checked for.
	wantIDs := []int64{100, 101, 100, 100, 101, 101}
	if len(gh.wants) != len(wantIDs) {
		t.Fatalf("Approvable verified %v, want issue ids %v", gh.wants, wantIDs)
	}
	for i, w := range gh.wants {
		if w.IssueID != wantIDs[i] {
			t.Fatalf("Approvable verified %v, want issue ids %v", gh.wants, wantIDs)
		}
	}
	if !gh.accounts[me] || len(gh.accounts) != 1 || !gh.heads[testHead+"@main"] || len(gh.heads) != 1 {
		t.Fatalf("Approvable compared against accounts %v and heads %v, want %d at %s", gh.accounts, gh.heads, me, testHead)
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
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/mine", "c/three"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 0 || len(gh.ops) != 3 {
		t.Fatalf("ops %v; want three checks and nothing written", gh.ops)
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
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 0 || len(gh.checked) != 1 || len(creds.rejected) != 1 {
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
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/lost", "b/locked", "c/ok"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment c/ok", "approve c/ok@" + testHead}; !reflect.DeepEqual(writes(gh.ops), want) {
		t.Fatalf("writes = %v, want %v", gh.ops, want)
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
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/lost", "b/limited", "c/later"), "/approve")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment a/lost", "comment b/limited"}; !reflect.DeepEqual(writes(gh.ops), want) {
		t.Fatalf("writes = %v, want %v", gh.ops, want)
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
	// Call 1 starts the batch, call 2 is the read before the first comment, and call
	// 3 the read before the first approval.
	s := newTestService(&fakeCreds{disconnectAfter: 2}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment a/one"}; !reflect.DeepEqual(writes(gh.ops), want) {
		t.Fatalf("writes = %v, want %v", gh.ops, want)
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
	if _, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one"), "/lgtm cancel"); !errors.Is(err, ErrNoApproval) {
		t.Fatalf("err = %v, want ErrNoApproval", err)
	}
	if len(gh.ops) != 0 {
		t.Fatal("a refused comment reached GitHub")
	}
	if !s.CanApprove() {
		t.Fatal("CanApprove is false with an approving client")
	}
	plain := newTestService(&fakeCreds{}, &fakeGH{})
	if plain.CanApprove() {
		t.Fatal("CanApprove is true without an approving client")
	}
	if _, err := plain.PostAndApprove(context.Background(), "u", me, approveTargets("a/one"), "/lgtm"); !errors.Is(err, ErrApprovalUnsupported) {
		t.Fatalf("err = %v, want ErrApprovalUnsupported", err)
	}
	if _, err := newTestService(&fakeCreds{writeErr: ErrNotConnected}, gh).PostAndApprove(context.Background(), "u", me, approveTargets("a/one"), "/lgtm"); err == nil {
		t.Fatal("no error without a write grant")
	}
}

// writes is ops without the checks.
func writes(ops []string) []string {
	var out []string
	for _, op := range ops {
		if !strings.HasPrefix(op, "check ") {
			out = append(out, op)
		}
	}
	return out
}

// Review P1: a disconnect while the checks run stops the batch before its first
// comment, though the batch read the grant before the checks.
func TestPostAndApproveRereadsGrantBeforeFirstComment(t *testing.T) {
	gh := &approveGH{}
	s := newTestService(&fakeCreds{disconnectAfter: 1}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.posts) != 0 || len(writes(gh.ops)) != 0 {
		t.Fatalf("wrote %v after the disconnect", gh.ops)
	}
	for _, r := range res {
		if r.Posted || !strings.Contains(r.Error, "disconnected") || !strings.Contains(r.ApproveError, "disconnected") {
			t.Fatalf("result %+v; want not attempted, disconnected", r)
		}
	}
}

// Review P1: a push to a pull request after the batch's checks, before its turn,
// stops that pull request's comment and approval (the comment carries no commit);
// the batch goes on to the next.
func TestPostAndApproveRechecksHeadBeforeComment(t *testing.T) {
	gh := &approveGH{recheckFail: map[string]error{"b/pushed": ghcomment.ErrHeadMoved}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/pushed", "c/three"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"comment a/one", "approve a/one@" + testHead, "comment c/three", "approve c/three@" + testHead}
	if !reflect.DeepEqual(writes(gh.ops), want) {
		t.Fatalf("writes = %v, want %v", gh.ops, want)
	}
	if res[1].Posted || res[1].Approved || !strings.Contains(res[1].Error, "new commits") || res[1].ApproveError == "" {
		t.Fatalf("pushed: %+v", res[1])
	}
	if !res[0].Approved || !res[2].Approved {
		t.Fatalf("others: %+v / %+v", res[0], res[2])
	}
}

// Review P1 (second round): a disconnect while a pull request's own check pages
// through GitHub stops the batch before that pull request's comment: the grant is
// read after the check, right before the write.
func TestPostAndApproveRereadsGrantAfterCheck(t *testing.T) {
	gh := &approveGH{}
	// Call 1 starts the batch; 2 and 3 precede a/one's comment and approval; 4
	// follows b/two's check.
	s := newTestService(&fakeCreds{disconnectAfter: 3}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"check a/one", "check b/two", "check a/one", "comment a/one", "check a/one", "approve a/one@" + testHead, "check b/two"}
	if !reflect.DeepEqual(gh.ops, want) {
		t.Fatalf("ops = %v, want %v", gh.ops, want)
	}
	if res[1].Posted || !strings.Contains(res[1].Error, "disconnected") || !strings.Contains(res[1].ApproveError, "disconnected") {
		t.Fatalf("second: %+v", res[1])
	}
}

// Review P1 (third round): a retarget (or push) between a pull request's comment and
// its approval skips the approval, whose commit_id pins only the head; the comment's
// receipt stands and the batch goes on.
func TestPostAndApproveRechecksBeforeApproval(t *testing.T) {
	gh := &approveGH{postedFail: map[string]error{"a/one": ghcomment.ErrHeadMoved}}
	s := newTestService(&fakeCreds{}, gh)
	res, err := s.PostAndApprove(context.Background(), "u", me, approveTargets("a/one", "b/two"), "/lgtm")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comment a/one", "comment b/two", "approve b/two@" + testHead}; !reflect.DeepEqual(writes(gh.ops), want) {
		t.Fatalf("writes = %v, want %v", gh.ops, want)
	}
	if !res[0].Posted || res[0].CommentURL == "" || res[0].Approved || res[0].ApproveUnknown || !strings.Contains(res[0].ApproveError, "new base branch") {
		t.Fatalf("retargeted after its comment: %+v", res[0])
	}
	if !res[1].Approved {
		t.Fatalf("second: %+v", res[1])
	}
}

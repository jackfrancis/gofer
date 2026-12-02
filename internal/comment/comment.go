// Package comment posts the user's own comment to the GitHub items they selected,
// and suggests whom to @-mention (ADR 0009). It runs in the web tier: the write grant
// it posts with never leaves this process, and no model is involved.
package comment

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/auth"
	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Bounds.
const (
	// MaxTargets is the most items one bulk comment may go to.
	MaxTargets = 50
	// MaxMentionRepos is the most repositories one suggestion request may name.
	MaxMentionRepos = 20
	// assigneeTTL is how long a repository's assignee list is reused.
	assigneeTTL = 6 * time.Hour
	// maxCachedRepos bounds the assignee cache.
	maxCachedRepos = 500
	// mentionFetchers is how many repositories' assignees are read at once.
	mentionFetchers = 4
	// postSpacing is the pause between two posts: GitHub asks for at least a second
	// between content-creating requests, and serial posting alone does not give it.
	postSpacing = time.Second
)

// ErrNotConnected means the user has no usable write grant: they must connect (or
// reconnect) commenting first.
var ErrNotConnected = errors.New("commenting is not connected")

// Credentials is the auth handler's side: the write grant for posting, the read
// credential for suggestions, and the write grant's state.
type Credentials interface {
	CommentingState(ctx context.Context, userID string) auth.CommentingState
	WriteCredential(ctx context.Context, userID string) (vault.Credential, error)
	WriteRejected(ctx context.Context, userID, version string)
	// WriteScopesChanged stops gofer using the write grant at version, which GitHub
	// reported carrying scopes beyond public_repo (ghcomment.ErrTokenScopes), and
	// reports whether gofer's copy was deleted (only a personal access token is, and
	// only the vault's confirmation counts).
	WriteScopesChanged(ctx context.Context, userID, version string) (deleted bool)
	Credential(ctx context.Context, userID, provider string, req auth.VendRequest) (vault.Credential, error)
}

// GitHub is the GitHub client (ghcomment.Client).
type GitHub interface {
	Comment(ctx context.Context, token, repo string, number int, want ghcomment.Expect, body string) (string, error)
	Assignees(ctx context.Context, token, repo string) ([]string, bool, error)
}

// Target is one item a comment goes to.
type Target struct {
	ID     string // the worklist item id
	Key    string // the item's GitHub identity (worklist.Identity), so a reused id is not followed to another item
	Repo   string
	Number int
	Title  string
	URL    string // the item on GitHub
	// PullRequest and Author are the item as stored, for the web tier's check before
	// Approve PR; GitHub's answer (Approvable) is what decides.
	PullRequest bool
	Author      string
	// Head and Base are the pull request's head commit and base branch as the radar
	// row showed them ("" when unknown): what Approve PR approves, and only while
	// GitHub still has both.
	Head string
	Base string
	// Via is which copy of the item's row was checked, for the radar to check that
	// copy again when it offers a comment back: "" for the item's own row, else the ID
	// of the item whose references it was shown with. Display only: it never decides
	// a target, and the same item checked twice is one target.
	Via string
	// node is the pull request node Approve PR's first check verified for this
	// target, which every later check, the comment and the approval are held to
	// (expect): never stored, never taken from a form.
	node string
}

// Result is what happened to one target: Posted, Unknown (the request reached
// GitHub but its answer was lost, so it may have been posted), or neither (Error
// says why it was not posted, or why it was not attempted).
type Result struct {
	Target
	Posted     bool
	Unknown    bool
	CommentURL string // the new comment, when GitHub gave a link
	Error      string // for the user, when not Posted
	// Approve marks a target of Approve PR (PostAndApprove): an approving review was
	// due once its comment posted. Approved, ApproveUnknown and ApproveError say what
	// became of it, as Posted, Unknown and Error do for the comment.
	Approve        bool
	Approved       bool
	ApproveUnknown bool
	ReviewURL      string // the approving review, when GitHub gave a link
	ApproveError   string // for the user, when Approve and not Approved
}

// Mention is one suggested login, against the selected repositories: Repos can
// assign it, and in Unknown of them gofer could not tell (a list that could not be
// read, was cut at its bound without naming it, or was past the lookup cap). The
// rest cannot assign it.
type Mention struct {
	Login   string `json:"login"`
	Repos   int    `json:"repos"`
	Unknown int    `json:"unknown,omitempty"`
}

// Mentions is the answer to a suggestion request. Selected is how many distinct
// repositories were asked about: the denominator of every Mention.
type Mentions struct {
	Users    []Mention `json:"users"`
	Selected int       `json:"selected"`
	// Checked is how many repositories answered with their whole list. Failed names
	// those whose list could not be read, Truncated those whose list was cut, and
	// Unchecked counts those past MaxMentionRepos, which were not asked.
	Checked   int      `json:"checked"`
	Failed    []string `json:"failed,omitempty"`
	Truncated []string `json:"truncated,omitempty"`
	Unchecked int      `json:"unchecked,omitempty"`
}

// Service posts comments and serves suggestions.
type Service struct {
	creds   Credentials
	gh      GitHub
	now     func() time.Time
	spacing time.Duration // between posts; postSpacing

	mu    sync.Mutex
	cache map[string]cached // lower-cased repo -> its assignees
}

type cached struct {
	logins   []string
	complete bool
	at       time.Time
}

// New builds the service.
func New(creds Credentials, gh GitHub) *Service {
	return &Service{creds: creds, gh: gh, now: time.Now, spacing: postSpacing, cache: map[string]cached{}}
}

// State reports whether commenting is configured and whether the user connected it.
func (s *Service) State(ctx context.Context, userID string) (enabled, connected bool) {
	st := s.creds.CommentingState(ctx, userID)
	return st.Enabled, st.Connected
}

// Details is the rest of the commenting state the radar shows: whether the user may
// connect with a personal access token, and whether the connected grant is one, with
// its expiry (ADR 0011).
type Details struct {
	TokensAllowed  bool
	Token          bool
	TokenExpired   bool // a token is stored but has expired: replace or disconnect it
	TokenDisabled  bool // a token is stored while tokens are not allowed: disconnect it
	OtherClient    bool // a grant from another commenting app is stored: disconnect it
	CleanupPending bool // a disconnect has not finished deleting gofer's copy: retry it
	Expires        time.Time
}

// Details reports the user's commenting details.
func (s *Service) Details(ctx context.Context, userID string) Details {
	st := s.creds.CommentingState(ctx, userID)
	return Details{
		TokensAllowed:  st.TokensAllowed,
		Token:          st.Token,
		TokenExpired:   st.TokenExpired,
		TokenDisabled:  st.TokenDisabled,
		OtherClient:    st.OtherClient,
		CleanupPending: st.CleanupPending,
		Expires:        st.Expires,
	}
}

// Post posts body to every target, in order, one at a time and at least spacing
// apart (GitHub asks for serial content creation, a second apart). ErrNotConnected
// means nothing was attempted. The batch stops, leaving the remaining targets
// unattempted, on a 401 (which GitHub's check-token confirms before the grant is
// deleted: WriteRejected), on a rate limit, when ctx ends, or when the grant is no
// longer usable locally: it is read again before every post after the first, so a
// disconnect (or logout) mid-batch stops the batch even if GitHub has not yet
// confirmed the revocation, and so does a grant of another version (disconnected and
// connected again): a batch never continues under a grant it did not start with. A
// post whose answer was lost is Unknown, never reported as not posted.
func (s *Service) Post(ctx context.Context, userID string, targets []Target, body string) ([]Result, error) {
	cred, err := s.creds.WriteCredential(ctx, userID)
	if errors.Is(err, vault.ErrSignInRequired) || errors.Is(err, vault.ErrNotFound) {
		return nil, ErrNotConnected
	}
	if err != nil {
		return nil, err
	}
	return s.run(ctx, userID, cred, targets, body, nil), nil
}

// approvable is Approve PR's check of one target (ghcomment.Client.Approvable): it
// returns the node ID of the pull request it verified is the one the row was checked
// for, which the approval is addressed to.
type approvable func(Target) (string, error)

// run is the batch's writes under cred: for each target in order, the comment and,
// when check is set (Approve PR), first that check, then, once the comment certainly
// posted and after the pause, that check again (a push or retarget during the pause
// would otherwise reach the approval, whose commit pins the head but not the base),
// and an APPROVE review pinned to the target's Head, addressed to the pull request
// node that last check verified is the item the row was checked for (Target.Key). Every write waits out the
// spacing after the first (pause) and, right before it is sent, reads the grant
// again (granted): after the target's check, which pages through GitHub, and for the
// first write of an Approve PR batch too, since its checks ran after the grant was
// read. A stop leaves every later write unattempted.
func (s *Service) run(ctx context.Context, userID string, cred vault.Credential, targets []Target, body string, check approvable) []Result {
	approve := check != nil
	ap, _ := s.gh.(Approver)
	out := make([]Result, len(targets))
	halt := "" // why the rest of the batch is not attempted
	writes := 0
	// pause waits out the spacing before a write: it returns why the batch must
	// stop, or "".
	pause := func() string {
		if writes > 0 && s.spacing > 0 {
			select {
			case <-time.After(s.spacing):
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			return "gofer ran out of time."
		}
		return ""
	}
	// granted is the grant check right before a write: why the batch must stop, or "".
	granted := func() string {
		if ctx.Err() != nil {
			return "gofer ran out of time."
		}
		if writes == 0 && !approve {
			return "" // Post read the grant just before
		}
		fresh, err := s.creds.WriteCredential(ctx, userID)
		switch {
		case errors.Is(err, vault.ErrSignInRequired) || errors.Is(err, vault.ErrNotFound):
			return "commenting was disconnected."
		case err != nil:
			return "gofer could not confirm commenting is still connected."
		case fresh.Version != cred.Version:
			// Disconnected and connected again (or refreshed) since the batch began:
			// the batch was approved under the grant it started with, so it never
			// carries on under another.
			return "commenting was reconnected while this batch ran."
		}
		return ""
	}
	notAttempted := func(i int) {
		out[i].Error = "Not attempted: " + halt
		if approve {
			out[i].ApproveError = "Not approved: " + halt
		}
	}
	for i, t := range targets {
		out[i].Target, out[i].Approve = t, approve
		if halt == "" {
			halt = pause()
		}
		if halt != "" {
			notAttempted(i)
			continue
		}
		if approve {
			// The comment is a Prow command with no commit: check the head (and the
			// rest) again right before it, not only before the batch.
			if _, err := check(t); err != nil {
				if msg := refusal(err); msg != "" {
					out[i].Error = "Not posted: " + msg
				} else {
					out[i].Error, halt = s.failure(ctx, userID, cred, "Not posted", err)
				}
				out[i].ApproveError = "Not approved: the comment was not posted."
				continue
			}
		}
		if halt = granted(); halt != "" {
			notAttempted(i)
			continue
		}
		writes++
		link, err := s.gh.Comment(ctx, cred.AccessToken, t.Repo, t.Number, expect(t), body)
		switch {
		case err == nil:
			out[i].Posted, out[i].CommentURL = true, link
		case errors.Is(err, ghcomment.ErrItemUnknown):
			out[i].Error = "Not posted: gofer cannot confirm which item " + t.Repo + " #" + strconv.Itoa(t.Number) + " is. Refresh the radar and select it again."
		case errors.Is(err, ghcomment.ErrItemChanged):
			out[i].Error = "Not posted: GitHub now has a different item at " + t.Repo + " #" + strconv.Itoa(t.Number) + "; not the item you checked."
		case errors.Is(err, ghcomment.ErrOutcomeUnknown):
			out[i].Unknown = true
			out[i].Error = "Unknown: GitHub's answer was lost, so this may have been posted. Check the item before posting again."
			var rl *ghcomment.RateLimitError
			if errors.As(err, &rl) {
				// The comment may exist, and GitHub also asked gofer to wait: the rest
				// of the batch waits too.
				halt = "GitHub is rate-limiting gofer. Try again in " + waitFor(rl) + "."
			}
		default:
			out[i].Error, halt = s.failure(ctx, userID, cred, "Not posted", err)
		}
		if !approve {
			continue
		}
		switch {
		case out[i].Unknown:
			out[i].ApproveError = "Not approved: gofer cannot tell whether the comment posted, so it did not approve."
			continue
		case !out[i].Posted:
			out[i].ApproveError = "Not approved: the comment was not posted."
			continue
		}
		if halt = pause(); halt != "" {
			out[i].ApproveError = "Not approved: " + halt
			continue
		}
		node, err := check(t)
		if err != nil {
			// The comment stands; only the approval is skipped.
			if msg := refusal(err); msg != "" {
				out[i].ApproveError = "Not approved: " + msg
			} else {
				out[i].ApproveError, halt = s.failure(ctx, userID, cred, "Not approved", err)
			}
			continue
		}
		if halt = granted(); halt != "" {
			out[i].ApproveError = "Not approved: " + halt
			continue
		}
		writes++
		// Addressed to the pull request the check just verified, never by repository
		// and number, which another pull request with the same revision could take.
		link, err = ap.Approve(ctx, cred.AccessToken, t.Repo, node, t.Head)
		switch {
		case err == nil:
			out[i].Approved, out[i].ReviewURL = true, link
		case errors.Is(err, ghcomment.ErrOutcomeUnknown):
			out[i].ApproveUnknown = true
			out[i].ApproveError = "Unknown: GitHub's answer was lost, so this pull request may have been approved. Check it on GitHub."
			var rl *ghcomment.RateLimitError
			if errors.As(err, &rl) {
				// The approval may exist, and GitHub also asked gofer to wait: the
				// rest of the batch waits too, as after an unknown comment.
				halt = "GitHub is rate-limiting gofer. Try again in " + waitFor(rl) + "."
			}
		default:
			out[i].ApproveError, halt = s.failure(ctx, userID, cred, "Not approved", err)
		}
	}
	return out
}

// failure words a write's error for the user, after the outcome word ("Not posted",
// "Not approved"), and, when the batch must stop, why the rest is not attempted: a
// 401 (which GitHub's check-token confirms before the grant is deleted:
// WriteRejected), scopes that are no longer exactly public_repo, or a rate limit.
func (s *Service) failure(ctx context.Context, userID string, cred vault.Credential, outcome string, err error) (msg, stop string) {
	var rl *ghcomment.RateLimitError
	switch {
	case errors.Is(err, ghcomment.ErrUnauthorized):
		s.creds.WriteRejected(context.WithoutCancel(ctx), userID, cred.Version)
		stop = "GitHub rejected gofer's access. Connect commenting again."
	case errors.Is(err, ghcomment.ErrTokenScopes):
		stop = scopesChanged(s.creds.WriteScopesChanged(context.WithoutCancel(ctx), userID, cred.Version))
	case errors.Is(err, ghcomment.ErrScopesUnknown):
		stop = scopesUnknown
	case errors.As(err, &rl):
		stop = "GitHub is rate-limiting gofer. Try again in " + waitFor(rl) + "."
	default:
		return describeAs(outcome, err), ""
	}
	return outcome + ": " + stop, stop
}

// waitFor words how long a rate limit asks gofer to wait.
func waitFor(rl *ghcomment.RateLimitError) string {
	switch {
	case rl.RetryAfter <= 0:
		return "a while"
	case rl.RetryAfter < time.Minute:
		return "a minute"
	}
	return rl.RetryAfter.Round(time.Minute).String()
}

// expect is what a target's identity (Target.Key, worklist.Identity), and the node an
// earlier check of the batch verified for it, say GitHub must serve at its repository
// and number for the write to go ahead.
func expect(t Target) ghcomment.Expect {
	id, typ, created := worklist.ParseIdentity(t.Key)
	e := ghcomment.Expect{IssueID: id, CreatedAt: created, NodeID: t.node}
	if typ != "" {
		pr := typ == worklist.TypePullRequest
		e.PullRequest = &pr
	}
	return e
}

// scopesChanged explains ghcomment.ErrTokenScopes. It says gofer's copy was deleted
// only when WriteScopesChanged confirmed it; otherwise (an OAuth grant, which gofer
// keeps so it can still revoke it, or a token whose deletion failed) the user is sent
// to Disconnect, which revokes or deletes it.
func scopesChanged(deleted bool) string {
	if deleted {
		return "your commenting token now has scopes beyond public_repo, so gofer wrote nothing and deleted its copy. Delete or narrow the token on GitHub, and connect again with a token that has only public_repo."
	}
	return "GitHub reports that gofer's commenting access now has scopes beyond public_repo, so gofer wrote nothing. Disconnect commenting on the radar, then connect again with only public_repo."
}

// scopesUnknown explains ghcomment.ErrScopesUnknown.
const scopesUnknown = "GitHub did not report what gofer's commenting access may do, so gofer could not confirm it is limited to public_repo and wrote nothing. Try again later."

// describe turns a posting error into words for the user.
func describe(err error) string { return describeAs("Not posted", err) }

// describeAs is describe with the outcome's own word ("Not posted", "Not created").
func describeAs(outcome string, err error) string {
	if msg := describeKnown(err); msg != "" {
		return outcome + ": " + msg
	}
	return outcome + ": " + strings.TrimPrefix(describeStatus(err), "Not posted: ")
}

// describeKnown words the refusals the user can act on, or "".
func describeKnown(err error) string {
	var ar *ghcomment.AppRestrictedError
	if errors.As(err, &ar) {
		org := "This repository's organization"
		if ar.Org != "" {
			org = "The " + ar.Org + " organization"
		}
		return org + " blocks OAuth apps it has not approved, including gofer's commenting app. Disconnect commenting and connect it with a personal access token instead (if this gofer allows tokens), or ask the organization to approve the app."
	}
	return ""
}

// describeStatus words any other posting error.
func describeStatus(err error) string {
	var se *ghcomment.StatusError
	switch {
	case errors.Is(err, ghcomment.ErrNotPublic):
		return "Not posted: the repository is not public, or GitHub would not show it."
	case errors.Is(err, ghcomment.ErrInvalidRepo):
		return "Not posted: not a repository gofer recognises."
	case errors.As(err, &se) && se.Status == http.StatusForbidden && se.Message != "":
		return "Not posted: GitHub refused: " + se.Message
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		return "Not posted: GitHub could not find the item, or your account cannot comment on it."
	case errors.As(err, &se) && se.Message != "":
		return "Not posted: " + se.Message
	}
	return "Not posted: " + err.Error()
}

// Mentions suggests logins assignable in repos, ranked by how many of them can
// assign each, then by login. Every count is against all the distinct repositories
// asked about (Selected), not just those that answered: a login gofer could not
// check somewhere carries that as Unknown. It reads with the user's read credential,
// at most MaxMentionRepos repositories, and caches each list for assigneeTTL.
func (s *Service) Mentions(ctx context.Context, userID string, repos []string) (Mentions, error) {
	repos = dedupe(repos)
	out := Mentions{Users: []Mention{}, Selected: len(repos)}
	if len(repos) > MaxMentionRepos {
		out.Unchecked = len(repos) - MaxMentionRepos
		repos = repos[:MaxMentionRepos]
	}
	if len(repos) == 0 {
		return out, nil
	}
	var token string // fetched only if a repository is not cached
	var tokenErr error
	var tokenOnce sync.Once
	getToken := func() (string, error) {
		tokenOnce.Do(func() {
			cred, err := s.creds.Credential(ctx, userID, "github", auth.VendRequest{})
			token, tokenErr = cred.AccessToken, err
		})
		return token, tokenErr
	}

	type answer struct {
		repo string
		c    cached
		err  error
	}
	answers := make([]answer, len(repos))
	sem := make(chan struct{}, mentionFetchers)
	var wg sync.WaitGroup
	for i, repo := range repos {
		if c, ok := s.cached(repo); ok {
			answers[i] = answer{repo: repo, c: c}
			continue
		}
		wg.Add(1)
		go func(i int, repo string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			tok, err := getToken()
			if err != nil {
				answers[i] = answer{repo: repo, err: err}
				return
			}
			logins, complete, err := s.gh.Assignees(ctx, tok, repo)
			if err != nil {
				answers[i] = answer{repo: repo, err: err}
				return
			}
			c := cached{logins: logins, complete: complete, at: s.now()}
			s.store(repo, c)
			answers[i] = answer{repo: repo, c: c}
		}(i, repo)
	}
	wg.Wait()

	type tally struct {
		login     string
		found     int
		truncated int // truncated lists that named it
	}
	counts := map[string]*tally{}
	answered := 0 // lists read, whole or cut
	for _, a := range answers {
		if a.err != nil {
			out.Failed = append(out.Failed, a.repo)
			continue
		}
		answered++
		if a.c.complete {
			out.Checked++
		} else {
			out.Truncated = append(out.Truncated, a.repo)
		}
		seen := map[string]bool{}
		for _, l := range a.c.logins {
			k := strings.ToLower(l)
			if seen[k] {
				continue
			}
			seen[k] = true
			t := counts[k]
			if t == nil {
				t = &tally{login: l}
				counts[k] = t
			}
			t.found++
			if !a.c.complete {
				t.truncated++
			}
		}
	}
	if answered == 0 && len(out.Failed) > 0 && errors.Is(tokenErr, vault.ErrSignInRequired) {
		return out, vault.ErrSignInRequired
	}
	// Not checked for everyone: lists that failed and repositories past the cap; a
	// cut list that did not name a login is unknown for that login too.
	notChecked := len(out.Failed) + out.Unchecked
	for _, t := range counts {
		out.Users = append(out.Users, Mention{
			Login:   t.login,
			Repos:   t.found,
			Unknown: notChecked + len(out.Truncated) - t.truncated,
		})
	}
	sort.Slice(out.Users, func(i, j int) bool {
		a, b := out.Users[i], out.Users[j]
		if a.Repos != b.Repos {
			return a.Repos > b.Repos
		}
		return strings.ToLower(a.Login) < strings.ToLower(b.Login)
	})
	return out, nil
}

func (s *Service) cached(repo string) (cached, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cache[strings.ToLower(repo)]
	if !ok || s.now().Sub(c.at) > assigneeTTL {
		return cached{}, false
	}
	return c, true
}

func (s *Service) store(repo string, c cached) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) >= maxCachedRepos {
		// Evict the stale first, then the oldest.
		var oldest string
		for k, v := range s.cache {
			if s.now().Sub(v.at) > assigneeTTL {
				delete(s.cache, k)
				continue
			}
			if oldest == "" || v.at.Before(s.cache[oldest].at) {
				oldest = k
			}
		}
		if len(s.cache) >= maxCachedRepos && oldest != "" {
			delete(s.cache, oldest)
		}
	}
	s.cache[strings.ToLower(repo)] = c
}

// dedupe drops empty and repeated (case-insensitive) names, keeping order.
func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		r = strings.TrimSpace(r)
		k := strings.ToLower(r)
		if r == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

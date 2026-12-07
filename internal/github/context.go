// Read-only context fetches for the assistive conversation: a discussion
// snapshot for the item under discussion, plus the lookups the conversation
// tools call (a file at a ref, a PR/issue's state, a search). Every call only
// ever GETs, with the user's vended credential, and only from public repositories:
// the public-only guard (visibility.go) refuses any other, whatever the token can
// see. gofer core never imports this client — only the agent runtime does.
package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Bounds on a fetched discussion snapshot, so a large thread cannot blow up the
// prompt. The client trims here; the converser frames the result as untrusted.
const (
	maxDiscussionBody     = 8 << 10 // description text kept
	maxCommentBody        = 2 << 10 // per-comment / per-review text kept
	maxDiscussionComments = 40      // most-recent comments/reviews kept
	maxChangedFiles       = 100     // changed file paths kept for a PR
)

// Bounds on the conversation tools' read-only lookups.
const (
	maxFileBytes     = 32 << 10 // decoded file text per read; a window, paged via offset
	maxSearchResults = 20       // search matches returned to the model
)

// Discussion is a bounded, read-only snapshot of an item's GitHub discussion:
// the description, recent comments, and — for a PR — reviews, inline review
// comments, changed file paths, and the head commit SHA.
type Discussion struct {
	// Author is the login that opened the issue or pull request, and
	// AuthorAssociation GitHub's author_association for it on this repository
	// (OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, FIRST_TIME_CONTRIBUTOR,
	// FIRST_TIMER, NONE), as the reading token sees it.
	Author            string
	AuthorAssociation string
	Body              string
	Comments          []Comment
	Reviews           []Review
	ReviewComments    []Comment
	ChangedFiles      []string
	HeadSHA           string
	BaseRef           string // the pull request's base branch
}

// Comment is one discussion or inline review comment.
type Comment struct {
	Author      string
	Association string // GitHub's author_association, where the API gives one
	Body        string
	At          time.Time
}

// Review is one PR review submission (state + optional summary body).
type Review struct {
	Author      string
	Association string // GitHub's author_association, where the API gives one
	State       string
	Body        string
	At          time.Time
}

// Discussion fetches a bounded snapshot of an item's discussion. The description
// comes from the issues endpoint (which serves both issues and PRs); comments,
// reviews, inline comments, changed files, and the head SHA are best-effort — a
// missing piece is not fatal, so a degraded snapshot is better than none.
func (c *Client) Discussion(ctx context.Context, token, repo string, number int, isPR bool) (Discussion, error) {
	var d Discussion
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return Discussion{}, err
	}

	// Description from the issues endpoint (works for both issues and PRs).
	issueBody, err := c.getIssue(ctx, token, repo, number)
	if err != nil {
		return Discussion{}, err
	}
	var issue struct {
		Body string `json:"body"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
		AuthorAssociation string `json:"author_association"`
	}
	if err := json.Unmarshal(issueBody, &issue); err != nil {
		return Discussion{}, err
	}
	d.Body = truncateRunes(issue.Body, maxDiscussionBody)
	if issue.User != nil {
		d.Author = issue.User.Login
	}
	d.AuthorAssociation = association(issue.AuthorAssociation)

	// Comments are best-effort: a missing discussion is not fatal.
	if body, err := c.get(ctx, token, fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100", repo, number)); err == nil {
		var raw []struct {
			Body string `json:"body"`
			User *struct {
				Login string `json:"login"`
			} `json:"user"`
			AuthorAssociation string    `json:"author_association"`
			CreatedAt         time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(body, &raw); err == nil {
			if len(raw) > maxDiscussionComments {
				raw = raw[len(raw)-maxDiscussionComments:] // keep the most recent
			}
			for _, cm := range raw {
				cc := Comment{Body: truncateRunes(cm.Body, maxCommentBody), At: cm.CreatedAt, Association: association(cm.AuthorAssociation)}
				if cm.User != nil {
					cc.Author = cm.User.Login
				}
				d.Comments = append(d.Comments, cc)
			}
		}
	}

	if !isPR {
		return d, nil
	}

	// The PR head commit, so the assistant reads changed files at the exact ref
	// the PR proposes rather than guessing a branch name. Best-effort but
	// important for fork PRs: the head *branch* lives on the contributor's fork
	// and does not resolve in this repo, whereas GitHub exposes the head *commit*
	// in the base repo — so the SHA is the reliable ref.
	body, err := c.getPull(ctx, token, repo, number)
	var refused *backstopError
	if errors.As(err, &refused) {
		return Discussion{}, err // the PR is another repository's: drop all of it
	}
	if err == nil {
		var pr struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.Unmarshal(body, &pr); err == nil {
			d.HeadSHA, d.BaseRef = pr.Head.SHA, pr.Base.Ref
		}
	}

	// PR review submissions: state + summary body. Best-effort.
	if body, err := c.get(ctx, token, fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", repo, number)); err == nil {
		var raw []struct {
			Body  string `json:"body"`
			State string `json:"state"`
			User  *struct {
				Login string `json:"login"`
			} `json:"user"`
			AuthorAssociation string    `json:"author_association"`
			SubmittedAt       time.Time `json:"submitted_at"`
		}
		if err := json.Unmarshal(body, &raw); err == nil {
			if len(raw) > maxDiscussionComments {
				raw = raw[len(raw)-maxDiscussionComments:] // keep the most recent
			}
			for _, rv := range raw {
				// Skip empty "commented" reviews: they are just containers for the
				// inline comments fetched below and carry no signal of their own.
				if strings.TrimSpace(rv.Body) == "" && strings.EqualFold(rv.State, "commented") {
					continue
				}
				r := Review{State: strings.ToLower(rv.State), Body: truncateRunes(rv.Body, maxCommentBody), At: rv.SubmittedAt, Association: association(rv.AuthorAssociation)}
				if rv.User != nil {
					r.Author = rv.User.Login
				}
				d.Reviews = append(d.Reviews, r)
			}
		}
	}

	// Inline review comments on the diff (path-prefixed). Best-effort.
	if body, err := c.get(ctx, token, fmt.Sprintf("/repos/%s/pulls/%d/comments?per_page=100", repo, number)); err == nil {
		var raw []struct {
			Body string `json:"body"`
			Path string `json:"path"`
			User *struct {
				Login string `json:"login"`
			} `json:"user"`
			AuthorAssociation string    `json:"author_association"`
			CreatedAt         time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(body, &raw); err == nil {
			if len(raw) > maxDiscussionComments {
				raw = raw[len(raw)-maxDiscussionComments:] // keep the most recent
			}
			for _, cm := range raw {
				text := cm.Body
				if cm.Path != "" {
					text = "[" + cm.Path + "] " + cm.Body
				}
				cc := Comment{Body: truncateRunes(text, maxCommentBody), At: cm.CreatedAt, Association: association(cm.AuthorAssociation)}
				if cm.User != nil {
					cc.Author = cm.User.Login
				}
				d.ReviewComments = append(d.ReviewComments, cc)
			}
		}
	}

	// Changed file paths are best-effort and low-risk (paths, not patch).
	if body, err := c.get(ctx, token, fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100", repo, number)); err == nil {
		var files []struct {
			Filename string `json:"filename"`
		}
		if err := json.Unmarshal(body, &files); err == nil {
			for i, f := range files {
				if i >= maxChangedFiles {
					break
				}
				d.ChangedFiles = append(d.ChangedFiles, f.Filename)
			}
		}
	}

	return d, nil
}

// truncateRunes caps s to at most max bytes without splitting a UTF-8 rune,
// appending a marker when it trims.
func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	t := s[:max]
	for len(t) > 0 && !utf8.ValidString(t) {
		t = t[:len(t)-1]
	}
	return t + "… (truncated)"
}

// FileContents reads a file from a repo at an optional ref (branch/tag/SHA;
// empty uses the default branch) and returns its decoded text, bounded to a
// maxFileBytes window starting at offset so the model can page through a file
// larger than one window. A path that resolves to a directory, a binary blob, or
// an unreadable object returns a short explanatory note rather than an error, so
// the assistant can react.
func (c *Client) FileContents(ctx context.Context, token, repo, path, ref string, offset int) (string, error) {
	raw, err := c.FileBytes(ctx, token, repo, path, ref)
	switch {
	case errors.Is(err, errNotAFile):
		return "(path is a directory, not a file)", nil
	case errors.Is(err, errNotText):
		return "(not a readable text file)", nil
	case err != nil:
		return "", err
	}
	if !utf8.Valid(raw) {
		return "(binary file omitted)", nil
	}
	return fileWindow(string(raw), offset), nil
}

// FileBytes errors: the path names a directory, or something GitHub does not serve
// as base64 file content (a submodule, a symlink, a file too large for the API).
var (
	errNotAFile = errors.New("path is a directory, not a file")
	errNotText  = errors.New("not a readable file")
)

// FileBytes reads one file's whole contents from a public repository at ref (the
// default branch when empty), through the public-only gate.
func (c *Client) FileBytes(ctx context.Context, token, repo, path, ref string) ([]byte, error) {
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return nil, err
	}
	// The path comes from the model: each segment is escaped on its own, and a "." or
	// ".." segment is refused, so the request names exactly the gated repository.
	var segs []string
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\x00") {
			return nil, fmt.Errorf("invalid path %q: use a path within the repository, without . or .. segments", path)
		}
		segs = append(segs, url.PathEscape(seg))
	}
	p := fmt.Sprintf("/repos/%s/contents/%s", repo, strings.Join(segs, "/"))
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	body, err := c.get(ctx, token, p)
	if err != nil {
		return nil, err
	}
	// A file responds with an object; a directory responds with a JSON array.
	var file struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(body, &file); err != nil {
		return nil, errNotAFile
	}
	if file.Type != "file" || file.Encoding != "base64" {
		return nil, errNotText
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("decode file contents: %w", err)
	}
	return raw, nil
}

// fileWindow returns the maxFileBytes-sized slice of text beginning at offset,
// aligned to UTF-8 boundaries and framed with markers that report the file's
// total size and the exact offset to request next, so the model can page through
// a file larger than one window. offset is clamped into range, so an
// out-of-range value from the model is harmless; a file that fits in one window
// from the start is returned verbatim with no markers.
func fileWindow(text string, offset int) string {
	total := len(text)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	for offset < total && !utf8.RuneStart(text[offset]) {
		offset++
	}
	end := offset + maxFileBytes
	if end > total {
		end = total
	}
	for end > offset && !utf8.ValidString(text[offset:end]) {
		end--
	}
	window := text[offset:end]
	if offset == 0 && end == total {
		return window
	}
	var b strings.Builder
	fmt.Fprintf(&b, "(file is %d bytes; showing %d-%d", total, offset, end)
	if end < total {
		fmt.Fprintf(&b, "; request offset %d to continue", end)
	}
	b.WriteString(")\n")
	if offset > 0 {
		b.WriteString("…\n")
	}
	b.WriteString(window)
	if end < total {
		b.WriteString("\n… (truncated; more below)")
	}
	return b.String()
}

// PullRequestStatus returns a pull request's current state (open/closed, merged
// or not, base/head, title) as a compact text summary.
func (c *Client) PullRequestStatus(ctx context.Context, token, repo string, number int) (string, error) {
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return "", err
	}
	body, err := c.getPull(ctx, token, repo, number)
	if err != nil {
		return "", err
	}
	var pr struct {
		Number   int        `json:"number"`
		State    string     `json:"state"`
		Merged   bool       `json:"merged"`
		MergedAt *time.Time `json:"merged_at"`
		Title    string     `json:"title"`
		Base     struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &pr); err != nil {
		return "", err
	}
	merged := "not merged"
	if pr.Merged {
		merged = "merged"
		if pr.MergedAt != nil {
			merged += " at " + pr.MergedAt.UTC().Format(time.RFC3339)
		}
	}
	summary := fmt.Sprintf("PR %s#%d %q: state=%s, %s, base=%s, head=%s",
		repo, pr.Number, pr.Title, pr.State, merged, pr.Base.Ref, pr.Head.Ref)
	if pr.Head.SHA != "" {
		summary += ", head commit=" + pr.Head.SHA
	}
	return summary + "\n" + pr.HTMLURL, nil
}

// IssueStatus returns an issue's (or PR's) current state as a compact summary.
func (c *Client) IssueStatus(ctx context.Context, token, repo string, number int) (string, error) {
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return "", err
	}
	body, err := c.getIssue(ctx, token, repo, number)
	if err != nil {
		return "", err
	}
	var is struct {
		Number      int        `json:"number"`
		State       string     `json:"state"`
		Title       string     `json:"title"`
		ClosedAt    *time.Time `json:"closed_at"`
		HTMLURL     string     `json:"html_url"`
		PullRequest *struct{}  `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &is); err != nil {
		return "", err
	}
	kind := "issue"
	if is.PullRequest != nil {
		kind = "pull request"
	}
	closed := ""
	if is.ClosedAt != nil {
		closed = ", closed at " + is.ClosedAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s %s#%d %q: state=%s%s\n%s", kind, repo, is.Number, is.Title, is.State, closed, is.HTMLURL), nil
}

// Search runs a GitHub issues/PRs search and returns the top matches as compact
// text. It accepts the full GitHub search syntax (e.g. "repo:owner/name otel"), and
// searches public repositories only (searchPage adds is:public).
//
// A GitHub App user token answers 422 to a query that does not say whether it wants
// issues or pull requests, so a query without is:issue, is:pr, is:pull-request,
// type:issue or type:pr runs twice, once for each, and the matches are merged by
// recency. Only the first page of each is read: the tool shows maxSearchResults, and
// GitHub's total_count gives the rest, so paging further would only spend the small
// search budget.
func (c *Client) Search(ctx context.Context, token, query string) (string, error) {
	variants := []string{query}
	if !hasTypeQualifier(query) {
		variants = []string{query + " is:issue", query + " is:pr"}
	}
	var items []searchItem
	total := 0
	for _, q := range variants {
		if !c.search.wait(ctx, 0) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			// The pause would outlast the run: sending now would only be refused.
			return "", fmt.Errorf("GitHub's search rate limit is used up for about %s, longer than this turn has left; try again later",
				c.search.resetIn().Round(time.Second))
		}
		sr, _, err := c.searchPage(ctx, token, q, 1, maxSearchResults)
		if err != nil {
			return "", err
		}
		items = append(items, sr.Items...)
		total += max(sr.TotalCount, len(sr.Items))
	}
	if len(items) == 0 {
		return "no matching issues or pull requests", nil
	}
	slices.SortStableFunc(items, func(a, b searchItem) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	var b strings.Builder
	shown := min(len(items), maxSearchResults)
	fmt.Fprintf(&b, "%d result(s) (showing %d):\n", total, shown)
	for _, it := range items[:shown] {
		repo := strings.TrimPrefix(it.RepositoryURL, defaultBaseURL+"/repos/")
		kind := "issue"
		if it.PullRequest != nil {
			kind = "PR"
		}
		fmt.Fprintf(&b, "- %s %s#%d %q [%s] %s\n", kind, repo, it.Number, it.Title, it.State, it.HTMLURL)
	}
	return b.String(), nil
}

// repoName is the only shape of "owner/name" the tarball fetch will put in a URL.
var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Tarball opens the gzip'd tar archive of a repository's source at ref (a branch,
// tag, or commit SHA; "" selects the default branch). It is how the conversation
// analyses a repository as a whole at a specific ref: GitHub's code search indexes
// default branches only. The caller bounds and unpacks the stream and must close it.
//
// GitHub answers with a redirect to a short-lived, pre-signed download URL on another
// host. net/http drops the Authorization header on that cross-host hop, so the user's
// token goes to the API host only. The pre-signed URL is itself a credential, so a
// transport error is returned WITHOUT the URL net/http would embed in it.
func (c *Client) Tarball(ctx context.Context, token, repo, ref string) (io.ReadCloser, error) {
	if !validRepo(repo) {
		return nil, fmt.Errorf("repo must be owner/name")
	}
	if ref != "" {
		for _, seg := range strings.Split(ref, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\x00\r\n \\") {
				return nil, fmt.Errorf("invalid ref %q", ref)
			}
		}
	}
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return nil, err
	}
	p := "/repos/" + repo + "/tarball"
	if ref != "" {
		for _, seg := range strings.Split(ref, "/") { // validated above
			p += "/" + url.PathEscape(seg)
		}
	}
	if unsafePath(p) { // the rule every other request passes through Client.get
		return nil, fmt.Errorf("invalid ref %q", ref)
	}
	return c.followArchive(ctx, token, c.baseURL+p)
}

// maxArchiveRedirects bounds the hops from the API to the archive.
const maxArchiveRedirects = 10

// followArchive fetches an archive, following its redirects one hop at a time (never
// Client.Do, which quotes a malformed Location in its error; see roundTrip). An
// API-host hop carries the token and is followed only to a repository that passes the
// public-only gate. A hop off the API origin (codeload) is a fresh request with no
// credential at all, so neither the hostname rule net/http applies nor a caller's
// headers decide where the token goes. No error carries a hop's URL: off the API host
// it is pre-signed, a credential in itself.
func (c *Client) followArchive(ctx context.Context, token, u string) (io.ReadCloser, error) {
	allowHTTP := strings.HasPrefix(c.baseURL, "http://")
	for hop := 0; ; hop++ {
		loc, err := url.Parse(u)
		if err != nil {
			return nil, fmt.Errorf("download archive: bad location")
		}
		_, onAPI := c.apiRelPath(loc)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("build archive request")
		}
		if onAPI {
			setHeaders(req, token)
		} else {
			if loc.Scheme != "https" && !(allowHTTP && loc.Scheme == "http") || loc.User != nil {
				return nil, fmt.Errorf("download archive: refusing the download location")
			}
			req.Header.Set("User-Agent", "gofer-agent")
		}
		// The shared client's timeout is sized for small JSON calls; an archive
		// download is bounded by the caller's context instead.
		resp, err := c.roundTrip(req, 0)
		if err != nil {
			if onAPI {
				return nil, fmt.Errorf("download archive: %w", err)
			}
			return nil, blobError(ctx, "archive", err)
		}
		if isRedirect(resp.StatusCode) {
			next, lerr := resp.Location()
			drain(resp)
			if lerr != nil {
				return nil, fmt.Errorf("download archive: redirect without a usable location")
			}
			if hop >= maxArchiveRedirects {
				return nil, fmt.Errorf("download archive: too many redirects")
			}
			if _, nextOnAPI := c.apiRelPath(next); nextOnAPI {
				if err := c.gateLocation(ctx, token, next, true); err != nil {
					return nil, err
				}
			}
			u = next.String()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			drain(resp)
			if resp.StatusCode == http.StatusNotFound {
				return nil, fmt.Errorf("repository or ref not found (status 404)")
			}
			return nil, fmt.Errorf("download archive: status %d", resp.StatusCode)
		}
		return resp.Body, nil
	}
}

// association keeps a GitHub author_association only when it is one GitHub
// defines: it reaches the model as a fact about the author, so a payload's other
// text never does.
func association(a string) string {
	switch a {
	case "OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE":
		return a
	}
	return ""
}

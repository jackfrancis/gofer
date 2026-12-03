package ghcomment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrIssueNotFound means the repository is public but GitHub has no issue or pull
// request with that number there (404), or it was deleted or moved (410, or a
// redirect, which gofer does not follow).
var ErrIssueNotFound = errors.New("no such issue or pull request")

// Issue is what Add Work reads of one issue or pull request (Client.Issue).
type Issue struct {
	// ID is GitHub's immutable issue ID (the issue JSON's "id", a pull request's
	// issue's), which identifies the item whatever path it is read at
	// (worklist.GitHubRef.IssueID): which item the path holds now, which its
	// repository and number alone do not say.
	ID          int64
	Repo        string // canonical owner/name, as GitHub answered
	Number      int
	Title       string
	URL         string // the item on github.com, https only ("" otherwise)
	State       string // "open" or "closed"
	StateReason string
	PullRequest bool
	Draft       bool
	Merged      bool
	Author      string
	// AuthorAvatar is the author's avatar_url as GitHub sent it (display only; the
	// caller admits only GitHub's avatar host).
	AuthorAvatar string
	Assignees    []string
	Labels       []IssueLabel
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Comments     int
}

// IssueLabel is one of an issue's labels.
type IssueLabel struct {
	Name  string
	Color string
}

// Issue reads issue or pull request number in repo with the user's read
// credential, after checking repo is public (ErrNotPublic otherwise). A number
// GitHub does not answer for is ErrIssueNotFound.
func (c *Client) Issue(ctx context.Context, token, repo string, number int) (Issue, error) {
	if number <= 0 {
		return Issue{}, ErrIssueNotFound
	}
	canon, err := c.PublicRepo(ctx, token, repo)
	if err != nil {
		return Issue{}, err
	}
	body, err := c.do(ctx, token, http.MethodGet, "/repos/"+canon+"/issues/"+strconv.Itoa(number), nil, http.StatusOK)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone ||
			(se.Status >= 300 && se.Status < 400)) {
			return Issue{}, ErrIssueNotFound
		}
		return Issue{}, err
	}
	var raw struct {
		ID            int64     `json:"id"`
		Number        int       `json:"number"`
		Title         string    `json:"title"`
		HTMLURL       string    `json:"html_url"`
		State         string    `json:"state"`
		StateReason   string    `json:"state_reason"`
		Draft         bool      `json:"draft"`
		CreatedAt     time.Time `json:"created_at"`
		UpdatedAt     time.Time `json:"updated_at"`
		Comments      int       `json:"comments"`
		RepositoryURL string    `json:"repository_url"`
		User          *struct {
			Login     string `json:"login"`
			AvatarURL string `json:"avatar_url"`
		} `json:"user"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		Labels []struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"labels"`
		PullRequest *struct {
			MergedAt *time.Time `json:"merged_at"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Issue{}, errors.New("github: unreadable issue")
	}
	// The issue must be the one asked for, in the repository just checked public.
	_, answered, _ := strings.Cut(raw.RepositoryURL, "/repos/")
	if raw.Number != number || !strings.EqualFold(answered, canon) || (raw.State != "open" && raw.State != "closed") {
		return Issue{}, errors.New("github: answered with another item")
	}
	out := Issue{
		ID: raw.ID, Repo: canon, Number: raw.Number, Title: raw.Title, State: raw.State, StateReason: raw.StateReason,
		CreatedAt: raw.CreatedAt, UpdatedAt: raw.UpdatedAt, Comments: raw.Comments,
	}
	if strings.HasPrefix(raw.HTMLURL, "https://") {
		out.URL = raw.HTMLURL
	}
	if raw.PullRequest != nil {
		out.PullRequest, out.Draft, out.Merged = true, raw.Draft, raw.PullRequest.MergedAt != nil
	}
	if raw.User != nil {
		out.Author, out.AuthorAvatar = raw.User.Login, raw.User.AvatarURL
	}
	for _, a := range raw.Assignees {
		out.Assignees = append(out.Assignees, a.Login)
	}
	for _, l := range raw.Labels {
		out.Labels = append(out.Labels, IssueLabel{Name: l.Name, Color: l.Color})
	}
	return out, nil
}

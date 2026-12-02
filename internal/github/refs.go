package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// ErrRefGone is returned by RefSummary for a reference that cannot be shown: its
// repository is not public, or the issue is not found (404) or was deleted (410). A
// stored summary of it should go. Any other error is transient, and a stored summary
// stands.
var ErrRefGone = errors.New("referenced item is not public or not found")

// RefGoneError is ErrRefGone for a reference GitHub redirected (a transfer) to an
// issue that then answered 404 or 410: Resolved names that destination, which passed
// the public-only gate, so the deletion is recorded against the issue that was
// actually gone, not only the address asked. A failure at the address asked, before
// any redirect, is plain ErrRefGone.
type RefGoneError struct {
	Resolved worklist.RefKey
}

func (e *RefGoneError) Error() string        { return ErrRefGone.Error() }
func (e *RefGoneError) Is(target error) bool { return target == ErrRefGone }

// RefSummary reads what the radar shows of a referenced issue or pull request
// (worklist.RefSummary), through the public-only gate like every per-repository
// call. The summary keeps the repository and number it was asked for, which is how
// the item names the reference. GitHub redirects a renamed or transferred one, which
// the gate follows only to a public repository; the summary then also records the
// repository and number GitHub answered for (Resolved), which is how the radar finds
// the item if it is on it.
func (c *Client) RefSummary(ctx context.Context, token string, ref worklist.RefKey) (worklist.RefSummary, error) {
	repo, err := c.gate(ctx, token, ref.Repo)
	if err != nil {
		return worklist.RefSummary{}, refErr(err)
	}
	body, err := c.getIssue(ctx, token, repo, ref.Number)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && se.at != nil && (se.status == http.StatusNotFound || se.status == http.StatusGone) {
			if r, n, ok := c.issueAt(ctx, token, se.at); ok {
				dest := worklist.RefKey{Repo: r, Number: n}
				if !strings.EqualFold(dest.Repo, ref.Repo) || dest.Number != ref.Number {
					return worklist.RefSummary{}, &RefGoneError{Resolved: dest}
				}
			}
		}
		return worklist.RefSummary{}, refErr(err)
	}
	var is struct {
		RepositoryURL string `json:"repository_url"`
		Number        int    `json:"number"`
		Title         string `json:"title"`
		State         string `json:"state"`
		StateReason   string `json:"state_reason"`
		Draft         bool   `json:"draft"`
		User          *struct {
			Login     string `json:"login"`
			AvatarURL string `json:"avatar_url"`
		} `json:"user"`
		Labels []struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"labels"`
		PullRequest *struct {
			MergedAt *string `json:"merged_at"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &is); err != nil {
		return worklist.RefSummary{}, err
	}
	s := worklist.RefSummary{Repo: ref.Repo, Number: ref.Number, Type: worklist.TypeIssue,
		Title: is.Title, State: is.State, StateReason: is.StateReason}
	if res := (worklist.RefKey{Repo: c.repoFromAPIURL(is.RepositoryURL), Number: is.Number}); res.Repo != "" && res.Number > 0 &&
		(!strings.EqualFold(res.Repo, ref.Repo) || res.Number != ref.Number) {
		s.Resolved = &res
	}
	if is.PullRequest != nil {
		s.Type = worklist.TypePullRequest
		s.Draft = is.Draft
		s.Merged = is.PullRequest.MergedAt != nil
	}
	if is.User != nil {
		s.Author, s.AuthorAvatar = is.User.Login, avatarPath(is.User.AvatarURL)
	}
	for _, l := range is.Labels {
		s.Labels = append(s.Labels, l.Name)
		if c := worklist.NormalizeLabelColor(l.Color); c != "" {
			if s.LabelColors == nil {
				s.LabelColors = map[string]string{}
			}
			s.LabelColors[l.Name] = c
		}
	}
	return s, nil
}

// refErr reports a refusal that means the reference cannot be shown as ErrRefGone:
// a repository that is not public, an issue or repository not found (404), or an
// issue deleted (410, GitHub's answer for an issue deleted from a repository the
// caller can read). The gate and get word both with their status; anything else (a
// 403, a timeout, an answer gofer could not judge) may pass, so it is returned as it
// is.
func refErr(err error) error {
	if msg := err.Error(); errors.Is(err, ErrNotPublic) || strings.Contains(msg, "status 404") || strings.Contains(msg, "status 410") {
		return ErrRefGone
	}
	return err
}

package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// ErrRefGone is returned by RefSummary for a reference that cannot be shown: its
// repository is not public, or the issue is not found. A stored summary of it should
// go. Any other error is transient, and a stored summary stands.
var ErrRefGone = errors.New("referenced item is not public or not found")

// RefSummary reads what the radar shows of a referenced issue or pull request
// (worklist.RefSummary), through the public-only gate like every per-repository
// call. The summary keeps the repository and number it was asked for, which is how
// the item names the reference; GitHub redirects a renamed or transferred one, and
// the gate follows only to a public repository.
func (c *Client) RefSummary(ctx context.Context, token string, ref worklist.RefKey) (worklist.RefSummary, error) {
	repo, err := c.gate(ctx, token, ref.Repo)
	if err != nil {
		return worklist.RefSummary{}, refErr(err)
	}
	body, err := c.getIssue(ctx, token, repo, ref.Number)
	if err != nil {
		return worklist.RefSummary{}, refErr(err)
	}
	var is struct {
		Title       string `json:"title"`
		State       string `json:"state"`
		StateReason string `json:"state_reason"`
		Draft       bool   `json:"draft"`
		User        *struct {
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
// a repository that is not public, or an issue or repository not found (404). The
// gate and get word a 404 with its status; anything else (a 403, a timeout, an answer
// gofer could not judge) may pass, so it is returned as it is.
func refErr(err error) error {
	if errors.Is(err, ErrNotPublic) || strings.Contains(err.Error(), "status 404") {
		return ErrRefGone
	}
	return err
}

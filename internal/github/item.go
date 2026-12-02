package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// ErrItemGone reports that GitHub definitely will not show an item the owner added
// by hand: its repository is private or not visible, or the item itself answers 404
// or 410 (deleted, or moved to another repository). Ingest retires the item; any
// other error says nothing about it.
var ErrItemGone = errors.New("the item is gone from GitHub, or no longer public")

// Item reads one issue or pull request the owner added to the radar by hand
// (worklist.WorkItem.AddedAt), through the public-only gate, and maps it as a search
// hit would be: the relationships its payload proves to viewer, with
// worklist.ReasonAdded beside them. Unlike a hit, another contributor's draft is
// returned: the owner asked for it by name. The item's ID comes from the repository
// GitHub answers with, so a renamed repository's item carries its new name.
func (c *Client) Item(ctx context.Context, token, repo string, number int, viewer string) (worklist.WorkItem, error) {
	if number <= 0 {
		return worklist.WorkItem{}, ErrItemGone
	}
	switch r := c.checkRepo(ctx, token, repo); r.verdict {
	case verdictPublic:
	case verdictPrivate, verdictInaccessible:
		if r.invalid {
			return worklist.WorkItem{}, ErrItemGone
		}
		// A 403 that is not a rate limit is a refusal of this token, not an answer
		// about the repository.
		if r.verdict == verdictInaccessible && r.status == http.StatusForbidden {
			return worklist.WorkItem{}, r.errFor(repo)
		}
		return worklist.WorkItem{}, ErrItemGone
	default:
		return worklist.WorkItem{}, r.errFor(repo)
	}
	body, err := c.getIssue(ctx, token, repo, number)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusGone) {
			return worklist.WorkItem{}, ErrItemGone
		}
		return worklist.WorkItem{}, err
	}
	var it searchItem
	if err := json.Unmarshal(body, &it); err != nil {
		return worklist.WorkItem{}, fmt.Errorf("read %s#%d: %w", repo, number, err)
	}
	if it.Number != number || it.repo() == "" {
		return worklist.WorkItem{}, fmt.Errorf("read %s#%d: GitHub answered with another item", repo, number)
	}
	reasons := reasonsFor(worklist.ReasonAdded, it, viewer)
	return it.workItem(reasons, time.Now().UTC()), nil
}

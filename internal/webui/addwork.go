package webui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Add Work: a text box at the top of the radar takes any GitHub issue or pull
// request (a link, or owner/repo#number), and gofer keeps it on the radar while it
// stays open, whether or not the searches that fill the radar find it. The web tier
// reads it once with the user's read credential (WorkFinder, over ghcomment), so
// only an open item on a public repository is stored, then stores it
// (worklist.AddItem) and asks for a refresh, as Unhide does, which fills in its
// signals and score. Ingest reads added items directly from then on (agent.readAdded).

// WorkFinder reads one issue or pull request on a public repository as the user
// (comment.Finder). Without one the radar offers no Add Work.
type WorkFinder interface {
	FindWork(ctx context.Context, userID, repo string, number int) (ghcomment.Issue, error)
}

// UseWorkFinder turns on Add Work.
func (h *Handler) UseWorkFinder(f WorkFinder) { h.finder = f }

const (
	// maxWorkRefBytes bounds what the Add Work box reads (a long link is still far
	// shorter).
	maxWorkRefBytes = 512
	// addTimeout bounds the GitHub read behind one Add Work.
	addTimeout = 20 * time.Second
	// avatarURLPrefix is GitHub's avatar host, as an avatar_url names it.
	avatarURLPrefix = "https://avatars.githubusercontent.com/"
)

// addWorkEnabled reports whether the radar offers Add Work to user: a finder is
// configured and the user signed in with GitHub, whose items the radar holds.
func (h *Handler) addWorkEnabled(provider string) bool {
	return h.finder != nil && provider == "github"
}

// parseWorkRef reads what the Add Work box names: a github.com link to an issue or
// pull request (anything after its number, a query or a fragment is ignored), or
// owner/repo#number. ok is false for anything else.
func parseWorkRef(s string) (repo string, number int, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxWorkRefBytes {
		return "", 0, false
	}
	if owner, rest, found := strings.Cut(s, "#"); found && !strings.Contains(owner, "://") && !strings.HasPrefix(owner, "github.com/") && !strings.HasPrefix(owner, "www.github.com/") {
		return checkWorkRef(owner, rest)
	}
	u := s
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	for _, p := range []string{"https://", "http://"} {
		if strings.HasPrefix(strings.ToLower(u), p) {
			u = u[len(p):]
			break
		}
	}
	host, path, _ := strings.Cut(u, "/")
	if h := strings.ToLower(host); h != "github.com" && h != "www.github.com" {
		return "", 0, false
	}
	parts := strings.Split(path, "/")
	if len(parts) < 4 {
		return "", 0, false
	}
	switch parts[2] {
	case "issues", "pull", "pulls":
	default:
		return "", 0, false
	}
	return checkWorkRef(parts[0]+"/"+parts[1], parts[3])
}

// checkWorkRef validates an owner/name and an issue number.
func checkWorkRef(repo, num string) (string, int, bool) {
	if !ghcomment.ValidRepo(repo) || num == "" || len(num) > 10 || num[0] == '0' {
		return "", 0, false
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return repo, n, true
}

// addedItem maps what GitHub showed of an issue or pull request to the item Add
// Work stores: its GitHub fields, the relationships its payload proves to login (the
// signed-in user's GitHub handle, "" when unknown), and its labels. GitHub's update
// time is left out of its GitHub fields, so the refresh that follows always writes its
// own read; it is kept as the version the owner saw open (AddedSeen), which ingest
// compares GitHub states with.
func addedItem(is ghcomment.Issue, login string) worklist.WorkItem {
	typ := worklist.TypeIssue
	if is.PullRequest {
		typ = worklist.TypePullRequest
	}
	reasons := []worklist.Reason{worklist.ReasonAdded}
	if login != "" {
		if strings.EqualFold(is.Author, login) {
			reasons = append(reasons, worklist.ReasonAuthor)
		}
		for _, a := range is.Assignees {
			if strings.EqualFold(a, login) {
				reasons = append(reasons, worklist.ReasonAssignee)
				break
			}
		}
	}
	var labels []string
	var colors map[string]string
	for _, l := range is.Labels {
		labels = append(labels, l.Name)
		if c := worklist.NormalizeLabelColor(l.Color); c != "" {
			if colors == nil {
				colors = map[string]string{}
			}
			colors[l.Name] = c
		}
	}
	link := is.URL
	if link == "" {
		kind := "issues"
		if is.PullRequest {
			kind = "pull"
		}
		link = "https://github.com/" + is.Repo + "/" + kind + "/" + strconv.Itoa(is.Number)
	}
	return worklist.WorkItem{
		ID:     worklist.GitHubItemID(is.Repo, is.Number),
		Source: "github",
		Type:   typ,
		GitHub: worklist.GitHubRef{
			IssueID:      is.ID, // its identity from the start, before any refresh
			Number:       is.Number,
			Repo:         is.Repo,
			Title:        is.Title,
			URL:          link,
			State:        is.State,
			StateReason:  is.StateReason,
			Draft:        is.Draft && is.PullRequest,
			Merged:       is.Merged,
			Author:       is.Author,
			AuthorAvatar: avatarPathOf(is.AuthorAvatar),
			LabelColors:  colors,
		},
		// The issue ID and creation time are the item's identity (worklist.Identity):
		// AddItem compares them with the row stored at the path.
		Signals:   worklist.Signals{Reasons: reasons, Labels: labels, OpenedAt: is.CreatedAt.UTC()},
		AddedSeen: is.UpdatedAt,
	}
}

// avatarPathOf reduces an avatar_url to its path on GitHub's avatar host, or "".
func avatarPathOf(avatarURL string) string {
	rest, ok := strings.CutPrefix(avatarURL, avatarURLPrefix)
	if !ok {
		return ""
	}
	path, _, _ := strings.Cut(rest, "?")
	return worklist.NormalizeAvatarPath(path)
}

// addFailure names, for the radar's notice (addNotices), why reading the item
// failed.
func addFailure(err error) string {
	var rl *ghcomment.RateLimitError
	switch {
	case errors.Is(err, ghcomment.ErrNotPublic), errors.Is(err, ghcomment.ErrIssueNotFound), errors.Is(err, ghcomment.ErrInvalidRepo):
		return "notfound"
	case errors.Is(err, vault.ErrSignInRequired), errors.Is(err, vault.ErrNotFound), errors.Is(err, ghcomment.ErrUnauthorized):
		return "signin"
	case errors.As(err, &rl):
		return "ratelimited"
	}
	return "error"
}

// addNotices are the radar's words for each Add Work outcome (the add query
// parameter); %s is the item, as owner/repo#number or as the user typed it.
var addNotices = map[string]string{
	"new":         "Added %s to your radar. gofer is reading it from GitHub; it is ranked once that refresh finishes.",
	"returned":    "%s is back on your radar. gofer is reading it from GitHub; it is ranked once that refresh finishes.",
	"kept":        "%s is already on your radar. gofer will now keep it there while it is open.",
	"already":     "%s is already on your radar.",
	"hidden":      "%s is in your hidden items. Unhide it there to bring it back.",
	"reopened":    "%s is open again and back in your hidden items. Unhide it there to bring it back.",
	"full":        "You already added " + strconv.Itoa(worklist.MaxAddedItems) + " open items, the most gofer tracks by hand. %s was not added.",
	"invalid":     "Paste a GitHub issue or pull request link, or type owner/repo#number.",
	"notfound":    "gofer could not find %s on a public repository. gofer works with public repositories only.",
	"closed":      "%s is closed. Add Work takes open issues and pull requests.",
	"signin":      "gofer could not read GitHub for you. Sign in again, then add %s.",
	"ratelimited": "GitHub's rate limit stopped gofer reading %s. Try again in a few minutes.",
	"error":       "gofer could not read %s from GitHub. Try again.",
	"store":       "gofer could not save %s. Nothing was added; try again.",
}

// addSucceeded names the outcomes that leave the item on the radar.
var addSucceeded = map[string]bool{"new": true, "returned": true, "kept": true, "already": true, "hidden": true, "reopened": true}

// addWorkNotice returns the radar's notice for the Add Work outcome in the query,
// whether it is a failure (the box is then refilled with the item, AddWorkRef), and
// the text to refill it with.
func addWorkNotice(q url.Values) (notice string, failed bool, refill string) {
	code := q.Get("add")
	words, ok := addNotices[code]
	if !ok {
		return "", false, ""
	}
	ref := strings.TrimSpace(q.Get("ref"))
	if len(ref) > maxWorkRefBytes {
		ref = ""
	}
	name := ref
	if name == "" {
		name = "that item"
		if strings.HasPrefix(words, "%s") {
			name = "That item"
		}
	}
	notice = strings.ReplaceAll(words, "%s", name)
	if addSucceeded[code] {
		return notice, false, ""
	}
	return notice, true, ref
}

// addPinned names the outcomes whose item the radar pins above the ranked list
// (addedPin) in place of the notice: the add put it on the radar. Every other
// success leaves the item where it was, and its notice links its thread.
var addPinned = map[string]bool{"new": true, "returned": true}

// addedItemID is the work item ID of the item a successful Add Work outcome in the
// query names (its ref, which AddWork writes as GitHub's owner/repo#number, the ID
// AddItem stored it under), whether the radar pins it, or "" for none.
func addedItemID(q url.Values) (id string, pin bool) {
	code := q.Get("add")
	if !addSucceeded[code] {
		return "", false
	}
	repo, number, ok := parseWorkRef(q.Get("ref"))
	if !ok {
		return "", false
	}
	return worklist.GitHubItemID(repo, number), addPinned[code]
}

// addedPin applies the Add Work outcome in q to the radar's data, given res, the
// radar as read, and inScope, which reports whether the page's filters select an
// item. An item the add put on the radar is pinned above the ranked list for this
// page (AddedPin), whatever the filters select, in place of the notice: moved there,
// not copied, from the ranked list or the Waiting section, so it is shown once. One
// the filters leave out is no bulk action's to take (AddedPinUnscoped). An item
// already stored keeps the notice, which links its thread (AddWorkThread). An item
// the radar no longer lists (a refresh retired it since) keeps the notice alone.
func addedPin(data *pageData, q url.Values, res worklist.Resolution, inScope func(worklist.WorkItem) bool) {
	id, pin := addedItemID(q)
	if id == "" {
		return
	}
	for _, sec := range []struct {
		items  []worklist.WorkItem
		ranked bool
	}{{res.Items, true}, {res.Waiting, false}, {res.Hidden, false}} {
		i := slices.IndexFunc(sec.items, func(it worklist.WorkItem) bool { return it.ID == id })
		if i < 0 {
			continue
		}
		it := sec.items[i]
		if !pin || !it.OnRadar() || it.IsHidden() {
			data.AddWorkThread = it.ID
			return
		}
		data.AddWorkNotice = ""
		data.AddedPin = &it
		data.AddedPinUnscoped = !inScope(it)
		data.AddedPinRanked = sec.ranked && !data.AddedPinUnscoped
		others := func(w worklist.WorkItem) bool { return w.ID != id }
		data.Items = filterItems(data.Items, others)
		data.Waiting = filterItems(data.Waiting, others)
		return
	}
}

// filterItems returns the items keep accepts, in a new slice: items may be the
// Resolution's own, which the rest of the render reads.
func filterItems(items []worklist.WorkItem, keep func(worklist.WorkItem) bool) []worklist.WorkItem {
	var out []worklist.WorkItem
	for _, it := range items {
		if keep(it) {
			out = append(out, it)
		}
	}
	return out
}

// AddWork handles POST /items/add (Add Work): it reads the item the form's "ref"
// names from GitHub as the user, stores it when it is an open issue or pull request
// on a public repository (worklist.AddItem, in one store update), asks for a
// refresh when the item needs filling in, and redirects to the radar with the
// outcome (addNotices). Same-origin only.
func (h *Handler) AddWork(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if !h.addWorkEnabled(user.Provider) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	raw := strings.TrimSpace(r.PostFormValue("ref"))
	repo, number, ok := parseWorkRef(raw)
	if !ok {
		if len(raw) > maxWorkRefBytes {
			raw = ""
		}
		addRedirect(w, r, "invalid", raw)
		return
	}
	ref := repo + "#" + strconv.Itoa(number)
	ctx, cancel := context.WithTimeout(r.Context(), addTimeout)
	is, err := h.finder.FindWork(ctx, user.ID, repo, number)
	cancel()
	if err != nil {
		addRedirect(w, r, addFailure(err), ref)
		return
	}
	ref = is.Repo + "#" + strconv.Itoa(is.Number)
	if is.State != "open" {
		addRedirect(w, r, "closed", ref)
		return
	}
	fresh := addedItem(is, user.Login)
	at := h.now().UTC()
	var outcome worklist.AddOutcome
	err = h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var out []worklist.WorkItem
		out, outcome = worklist.AddItem(current, fresh, at)
		return out, nil
	})
	if err != nil {
		addRedirect(w, r, "store", ref)
		return
	}
	code := map[worklist.AddOutcome]string{
		worklist.AddNew: "new", worklist.AddReturned: "returned", worklist.AddKept: "kept",
		worklist.AddAlready: "already", worklist.AddHidden: "hidden", worklist.AddHiddenReopened: "reopened",
		worklist.AddFull: "full",
	}[outcome]
	if outcome == worklist.AddNew || outcome == worklist.AddReturned {
		// The item has no signals or score yet; a refresh fills it in, the next one
		// if a run is already in flight (it may have read the store before this).
		if f, ok := h.pipeline.(FollowUpRefresher); ok {
			_ = f.RefreshFollowUp(r.Context(), user.ID)
		} else {
			_ = h.pipeline.Refresh(r.Context(), user.ID)
		}
	}
	addRedirect(w, r, code, ref)
}

// addRedirect returns to the radar with an Add Work outcome.
func addRedirect(w http.ResponseWriter, r *http.Request, code, ref string) {
	q := url.Values{"add": {code}}
	if ref != "" {
		q.Set("ref", ref)
	}
	http.Redirect(w, r, "/?"+q.Encode(), http.StatusSeeOther)
}

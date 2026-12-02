package worklist

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// An item's REFERENCES are the other issues and pull requests it refers to: in its
// body (GitHubRef.BodyRefs, found by the refresh from the search hit) and in its
// comments and reviews (GitHubRef.CommentRefs, found by enrich from the timeline it
// reads anyway). The radar shows them attached to the item, as context: they never
// change its rank, and a reference does not join the worklist by being referenced.
//
// A referenced item that is on the radar is shown as its own row. One that is not is
// shown from the details enrich last read of it (GitHubRef.RefInfo), read-only. A
// reference enrich could not confirm public has no details and is not shown.
//
// Each of the three fields is kept like the CI summary (KeepReferences): a
// write-back that carries none keeps the stored one, so a pass that did not derive
// it never restores the copy it read. Only the refresh sends BodyRefs and only
// enrich CommentRefs and RefInfo; RefInfo carries only what that enrich read, and
// the merge folds it into the stored details per reference.

// Bounds on stored references (RunPolicy.Apply, BoundReferences).
const (
	// MaxRefs bounds each list of references (BodyRefs, CommentRefs).
	MaxRefs = 20
	// MaxRefInfo bounds the details kept: one per reference of both lists.
	MaxRefInfo = 2 * MaxRefs
	// MaxRefTitleBytes bounds a referenced item's stored title.
	MaxRefTitleBytes = 512
	// MaxRefLabels and MaxRefLabelBytes bound a referenced item's stored labels.
	MaxRefLabels     = 20
	MaxRefLabelBytes = 100
	// maxRefNumber bounds an issue number read from text (GitHub's are far smaller).
	maxRefNumber = 1 << 30
)

// RefKey names an issue or pull request by repository ("owner/name") and number.
type RefKey struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

// ID is the work item ID the reference has on the worklist, as ingest names items.
func (k RefKey) ID() string { return "github:" + k.Repo + "#" + strconv.Itoa(k.Number) }

// key is the reference's identity: GitHub repository names ignore case.
func (k RefKey) key() string { return RefIndexKey(k.ID()) }

// RefIndexKey is the key under which an item is found by reference: its ID,
// ignoring case, as GitHub repository names do.
func RefIndexKey(id string) string { return strings.ToLower(id) }

// RefList is the references found in one source of an item.
type RefList struct {
	// Refs lists each reference once, in the order the source first names it, at most
	// MaxRefs. Empty means the source names none.
	Refs []RefKey `json:"refs"`
	// Partial says the source was not read whole (a timeline longer than enrich
	// reads): the merge then adds the stored references to the ones found, rather
	// than forget those the unread part may still hold. Never stored.
	Partial bool `json:"partial,omitempty"`
}

// RefSummary is what enrich last read of a referenced issue or pull request, for a
// row that shows it read-only.
type RefSummary struct {
	Repo         string            `json:"repo"`
	Number       int               `json:"number"`
	Type         ItemType          `json:"type"`
	Title        string            `json:"title"`
	State        string            `json:"state"`
	StateReason  string            `json:"state_reason,omitempty"`
	Draft        bool              `json:"draft,omitempty"`
	Merged       bool              `json:"merged,omitempty"`
	Author       string            `json:"author,omitempty"`
	AuthorAvatar string            `json:"author_avatar,omitempty"`
	Labels       []string          `json:"labels,omitempty"`
	LabelColors  map[string]string `json:"label_colors,omitempty"`
	// Gone travels only in a write-back, never stored: enrich found the reference
	// cannot be shown (missing, or not confirmed public), so its stored details go.
	Gone bool `json:"gone,omitempty"`
}

// Ref is the reference the summary describes.
func (s RefSummary) Ref() RefKey { return RefKey{Repo: s.Repo, Number: s.Number} }

// URL is the referenced item's page on GitHub, built from its repository and number
// (never a stored URL), or "" when the repository is not a valid name.
func (s RefSummary) URL() string {
	if !validRepoName(s.Repo) || s.Number <= 0 {
		return ""
	}
	kind := "issues"
	if s.Type == TypePullRequest {
		kind = "pull"
	}
	return "https://github.com/" + s.Repo + "/" + kind + "/" + strconv.Itoa(s.Number)
}

// Item is the summary as a work item, for the templates that render one (state icon,
// author, labels). It is never stored, has no gofer metadata, and is not on the
// worklist.
func (s RefSummary) Item() WorkItem {
	return WorkItem{
		ID:     s.Ref().ID(),
		Source: "github",
		Type:   s.Type,
		GitHub: GitHubRef{
			Number: s.Number, Repo: s.Repo, Title: s.Title, URL: s.URL(), State: s.State,
			StateReason: s.StateReason, Draft: s.Draft, Merged: s.Merged,
			Author: s.Author, AuthorAvatar: s.AuthorAvatar, LabelColors: s.LabelColors,
		},
		Signals: Signals{Labels: s.Labels},
	}
}

// References returns the item's references, body first, each once (by repository,
// ignoring case, and number).
func (g GitHubRef) References() []RefKey {
	var out []RefKey
	seen := map[string]bool{}
	for _, l := range []*RefList{g.BodyRefs, g.CommentRefs} {
		if l == nil {
			continue
		}
		for _, r := range l.Refs {
			if k := r.key(); !seen[k] {
				seen[k] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// RefSummaryFor returns the stored details of reference r, if any.
func (g GitHubRef) RefSummaryFor(r RefKey) (RefSummary, bool) {
	k := r.key()
	for _, s := range g.RefInfo {
		if s.Ref().key() == k {
			return s, true
		}
	}
	return RefSummary{}, false
}

// KeepReferences settles an item's references in a write-back's merge (stored is the
// zero item for a new one). A list the write-back does not carry is kept from the
// store; a partial CommentRefs (Partial) is joined with the stored one, the found
// references first. The details the write-back carries replace the stored details
// of the same references, and a Gone entry removes them; then only details of a
// reference either list still names are kept, in the lists' order.
func KeepReferences(incoming *WorkItem, stored WorkItem) {
	g, s := &incoming.GitHub, stored.GitHub
	if g.BodyRefs == nil {
		g.BodyRefs = cloneRefList(s.BodyRefs)
	}
	switch {
	case g.CommentRefs == nil:
		g.CommentRefs = cloneRefList(s.CommentRefs)
	case g.CommentRefs.Partial:
		joined := &RefList{Refs: slices.Clone(g.CommentRefs.Refs)}
		if s.CommentRefs != nil {
			joined.Refs = append(joined.Refs, s.CommentRefs.Refs...)
		}
		joined.Refs = dedupeRefs(joined.Refs, MaxRefs)
		g.CommentRefs = joined
	}
	if g.BodyRefs != nil {
		g.BodyRefs.Partial = false
	}
	if g.CommentRefs != nil {
		g.CommentRefs.Partial = false
	}
	info := make(map[string]RefSummary, len(s.RefInfo)+len(g.RefInfo))
	for _, r := range s.RefInfo {
		info[r.Ref().key()] = r
	}
	for _, r := range g.RefInfo {
		if r.Gone {
			delete(info, r.Ref().key())
			continue
		}
		info[r.Ref().key()] = r
	}
	var kept []RefSummary
	for _, r := range g.References() {
		if v, ok := info[r.key()]; ok && len(kept) < MaxRefInfo {
			v.Gone = false
			kept = append(kept, cloneRefSummary(v))
		}
	}
	g.RefInfo = kept
}

// BoundReferences holds a write-back's references to the stored bounds: each list
// to MaxRefs valid references, each once; the details to MaxRefInfo valid entries
// with bounded titles and labels, and colors and avatars only in the forms the page
// admits. Called by RunPolicy.Apply on every write-back.
func BoundReferences(g *GitHubRef) {
	for _, l := range []**RefList{&g.BodyRefs, &g.CommentRefs} {
		if *l == nil {
			continue
		}
		b := &RefList{Partial: (*l).Partial, Refs: []RefKey{}}
		for _, r := range (*l).Refs {
			if validRefKey(r) {
				b.Refs = append(b.Refs, r)
			}
		}
		b.Refs = dedupeRefs(b.Refs, MaxRefs)
		*l = b
	}
	if g.RefInfo == nil {
		return
	}
	var out []RefSummary
	seen := map[string]bool{}
	for _, r := range g.RefInfo {
		if len(out) >= MaxRefInfo {
			break
		}
		k := r.Ref().key()
		if !validRefKey(r.Ref()) || seen[k] {
			continue
		}
		seen[k] = true
		if r.Gone {
			out = append(out, RefSummary{Repo: r.Repo, Number: r.Number, Gone: true})
			continue
		}
		b := RefSummary{Repo: r.Repo, Number: r.Number, Type: TypeIssue,
			Title: truncateUTF8(r.Title, MaxRefTitleBytes), Draft: r.Draft, Merged: r.Merged,
			Author: truncateUTF8(r.Author, 64), AuthorAvatar: NormalizeAvatarPath(r.AuthorAvatar)}
		if r.Type == TypePullRequest {
			b.Type = TypePullRequest
		} else {
			b.Draft, b.Merged = false, false
		}
		switch r.State {
		case "open", "closed":
			b.State = r.State
		default:
			b.State = "open"
		}
		b.StateReason = truncateUTF8(r.StateReason, 32)
		for _, l := range r.Labels {
			if len(b.Labels) >= MaxRefLabels {
				break
			}
			l = truncateUTF8(l, MaxRefLabelBytes)
			if l == "" || slices.Contains(b.Labels, l) {
				continue
			}
			b.Labels = append(b.Labels, l)
			if c := NormalizeLabelColor(r.LabelColors[l]); c != "" {
				if b.LabelColors == nil {
					b.LabelColors = map[string]string{}
				}
				b.LabelColors[l] = c
			}
		}
		out = append(out, b)
	}
	g.RefInfo = out
}

// validRefKey reports whether r names a repository GitHub could have and a positive
// issue number.
func validRefKey(r RefKey) bool {
	return validRepoName(r.Repo) && r.Number > 0 && r.Number < maxRefNumber
}

// repoNameRE is GitHub's repository name shape, "owner/name".
var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// validRepoName reports whether repo is "owner/name" as GitHub names repositories.
func validRepoName(repo string) bool {
	if !repoNameRE.MatchString(repo) {
		return false
	}
	_, name, _ := strings.Cut(repo, "/")
	return name != "." && name != ".."
}

// dedupeRefs returns refs with each reference once (the first spelling kept), at
// most limit.
func dedupeRefs(refs []RefKey, limit int) []RefKey {
	out := make([]RefKey, 0, min(len(refs), limit))
	seen := map[string]bool{}
	for _, r := range refs {
		if len(out) >= limit {
			break
		}
		if k := r.key(); !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	return out
}

func cloneRefList(l *RefList) *RefList {
	if l == nil {
		return nil
	}
	return &RefList{Refs: slices.Clone(l.Refs), Partial: l.Partial}
}

func cloneRefSummary(s RefSummary) RefSummary {
	s.Labels = slices.Clone(s.Labels)
	s.LabelColors = maps.Clone(s.LabelColors)
	return s
}

// Patterns ParseReferences reads. Go's regexp has no lookbehind, so the character
// before a short reference is matched (and kept out of the reference).
var (
	refURLRE   = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})/(?:issues|pull)/([0-9]{1,10})`)
	refCrossRE = regexp.MustCompile(`(?:^|[^\w/.#&-])([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})#([0-9]{1,10})\b`)
	refLocalRE = regexp.MustCompile(`(?:^|[^\w/.#&-])#([0-9]{1,10})\b`)
)

// ParseReferences returns the issues and pull requests text refers to, in the order
// it first names them, each once and at most MaxRefs: GitHub links to an issue or
// pull request, "owner/name#N", and "#N" (an item of repo). Quoted lines, fenced
// code and code spans are skipped, as Mentions skips them: a quote is someone else's
// words, and code is not a reference. The item itself (repo#number) is left out.
func ParseReferences(text, repo string, number int) []RefKey {
	var found []RefKey
	add := func(owner, name, n string) {
		v, err := strconv.Atoi(n)
		if err != nil || v <= 0 || v >= maxRefNumber {
			return
		}
		r := RefKey{Repo: owner + "/" + name, Number: v}
		if owner == "" {
			r.Repo = repo
		}
		if !validRefKey(r) || (strings.EqualFold(r.Repo, repo) && r.Number == number) {
			return
		}
		found = append(found, r)
	}
	type match struct {
		at               int
		owner, name, num string
	}
	for _, line := range proseLines(text) {
		var ms []match
		sub := func(m []int, i int) string { return line[m[2*i]:m[2*i+1]] }
		for _, m := range refURLRE.FindAllStringSubmatchIndex(line, -1) {
			ms = append(ms, match{m[0], sub(m, 1), sub(m, 2), sub(m, 3)})
		}
		// A link is read once: blank it before looking for the short forms, which a
		// link's own text (a fragment, a path) could otherwise match. Blanking keeps
		// every offset.
		line = refURLRE.ReplaceAllStringFunc(line, func(s string) string { return strings.Repeat(" ", len(s)) })
		for _, m := range refCrossRE.FindAllStringSubmatchIndex(line, -1) {
			ms = append(ms, match{m[2], sub(m, 1), sub(m, 2), sub(m, 3)})
		}
		for _, m := range refLocalRE.FindAllStringSubmatchIndex(line, -1) {
			ms = append(ms, match{m[2], "", "", sub(m, 1)})
		}
		slices.SortStableFunc(ms, func(a, b match) int { return a.at - b.at })
		for _, m := range ms {
			add(m.owner, m.name, m.num)
		}
		if len(found) >= 4*MaxRefs {
			break // enough to fill the bound after duplicates go
		}
	}
	return dedupeRefs(found, MaxRefs)
}

// proseLines returns text's lines outside fenced code and quotes, with code spans
// blanked: the words written there, not quoted or shown as code.
func proseLines(text string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(t, ">") {
			continue
		}
		out = append(out, stripCodeSpans(line))
	}
	return out
}

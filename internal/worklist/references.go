package worklist

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/net/html"
)

// An item's REFERENCES are the other issues and pull requests it refers to: in its
// body (GitHubRef.BodyRefs, found by the refresh from the search hit) and in its
// comments and reviews (GitHubRef.CommentRefs, found by enrich from the timeline it
// reads anyway). The radar shows them attached to the item, as context: they never
// change its rank, and a reference does not join the worklist by being referenced.
//
// A referenced item that is on the radar is shown as its own row; one the owner hid
// is not shown at all. One that is not on the radar is shown from the details enrich
// last read of it (GitHubRef.RefInfo), read-only, and only under an item on the
// radar, which enrich keeps current. A reference enrich could not confirm public, or
// found deleted, has no details (Gone) and is not shown.
//
// Every attempt enrich makes to check a reference is recorded with its time
// (RefSummary.TriedAt), whatever it found, a lookup that failed or ran out of time
// included, and enrich tries the references tried longest ago first, so a bounded
// pass still reaches every reference in turn. What decides whether details show is
// the last conclusive check apart (RefSummary.CheckedAt: details read, or Gone), so
// a later failed attempt never outranks a deletion observed before it.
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
// row that shows it read-only. Only a summary with details (Displayable) is shown.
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
	// Resolved is the item GitHub answered for when it is not the one asked for (an
	// issue transferred, a repository renamed): how the radar finds it on the radar.
	// On a Gone summary it is the destination a redirect led to that answered 404 or
	// 410, so the deletion counts against that item wherever it is named.
	Resolved *RefKey `json:"resolved,omitempty"`
	// CheckedAt is when the last conclusive check was observed: details read, or the
	// reference found Gone. Zero when none was (an Unread entry). Checks are ordered
	// by it, so a result that arrives late never replaces a later one.
	CheckedAt time.Time `json:"checked_at,omitempty"`
	// TriedAt is when enrich last tried to check the reference, whatever came of it
	// (a failure or a timeout included): what rotation orders references by
	// (LastTried), never what decides which details show.
	TriedAt time.Time `json:"tried_at,omitempty"`
	// Gone records that the last check found the reference cannot be shown (not
	// public, not found, or deleted): it carries no details.
	Gone bool `json:"gone,omitempty"`
	// Unread records a check that could not read the reference (a transient error)
	// with no details stored: it carries none. A write-back's Unread entry keeps the
	// stored details and only records the check (KeepReferences).
	Unread bool `json:"unread,omitempty"`
	// Superseded records that the details this item's check read no longer stand: a
	// later check of the same issue, by any item, disagrees with them or found it
	// somewhere else (enrich's settling), or the item comes back onto the radar
	// (unhidden, reopened) after checks it never saw (SupersedeRefInfo). It carries no
	// details, only what the check observed of where GitHub answered from (Resolved)
	// and when (CheckedAt, TriedAt), so the redirect still counts and rotation still
	// orders it by its own attempts. Nothing shows it until this item checks it again.
	Superseded bool `json:"superseded,omitempty"`
	// SupersededAt is when the observation that superseded the details was made (the
	// later check that contradicted them): only details read after it restore them
	// (ObservedAt), and it stands as that evidence against other items' older details
	// after the check itself is gone. Zero for a supersession that is no evidence
	// (an item back on the radar only needs to check again).
	SupersededAt time.Time `json:"superseded_at,omitempty"`
}

// ObservedAt is the latest observation the summary stands for: its check, or the
// later evidence that superseded it.
func (s RefSummary) ObservedAt() time.Time {
	if s.Superseded && s.SupersededAt.After(s.CheckedAt) {
		return s.SupersededAt
	}
	return s.CheckedAt
}

// Evidence reports whether the summary says anything about what the issue shows
// now: details, Gone, or details superseded by a later observation (SupersededAt).
// A supersession with no evidence (SupersedeRefInfo) only asks for a new check.
func (s RefSummary) Evidence() bool {
	return !s.Unread && (!s.Superseded || !s.SupersededAt.IsZero())
}

// Displayable reports whether the summary holds details to show.
func (s RefSummary) Displayable() bool { return !s.Gone && !s.Unread && !s.Superseded }

// Conclusive reports whether the summary records a check that read the reference:
// details, Gone, or details since superseded (whose redirect still stands).
func (s RefSummary) Conclusive() bool { return !s.Unread }

// Supersede is s with its details dropped (Superseded) by an observation made at
// (zero: no evidence, only a call for a new check), keeping where and when its check
// observed GitHub answering. Only details are superseded: any other summary is
// returned as it is.
func (s RefSummary) Supersede(at time.Time) RefSummary {
	if !s.Displayable() {
		return s
	}
	t := RefSummary{Repo: s.Repo, Number: s.Number, CheckedAt: s.CheckedAt, TriedAt: s.TriedAt, Superseded: true, SupersededAt: at}
	if r := s.Resolved; r != nil {
		v := *r
		t.Resolved = &v
	}
	return t
}

// SupersedeRefInfo supersedes every reference's details g holds: for an item coming
// back onto the radar, whose stored details enrich never settled against checks
// made while it was away.
func SupersedeRefInfo(g *GitHubRef) {
	if len(g.RefInfo) == 0 {
		return
	}
	out := make([]RefSummary, len(g.RefInfo))
	for i, s := range g.RefInfo {
		out[i] = cloneRefSummary(s).Supersede(time.Time{})
	}
	g.RefInfo = out
}

// LastTried is when enrich last tried to check the reference itself: TriedAt, or
// CheckedAt if later (a summary written before TriedAt was recorded). Only this
// item's own lookups set either, so rotation follows each address's real attempts.
func (s RefSummary) LastTried() time.Time {
	if s.CheckedAt.After(s.TriedAt) {
		return s.CheckedAt
	}
	return s.TriedAt
}

// Ref is the reference the summary describes.
func (s RefSummary) Ref() RefKey { return RefKey{Repo: s.Repo, Number: s.Number} }

// Shown is the item the summary shows: the one GitHub answered for (Resolved) if it
// is not the one asked for, else the reference itself.
func (s RefSummary) Shown() RefKey {
	if r := s.Resolved; r != nil && validRefKey(*r) {
		return *r
	}
	return s.Ref()
}

// URL is the referenced item's page on GitHub, built from its repository and number
// (never a stored URL), or "" when the repository is not a valid name.
func (s RefSummary) URL() string {
	k := s.Shown()
	if !validRepoName(k.Repo) || k.Number <= 0 {
		return ""
	}
	kind := "issues"
	if s.Type == TypePullRequest {
		kind = "pull"
	}
	return "https://github.com/" + k.Repo + "/" + kind + "/" + strconv.Itoa(k.Number)
}

// Item is the summary as a work item, for the templates that render one (state icon,
// author, labels). It is never stored, has no gofer metadata, and is not on the
// worklist.
func (s RefSummary) Item() WorkItem {
	k := s.Shown()
	return WorkItem{
		ID:     k.ID(),
		Source: "github",
		Type:   s.Type,
		GitHub: GitHubRef{
			Number: k.Number, Repo: k.Repo, Title: s.Title, URL: s.URL(), State: s.State,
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

// RefSummaryFor returns the stored summary of reference r, if any (with or without
// details: see Displayable).
func (g GitHubRef) RefSummaryFor(r RefKey) (RefSummary, bool) {
	k := r.key()
	for _, s := range g.RefInfo {
		if s.Ref().key() == k {
			return s, true
		}
	}
	return RefSummary{}, false
}

// settleChecks is what one item keeps of two conclusive summaries of a reference
// (stored, incoming), whatever order they arrived in: the one standing for the later
// observation (ObservedAt; on a tie the incoming one, unless it has details and
// the stored one has none: a deletion or a supersession is not undone by the same
// moment's details), so a delayed read made before the evidence that superseded
// details does not restore them. A supersession that wins over this
// item's own later check (made before the evidence) supersedes that check instead,
// keeping its newer redirect.
func settleChecks(stored, incoming RefSummary) RefSummary {
	win, lose := incoming, stored
	if t, u := incoming.ObservedAt(), stored.ObservedAt(); t.Before(u) || (t.Equal(u) && incoming.Displayable() && !stored.Displayable()) {
		win, lose = stored, incoming
	}
	if win.Superseded && lose.Displayable() && lose.CheckedAt.After(win.CheckedAt) {
		return lose.Supersede(win.SupersededAt)
	}
	return win
}

// MergeCommentRefs is the comments' references a write-back's list (incoming) leaves
// stored over the stored one: the stored list when the write-back carries none; for a
// partial one (Partial: a timeline read in part), the found references joined with
// the stored ones, found first, each once, at most MaxRefs; otherwise the incoming
// list. Whoever needs the list a write will leave (enrich, before it looks anything
// up) uses this, so it never counts a reference the store would drop.
func MergeCommentRefs(incoming, stored *RefList) *RefList {
	switch {
	case incoming == nil:
		return cloneRefList(stored)
	case incoming.Partial:
		joined := &RefList{Refs: slices.Clone(incoming.Refs)}
		if stored != nil {
			joined.Refs = append(joined.Refs, stored.Refs...)
		}
		joined.Refs = dedupeRefs(joined.Refs, MaxRefs)
		return joined
	}
	return incoming
}

// KeepReferences settles an item's references in a write-back's merge (stored is the
// zero item for a new one). A list the write-back does not carry is kept from the
// store; a partial CommentRefs (Partial) is joined with the stored one, the found
// references first. Each summary the write-back carries is an attempt at its
// TriedAt, and the later attempt time is always kept (rotation). A conclusive one
// (details or Gone) is a check observed at its CheckedAt: it replaces the stored
// details unless the stored check is later (arrival order is not observation
// order), and a Gone one removes them. An Unread one (a failure or timeout) never
// touches the stored details or their CheckedAt, so it cannot make an older
// result outrank a later deletion. Superseded ones are ordered by the evidence that
// superseded them (settleChecks), so only details read after it undo one. Then only summaries of a reference either list
// still names are kept, in the lists' order.
func KeepReferences(incoming *WorkItem, stored WorkItem) {
	keepReferences(incoming, stored, cloneRefSummary)
}

// keepReferences is KeepReferences, each summary kept passed through keep: a deep
// copy (cloneRefSummary), or, for summaries already bounded and shared read-only
// across the rows of one store write (ApplyRefUpdates), the summary itself.
func keepReferences(incoming *WorkItem, stored WorkItem, keep func(RefSummary) RefSummary) {
	g, s := &incoming.GitHub, stored.GitHub
	if g.BodyRefs == nil {
		g.BodyRefs = cloneRefList(s.BodyRefs)
	}
	g.CommentRefs = MergeCommentRefs(g.CommentRefs, s.CommentRefs)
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
		k := r.Ref().key()
		old, has := info[k]
		tried := r.LastTried()
		if has && old.LastTried().After(tried) {
			tried = old.LastTried()
		}
		switch {
		case !has:
			if r.Unread {
				r.CheckedAt = time.Time{}
			}
			info[k] = r
		case r.Unread:
			// only an attempt: the stored summary stands
			old.TriedAt = tried
			info[k] = old
		case old.Unread:
			r.TriedAt = tried
			info[k] = r
		default:
			v := settleChecks(old, r)
			v.TriedAt = tried
			info[k] = v
		}
	}
	var kept []RefSummary
	for _, r := range g.References() {
		if v, ok := info[r.key()]; ok && len(kept) < MaxRefInfo {
			kept = append(kept, keep(v))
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
		if r.Gone || r.Unread || r.Superseded {
			t := RefSummary{Repo: r.Repo, Number: r.Number, Gone: r.Gone, Unread: r.Unread && !r.Gone,
				Superseded: r.Superseded && !r.Gone && !r.Unread, CheckedAt: r.CheckedAt, TriedAt: r.TriedAt}
			if t.Superseded {
				t.SupersededAt = r.SupersededAt
			}
			if t.Unread {
				t.CheckedAt = time.Time{}
			}
			if res := r.Resolved; (t.Gone || t.Superseded) && res != nil && validRefKey(*res) {
				v := *res // where GitHub answered from (found it gone), after a redirect
				t.Resolved = &v
			}
			out = append(out, t)
			continue
		}
		b := RefSummary{Repo: r.Repo, Number: r.Number, Type: TypeIssue, CheckedAt: r.CheckedAt, TriedAt: r.TriedAt,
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
		if res := r.Resolved; res != nil && validRefKey(*res) {
			v := *res
			b.Resolved = &v
		}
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
	if s.Resolved != nil {
		v := *s.Resolved
		s.Resolved = &v
	}
	s.Labels = slices.Clone(s.Labels)
	s.LabelColors = maps.Clone(s.LabelColors)
	return s
}

// Patterns ParseReferences reads. Go's regexp has no lookbehind, so the character
// before a short reference is matched (and kept out of the reference).
var (
	refURLRE   = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})/(?:issues|pull)/([0-9]{1,10})`)
	refDestRE  = regexp.MustCompile(`^` + refURLRE.String() + `(?:[/?#].*)?$`)
	refCrossRE = regexp.MustCompile(`(?:^|[^\w/.#&-])([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})#([0-9]{1,10})\b`)
	refLocalRE = regexp.MustCompile(`(?:^|[^\w/.#&-])#([0-9]{1,10})\b`)
)

// ParseReferences returns the issues and pull requests text refers to, in the order
// it first names them, each once and at most MaxRefs distinct ones: GitHub links to
// an issue or pull request, "owner/name#N", and "#N" (an item of repo). The text is
// read as Markdown (goldmark), so what is not the author's own prose is skipped:
// quotes (someone else's words), code blocks and code spans, HTML (a template's
// comments among it) and images, and inline HTML code (<code>, <kbd>, …) with its
// contents. A link is read once, by its destination: its text
// ("[#42](…upstream/lib/pull/42)", or an HTML <a href> element's) names nothing
// else. The item itself
// (repo#number) is left out.
func ParseReferences(src, repo string, number int) []RefKey {
	var found []RefKey
	seen := map[string]bool{}
	full := func() bool { return len(found) >= MaxRefs }
	add := func(owner, name, n string) {
		v, err := strconv.Atoi(n)
		if full() || err != nil || v <= 0 || v >= maxRefNumber {
			return
		}
		r := RefKey{Repo: owner + "/" + name, Number: v}
		if owner == "" {
			r.Repo = repo
		}
		if !validRefKey(r) || (strings.EqualFold(r.Repo, repo) && r.Number == number) || seen[r.key()] {
			return
		}
		seen[r.key()] = true
		found = append(found, r)
	}
	b := []byte(src)
	doc := goldmark.New().Parser().Parse(text.NewReader(b))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if full() {
			return ast.WalkStop, nil
		}
		switch n.Kind() {
		case ast.KindBlockquote, ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindHTMLBlock:
			return ast.WalkSkipChildren, nil
		}
		if n.Type() != ast.TypeBlock || !n.HasChildren() || n.FirstChild().Type() != ast.TypeInline {
			return ast.WalkContinue, nil
		}
		scanInlines(n, b, add)
		return ast.WalkSkipChildren, nil
	})
	return found
}

// prose is a block's inline text with what is not prose blanked, and the links it
// holds, by the offset where each stands, so references come out in reading order.
type prose struct {
	text  strings.Builder
	links []proseLink
	// skip is the inline HTML element whose contents are being skipped (lowercase
	// tag name, "" for none), and depth how many of it are open. goldmark gives an
	// element's tags as separate RawHTML nodes around its text, so the state spans
	// siblings.
	skip  string
	depth int
}

// skippedHTML are the inline HTML elements whose contents are not prose: code, and
// a link, which is read by its href alone.
var skippedHTML = map[string]bool{"a": true, "code": true, "kbd": true, "pre": true, "samp": true, "tt": true, "var": true, "script": true, "style": true}

var (
	htmlTagRE = regexp.MustCompile(`(?s)^<(/?)([A-Za-z][A-Za-z0-9-]*)(.*)>$`)
)

// htmlTag reads an inline HTML tag: whether it closes an element, its lowercase name
// and its attributes ("" name for anything else: a comment, a declaration).
func htmlTag(raw string) (closing bool, name, attrs string, selfClosing bool) {
	m := htmlTagRE.FindStringSubmatch(raw)
	if m == nil {
		return false, "", "", false
	}
	return m[1] == "/", strings.ToLower(m[2]), m[3], strings.HasSuffix(m[3], "/")
}

// htmlHref is the href attribute of an <a> start tag (raw, as written), entities
// decoded, read by an HTML tokenizer: "href=" inside another attribute's quoted value
// (a title quoting an example) is that value, not a destination.
func htmlHref(raw string) string {
	z := html.NewTokenizer(strings.NewReader(raw))
	if tt := z.Next(); tt != html.StartTagToken && tt != html.SelfClosingTagToken {
		return ""
	}
	if name, hasAttr := z.TagName(); string(name) != "a" || !hasAttr {
		return ""
	}
	for {
		k, v, more := z.TagAttr()
		if string(k) == "href" {
			return string(v)
		}
		if !more {
			return ""
		}
	}
}

func rawHTML(h *ast.RawHTML, src []byte) string {
	var b strings.Builder
	for i := 0; i < h.Segments.Len(); i++ {
		s := h.Segments.At(i)
		b.Write(s.Value(src))
	}
	return b.String()
}

type proseLink struct {
	at  int
	url string
}

// scanInlines reads the inline content of block (a paragraph, a heading) and reports
// every reference in it, in order, through add.
func scanInlines(block ast.Node, src []byte, add func(owner, name, n string)) {
	var p prose
	for c := block.FirstChild(); c != nil; c = c.NextSibling() {
		p.inline(c, src)
	}
	type match struct {
		at               int
		owner, name, num string
	}
	line := p.text.String()
	var ms []match
	for _, l := range p.links {
		if m := refDestRE.FindStringSubmatch(l.url); m != nil {
			ms = append(ms, match{l.at, m[1], m[2], m[3]})
		}
	}
	sub := func(m []int, i int) string { return line[m[2*i]:m[2*i+1]] }
	for _, m := range refURLRE.FindAllStringSubmatchIndex(line, -1) {
		ms = append(ms, match{m[0], sub(m, 1), sub(m, 2), sub(m, 3)})
	}
	// A bare link is read once: blank it before looking for the short forms, which
	// its own text (a fragment, a path) could otherwise match. Blanking keeps every
	// offset.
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
}

// inline appends n's prose to p: text as written, a link as its destination (its
// text is not read), and code spans, raw HTML and images as a space, so text on
// either side never joins into a reference. An inline HTML element in skippedHTML
// is skipped to its closing tag, an <a> recorded by its href.
func (p *prose) inline(n ast.Node, src []byte) {
	if p.skip != "" {
		if h, ok := n.(*ast.RawHTML); ok {
			if closing, name, _, self := htmlTag(rawHTML(h, src)); name == p.skip && !self {
				if !closing {
					p.depth++
				} else if p.depth--; p.depth == 0 {
					p.skip = ""
					p.text.WriteByte(' ')
				}
			}
			return
		}
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			p.inline(c, src)
		}
		return
	}
	switch v := n.(type) {
	case *ast.RawHTML:
		raw := rawHTML(v, src)
		closing, name, _, self := htmlTag(raw)
		if !closing && name == "a" {
			if href := htmlHref(raw); href != "" {
				p.links = append(p.links, proseLink{p.text.Len(), href})
			}
		}
		if !closing && !self && skippedHTML[name] {
			p.skip, p.depth = name, 1
		}
		p.text.WriteByte(' ')
		return
	case *ast.Text:
		p.text.Write(v.Segment.Value(src))
		if v.SoftLineBreak() || v.HardLineBreak() {
			p.text.WriteByte('\n')
		}
		return
	case *ast.String:
		p.text.Write(v.Value)
		return
	case *ast.Link:
		p.links = append(p.links, proseLink{p.text.Len(), string(v.Destination)})
		p.text.WriteByte(' ')
		return
	case *ast.AutoLink:
		if v.AutoLinkType == ast.AutoLinkURL {
			p.links = append(p.links, proseLink{p.text.Len(), string(v.URL(src))})
		}
		p.text.WriteByte(' ')
		return
	case *ast.CodeSpan, *ast.Image:
		p.text.WriteByte(' ')
		return
	}
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		p.inline(c, src)
	}
}

// Patterns ItemLinkRef and ItemURLs read: an issue or pull request URL on GitHub
// as Add Work reads one (webui.parseWorkRef), the host in any case and with or
// without "www.". ParseReferences keeps its own, stricter patterns.
var (
	// The host's case is matched in ASCII only, never by (?i), whose Unicode folding
	// would also take "ſ" for "s" and the Kelvin sign for "k".
	itemURLRE  = regexp.MustCompile(`[Hh][Tt][Tt][Pp][Ss]?://(?:[Ww][Ww][Ww]\.)?[Gg][Ii][Tt][Hh][Uu][Bb]\.[Cc][Oo][Mm]/([A-Za-z0-9-]{1,39})/([A-Za-z0-9._-]{1,100})/(?:issues|pull)/([0-9]{1,10})`)
	itemDestRE = regexp.MustCompile(`^` + itemURLRE.String() + `(?:\.(?:patch|diff))?(?:[/?#].*)?$`)
	// schemeRE finds where any URL starts ("https://", "ftp://"), work item or not,
	// so no URL's span runs into the next.
	schemeRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://`)
)

// ItemLinkRef is the issue or pull request a link destination names: a GitHub
// issue or pull request URL, anything after its number allowed (a comment's
// fragment, a pull request's /files, its .patch or .diff). Anything else names none.
func ItemLinkRef(dest string) (RefKey, bool) {
	m := itemDestRE.FindStringSubmatch(dest)
	if m == nil {
		return RefKey{}, false
	}
	return itemRef(m[1], m[2], m[3])
}

func itemRef(owner, name, num string) (RefKey, bool) {
	v, err := strconv.Atoi(num)
	if err != nil {
		return RefKey{}, false
	}
	r := RefKey{Repo: owner + "/" + name, Number: v}
	if !validRefKey(r) {
		return RefKey{}, false
	}
	return r, true
}

// ItemURL is a GitHub issue or pull request URL found in plain text: text[Start:End]
// is the whole URL, naming Ref.
type ItemURL struct {
	Start, End int
	Ref        RefKey
}

// ItemURLs finds the GitHub issue and pull request URLs in plain text, in order.
// It reads every URL in the text once, whole, and only then asks whether it is an
// issue or pull request link (ItemLinkRef), so a link inside another URL (a search
// for it, a redirect's query) is part of that URL and names nothing, and no two
// spans overlap. A URL starts at a "scheme://" and runs, in one linear pass over
// the text, to the first of:
//
//   - a space (any Unicode space), a control, a character no URL holds as written
//     ("<", ">", a quote, …), or non-ASCII punctuation or a symbol ("。", "”"):
//     prose around it (proseStop), while non-ASCII letters stay in it ("#résumé");
//   - the next URL, when a separator sets it apart (setsURLApart: a comma, bracket,
//     quote, …); one after URL text ("?ref=https://…") is part of this one;
//
// less what trails it as prose (trimURLEnd: punctuation, unbalanced brackets such
// as the "](" of a pasted Markdown link, an emphasis marker closing one opened
// before it). A
// pull request's .patch or .diff is part of its URL; a URL whose number runs on
// ("…/pull/12x", "…/pull/1.patches") names no item.
func ItemURLs(text string) []ItemURL {
	schemes := schemeRE.FindAllStringIndex(text, -1)
	var out []ItemURL
	for i := 0; i < len(schemes); {
		start, body := schemes[i][0], schemes[i][1]
		i++
		end := body
		for end < len(text) {
			if i < len(schemes) && end == schemes[i][0] {
				if r, _ := utf8.DecodeLastRuneInString(text[:end]); setsURLApart(r) {
					break // the next URL starts here
				}
				i++ // a scheme inside this URL ("?ref=https://…"): part of it
				continue
			}
			c, n := utf8.DecodeRuneInString(text[end:])
			if c == utf8.RuneError && n <= 1 || unicode.IsSpace(c) || unicode.IsControl(c) || strings.ContainsRune("<>\"`{}|\\^", c) ||
				c >= utf8.RuneSelf && proseStop(c) {
				break
			}
			end += n
		}
		// A scheme the scan stopped short of belongs to no URL of its own unless it
		// starts where the scan stopped; any this URL passed over are part of it.
		for i < len(schemes) && schemes[i][0] < end {
			i++
		}
		end = trimURLEnd(text, start, body, end)
		if r, ok := ItemLinkRef(text[start:end]); ok {
			out = append(out, ItemURL{Start: start, End: end, Ref: r})
		}
	}
	return out
}

// trimURLEnd is where the URL text[start:end] (its "scheme://" ending at body) ends
// once what trails it as prose is dropped, over and over:
//
//   - sentence punctuation (".,;:!?'"), and an opening bracket;
//   - a closing ")" or "]" the URL does not open itself, so a pair it holds stays
//     ("#:~:text=run()" inside parentheses keeps its "()");
//   - an emphasis marker ("*", "**", "_", "~~", …) closing the same marker just
//     before the URL ("**https://…**"); without that opening marker, the URL's
//     own "*", "_" or "~" are kept.
//
// Bracket counts are taken once and kept as characters are dropped, so trimming is
// linear.
func trimURLEnd(text string, start, body, end int) int {
	span := text[start:end]
	opens := map[byte]int{'(': strings.Count(span, "("), '[': strings.Count(span, "[")}
	closes := map[byte]int{')': strings.Count(span, ")"), ']': strings.Count(span, "]")}
	opener := map[byte]byte{')': '(', ']': '['}
	marker := emphasisBefore(text, start)
	for end > body {
		switch c := text[end-1]; {
		case strings.IndexByte(".,;:!?'", c) >= 0:
			end--
		case c == '(' || c == '[':
			opens[c]--
			end--
		case (c == ')' || c == ']') && closes[c] > opens[opener[c]]:
			closes[c]--
			end--
		case marker != "" && end-len(marker) > body && strings.HasSuffix(text[:end], marker):
			end -= len(marker)
			marker = "" // one pair closes
		default:
			return end
		}
	}
	return end
}

// emphasisBefore is the Markdown emphasis or strikethrough marker run ("*", "**",
// "_", "~~", at most three of one character) just before start, or "".
func emphasisBefore(text string, start int) string {
	if start == 0 || strings.IndexByte("*_~", text[start-1]) < 0 {
		return ""
	}
	c, i := text[start-1], start-1
	for i > 0 && text[i-1] == c && start-i < 3 {
		i--
	}
	return text[i:start]
}

// setsURLApart reports whether r, just before a "scheme://", sets it apart as a
// URL of its own: a list or bracket separator, a quote, or any space or punctuation
// outside ASCII. Characters a URL's own path or query holds ("=", "&", "/", …) do not.
func setsURLApart(r rune) bool {
	if r >= utf8.RuneSelf {
		return proseStop(r)
	}
	return unicode.IsSpace(r) || strings.ContainsRune(",;|()[]{}<>\"'`!", r)
}

// proseStop reports whether a non-ASCII rune is prose around a URL rather than
// part of it: a space, punctuation ("。", "”", "」") or a symbol. Letters, marks
// and digits stay in a URL ("#résumé").
func proseStop(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r)
}

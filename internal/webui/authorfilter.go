package webui

import (
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The radar's author filter narrows the worklist, after the project and label filters,
// to the items opened by any of the chosen GitHub accounts (GitHubRef.Author). Like the
// other filters it never changes what is stored or how it is ranked: it drops items,
// never re-sorts them.
//
// The checklist offers every author on the radar (ranked, waiting or hidden), across all
// projects and labels, whatever those filters select; each author's count is the items
// it would show within the selected projects and labels. Authors are merged by login,
// ignoring case (as GitHub compares logins), and each is shown with their avatar, added
// by avatar.js from the item's stored avatar path (authorAvatarURL), never an <img> in
// the markup. An "Unknown author" entry selects the items with no recorded author
// (stored before ingest recorded one).
//
// The saved selection lives in its own cookie, bound to the account that saved it, like
// the other filters': no cookie means "Select all". It is a view preference only. Each
// bulk form posts the author selection its page was rendered with (form "authors"),
// narrowed to the authors the checklist names, beside the project and label scopes, and
// the action covers only the items all three select.

// authorsCookie names the cookie that holds the saved author selection.
const authorsCookie = "gofer_authors"

// authorSelection is an author filter's selection. A nil *authorSelection selects every
// item (no filter).
type authorSelection struct {
	logins map[string]bool // selected authors, by authorKey
	none   bool            // items with no recorded author
}

// authorKey is the login an author is compared by: GitHub logins are ASCII and compared
// ignoring case.
func authorKey(login string) string { return strings.ToLower(login) }

// matches reports whether the selection shows it: always with no selection; otherwise
// when its author is selected, or it has none and "Unknown author" is selected.
func (s *authorSelection) matches(it worklist.WorkItem) bool {
	if s == nil {
		return true
	}
	if it.GitHub.Author == "" {
		return s.none
	}
	return s.logins[authorKey(it.GitHub.Author)]
}

// AuthorOption is one entry in the author filter's checklist.
type AuthorOption struct {
	Key      string // authorKey of the login, the form value; "" for the "Unknown author" entry
	Login    string // the login as first seen on the radar
	Avatar   string // the author's avatar URL (authorAvatarURL), or ""
	Count    int    // items in the selected projects and labels opened by them (or, for None, by nobody known)
	Selected bool   // shown on the radar
	None     bool   // the "Unknown author" entry
}

// authorOptions lists the authors found on all (every listed item, in every project and
// label), by login, ending with "Unknown author" when some item records none. Each count
// comes from counted (the listed items the project and label filters select). Each option
// is marked selected by sel (every one when sel is nil).
func authorOptions(all, counted []worklist.WorkItem, sel *authorSelection) []AuthorOption {
	byKey := map[string]*AuthorOption{}
	var keys []string
	anyNone := false
	for _, it := range all {
		login := it.GitHub.Author
		if login == "" {
			anyNone = true
			continue
		}
		k := authorKey(login)
		o := byKey[k]
		if o == nil {
			o = &AuthorOption{Key: k, Login: login, Selected: sel == nil || sel.logins[k]}
			byKey[k] = o
			keys = append(keys, k)
		}
		if o.Avatar == "" {
			o.Avatar = authorAvatarURL(it)
		}
	}
	noneCount := 0
	for _, it := range counted {
		if it.GitHub.Author == "" {
			noneCount++
		} else if o := byKey[authorKey(it.GitHub.Author)]; o != nil {
			o.Count++
		}
	}
	sort.Strings(keys)
	opts := make([]AuthorOption, 0, len(keys)+1)
	for _, k := range keys {
		opts = append(opts, *byKey[k])
	}
	if anyNone {
		opts = append(opts, AuthorOption{Login: "Unknown author", None: true, Count: noneCount, Selected: sel == nil || sel.none})
	}
	return opts
}

// filterAuthors returns the items sel shows, in their original order. A nil selection
// keeps every item.
func filterAuthors(items []worklist.WorkItem, sel *authorSelection) []worklist.WorkItem {
	if sel == nil {
		return items
	}
	kept := make([]worklist.WorkItem, 0, len(items))
	for _, it := range items {
		if sel.matches(it) {
			kept = append(kept, it)
		}
	}
	return kept
}

// selects reports whether sel includes the option.
func (s *authorSelection) selects(o AuthorOption) bool {
	if o.None {
		return s.none
	}
	return s.logins[o.Key]
}

// shownAuthorSelection narrows a saved selection to the options the checklist offers,
// which is what each bulk form posts back. A nil selection stays nil.
func shownAuthorSelection(sel *authorSelection, opts []AuthorOption) *authorSelection {
	if sel == nil {
		return nil
	}
	shown := &authorSelection{logins: map[string]bool{}}
	for _, o := range opts {
		switch {
		case !sel.selects(o):
		case o.None:
			shown.none = true
		default:
			shown.logins[o.Key] = true
		}
	}
	return shown
}

// encodeAuthors encodes a non-nil selection: "f=1" (a filter is set, so an empty
// selection is distinct from none), the author keys as repeated "a" values, by login,
// and "n=1" when "Unknown author" is selected.
func encodeAuthors(sel *authorSelection) string {
	logins := make([]string, 0, len(sel.logins))
	for k := range sel.logins {
		logins = append(logins, k)
	}
	sort.Strings(logins)
	v := url.Values{"f": {"1"}}
	if len(logins) > 0 {
		v["a"] = logins
	}
	if sel.none {
		v.Set("n", "1")
	}
	return v.Encode()
}

// decodeAuthors reads a selection encoded by encodeAuthors. It returns nil (every item)
// when v sets no filter.
func decodeAuthors(v url.Values) *authorSelection {
	if _, ok := v["f"]; !ok {
		return nil
	}
	sel := &authorSelection{logins: map[string]bool{}, none: v.Get("n") != ""}
	for _, k := range v["a"] {
		if k != "" {
			sel.logins[authorKey(k)] = true
		}
	}
	return sel
}

// savedAuthors reads ownerID's saved author selection from the request's cookie. It
// returns nil (every item) with no usable cookie, or one another account saved.
func savedAuthors(r *http.Request, ownerID string) *authorSelection {
	c, err := r.Cookie(authorsCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	v, err := url.ParseQuery(c.Value)
	if err != nil || v.Get("u") != ownerID {
		return nil
	}
	return decodeAuthors(v)
}

// formAuthors reads the author selection a bulk form was rendered with (form
// "authors"), from a form formSelection has already parsed. Only an absent field means
// the page showed every author: a filtered page always posts a non-empty encoding.
// Anything else that is not exactly one well-formed encoding (an empty value, repeated
// fields, a garbled or unrecognized one) selects nothing rather than everything.
func formAuthors(r *http.Request) *authorSelection {
	raws, present := r.PostForm["authors"]
	if !present {
		return nil
	}
	if len(raws) == 1 {
		if sel := parseAuthors(raws[0]); sel != nil {
			return sel
		}
	}
	return &authorSelection{}
}

// parseAuthors strictly decodes a selection encodeAuthors wrote, or returns nil if raw
// is anything else: exactly one "f=1", at most one "n=1", non-empty "a" values, and no
// other key.
func parseAuthors(raw string) *authorSelection {
	v, err := url.ParseQuery(raw)
	if err != nil {
		return nil
	}
	if f := v["f"]; len(f) != 1 || f[0] != "1" {
		return nil
	}
	if n, hasN := v["n"]; hasN && (len(n) != 1 || n[0] != "1") {
		return nil
	}
	for k, vals := range v {
		switch k {
		case "f", "n":
		case "a":
			for _, a := range vals {
				if a == "" {
					return nil
				}
			}
		default:
			return nil
		}
	}
	return decodeAuthors(v)
}

// FilterAuthors handles POST /items/authors, the author filter's Apply. The checked
// authors (form "author", repeated, by key) and "Unknown author" (form "noauthor") are
// saved for the signed-in account, narrowed to the authors on the radar now. "Select
// all" or "Show all authors" (both form "all"), or checking every option the checklist
// rendered (form "offered", at least one), clears the filter instead, judged against
// the checklist the user saw, never the store at POST time (as FilterLabels does). An
// empty selection is saved too, and shows no items. A selection too large for the
// cookie is refused and the previous filter kept. It redirects back to the radar
// (Post/Redirect/Get).
func (h *Handler) FilterAuthors(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || r.ParseForm() != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	clear := r.PostForm.Get("all") != ""
	var value string
	if !clear {
		items, err := h.store.List(r.Context(), user.ID)
		if err != nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		// Keep only authors the radar lists (ranked, waiting or hidden), in any project:
		// the cookie never carries a login the page did not offer.
		var onPage []worklist.WorkItem
		for _, it := range items {
			if listed(it) {
				onPage = append(onPage, it)
			}
		}
		offered := map[string]bool{}
		noneOffered := false
		for _, o := range authorOptions(onPage, nil, nil) {
			if o.None {
				noneOffered = true
			} else {
				offered[o.Key] = true
			}
		}
		submitted := &authorSelection{logins: map[string]bool{}, none: r.PostForm.Get("noauthor") != ""}
		for _, k := range r.PostForm["author"] {
			submitted.logins[authorKey(k)] = true
		}
		clear = coversRenderedAuthors(submitted, r.PostForm["offered"])
		chosen := &authorSelection{logins: map[string]bool{}, none: noneOffered && submitted.none}
		for k := range submitted.logins {
			if offered[k] {
				chosen.logins[k] = true
			}
		}
		value = url.Values{"u": {user.ID}}.Encode() + "&" + encodeAuthors(chosen)
		if !clear && len(value) > maxProjectsCookie {
			http.Redirect(w, r, "/?authors="+projectsTooMany, http.StatusSeeOther)
			return
		}
	}
	setFilterCookie(w, r, authorsCookie, value, clear)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// coversRenderedAuthors reports whether submitted checks every option of the rendered
// checklist (form "offered": exactly one encodeAuthors value naming at least one option).
func coversRenderedAuthors(submitted *authorSelection, offered []string) bool {
	if len(offered) != 1 {
		return false
	}
	rendered := parseAuthors(offered[0])
	if rendered == nil || len(rendered.logins) == 0 && !rendered.none {
		return false
	}
	if rendered.none && !submitted.none {
		return false
	}
	for k := range rendered.logins {
		if !submitted.logins[k] {
			return false
		}
	}
	return true
}

// offeredAuthors encodes the options a checklist renders, which its form posts back
// (form "offered") so Apply can tell whether every rendered option was checked.
func offeredAuthors(opts []AuthorOption) string {
	all := &authorSelection{logins: map[string]bool{}}
	for _, o := range opts {
		if o.None {
			all.none = true
		} else {
			all.logins[o.Key] = true
		}
	}
	return encodeAuthors(all)
}

// MatchedFilters names the filters narrowing the radar, for its empty state: "labels",
// "projects and labels", "projects, labels and authors" and so on.
func (d pageData) MatchedFilters() string {
	var names []string
	if d.ProjectsFiltered {
		names = append(names, "projects")
	}
	if d.LabelsFiltered {
		names = append(names, "labels")
	}
	if d.AuthorsFiltered {
		names = append(names, "authors")
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

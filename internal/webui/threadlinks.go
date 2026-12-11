package webui

import (
	"html/template"
	"net/url"
	"slices"
	"strings"

	"github.com/jackfrancis/gofer/internal/markdown"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// threadLinks links a conversation's turns to gofer: wherever a turn links to a
// GitHub issue or pull request the owner has a work item for, a link to that item's
// gofer thread follows it (an agent reply's Markdown links and bare URLs, and the
// URLs in the owner's own messages and comments, which render as plain text). It
// serves an item's thread and a work session's conversation alike.
//
// An item counts wherever its thread opens: on the radar, hidden or retired, but
// never an archive (worklist.IsArchivedID), whose thread no read serves by its path.
// An item's own thread gets no link to itself: the page is already its thread (a
// work session, about several items, has no own item). Matching is
// by the item's repository (case ignored, as GitHub does) and number.
//
// A nil threadLinks links nothing.
type threadLinks struct {
	self  string            // itemLinkKey of the thread's own item; "" for a work session
	items map[string]string // itemLinkKey of each item → its ID
}

// newThreadLinks is the links to the owner's items (lists) of the thread of item
// self, or of a work session (self nil).
func newThreadLinks(self *worklist.WorkItem, lists ...[]worklist.WorkItem) *threadLinks {
	l := &threadLinks{items: map[string]string{}}
	if self != nil {
		l.self = itemLinkKey(*self)
	}
	onRadar := map[string]bool{}
	for _, it := range slices.Concat(lists...) {
		if it.ID == "" || worklist.IsArchivedID(it.ID) {
			continue
		}
		k := itemLinkKey(it)
		if _, ok := l.items[k]; ok && onRadar[k] {
			continue // the row on the radar wins over another of the same address
		}
		l.items[k], onRadar[k] = it.ID, it.OnRadar()
	}
	return l
}

// itemLinkKey is the address an item is linked by: its GitHub repository and
// number (case ignored, as GitHub does), else its ID.
func itemLinkKey(it worklist.WorkItem) string {
	if it.GitHub.Repo != "" && it.GitHub.Number > 0 {
		return worklist.RefIndexKey(worklist.GitHubItemID(it.GitHub.Repo, it.GitHub.Number))
	}
	return worklist.RefIndexKey(it.ID)
}

// sessionLinks is a work session's links: every item res read, on the radar or
// off it (Resolution.OffRadar holds every stored item the radar leaves out).
func sessionLinks(res worklist.Resolution) *threadLinks {
	return newThreadLinks(nil, res.Items, res.Waiting, res.OffRadar)
}

// thread is the ID of the item r names, when the owner has one other than the
// thread's own.
func (l *threadLinks) thread(r worklist.RefKey) (string, bool) {
	if l == nil {
		return "", false
	}
	k := worklist.RefIndexKey(r.ID())
	if l.self != "" && k == l.self {
		return "", false
	}
	id, ok := l.items[k]
	return id, ok
}

const threadLinkLabel = "gofer thread"

// threadURL is the page of item id's thread.
func threadURL(id string) string { return "/items/thread?id=" + url.QueryEscape(id) }

// threadLinkTitle is a thread link's title. It names no item: the sanitizer keeps
// a title only in plain words (no "#"), and the link sits beside the item's own.
const threadLinkTitle = "Open this item's thread in gofer"

// companion is the markdown.Companion of a turn: the thread of the item a link's
// destination names.
func (l *threadLinks) companion(dest string) (href, label, title string, ok bool) {
	r, ok := worklist.ItemLinkRef(dest)
	if !ok {
		return "", "", "", false
	}
	id, ok := l.thread(r)
	if !ok {
		return "", "", "", false
	}
	return threadURL(id), threadLinkLabel, threadLinkTitle, true
}

// turnMarkdown renders an agent reply (markdown.ToSafeHTML), each link to an item
// the owner has followed by a link to its thread.
func turnMarkdown(l *threadLinks, src string) template.HTML {
	if l == nil {
		return markdown.ToSafeHTML(src)
	}
	return markdown.ToSafeHTMLWith(src, l.companion)
}

// turnText is the owner's plain-text turn as HTML: the text escaped, each GitHub
// URL of an item the owner has followed by a link to its thread.
func turnText(l *threadLinks, src string) template.HTML {
	var b strings.Builder
	at := 0
	if l != nil {
		for _, u := range worklist.ItemURLs(src) {
			id, ok := l.thread(u.Ref)
			if !ok || u.Start < at || u.End > len(src) {
				continue // ItemURLs never overlaps spans; never slice backwards if it did
			}
			b.WriteString(template.HTMLEscapeString(src[at:u.End]))
			b.WriteString(` <a class="` + markdown.CompanionClass + `" href="`)
			b.WriteString(template.HTMLEscapeString(threadURL(id)))
			b.WriteString(`" title="`)
			b.WriteString(template.HTMLEscapeString(threadLinkTitle))
			b.WriteString(`">` + threadLinkLabel + `</a>`)
			at = u.End
		}
	}
	b.WriteString(template.HTMLEscapeString(src[at:]))
	return template.HTML(b.String())
}

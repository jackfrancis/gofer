package webui

import (
	"html/template"
	"net/url"
	"strings"

	"github.com/jackfrancis/gofer/internal/markdown"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// threadLinks links a thread's turns to gofer: wherever a turn links to a GitHub
// issue or pull request the owner has a work item for, a link to that item's gofer
// thread follows it (an agent reply's Markdown links and bare URLs, and the URLs in
// the owner's own messages and comments, which render as plain text).
//
// An item counts wherever its thread opens: on the radar, hidden or retired, but
// never an archive (worklist.IsArchivedID), whose thread no read serves by its path.
// The thread's own item gets no link: the page is already its thread. Matching is
// by the item's ID, which names its repository (case ignored, as GitHub does) and
// number.
//
// A nil threadLinks links nothing.
type threadLinks struct {
	self  string            // RefIndexKey of the thread's own item
	items map[string]string // RefIndexKey of each item's ID → the ID
}

// newThreadLinks is the thread of self's links to the owner's items.
func newThreadLinks(self worklist.WorkItem, items []worklist.WorkItem) *threadLinks {
	l := &threadLinks{self: worklist.RefIndexKey(self.ID), items: make(map[string]string, len(items))}
	for _, it := range items {
		if worklist.IsArchivedID(it.ID) {
			continue
		}
		l.items[worklist.RefIndexKey(it.ID)] = it.ID
	}
	return l
}

// thread is the ID of the item r names, when the owner has one other than the
// thread's own.
func (l *threadLinks) thread(r worklist.RefKey) (string, bool) {
	if l == nil {
		return "", false
	}
	k := worklist.RefIndexKey(r.ID())
	if k == l.self {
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
			if !ok {
				continue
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

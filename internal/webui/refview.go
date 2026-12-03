package webui

import (
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// refView is what a page knows of the owner's references, gathered from every item
// it read, so one item's attachments never contradict another's: items, each item on
// the radar and each the owner hid, by reference key (worklist.RefIndexKey of its
// ID), scored as the radar shows it; and the resolver (worklist.RefResolver) of the
// checks the items recorded, which follows an address through its aliases to the
// item it names now, stopping at an item in items, and knows the latest check of it
// by an item on the radar.
//
// A nil view knows nothing.
type refView struct {
	items map[string]worklist.WorkItem
	res   *worklist.RefResolver
}

// refIndex is the view of the owner's references from the items of lists (the
// radar's sections, hidden and retired items included: every check counts).
func refIndex(lists ...[]worklist.WorkItem) *refView {
	v := &refView{items: map[string]worklist.WorkItem{}}
	for _, items := range lists {
		for _, it := range items {
			if it.OnRadar() || it.IsHidden() {
				v.items[worklist.RefIndexKey(it.ID)] = it
			}
		}
	}
	// Every item's redirects count, but only items on the radar are kept current by
	// enrich, so only their checks decide what a reference shows.
	v.res = worklist.ResolveRefs(v.holds, worklist.WorkItem.OnRadar, lists...)
	return v
}

// holds reports whether the view has an item at key k: resolution stops there.
func (v *refView) holds(k string) bool {
	_, ok := v.items[k]
	return ok
}

// threadRefs is the view a thread's header row attaches from: every check any item
// recorded, and only the items on the radar, or hidden, that it attaches, each on
// the radar scored as the radar scores it (worklist.Rescore). Resolution still stops
// at every item the page read, attached or not.
func threadRefs(it worklist.WorkItem, items []worklist.WorkItem, now time.Time) *refView {
	all := refIndex(items, []worklist.WorkItem{it})
	want := map[string]bool{}
	for _, r := range it.GitHub.References() {
		want[worklist.RefIndexKey(all.final(r).ID())] = true
	}
	v := &refView{items: map[string]worklist.WorkItem{}, res: all.res}
	for k, o := range all.items {
		if !want[k] {
			continue
		}
		if o.OnRadar() {
			o.Meta = worklist.Rescore(o, now)
		}
		v.items[k] = o
	}
	return v
}

// final is the item r names now (worklist.RefResolver.Final).
func (v *refView) final(r worklist.RefKey) worklist.RefKey {
	if v == nil {
		return r
	}
	return v.res.Final(r)
}

// item is the page's item at key k (on the radar or hidden), if any.
func (v *refView) item(k string) (worklist.WorkItem, bool) {
	if v == nil {
		return worklist.WorkItem{}, false
	}
	it, ok := v.items[k]
	return it, ok
}

// summary is the latest conclusive check of final item f (any address of it, by any
// item), shown as f: its link and ID name f, wherever the check asked.
func (v *refView) summary(f worklist.RefKey) (worklist.RefSummary, bool) {
	if v == nil {
		return worklist.RefSummary{}, false
	}
	s, ok := v.res.Latest(f)
	if !ok {
		return s, false
	}
	if s.Ref() != f {
		s.Resolved = &f
	} else {
		s.Resolved = nil
	}
	return s, true
}

// Items is the page's items the view holds (on the radar or hidden).
func (v *refView) Items() []worklist.WorkItem {
	if v == nil {
		return nil
	}
	out := make([]worklist.WorkItem, 0, len(v.items))
	for _, it := range v.items {
		out = append(out, it)
	}
	return out
}

// Attachments are the rows shown attached to the item's own row: each item it
// references (worklist.GitHubRef.References), each address resolved to the item it
// names now through every alias any item's checks recorded (refView.final):
//
//   - on the radar: its own radar row, every control included, its checkbox
//     independent of the item's own row;
//   - hidden by the owner: not shown, since the owner set it aside (it stays in the
//     hidden section);
//   - otherwise: read-only from the latest conclusive check of any address of it by
//     any item (refView.summary), so a deletion seen anywhere hides it everywhere,
//     and only while the item is itself on the radar, since enrich keeps only those
//     current (a retired item's thread would show a reference long since deleted or
//     made private); not at all without details.
//
// Addresses naming one item are settled together before anything is shown, so their
// order never changes the result: the item is attached once, at the first of them.
// An attached row has no attachments of its own. They never change the item's place.
func (r itemRow) Attachments() []itemRow {
	if r.Attached != "" || r.ReadOnly {
		return nil
	}
	shown := map[string]bool{worklist.RefIndexKey(r.Item.ID): true}
	var out []itemRow
	for _, ref := range r.Item.GitHub.References() {
		f := r.refs.final(ref)
		k := worklist.RefIndexKey(f.ID())
		if shown[k] {
			continue
		}
		shown[k] = true
		it, ok := r.refs.item(k)
		s, hasSum := r.refs.summary(f)
		switch {
		case ok && it.IsHidden():
		case ok && it.OnRadar():
			row := itemRow{Item: it, ConvEnabled: r.ConvEnabled || r.refConv, CommentConnected: r.CommentConnected,
				Attached: r.Item.ID, NoHide: r.Thread}
			if pin, ok := r.checked[it.ID]; ok && pin.Via == r.Item.ID && pinMatches(pin, it) {
				row.Checked = true
			}
			if r.refresh != nil {
				if row.Refresh = r.refresh(it); row.Refresh != nil {
					row.Refresh.Via = r.Item.ID // returns to this copy (copyAnchor)
				}
			}
			out = append(out, row)
		case hasSum && s.Displayable() && s.URL() != "" && r.Item.OnRadar():
			out = append(out, itemRow{Item: s.Item(), Attached: r.Item.ID, ReadOnly: true})
		}
	}
	return out
}

// refContext is the read-only reference rows of items (as work items), for the
// label stylesheet: their labels are drawn in color too.
func refContext(refs *refView, items []worklist.WorkItem) []worklist.WorkItem {
	var out []worklist.WorkItem
	for _, it := range items {
		for _, a := range (itemRow{Item: it, refs: refs}).Attachments() {
			if a.ReadOnly {
				out = append(out, a.Item)
			}
		}
	}
	return out
}

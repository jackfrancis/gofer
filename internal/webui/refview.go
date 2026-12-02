package webui

import (
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// refView is what a page knows of the owner's references, gathered from every item
// it read, so one item's attachments never contradict another's:
//
//   - items: each item on the radar, and each the owner hid, by reference key
//     (worklist.RefIndexKey of its ID), scored as the radar shows it;
//   - alias: for each address some item's latest conclusive check found GitHub
//     answering from elsewhere (a transfer, a rename; worklist.RefSummary.Resolved,
//     a Gone result's included), where it answered from;
//   - latest: for each final item (an address with every alias followed), the latest
//     conclusive check of any address of it, by any item: details, or Gone.
//
// A nil view knows nothing.
type refView struct {
	items  map[string]worklist.WorkItem
	alias  map[string]worklist.RefKey
	latest map[string]worklist.RefSummary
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
	v.learn(lists...)
	return v
}

// threadRefs is the view a thread's header row attaches from: every check any item
// recorded, and only the items on the radar, or hidden, that it attaches, each on
// the radar scored as the radar scores it (worklist.Rescore).
func threadRefs(it worklist.WorkItem, items []worklist.WorkItem, now time.Time) *refView {
	all := refIndex(items, []worklist.WorkItem{it})
	want := map[string]bool{}
	for _, r := range it.GitHub.References() {
		want[worklist.RefIndexKey(all.final(r).ID())] = true
	}
	v := &refView{items: map[string]worklist.WorkItem{}, alias: all.alias, latest: all.latest}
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

// learn records every conclusive check the items of lists hold: per address the
// latest (alias), then per final item the latest of all its addresses (latest).
func (v *refView) learn(lists ...[]worklist.WorkItem) {
	byAddr := map[string]worklist.RefSummary{}
	for _, items := range lists {
		for _, it := range items {
			for _, s := range it.GitHub.RefInfo {
				if !s.Displayable() && !s.Gone {
					continue // an attempt that read nothing
				}
				k := worklist.RefIndexKey(s.Ref().ID())
				if old, ok := byAddr[k]; !ok || s.CheckedAt.After(old.CheckedAt) {
					byAddr[k] = s
				}
			}
		}
	}
	v.alias = map[string]worklist.RefKey{}
	for k, s := range byAddr {
		if sh := s.Shown(); worklist.RefIndexKey(sh.ID()) != k {
			v.alias[k] = sh
		}
	}
	v.latest = map[string]worklist.RefSummary{}
	for _, s := range byAddr {
		f := worklist.RefIndexKey(v.final(s.Ref()).ID())
		if old, ok := v.latest[f]; !ok || s.CheckedAt.After(old.CheckedAt) {
			v.latest[f] = s
		}
	}
}

// final is the item r names now: r with every known alias followed, stopping at an
// item the page has (on the radar or hidden: GitHub lists it there now) and at a
// cycle (an item moved back).
func (v *refView) final(r worklist.RefKey) worklist.RefKey {
	if v == nil {
		return r
	}
	seen := map[string]bool{}
	for {
		k := worklist.RefIndexKey(r.ID())
		if _, ok := v.items[k]; ok || seen[k] {
			return r
		}
		seen[k] = true
		next, ok := v.alias[k]
		if !ok {
			return r
		}
		r = next
	}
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
	s, ok := v.latest[worklist.RefIndexKey(f.ID())]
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

package worklist

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// RefResolver is what the owner's items know of their references together, so one
// item's check never contradicts another's. Both the page (each parent's
// attachments) and enrich (superseding outdated details, agent.settleRefInfo)
// resolve references through it:
//
//   - an alias, per address some item's latest conclusive check of it found GitHub
//     answering from elsewhere (a transfer or rename: RefSummary.Shown, a Gone
//     result's destination and a superseded check's included), and when that check
//     was made. An alias is retired once any check, of any address, found GitHub
//     answering from the aliased address itself later (served): it had not moved on
//     by then, wherever the walk to it began;
//   - Final, an address with its aliases followed forward in time: from an alias
//     observed at t, only an alias of the next address observed after t is followed,
//     since GitHub answering from that address at t means it had not moved on by
//     then. So a repository renamed and renamed back settles on the latest rename
//     from whichever address the walk begins at. The walk stops at an item the caller
//     holds (stop);
//   - Latest, per final item, the latest evidence of what it shows (RefSummary.Evidence,
//     ordered by ObservedAt) from any address of it, by any item kept current
//     (current: enrich settles only items on the radar, so another item's details
//     may be older than a check it never saw): details, Gone, or details superseded
//     by a later observation. Only details are shown, so a deletion or a
//     supersession hides whatever older details another item holds. A supersession
//     that is no evidence (an item back on the radar, asked to check again) counts
//     against nothing.
//
// A nil resolver knows nothing: every address is its own final item.
type RefResolver struct {
	stop   func(key string) bool
	alias  map[string]refHop
	served map[string]time.Time
	latest map[string]RefSummary
}

// refHop is an alias: GitHub answered for to, as observed by a check at at.
type refHop struct {
	to RefKey
	at time.Time
}

// ResolveRefs gathers the checks the items of lists hold. stop reports, by reference
// key (RefIndexKey), an address that names an item the caller holds, where Final
// stops; nil stops nowhere. current reports an item whose checks are kept current:
// only those decide what Latest shows (every item's redirects count); nil counts
// every item.
func ResolveRefs(stop func(key string) bool, current func(WorkItem) bool, lists ...[]WorkItem) *RefResolver {
	if stop == nil {
		stop = func(string) bool { return false }
	}
	v := &RefResolver{stop: stop, alias: map[string]refHop{}, served: map[string]time.Time{}, latest: map[string]RefSummary{}}
	byAddr := map[string]RefSummary{}
	var content []RefSummary
	for _, items := range lists {
		for _, it := range items {
			cur := current == nil || current(it)
			for _, s := range it.GitHub.RefInfo {
				if !s.Conclusive() {
					continue // an attempt that read nothing
				}
				k := s.Ref().key()
				if old, ok := byAddr[k]; !ok || s.CheckedAt.After(old.CheckedAt) {
					byAddr[k] = s
				}
				if sh := s.Shown().key(); s.CheckedAt.After(v.served[sh]) {
					v.served[sh] = s.CheckedAt
				}
				if cur && s.Evidence() {
					content = append(content, s)
				}
			}
		}
	}
	for k, s := range byAddr {
		if sh := s.Shown(); sh.key() != k && !v.served[k].After(s.CheckedAt) {
			v.alias[k] = refHop{to: sh, at: s.CheckedAt}
		}
	}
	for _, s := range content {
		f := v.Final(s.Ref()).key()
		if old, ok := v.latest[f]; !ok || outranks(s, old) {
			v.latest[f] = s
		}
	}
	return v
}

// outranks reports whether evidence s outranks old: observed later (ObservedAt), or
// at the same moment and more decisive: a deletion over details, details over a
// supersession (whose evidence is most likely those very details).
func outranks(s, old RefSummary) bool {
	if t, u := s.ObservedAt(), old.ObservedAt(); !t.Equal(u) {
		return t.After(u)
	}
	return weight(s) > weight(old)
}

func weight(s RefSummary) int {
	switch {
	case s.Gone:
		return 2
	case s.Displayable():
		return 1
	}
	return 0
}

// Final is the item r names now: r with its aliases followed forward in time,
// stopping at an address the caller holds an item for.
func (v *RefResolver) Final(r RefKey) RefKey {
	f, _ := v.FinalAt(r)
	return f
}

// FinalAt is Final, with the time of the latest observation the walk relied on: the
// last alias it followed, or a later check that found GitHub answering from the
// address it ended at (zero when it followed none and none did).
func (v *RefResolver) FinalAt(r RefKey) (RefKey, time.Time) {
	if v == nil {
		return r, time.Time{}
	}
	var since time.Time
	seen := map[string]bool{}
	for first := true; ; first = false {
		k := r.key()
		if v.stop(k) || seen[k] {
			return r, since
		}
		seen[k] = true
		hop, ok := v.alias[k]
		if !ok || (!first && !hop.at.After(since)) {
			// no later move observed
			if t := v.served[k]; t.After(since) {
				since = t
			}
			return r, since
		}
		r, since = hop.to, hop.at
	}
}

// Latest is the latest evidence of what final item f shows (any address of it, by
// any item kept current), as recorded: keyed by the address that check asked.
func (v *RefResolver) Latest(f RefKey) (RefSummary, bool) {
	if v == nil {
		return RefSummary{}, false
	}
	s, ok := v.latest[f.key()]
	if !ok {
		return RefSummary{}, false
	}
	return cloneRefSummary(s), true
}

// ItemRefInfo is one item's referenced-item details as an enrich pass settled them
// (its lookups' results and the supersessions RefResolver called for), named by the
// item's ID and its GitHub identity (SameGitHubItem: issue ID, type, creation time).
type ItemRefInfo struct {
	ID       string       `json:"id"`
	IssueID  int64        `json:"issue_id,omitempty"`
	Type     ItemType     `json:"type,omitempty"`
	OpenedAt time.Time    `json:"opened_at,omitempty"`
	RefInfo  []RefSummary `json:"ref_info"`
}

// RefInfoFor is the ItemRefInfo of it carrying info.
func RefInfoFor(it WorkItem, info []RefSummary) ItemRefInfo {
	return ItemRefInfo{ID: it.ID, IssueID: it.GitHub.IssueID, Type: it.Type, OpenedAt: it.Signals.OpenedAt, RefInfo: info}
}

// MaxRefInfoBatch bounds the items one ApplyRefInfo call (one agent-plane request)
// carries.
const MaxRefInfoBatch = 5000

// MaxRefEntries bounds the summaries one write carries counted per item (every
// item's list, shared summaries counted each time): what the store builds for the
// rows it changes, beside the compact encoding the request limit bounds.
const MaxRefEntries = 20000

// RefUpdates is ItemRefInfo updates as one write sends them: each distinct summary
// once (Summaries), and per item the indexes of its summaries there. Many items
// naming one issue share its lookup's result, so the size of a write grows with the
// distinct observations, not with every parent that repeats them.
type RefUpdates struct {
	Summaries []RefSummary  `json:"summaries"`
	Items     []ItemRefRefs `json:"items"`
}

// ItemRefRefs is one item of RefUpdates: its ID and identity (as ItemRefInfo), and
// its summaries by index into RefUpdates.Summaries.
type ItemRefRefs struct {
	ID       string    `json:"id"`
	IssueID  int64     `json:"issue_id,omitempty"`
	Type     ItemType  `json:"type,omitempty"`
	OpenedAt time.Time `json:"opened_at,omitempty"`
	Refs     []int     `json:"refs"`
}

// PackRefUpdates is updates as one write sends them (RefUpdates).
func PackRefUpdates(updates []ItemRefInfo) RefUpdates {
	var w RefUpdates
	at := map[string]int{}
	for _, u := range updates {
		item := ItemRefRefs{ID: u.ID, IssueID: u.IssueID, Type: u.Type, OpenedAt: u.OpenedAt, Refs: []int{}}
		for _, s := range u.RefInfo {
			b, _ := json.Marshal(s)
			i, ok := at[string(b)]
			if !ok {
				i = len(w.Summaries)
				at[string(b)] = i
				w.Summaries = append(w.Summaries, s)
			}
			item.Refs = append(item.Refs, i)
		}
		w.Items = append(w.Items, item)
	}
	return w
}

// bounded validates w (Validate) and returns the summaries some item names, each
// held to the stored bounds once (BoundReferences; nil for one that names no valid
// reference, or that no item names). Items share the bounded summaries: none is
// copied per item here.
func (w RefUpdates) bounded() ([]*RefSummary, error) {
	if err := w.Validate(); err != nil {
		return nil, err
	}
	used := make([]bool, len(w.Summaries))
	for _, it := range w.Items {
		for _, i := range it.Refs {
			used[i] = true
		}
	}
	out := make([]*RefSummary, len(w.Summaries))
	for i, s := range w.Summaries {
		if !used[i] {
			continue // named by no item: never normalized, never kept
		}
		g := GitHubRef{RefInfo: []RefSummary{s}}
		BoundReferences(&g)
		if len(g.RefInfo) == 1 {
			out[i] = &g.RefInfo[0]
		}
	}
	return out, nil
}

// Validate reports whether w is a write ApplyRefUpdates accepts: every item has an ID
// and at most MaxRefInfo summaries, each held by w, and w carries at most
// MaxRefInfoBatch items, MaxRefEntries summaries counted per item, and MaxRefEntries
// distinct summaries (a write read from a request is held to all of these as it is
// read, DecodeRefUpdates).
func (w RefUpdates) Validate() error {
	if len(w.Items) > MaxRefInfoBatch {
		return errors.New("too many items in one write")
	}
	if len(w.Summaries) > MaxRefEntries {
		return errors.New("too many summaries in one write")
	}
	entries := 0
	for _, it := range w.Items {
		if it.ID == "" || len(it.Refs) > MaxRefInfo {
			return errors.New("every item needs an id and at most MaxRefInfo summaries")
		}
		if entries += len(it.Refs); entries > MaxRefEntries {
			return errors.New("too many summaries in one write")
		}
		for _, i := range it.Refs {
			if i < 0 || i >= len(w.Summaries) {
				return errors.New("an item names a summary the write does not hold")
			}
		}
	}
	return nil
}

// ApplyRefInfo is ApplyRefUpdates for updates as a pass holds them.
func ApplyRefInfo(ctx context.Context, store Store, ownerID string, updates []ItemRefInfo) error {
	if len(updates) == 0 {
		return nil
	}
	return ApplyRefUpdates(ctx, store, ownerID, PackRefUpdates(updates))
}

// ApplyRefUpdates folds each item's details into the stored row of ownerID's item
// with its ID (KeepReferences), and changes nothing else, all in one Store.Update: a
// pass's results and the supersessions they call for, across every item naming the
// issue, land together or not at all, so no partial write can leave one item holding
// a deletion while another still shows older details. An update for an item that is
// gone, or whose row is now another GitHub item (a path reused), is dropped without
// error.
//
// Each distinct summary is held to the stored bounds once and shared; an item's own
// list is built only as its row is changed, so the memory a write takes grows with
// its distinct summaries and the rows it changes, never with every item repeating
// them.
func ApplyRefUpdates(ctx context.Context, store Store, ownerID string, w RefUpdates) error {
	sums, err := w.bounded()
	if err != nil {
		return err
	}
	if len(w.Items) == 0 {
		return nil
	}
	byID := make(map[string]ItemRefRefs, len(w.Items))
	for _, u := range w.Items {
		byID[u.ID] = u
	}
	return store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		var changed []WorkItem
		for _, it := range current {
			u, ok := byID[it.ID]
			if !ok {
				continue
			}
			who := WorkItem{Type: u.Type, Signals: Signals{OpenedAt: u.OpenedAt}, GitHub: GitHubRef{IssueID: u.IssueID}}
			if !SameGitHubItem(it, who) {
				continue
			}
			info := make([]RefSummary, 0, len(u.Refs))
			for _, i := range u.Refs {
				if s := sums[i]; s != nil {
					info = append(info, *s)
				}
			}
			// The bounded summaries are shared, read-only, by every row this write
			// changes: no per-row copy, so memory grows with distinct summaries.
			inc := WorkItem{GitHub: GitHubRef{RefInfo: info}}
			keepReferences(&inc, it, func(s RefSummary) RefSummary { return s })
			it.GitHub.RefInfo = inc.GitHub.RefInfo
			changed = append(changed, it)
		}
		return changed, nil
	})
}

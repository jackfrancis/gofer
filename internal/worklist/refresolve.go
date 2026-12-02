package worklist

import "time"

// RefResolver is what the owner's items know of their references together, so one
// item's copy of a check never contradicts another's. Both the page (each parent's
// attachments) and enrich (settling every parent's stored copies, SettleRefInfo)
// resolve references through it:
//
//   - an alias, per address some item's latest conclusive check of it found GitHub
//     answering from elsewhere (a transfer or rename: RefSummary.Shown, a Gone
//     result's destination included), and when that check was made;
//   - Final, an address with every alias followed, stopping at an item the caller
//     holds (stop) and settling a cycle (a repository renamed and renamed back) on
//     the destination of its most recently observed rename, so every address in it
//     names one item;
//   - Latest, per final item, the latest conclusive check of any address of it, by
//     any item: details, or Gone.
//
// A nil resolver knows nothing: every address is its own final item.
type RefResolver struct {
	stop   func(key string) bool
	alias  map[string]refHop
	latest map[string]RefSummary
}

// refHop is an alias: GitHub answered for to, as observed by a check at at.
type refHop struct {
	to RefKey
	at time.Time
}

// ResolveRefs gathers every conclusive check the items of lists hold. stop reports,
// by reference key (RefIndexKey), an address that names an item the caller holds,
// where Final stops; nil stops nowhere.
func ResolveRefs(stop func(key string) bool, lists ...[]WorkItem) *RefResolver {
	if stop == nil {
		stop = func(string) bool { return false }
	}
	v := &RefResolver{stop: stop, alias: map[string]refHop{}, latest: map[string]RefSummary{}}
	byAddr := map[string]RefSummary{}
	for _, items := range lists {
		for _, it := range items {
			for _, s := range it.GitHub.RefInfo {
				if !s.Displayable() && !s.Gone {
					continue // an attempt that read nothing
				}
				k := s.Ref().key()
				if old, ok := byAddr[k]; !ok || s.CheckedAt.After(old.CheckedAt) {
					byAddr[k] = s
				}
			}
		}
	}
	for k, s := range byAddr {
		if sh := s.Shown(); sh.key() != k {
			v.alias[k] = refHop{to: sh, at: s.CheckedAt}
		}
	}
	for _, s := range byAddr {
		f := v.Final(s.Ref()).key()
		if old, ok := v.latest[f]; !ok || s.CheckedAt.After(old.CheckedAt) {
			v.latest[f] = s
		}
	}
	return v
}

// Final is the item r names now: r with every alias followed, stopping at an address
// the caller holds an item for. A cycle settles on the destination of the alias in
// it observed last (ties: the smallest key), whichever address the walk began from.
func (v *RefResolver) Final(r RefKey) RefKey {
	if v == nil {
		return r
	}
	var path []string
	at := map[string]int{}
	for {
		k := r.key()
		if v.stop(k) {
			return r
		}
		if i, ok := at[k]; ok {
			return v.settleCycle(path[i:])
		}
		at[k] = len(path)
		path = append(path, k)
		hop, ok := v.alias[k]
		if !ok {
			return r
		}
		r = hop.to
	}
}

// settleCycle is the item a cycle of aliases names: the destination of its latest.
func (v *RefResolver) settleCycle(cycle []string) RefKey {
	best := cycle[0]
	for _, k := range cycle[1:] {
		a, b := v.alias[k], v.alias[best]
		if a.at.After(b.at) || (a.at.Equal(b.at) && k < best) {
			best = k
		}
	}
	return v.alias[best].to
}

// Next is the alias of r's own address, if any: where its latest check found GitHub
// answering from.
func (v *RefResolver) Next(r RefKey) (RefKey, bool) {
	if v == nil {
		return RefKey{}, false
	}
	hop, ok := v.alias[r.key()]
	return hop.to, ok
}

// Latest is the latest conclusive check of final item f (any address of it, by any
// item), as recorded: keyed by the address that check asked.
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

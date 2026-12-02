package worklist

import "time"

// RefResolver is what the owner's items know of their references together, so one
// item's check never contradicts another's. Both the page (each parent's
// attachments) and enrich (superseding outdated details, agent.settleRefInfo)
// resolve references through it:
//
//   - an alias, per address some item's latest conclusive check of it found GitHub
//     answering from elsewhere (a transfer or rename: RefSummary.Shown, a Gone
//     result's destination and a superseded check's included), and when that check
//     was made;
//   - Final, an address with its aliases followed forward in time: from an alias
//     observed at t, only an alias of the next address observed after t is followed,
//     since GitHub answering from that address at t means it had not moved on by
//     then. So a repository renamed and renamed back settles on the latest rename
//     from whichever address the walk begins at. The walk stops at an item the caller
//     holds (stop);
//   - Latest, per final item, the latest check of any address of it by any item kept
//     current (current: enrich settles only items on the radar, so another item's
//     details may be older than a check it never saw): details, Gone, or Superseded.
//     Only details are shown, so a deletion or a superseded check hides whatever
//     older details another item holds.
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

// ResolveRefs gathers the checks the items of lists hold. stop reports, by reference
// key (RefIndexKey), an address that names an item the caller holds, where Final
// stops; nil stops nowhere. current reports an item whose checks are kept current:
// only those decide what Latest shows (every item's redirects count); nil counts
// every item.
func ResolveRefs(stop func(key string) bool, current func(WorkItem) bool, lists ...[]WorkItem) *RefResolver {
	if stop == nil {
		stop = func(string) bool { return false }
	}
	v := &RefResolver{stop: stop, alias: map[string]refHop{}, latest: map[string]RefSummary{}}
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
				if old, ok := byAddr[k]; !ok || laterCheck(s, old) {
					byAddr[k] = s
				}
				if cur {
					content = append(content, s)
				}
			}
		}
	}
	for k, s := range byAddr {
		if sh := s.Shown(); sh.key() != k {
			v.alias[k] = refHop{to: sh, at: s.CheckedAt}
		}
	}
	for _, s := range content {
		f := v.Final(s.Ref()).key()
		if old, ok := v.latest[f]; !ok || laterCheck(s, old) {
			v.latest[f] = s
		}
	}
	return v
}

// laterCheck reports whether s outranks old: checked later, or at the same time
// without details where old has them (a deletion or supersession is not undone by
// the same moment's details).
func laterCheck(s, old RefSummary) bool {
	if !s.CheckedAt.Equal(old.CheckedAt) {
		return s.CheckedAt.After(old.CheckedAt)
	}
	return !s.Displayable() && old.Displayable()
}

// Final is the item r names now: r with its aliases followed forward in time,
// stopping at an address the caller holds an item for.
func (v *RefResolver) Final(r RefKey) RefKey {
	if v == nil {
		return r
	}
	var since time.Time
	seen := map[string]bool{}
	for first := true; ; first = false {
		k := r.key()
		if v.stop(k) || seen[k] {
			return r
		}
		seen[k] = true
		hop, ok := v.alias[k]
		if !ok || (!first && !hop.at.After(since)) {
			return r // no later move observed
		}
		r, since = hop.to, hop.at
	}
}

// Latest is the latest check of final item f (any address of it, by any item kept
// current), as recorded: keyed by the address that check asked.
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

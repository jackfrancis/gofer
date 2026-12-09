package ingest

import (
	"maps"
	"time"
)

// maxItemRefreshTimes bounds the item refresh times kept per owner (LastRefresh). An
// item's entry is dropped once a whole refresh started after it, so the map holds only
// items refreshed alone since the last whole refresh; past the bound the oldest go.
const maxItemRefreshTimes = 1000

// LastRefresh reports when ownerID's latest ingest run that the backend reported
// Succeeded started: whole is the latest whole refresh's (a Refresh click, a scheduled
// tick, the backfill; zero for none), and items, for each item refreshed alone since
// (RefreshItem, a follow-up owed for some items), the latest such run's that covered
// it. An item was last refreshed at the later of whole and its own entry. A run's time
// is when gofer reserved it, just before dispatching it: everything it read from
// GitHub it read after that, however late the backend's acceptance reached gofer. A
// run that failed, or ended without gofer learning how, is not counted, and neither
// is one restored from a ledger record that kept no scope. The map is the caller's.
func (i *Ingestor) LastRefresh(ownerID string) (whole time.Time, items map[string]time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.refreshed[ownerID], maps.Clone(i.itemsRefreshed[ownerID])
}

// LastRefreshSettling reports whether LastRefresh may still change for ownerID with
// no refresh in flight: the owner's run is past its deadline with its outcome unknown
// and the backend is being asked, or may still be (finalProbe; at most maxFinalReads
// lookups). A page that shows the times and does not watch refreshes (an idle thread)
// watches until it is false, then stops. A lookup outstanding past settleCutoff (a
// backend that ignores cancellation) no longer counts, though it is still the one
// every caller shares, so a page never watches a stalled one for good.
func (i *Ingestor) LastRefreshSettling(ownerID string) bool {
	key := ingestKey(ownerID)
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	cur := i.runs[key]
	if cur == nil || !cur.outcomeUnknown(now, key) {
		return false
	}
	if cur.final != nil {
		return now.Before(cur.finalAt.Add(settleCutoff * i.finalProbeWait))
	}
	return cur.finalReads < maxFinalReads
}

// settleCutoff is how many final lookup bounds (finalProbeWait) an outstanding lookup
// counts as settling (LastRefreshSettling): one that has not ended by then ignored
// its context, and may never end.
const settleCutoff = 2

// noteSucceededLocked records that r, an ingest run of ownerID's, succeeded
// (LastRefresh), and reports whether that changed anything. The caller holds i.mu.
func (i *Ingestor) noteSucceededLocked(ownerID string, r *run) bool {
	if r.id == "" || r.started.IsZero() || r.scopeUnknown {
		return false // never accepted, or what it refreshed is not known
	}
	at := r.started
	whole := i.refreshed[ownerID]
	if len(r.items) == 0 {
		if !at.After(whole) {
			return false
		}
		i.refreshed[ownerID] = at
		for id, t := range i.itemsRefreshed[ownerID] {
			if !t.After(at) {
				delete(i.itemsRefreshed[ownerID], id)
			}
		}
		if len(i.itemsRefreshed[ownerID]) == 0 {
			delete(i.itemsRefreshed, ownerID)
		}
		return true
	}
	if !at.After(whole) {
		return false
	}
	m := i.itemsRefreshed[ownerID]
	changed := false
	for _, id := range r.items {
		if at.After(m[id]) {
			if m == nil {
				m = map[string]time.Time{}
				i.itemsRefreshed[ownerID] = m
			}
			m[id] = at
			changed = true
		}
	}
	pruneItemTimes(m, maxItemRefreshTimes)
	return changed
}

// pruneItemTimes drops the oldest entries of m until it holds at most limit.
func pruneItemTimes(m map[string]time.Time, limit int) {
	for len(m) > limit {
		var oldest string
		for id, at := range m {
			if oldest == "" || at.Before(m[oldest]) || (at.Equal(m[oldest]) && id < oldest) {
				oldest = id
			}
		}
		delete(m, oldest)
	}
}

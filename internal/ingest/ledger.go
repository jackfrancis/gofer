package ingest

import (
	"context"
	"maps"
	"slices"
	"time"
)

// IngestRecord is what a RunLedger keeps for one owner: the generation counter, the
// refresh version, and the owner's current ingest run as the gate holds it.
type IngestRecord struct {
	Gen  uint64 // the last generation handed to a reservation (never reused)
	Done uint64 // the highest generation known to have ended
	// The current run; RunGen is 0 when there is none.
	RunGen  uint64    // its generation
	RunID   string    // the backend's id for it; empty while acceptance is unknown
	RunAt   time.Time // when it was reserved, or accepted once it was
	Pending bool      // reserved, and whether the backend accepted it is not known
	// RunUntil is when the run stops counting as in flight however it went: for one
	// of unknown acceptance, the latest moment the backend could have accepted it
	// plus the run's deadline (holdPending, holdUncertain); for an accepted run,
	// RunAt plus the deadline.
	RunUntil time.Time
	// RunStarted is when the current run was reserved, before Submit (run.started),
	// and RunItems the items it refreshes alone (nil for a whole refresh), known only
	// when RunScopeKnown: a record written before they were kept has neither, and a
	// success of that run then says nothing about what it refreshed (LastRefresh).
	RunStarted    time.Time
	RunItems      []string
	RunScopeKnown bool
	// Refreshed is when the owner's latest successful whole refresh started, and
	// ItemsRefreshed when the latest successful refresh of each item alone since
	// did (Ingestor.LastRefresh); zero and nil for none.
	Refreshed      time.Time
	ItemsRefreshed map[string]time.Time
}

// RunLedger persists each owner's IngestRecord. The in-flight gate and the refresh
// version are otherwise in memory, and runs outlive a web-tier restart: without it a
// restarted web tier could start a second ingest while the first is still writing
// (two runs landing out of order), and a page open across the restart would compare
// refresh versions from two processes. storage.WorklistStore implements it; without
// one (no DATA_DIR) a restart forgets both, as before.
type RunLedger interface {
	IngestRuns(ctx context.Context) (map[string]IngestRecord, error)
	PutIngestRun(ctx context.Context, ownerID string, rec IngestRecord) error
}

// ledgerTimeout bounds one ledger write.
const ledgerTimeout = 5 * time.Second

// UseLedger loads every owner's record from l and keeps l up to date from now on; it
// fails if the records cannot be read, and then attaches nothing (the caller should
// not serve, since the gate would be empty). A current run that has not been seen
// to end and is within its deadline is restored into the gate, so neither the
// schedule, a Refresh, nor the empty-worklist poll starts another until it ends: an
// accepted run until the backend reports it ended (an id the backend no longer knows
// reads as a failed status read, which blocks only until the deadline), one of
// unknown acceptance until the latest moment it could still be running (RunUntil). A
// run past that counts as ended.
// Call it before serving.
func (i *Ingestor) UseLedger(ctx context.Context, l RunLedger) error {
	recs, err := l.IngestRuns(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ledger = l
	for owner, rec := range recs {
		i.gens[owner], i.dones[owner] = max(rec.Gen, rec.RunGen, rec.Done), rec.Done
		if !rec.Refreshed.IsZero() {
			i.refreshed[owner] = rec.Refreshed
		}
		if items := keptItemTimes(rec.ItemsRefreshed, rec.Refreshed); len(items) > 0 {
			i.itemsRefreshed[owner] = items
		}
		if rec.RunGen == 0 {
			continue
		}
		r := &run{id: rec.RunID, at: rec.RunAt, g: refreshGate, gen: rec.RunGen,
			uncertain: rec.Pending || rec.RunID == "", until: rec.RunUntil,
			started: rec.RunStarted, items: slices.Clone(rec.RunItems),
			scopeUnknown: !rec.RunScopeKnown || rec.RunStarted.IsZero()}
		if r.uncertain && r.until.IsZero() {
			r.until = rec.RunAt.Add(holdPending) // a record without its expiry: assume the longest
		}
		if r.expired(now) {
			// It ended, as far as the gate goes. An accepted one whose outcome may never
			// have been read is kept, holding nothing (expired), so the next reservation
			// asks the backend how it went before replacing it (outcomeUnknown).
			i.dones[owner] = max(i.dones[owner], rec.RunGen)
			if r.id != "" && !r.uncertain && !r.scopeUnknown {
				i.runs[ingestKey(owner)] = r
			}
			continue
		}
		if rec.RunGen <= rec.Done {
			continue // seen to end: its outcome was read then
		}
		i.runs[ingestKey(owner)] = r
	}
	return nil
}

// persist writes ownerID's record, as the gate now holds it, to the ledger, if there
// is one, and returns the write's error (also logged). Writes for one Ingestor are
// serialized and each takes the state as it is when its turn comes, so the last write
// is always the newest state.
func (i *Ingestor) persist(ownerID string) error {
	i.persistMu.Lock()
	defer i.persistMu.Unlock()
	i.mu.Lock()
	l := i.ledger
	rec := IngestRecord{Gen: i.gens[ownerID], Done: i.dones[ownerID],
		Refreshed: i.refreshed[ownerID], ItemsRefreshed: maps.Clone(i.itemsRefreshed[ownerID])}
	if cur := i.runs[ingestKey(ownerID)]; cur != nil && cur.gen > 0 {
		rec.RunGen, rec.RunID, rec.RunAt = cur.gen, cur.id, cur.at
		if !cur.scopeUnknown {
			rec.RunStarted, rec.RunItems, rec.RunScopeKnown = cur.started, slices.Clone(cur.items), true
		}
		rec.Pending = cur.pending || cur.uncertain
		rec.RunUntil = cur.deadline()
		if cur.pending {
			// Submit has not returned (and starts only after this write): if gofer
			// stops now, the backend may still accept the run up to the end of the
			// dispatch window, counted from this write, not from the reservation,
			// since the wait for earlier writes is not bounded by ledgerTimeout.
			rec.RunUntil = time.Now().Add(holdPending)
		}
	}
	i.mu.Unlock()
	if l == nil || rec.Gen == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerTimeout)
	defer cancel()
	if err := l.PutIngestRun(ctx, ownerID, rec); err != nil {
		i.log.Warn("recording the ingest run failed", "owner", ownerID, "run_id", rec.RunID, "err", err)
		return err
	}
	return nil
}

// keptItemTimes is a stored record's item refresh times as the Ingestor keeps them
// (noteSucceededLocked): only items refreshed after the whole refresh, at most
// maxItemRefreshTimes.
func keptItemTimes(stored map[string]time.Time, whole time.Time) map[string]time.Time {
	var out map[string]time.Time
	for id, at := range stored {
		if id == "" || !at.After(whole) {
			continue
		}
		if out == nil {
			out = map[string]time.Time{}
		}
		out[id] = at
	}
	pruneItemTimes(out, maxItemRefreshTimes)
	return out
}

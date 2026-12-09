package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackfrancis/gofer/internal/ingest"
)

var _ ingest.RunLedger = (*WorklistStore)(nil)

// IngestRuns returns every owner's ingest record (ingest.RunLedger).
func (s *WorklistStore) IngestRuns(ctx context.Context) (map[string]ingest.IngestRecord, error) {
	rows, err := s.db.sql.QueryContext(ctx,
		`SELECT owner_id, gen, done, run_gen, run_id, run_at, pending, run_until, refreshed_at, items_refreshed, run_started, run_items FROM ingest_runs`)
	if err != nil {
		return nil, fmt.Errorf("storage: list ingest runs: %w", err)
	}
	defer rows.Close()
	out := map[string]ingest.IngestRecord{}
	for rows.Next() {
		var (
			owner, runID, items                                          string
			gen, done, runGen, runAt, pend, until, refreshed, runStarted int64
			runItems                                                     sql.NullString
		)
		if err := rows.Scan(&owner, &gen, &done, &runGen, &runID, &runAt, &pend, &until, &refreshed, &items, &runStarted, &runItems); err != nil {
			return nil, fmt.Errorf("storage: list ingest runs: %w", err)
		}
		rec := ingest.IngestRecord{Gen: uint64(gen), Done: uint64(done), RunGen: uint64(runGen), RunID: runID, Pending: pend != 0}
		if runAt != 0 {
			rec.RunAt = time.Unix(0, runAt)
		}
		if until != 0 {
			rec.RunUntil = time.Unix(0, until)
		}
		if refreshed != 0 {
			rec.Refreshed = time.Unix(0, refreshed)
		}
		// The current run's scope, when its record kept one (NULL: written before
		// this was kept, or unreadable): unknown otherwise, never a whole refresh.
		if runItems.Valid && runStarted != 0 {
			var ids []string
			if json.Unmarshal([]byte(runItems.String), &ids) == nil {
				rec.RunStarted, rec.RunScopeKnown = time.Unix(0, runStarted), true
				if len(ids) > 0 {
					rec.RunItems = ids
				}
			}
		}
		// The item times are display data: an unreadable list is dropped, never a
		// reason to refuse the gate's state.
		var nanos map[string]int64
		if json.Unmarshal([]byte(items), &nanos) == nil {
			for id, n := range nanos {
				if n == 0 {
					continue
				}
				if rec.ItemsRefreshed == nil {
					rec.ItemsRefreshed = map[string]time.Time{}
				}
				rec.ItemsRefreshed[id] = time.Unix(0, n)
			}
		}
		out[owner] = rec
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list ingest runs: %w", err)
	}
	return out, nil
}

// PutIngestRun replaces ownerID's ingest record (ingest.RunLedger).
func (s *WorklistStore) PutIngestRun(ctx context.Context, ownerID string, rec ingest.IngestRecord) error {
	if ownerID == "" {
		return fmt.Errorf("storage: ingest run: owner is required")
	}
	var runAt, pend, until int64
	if !rec.RunAt.IsZero() {
		runAt = rec.RunAt.UnixNano()
	}
	if !rec.RunUntil.IsZero() {
		until = rec.RunUntil.UnixNano()
	}
	if rec.Pending {
		pend = 1
	}
	var refreshed int64
	if !rec.Refreshed.IsZero() {
		refreshed = rec.Refreshed.UnixNano()
	}
	nanos := map[string]int64{}
	for id, at := range rec.ItemsRefreshed {
		if !at.IsZero() {
			nanos[id] = at.UnixNano()
		}
	}
	items, err := json.Marshal(nanos)
	if err != nil {
		return fmt.Errorf("storage: record ingest run: %w", err)
	}
	var runStarted int64
	var runItems sql.NullString
	if rec.RunScopeKnown && !rec.RunStarted.IsZero() {
		ids := rec.RunItems
		if ids == nil {
			ids = []string{} // a whole refresh: known, and empty
		}
		b, err := json.Marshal(ids)
		if err != nil {
			return fmt.Errorf("storage: record ingest run: %w", err)
		}
		runStarted, runItems = rec.RunStarted.UnixNano(), sql.NullString{String: string(b), Valid: true}
	}
	_, err = s.db.sql.ExecContext(ctx, `
		INSERT INTO ingest_runs (owner_id, gen, done, run_gen, run_id, run_at, pending, run_until, refreshed_at, items_refreshed, run_started, run_items) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (owner_id) DO UPDATE SET
			gen = excluded.gen, done = excluded.done, run_gen = excluded.run_gen,
			run_id = excluded.run_id, run_at = excluded.run_at, pending = excluded.pending,
			run_until = excluded.run_until, refreshed_at = excluded.refreshed_at,
			items_refreshed = excluded.items_refreshed, run_started = excluded.run_started,
			run_items = excluded.run_items`,
		ownerID, int64(rec.Gen), int64(rec.Done), int64(rec.RunGen), rec.RunID, runAt, pend, until, refreshed, string(items), runStarted, runItems)
	if err != nil {
		return fmt.Errorf("storage: record ingest run: %w", err)
	}
	return nil
}

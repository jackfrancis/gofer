package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackfrancis/gofer/internal/worksession"
)

// WorkSessionStore is the SQLite worksession.Store: one row per session, its listing
// apart from the whole session, so List reads no thread.
type WorkSessionStore struct {
	db *DB
}

// WorkSessions returns the work session store over this database.
func (db *DB) WorkSessions() *WorkSessionStore { return &WorkSessionStore{db: db} }

// WorkSessions returns the work session store over the worklist's database, so the
// server finds it from the worklist store it is given.
func (s *WorklistStore) WorkSessions() worksession.Store { return s.db.WorkSessions() }

var _ worksession.Store = (*WorkSessionStore)(nil)

// Get implements worksession.Store.
func (s *WorkSessionStore) Get(ctx context.Context, ownerID, id string) (worksession.Session, bool, error) {
	return getSession(ctx, s.db.sql, ownerID, id)
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getSession(ctx context.Context, q rowQueryer, ownerID, id string) (worksession.Session, bool, error) {
	var doc []byte
	err := q.QueryRowContext(ctx, `SELECT doc FROM work_sessions WHERE owner_id = ? AND id = ?`, ownerID, id).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return worksession.Session{}, false, nil
	}
	if err != nil {
		return worksession.Session{}, false, fmt.Errorf("storage: get work session: %w", err)
	}
	var sess worksession.Session
	if err := json.Unmarshal(doc, &sess); err != nil {
		return worksession.Session{}, false, fmt.Errorf("storage: decode work session: %w", err)
	}
	return sess, true, nil
}

// List implements worksession.Store.
func (s *WorkSessionStore) List(ctx context.Context, ownerID string) ([]worksession.Summary, error) {
	rows, err := s.db.sql.QueryContext(ctx,
		`SELECT summary FROM work_sessions WHERE owner_id = ? ORDER BY updated_at DESC, id`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("storage: list work sessions: %w", err)
	}
	defer rows.Close()
	out := []worksession.Summary{}
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			return nil, fmt.Errorf("storage: list work sessions: %w", err)
		}
		var sum worksession.Summary
		if err := json.Unmarshal(doc, &sum); err != nil {
			return nil, fmt.Errorf("storage: decode work session summary: %w", err)
		}
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list work sessions: %w", err)
	}
	worksession.SortSummaries(out)
	return out, nil
}

// Update implements worksession.Store, in one transaction.
func (s *WorkSessionStore) Update(ctx context.Context, ownerID, id string, fn func(*worksession.Session, bool) (bool, error)) error {
	tx, err := s.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: update work session: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	sess, exists, err := getSession(ctx, tx, ownerID, id)
	if err != nil {
		return err
	}
	changed, err := fn(&sess, exists)
	if err != nil || !changed {
		return err
	}
	if len(sess.Thread) == 0 {
		// A session is stored only with its conversation.
		if _, err := tx.ExecContext(ctx, `DELETE FROM work_sessions WHERE owner_id = ? AND id = ?`, ownerID, id); err != nil {
			return fmt.Errorf("storage: remove work session: %w", err)
		}
		return commitSession(tx)
	}
	sess.ID = id
	doc, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("storage: encode work session: %w", err)
	}
	summary, err := json.Marshal(sess.Summary())
	if err != nil {
		return fmt.Errorf("storage: encode work session summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO work_sessions (owner_id, id, summary, doc, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (owner_id, id) DO UPDATE SET summary = excluded.summary, doc = excluded.doc, updated_at = excluded.updated_at`,
		ownerID, id, string(summary), string(doc), sess.UpdatedAt.UnixNano()); err != nil {
		return fmt.Errorf("storage: write work session: %w", err)
	}
	return commitSession(tx)
}

func commitSession(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: update work session: %w", err)
	}
	return nil
}

// Evict implements worksession.Store: past MaxSessions, the least recently active
// confirmed sessions go (worksession.Evictable), in one transaction.
func (s *WorkSessionStore) Evict(ctx context.Context, ownerID string, now time.Time) error {
	tx, err := s.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: trim work sessions: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	rows, err := tx.QueryContext(ctx, `SELECT summary FROM work_sessions WHERE owner_id = ?`, ownerID)
	if err != nil {
		return fmt.Errorf("storage: trim work sessions: %w", err)
	}
	var sums []worksession.Summary
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			rows.Close()
			return fmt.Errorf("storage: trim work sessions: %w", err)
		}
		var sum worksession.Summary
		if err := json.Unmarshal(doc, &sum); err != nil {
			rows.Close()
			return fmt.Errorf("storage: decode work session summary: %w", err)
		}
		sums = append(sums, sum)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("storage: trim work sessions: %w", err)
	}
	if len(sums) <= worksession.MaxSessions {
		return nil
	}
	for _, id := range worksession.Evictable(sums, now) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM work_sessions WHERE owner_id = ? AND id = ?`, ownerID, id); err != nil {
			return fmt.Errorf("storage: trim work sessions: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: trim work sessions: %w", err)
	}
	return nil
}

// Delete implements worksession.Store.
func (s *WorkSessionStore) Delete(ctx context.Context, ownerID, id string) error {
	if _, err := s.db.sql.ExecContext(ctx, `DELETE FROM work_sessions WHERE owner_id = ? AND id = ?`, ownerID, id); err != nil {
		return fmt.Errorf("storage: delete work session: %w", err)
	}
	return nil
}

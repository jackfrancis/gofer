package ingest

import (
	"context"
	"fmt"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// SessionParam is the run parameter of a github-converse run that answers a work
// session's turn (internal/worksession, ADR 0015) instead of an item's: the session's
// ID, with the turn in run parameter turn. A runtime that does not know it finds no
// item to answer and fails the run, which the session page shows as an answer that
// never came.
const SessionParam = "session"

// ConverseSession requests a github-converse run answering the user turn turn of
// ownerID's work session sessionID, with the chosen model (empty = the default). A run
// for the same turn already in flight is shared, and the error matches ErrRunShared;
// a refusal wraps ErrNotAccepted, after which no run exists.
func (i *Ingestor) ConverseSession(ctx context.Context, ownerID, sessionID, turn, endpoint, model string) error {
	params := i.runParams(ownerID)
	params[SessionParam] = sessionID
	params["turn"] = turn
	if endpoint != "" {
		params["ai_endpoint"] = endpoint
	}
	if model != "" {
		params["ai_model"] = model
	}
	levels := i.efforts[effortModel{params["ai_endpoint"], params["ai_model"]}]
	if v := levels[worklist.EffortMedium]; v != "" {
		params[EffortMediumParam] = v
	}
	if v := levels[worklist.EffortMax]; v != "" {
		params[EffortMaxParam] = v
	}
	key := runKey{owner: ownerID, task: taskSession, item: sessionID, turn: turn}
	mine, ok := i.reserve(ctx, key, converseGate, nil)
	if !ok {
		return fmt.Errorf("ingest: session %s turn %s: %w", sessionID, turn, ErrRunShared)
	}
	id, err := i.submit(ctx, RunSpec{
		TaskRef:    taskConverse,
		Parameters: params,
		Subject:    ownerID,
		Scopes:     []string{"signals:read", "metadata:write"},
		Audience:   i.audience,
		Deadline:   converseDeadline,
	})
	i.settle(key, mine, id, err)
	return err
}

// SessionRunning reports whether a run answering turn of ownerID's session sessionID
// may still answer: dispatched within its deadline and not seen to end. With probe, a
// run that still looks live is asked about once (Dispatcher.Status); a failed status
// read counts it as running, as its deadline bounds the wait. Without, it answers from
// gofer's records alone and makes no backend call. gofer keeps these records in
// memory, so after a restart it reports false.
func (i *Ingestor) SessionRunning(ctx context.Context, ownerID, sessionID, turn string, probe bool) bool {
	key := runKey{owner: ownerID, task: taskSession, item: sessionID, turn: turn}
	i.mu.Lock()
	r := i.runs[key]
	live := r != nil && !r.expired(time.Now()) && r.liveLocally()
	probe = probe && live && !r.pending && r.id != ""
	i.mu.Unlock()
	if !probe {
		return live
	}
	failed, succeeded, _, err := i.probeRun(ctx, key)
	return err != nil || !(failed || succeeded)
}

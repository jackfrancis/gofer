-- Schema version 5: work sessions (internal/worksession, ADR 0015), conversations
-- about the radar items a filter selected. Each row is one session: its listing
-- (summary: filters, items, first message, turn count, as JSON) apart from the whole
-- session (doc, thread included), so the Work Sessions page reads no thread.
CREATE TABLE work_sessions (
    owner_id   TEXT    NOT NULL,
    id         TEXT    NOT NULL,
    summary    TEXT    NOT NULL,
    doc        TEXT    NOT NULL,
    updated_at INTEGER NOT NULL,        -- the session's last activity (Unix nanoseconds)
    PRIMARY KEY (owner_id, id)
);
CREATE INDEX work_sessions_recent ON work_sessions (owner_id, updated_at);

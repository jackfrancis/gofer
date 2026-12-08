-- Schema version 4: when each owner's latest successful refresh started
-- (ingest.Ingestor.LastRefresh), which the refresh buttons' tooltips report, so a
-- restart does not forget it: the whole refresh's, and each item refreshed alone
-- since (a JSON object of item ID to Unix nanoseconds). The current run also keeps
-- what a success of it would record: when it was reserved, before dispatch, and the
-- items it refreshes alone (a JSON array, empty for a whole refresh). A run recorded
-- before this migration has neither (run_items NULL): its success records nothing.
ALTER TABLE ingest_runs ADD COLUMN refreshed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ingest_runs ADD COLUMN items_refreshed TEXT NOT NULL DEFAULT '{}';
ALTER TABLE ingest_runs ADD COLUMN run_started INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ingest_runs ADD COLUMN run_items TEXT;

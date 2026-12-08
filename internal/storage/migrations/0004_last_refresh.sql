-- Schema version 4: when each owner's latest successful refresh started
-- (ingest.Ingestor.LastRefresh), which the refresh buttons' tooltips report, so a
-- restart does not forget it: the whole refresh's, and each item refreshed alone
-- since (a JSON object of item ID to Unix nanoseconds).
ALTER TABLE ingest_runs ADD COLUMN refreshed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ingest_runs ADD COLUMN items_refreshed TEXT NOT NULL DEFAULT '{}';

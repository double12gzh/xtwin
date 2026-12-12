ALTER TABLE deferred_events
	ADD COLUMN IF NOT EXISTS not_before_at TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_deferred_not_before
	ON deferred_events(status, not_before_at, created_at ASC)
	WHERE replayed_at = '';

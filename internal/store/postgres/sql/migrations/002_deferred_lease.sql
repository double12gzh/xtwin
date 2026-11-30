ALTER TABLE deferred_events
	ADD COLUMN IF NOT EXISTS lease_until TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_deferred_lease
	ON deferred_events(created_at ASC)
	WHERE replayed_at = '';

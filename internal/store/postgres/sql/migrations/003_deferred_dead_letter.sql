ALTER TABLE deferred_events
	ADD COLUMN IF NOT EXISTS max_attempts INTEGER NOT NULL DEFAULT 12;

ALTER TABLE deferred_events
	ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'pending';

UPDATE deferred_events
SET status = 'replayed'
WHERE replayed_at != '' AND status = 'pending';

CREATE INDEX IF NOT EXISTS idx_deferred_status
	ON deferred_events(status, created_at ASC);

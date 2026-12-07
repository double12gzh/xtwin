ALTER TABLE scheduled_actions ADD COLUMN expires_at TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_expires_at ON scheduled_actions(status, expires_at);

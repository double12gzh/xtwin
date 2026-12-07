-- Add additive expires_at expiry guard on scheduled_actions.
ALTER TABLE scheduled_actions ADD COLUMN IF NOT EXISTS expires_at TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_expires_at ON scheduled_actions(status, expires_at);

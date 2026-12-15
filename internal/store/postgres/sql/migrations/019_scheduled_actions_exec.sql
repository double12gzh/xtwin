ALTER TABLE scheduled_actions ADD COLUMN IF NOT EXISTS idempotency_key TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN IF NOT EXISTS payload_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN IF NOT EXISTS executed_at TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN IF NOT EXISTS result_json TEXT NOT NULL DEFAULT '{}';

CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_actions_idem
	ON scheduled_actions(idempotency_key) WHERE idempotency_key <> '';

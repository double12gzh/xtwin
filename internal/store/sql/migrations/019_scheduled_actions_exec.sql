ALTER TABLE scheduled_actions ADD COLUMN idempotency_key TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN payload_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN executed_at TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduled_actions ADD COLUMN result_json TEXT NOT NULL DEFAULT '{}';

CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_actions_idem
	ON scheduled_actions(idempotency_key) WHERE idempotency_key <> '';

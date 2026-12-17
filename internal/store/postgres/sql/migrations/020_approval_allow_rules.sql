CREATE TABLE IF NOT EXISTS approval_allow_rules (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	action_kind TEXT NOT NULL,
	tool_pattern TEXT NOT NULL DEFAULT '',
	max_risk TEXT NOT NULL CHECK (max_risk IN ('low', 'medium')),
	created_by TEXT NOT NULL DEFAULT '',
	source_approval_id TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL DEFAULT '',
	revoked_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_approval_allow_rules_lookup
	ON approval_allow_rules(agent, action_kind, revoked_at);

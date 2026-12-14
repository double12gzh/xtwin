CREATE TABLE IF NOT EXISTS agent_runtime_overrides (
	agent_name TEXT PRIMARY KEY,
	auto_reply TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT ''
);

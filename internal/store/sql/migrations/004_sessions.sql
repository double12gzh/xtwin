CREATE TABLE IF NOT EXISTS agent_sessions (
	session_key TEXT PRIMARY KEY,
	executor TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	session_id TEXT NOT NULL,
	cwd TEXT NOT NULL DEFAULT '',
	turn_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_updated ON agent_sessions(updated_at DESC);

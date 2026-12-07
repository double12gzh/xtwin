CREATE TABLE IF NOT EXISTS awaiting_clues (
	id TEXT PRIMARY KEY,
	channel TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	actor_id TEXT NOT NULL,
	agent_name TEXT NOT NULL DEFAULT '',
	original_intent TEXT NOT NULL DEFAULT '',
	original_text TEXT NOT NULL DEFAULT '',
	question_summary TEXT NOT NULL DEFAULT '',
	missing_clues_json TEXT NOT NULL DEFAULT '[]',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'consumed', 'expired')),
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_awaiting_clues_lookup ON awaiting_clues(channel, thread_id, actor_id, status, expires_at DESC);

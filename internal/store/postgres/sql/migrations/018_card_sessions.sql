CREATE TABLE IF NOT EXISTS card_sessions (
	id TEXT PRIMARY KEY,
	channel TEXT NOT NULL,
	correlation_key TEXT NOT NULL,
	card_id TEXT NOT NULL DEFAULT '',
	surface_id TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'processing',
	title TEXT NOT NULL DEFAULT '',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_card_sessions_channel_corr
	ON card_sessions(channel, correlation_key);

CREATE INDEX IF NOT EXISTS idx_card_sessions_card_id
	ON card_sessions(channel, card_id) WHERE card_id <> '';

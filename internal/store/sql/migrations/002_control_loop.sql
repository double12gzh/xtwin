CREATE TABLE IF NOT EXISTS approvals (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	target_agent TEXT NOT NULL,
	subject TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	target_fingerprint TEXT NOT NULL DEFAULT '',
	channel TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	external_ref TEXT NOT NULL DEFAULT '',
	decided_by TEXT NOT NULL DEFAULT '',
	decided_at TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, created_at DESC);

CREATE TABLE IF NOT EXISTS alert_cooldowns (
	alert_key TEXT PRIMARY KEY,
	last_sent_at TEXT NOT NULL,
	last_summary TEXT NOT NULL DEFAULT ''
);

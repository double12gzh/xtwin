CREATE TABLE IF NOT EXISTS gate_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL,
	paused INTEGER NOT NULL DEFAULT 0,
	executor_type TEXT NOT NULL,
	radar_mode TEXT NOT NULL DEFAULT 'DM_DRAFT',
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT 'system'
);

CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	status TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	repo TEXT NOT NULL DEFAULT '',
	pr_number INTEGER NOT NULL DEFAULT 0,
	pr_url TEXT NOT NULL DEFAULT '',
	worktree TEXT NOT NULL DEFAULT '',
	source_ref TEXT NOT NULL DEFAULT '',
	hop_count INTEGER NOT NULL DEFAULT 0,
	coder_agent TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	review_sha TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS slots (
	resource TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	stage TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_request_id ON audit_logs(request_id);

CREATE TABLE IF NOT EXISTS sync_cursors (
	key TEXT PRIMARY KEY,
	cursor_time TEXT NOT NULL,
	cursor_id TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

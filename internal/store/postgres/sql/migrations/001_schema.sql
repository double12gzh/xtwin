CREATE TABLE IF NOT EXISTS schema_migrations (
	version TEXT PRIMARY KEY,
	applied_at TEXT NOT NULL
);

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
	id BIGSERIAL PRIMARY KEY,
	request_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL,
	duration_ms BIGINT NOT NULL DEFAULT 0,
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

CREATE TABLE IF NOT EXISTS usage_logs (
	id BIGSERIAL PRIMARY KEY,
	request_id TEXT NOT NULL DEFAULT '',
	actor TEXT NOT NULL DEFAULT '',
	agent_name TEXT NOT NULL DEFAULT '',
	executor TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_logs_created ON usage_logs(created_at DESC);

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

CREATE TABLE IF NOT EXISTS inbound_dedup (
	dedup_key TEXT PRIMARY KEY,
	channel TEXT NOT NULL,
	event_id TEXT NOT NULL,
	decision TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbound_dedup_exp ON inbound_dedup(expires_at);

CREATE TABLE IF NOT EXISTS effects (
	id TEXT PRIMARY KEY,
	effect_kind TEXT NOT NULL,
	idempotency_key TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'unknown', 'dropped')),
	max_attempts INTEGER NOT NULL DEFAULT 1,
	attempt_count INTEGER NOT NULL DEFAULT 0,
	payload_json TEXT NOT NULL DEFAULT '{}',
	result_json TEXT NOT NULL DEFAULT '',
	prior_dropped_audit TEXT NOT NULL DEFAULT '[]',
	reconcile_evidence TEXT NOT NULL DEFAULT '',
	reconciled_by TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE (effect_kind, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_effects_uncertain ON effects(status, updated_at) WHERE status IN ('running', 'unknown');

CREATE TABLE IF NOT EXISTS deferred_events (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	external_event_id TEXT NOT NULL,
	event_json TEXT NOT NULL,
	defer_reason TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL,
	replayed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	UNIQUE (source, external_event_id)
);
CREATE INDEX IF NOT EXISTS idx_deferred_pending ON deferred_events(created_at ASC) WHERE replayed_at = '';

CREATE TABLE IF NOT EXISTS web_login_tickets (
	ticket_hash TEXT PRIMARY KEY,
	expires_at TEXT NOT NULL,
	consumed_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_web_login_tickets_exp ON web_login_tickets(expires_at);

CREATE TABLE IF NOT EXISTS kb_notes (
	id TEXT PRIMARY KEY,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	file_mtime_ns BIGINT NOT NULL DEFAULT 0,
	title TEXT NOT NULL,
	folder TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'published' CHECK (status IN ('draft', 'published', 'archived', 'superseded')),
	curation_tier TEXT NOT NULL DEFAULT 'published' CHECK (curation_tier IN ('raw_candidate', 'curated', 'published', 'superseded')),
	tags_json TEXT NOT NULL DEFAULT '[]',
	summary TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	superseded_by TEXT NOT NULL DEFAULT '',
	wikilinks_json TEXT NOT NULL DEFAULT '[]',
	body_preview TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	UNIQUE (vault_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_kb_notes_scope ON kb_notes(vault_id, status, curation_tier);

CREATE TABLE IF NOT EXISTS kb_notes_fts (
	note_id TEXT PRIMARY KEY,
	vault_id TEXT NOT NULL,
	title_tok TEXT NOT NULL DEFAULT '',
	tags_tok TEXT NOT NULL DEFAULT '',
	summary_tok TEXT NOT NULL DEFAULT '',
	body_tok TEXT NOT NULL DEFAULT '',
	search_tsv TSVECTOR NOT NULL DEFAULT ''::tsvector
);
CREATE INDEX IF NOT EXISTS idx_kb_notes_fts_vault ON kb_notes_fts(vault_id);
CREATE INDEX IF NOT EXISTS idx_kb_notes_fts_tsv ON kb_notes_fts USING GIN (search_tsv);

CREATE TABLE IF NOT EXISTS kb_embeddings (
	note_id TEXT NOT NULL,
	model TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BYTEA NOT NULL,
	indexed_at TEXT NOT NULL,
	PRIMARY KEY (note_id, model)
);
CREATE INDEX IF NOT EXISTS idx_kb_embeddings_sha ON kb_embeddings(content_sha256, model);

CREATE TABLE IF NOT EXISTS kb_telemetry (
	id BIGSERIAL PRIMARY KEY,
	request_id TEXT NOT NULL,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	score DOUBLE PRECISION NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'inject',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_telemetry_path ON kb_telemetry(vault_id, rel_path, created_at DESC);

CREATE TABLE IF NOT EXISTS kb_drafts (
	id TEXT PRIMARY KEY,
	vault_id TEXT NOT NULL,
	approval_id TEXT NOT NULL DEFAULT '',
	draft_rel_path TEXT NOT NULL,
	target_rel_path TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending_review' CHECK (status IN ('pending_review', 'promoted', 'rejected', 'superseded')),
	overlap_json TEXT NOT NULL DEFAULT '[]',
	created_by TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_drafts_status ON kb_drafts(vault_id, status, created_at DESC);

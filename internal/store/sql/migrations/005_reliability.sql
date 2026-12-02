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
	status TEXT NOT NULL DEFAULT 'pending',
	max_attempts INTEGER NOT NULL DEFAULT 12,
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

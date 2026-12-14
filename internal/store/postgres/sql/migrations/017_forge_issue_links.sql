CREATE TABLE IF NOT EXISTS forge_issue_links (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL DEFAULT '',
	repo_key TEXT NOT NULL,
	forge_kind TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	repo TEXT NOT NULL DEFAULT '',
	issue_number INTEGER NOT NULL,
	issue_url TEXT NOT NULL DEFAULT '',
	idempotency_key TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_forge_issue_links_idem
	ON forge_issue_links(repo_key, idempotency_key) WHERE idempotency_key <> '';

CREATE INDEX IF NOT EXISTS idx_forge_issue_links_task
	ON forge_issue_links(task_id);

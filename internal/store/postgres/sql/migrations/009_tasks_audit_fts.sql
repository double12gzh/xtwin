-- Add full-text search parity tables (tsvector + GIN) for tasks and audit_logs.
CREATE TABLE IF NOT EXISTS tasks_fts (
	task_id TEXT PRIMARY KEY,
	title_tok TEXT NOT NULL DEFAULT '',
	agent_tok TEXT NOT NULL DEFAULT '',
	repo_tok TEXT NOT NULL DEFAULT '',
	meta_tok TEXT NOT NULL DEFAULT '',
	search_tsv TSVECTOR NOT NULL DEFAULT ''::tsvector
);
CREATE INDEX IF NOT EXISTS idx_tasks_fts_tsv ON tasks_fts USING GIN (search_tsv);

CREATE TABLE IF NOT EXISTS audit_logs_fts (
	audit_id BIGINT PRIMARY KEY,
	action_tok TEXT NOT NULL DEFAULT '',
	actor_tok TEXT NOT NULL DEFAULT '',
	target_tok TEXT NOT NULL DEFAULT '',
	summary_tok TEXT NOT NULL DEFAULT '',
	search_tsv TSVECTOR NOT NULL DEFAULT ''::tsvector
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_fts_tsv ON audit_logs_fts USING GIN (search_tsv);

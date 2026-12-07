CREATE VIRTUAL TABLE IF NOT EXISTS tasks_fts USING fts5(
	task_id UNINDEXED,
	title_tok,
	agent_tok,
	repo_tok,
	meta_tok,
	tokenize = 'unicode61'
);

CREATE VIRTUAL TABLE IF NOT EXISTS audit_logs_fts USING fts5(
	audit_id UNINDEXED,
	action_tok,
	actor_tok,
	target_tok,
	summary_tok,
	tokenize = 'unicode61'
);

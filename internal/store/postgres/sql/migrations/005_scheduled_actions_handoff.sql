-- Phase 3 P2 Task 17: scheduled_actions & guarded multi-agent task handoff columns.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS hop_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS coder_agent TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS reviewed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS review_sha TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS scheduled_actions (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL DEFAULT 'agent_dispatch',
	target_agent TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL DEFAULT '{}',
	run_at TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	post_check_delay_sec INTEGER NOT NULL DEFAULT 0,
	post_check_status TEXT NOT NULL DEFAULT 'none',
	card_ref TEXT NOT NULL DEFAULT '',
	created_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_due ON scheduled_actions(status, run_at ASC);
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_post_check ON scheduled_actions(status, post_check_status, updated_at ASC);

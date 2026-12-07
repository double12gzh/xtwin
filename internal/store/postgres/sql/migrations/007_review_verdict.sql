-- Enforce three-state review verdict (APPROVE | REQUEST_CHANGES | BLOCKED) on tasks and task_reviews.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS review_verdict TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS task_reviews (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL,
	coder_agent TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL,
	review_sha TEXT NOT NULL,
	verdict TEXT NOT NULL CHECK (verdict IN ('APPROVE', 'REQUEST_CHANGES', 'BLOCKED')),
	summary TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_task_reviews_task ON task_reviews(task_id, created_at DESC);

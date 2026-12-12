CREATE TABLE IF NOT EXISTS thread_subscriptions (
	channel TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'owner' CHECK (role IN ('owner', 'context_only')),
	agent_name TEXT NOT NULL DEFAULT '',
	stopped_by_human INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (channel, thread_id, task_id)
);
CREATE INDEX IF NOT EXISTS idx_thread_subscriptions_lookup ON thread_subscriptions(channel, thread_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_thread_subscriptions_task ON thread_subscriptions(task_id);

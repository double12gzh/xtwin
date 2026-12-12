-- name: UpsertThreadSubscription :exec
INSERT INTO thread_subscriptions (channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(channel, thread_id, task_id) DO UPDATE SET
	role = excluded.role,
	agent_name = CASE WHEN excluded.agent_name != '' THEN excluded.agent_name ELSE thread_subscriptions.agent_name END,
	stopped_by_human = CASE WHEN thread_subscriptions.stopped_by_human = 1 THEN 1 ELSE excluded.stopped_by_human END,
	updated_at = excluded.updated_at;

-- name: GetThreadSubscription :one
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE channel = ? AND thread_id = ? AND task_id = ?;

-- name: ListThreadSubscriptions :many
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE channel = ? AND thread_id = ?
ORDER BY updated_at DESC, created_at DESC, task_id DESC;

-- name: ListThreadSubscriptionsByTask :many
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE task_id = ?
ORDER BY updated_at DESC, created_at DESC, channel ASC, thread_id ASC;

-- name: StopThreadSubscriptionsByThread :execrows
UPDATE thread_subscriptions
SET stopped_by_human = 1, updated_at = ?
WHERE channel = ? AND thread_id = ?;

-- name: StopThreadSubscriptionByTask :execrows
UPDATE thread_subscriptions
SET stopped_by_human = 1, updated_at = ?
WHERE channel = ? AND thread_id = ? AND task_id = ?;

-- name: DeleteThreadSubscriptionsByThread :execrows
DELETE FROM thread_subscriptions
WHERE channel = ? AND thread_id = ? AND stopped_by_human = 0;

-- name: DeleteThreadSubscriptionByTask :execrows
DELETE FROM thread_subscriptions
WHERE channel = ? AND thread_id = ? AND task_id = ? AND stopped_by_human = 0;

-- name: UpsertThreadSubscription :exec
INSERT INTO thread_subscriptions (channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (channel, thread_id, task_id) DO UPDATE SET
	role = EXCLUDED.role,
	agent_name = CASE WHEN EXCLUDED.agent_name != '' THEN EXCLUDED.agent_name ELSE thread_subscriptions.agent_name END,
	stopped_by_human = CASE WHEN thread_subscriptions.stopped_by_human = 1 THEN 1 ELSE EXCLUDED.stopped_by_human END,
	updated_at = EXCLUDED.updated_at;

-- name: GetThreadSubscription :one
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE channel = $1 AND thread_id = $2 AND task_id = $3;

-- name: ListThreadSubscriptions :many
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE channel = $1 AND thread_id = $2
ORDER BY updated_at DESC, created_at DESC, task_id DESC;

-- name: ListThreadSubscriptionsByTask :many
SELECT channel, thread_id, task_id, role, agent_name, stopped_by_human, created_at, updated_at
FROM thread_subscriptions
WHERE task_id = $1
ORDER BY updated_at DESC, created_at DESC, channel ASC, thread_id ASC;

-- name: StopThreadSubscriptionsByThread :execrows
UPDATE thread_subscriptions
SET stopped_by_human = 1, updated_at = $1
WHERE channel = $2 AND thread_id = $3;

-- name: StopThreadSubscriptionByTask :execrows
UPDATE thread_subscriptions
SET stopped_by_human = 1, updated_at = $1
WHERE channel = $2 AND thread_id = $3 AND task_id = $4;

-- name: DeleteThreadSubscriptionsByThread :execrows
DELETE FROM thread_subscriptions
WHERE channel = $1 AND thread_id = $2 AND stopped_by_human = 0;

-- name: DeleteThreadSubscriptionByTask :execrows
DELETE FROM thread_subscriptions
WHERE channel = $1 AND thread_id = $2 AND task_id = $3 AND stopped_by_human = 0;

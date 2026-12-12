-- name: GetGateState :one
SELECT mode, paused, paused_at, executor_type, radar_mode, updated_at, updated_by
FROM gate_state
WHERE id = 1;

-- name: SeedGateState :exec
INSERT INTO gate_state (id, mode, paused, executor_type, updated_at, updated_by)
VALUES (1, $1, 0, $2, $3, 'init')
ON CONFLICT (id) DO NOTHING;

-- name: UpdateGateMode :exec
UPDATE gate_state
SET mode = $1, updated_at = $2, updated_by = $3
WHERE id = 1;

-- name: UpdateGatePaused :exec
UPDATE gate_state
SET paused = $1, paused_at = $2, updated_at = $3, updated_by = $4
WHERE id = 1;

-- name: UpdateGateExecutorType :exec
UPDATE gate_state
SET executor_type = $1, updated_at = $2, updated_by = $3
WHERE id = 1;

-- name: UpdateGateRadarMode :exec
UPDATE gate_state
SET radar_mode = $1, updated_at = $2, updated_by = $3
WHERE id = 1;

-- name: CreateTask :exec
INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: GetTask :one
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at, hop_count, coder_agent, reviewed_by, review_sha, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
WHERE id = $1;

-- name: ListTasks :many
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at, hop_count, coder_agent, reviewed_by, review_sha, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
ORDER BY created_at DESC, id DESC
LIMIT $1;

-- name: ListTasksByStatus :many
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at, hop_count, coder_agent, reviewed_by, review_sha, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
WHERE status = $1
ORDER BY updated_at ASC
LIMIT $2;

-- name: ListTaskIDs :many
SELECT id FROM tasks;

-- name: UpdateTaskStatus :execrows
UPDATE tasks
SET status = CASE WHEN sqlc.arg(status)::text != '' THEN sqlc.arg(status)::text ELSE status END,
    repo = CASE WHEN sqlc.arg(repo)::text != '' THEN sqlc.arg(repo)::text ELSE repo END,
    pr_number = CASE WHEN sqlc.arg(pr_number)::integer > 0 THEN sqlc.arg(pr_number)::integer ELSE pr_number END,
    pr_url = CASE WHEN sqlc.arg(pr_url)::text != '' THEN sqlc.arg(pr_url)::text ELSE pr_url END,
    worktree = CASE WHEN sqlc.arg(worktree)::text != '' THEN sqlc.arg(worktree)::text ELSE worktree END,
    updated_at = sqlc.arg(updated_at)::text
WHERE id = sqlc.arg(id)::text;

-- name: UpdateTaskMetadata :execrows
UPDATE tasks
SET agent_name = CASE WHEN sqlc.arg(agent_name)::text != '' THEN sqlc.arg(agent_name)::text ELSE agent_name END,
    status = CASE WHEN sqlc.arg(status)::text != '' THEN sqlc.arg(status)::text ELSE status END,
    repo = CASE WHEN sqlc.arg(repo)::text != '' THEN sqlc.arg(repo)::text ELSE repo END,
    pr_number = CASE WHEN sqlc.arg(pr_number)::integer > 0 THEN sqlc.arg(pr_number)::integer ELSE pr_number END,
    pr_url = CASE WHEN sqlc.arg(pr_url)::text != '' THEN sqlc.arg(pr_url)::text ELSE pr_url END,
    worktree = CASE WHEN sqlc.arg(worktree)::text != '' THEN sqlc.arg(worktree)::text ELSE worktree END,
    source_ref = CASE WHEN sqlc.arg(source_ref)::text != '' THEN sqlc.arg(source_ref)::text ELSE source_ref END,
    external_id = CASE WHEN sqlc.arg(external_id)::text != '' THEN sqlc.arg(external_id)::text ELSE external_id END,
    hop_count = CASE WHEN sqlc.arg(set_hop_count)::integer != 0 THEN sqlc.arg(hop_count)::integer ELSE hop_count END,
    coder_agent = CASE WHEN sqlc.arg(coder_agent)::text != '' THEN sqlc.arg(coder_agent)::text ELSE coder_agent END,
    reviewed_by = CASE WHEN sqlc.arg(reviewed_by)::text != '' THEN sqlc.arg(reviewed_by)::text ELSE reviewed_by END,
    review_sha = CASE WHEN sqlc.arg(review_sha)::text != '' THEN sqlc.arg(review_sha)::text ELSE review_sha END,
    review_verdict = CASE WHEN sqlc.arg(review_verdict)::text != '' THEN sqlc.arg(review_verdict)::text ELSE review_verdict END,
    policy_version = CASE WHEN BTRIM(policy_version) = '' AND sqlc.arg(policy_version)::text != '' THEN sqlc.arg(policy_version)::text ELSE policy_version END,
    mandate_basis_json = CASE WHEN BTRIM(mandate_basis_json) = '' AND sqlc.arg(mandate_basis_json)::text != '' THEN sqlc.arg(mandate_basis_json)::text ELSE mandate_basis_json END,
    paused_at = CASE WHEN sqlc.arg(set_paused_at)::integer != 0 THEN sqlc.arg(paused_at)::text ELSE paused_at END,
    pause_accumulated_ms = CASE WHEN sqlc.arg(set_pause_accumulated_ms)::integer != 0 THEN sqlc.arg(pause_accumulated_ms)::bigint ELSE pause_accumulated_ms END,
    deadline_at = CASE WHEN sqlc.arg(set_deadline_at)::integer != 0 THEN sqlc.arg(deadline_at)::text ELSE deadline_at END,
    updated_at = sqlc.arg(updated_at)::text
WHERE id = sqlc.arg(id)::text;

-- name: GetSlotHolderForUpdate :one
SELECT holder FROM slots WHERE resource = $1 FOR UPDATE;

-- name: UpdateSlot :exec
UPDATE slots
SET agent_name = $1, stage = $2, updated_at = $3
WHERE resource = $4;

-- name: InsertSlot :exec
INSERT INTO slots (resource, holder, agent_name, stage, updated_at)
VALUES ($1, $2, $3, $4, $5);

-- name: DeleteSlot :exec
DELETE FROM slots WHERE resource = $1;

-- name: InsertAuditLog :exec
INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListAuditLogs :many
SELECT id, request_id, actor, action, target, status, summary, duration_ms, created_at
FROM audit_logs
ORDER BY id DESC
LIMIT $1;

-- name: GetSyncCursorForUpdate :one
SELECT cursor_time, cursor_id
FROM sync_cursors
WHERE key = $1
FOR UPDATE;

-- name: UpsertSyncCursor :exec
INSERT INTO sync_cursors (key, cursor_time, cursor_id, updated_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (key) DO UPDATE SET
	cursor_time = EXCLUDED.cursor_time,
	cursor_id = EXCLUDED.cursor_id,
	updated_at = EXCLUDED.updated_at;

-- name: ListSyncCursors :many
SELECT key, cursor_time, cursor_id, updated_at
FROM sync_cursors
ORDER BY key ASC;

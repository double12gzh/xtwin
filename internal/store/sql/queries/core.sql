-- name: GetGateState :one
SELECT mode, paused, paused_at, executor_type, radar_mode, updated_at, updated_by
FROM gate_state
WHERE id = 1;

-- name: SeedGateState :exec
INSERT OR IGNORE INTO gate_state (id, mode, paused, executor_type, updated_at, updated_by)
VALUES (1, ?, 0, ?, ?, 'init');

-- name: UpdateGateMode :exec
UPDATE gate_state
SET mode = ?, updated_at = ?, updated_by = ?
WHERE id = 1;

-- name: UpdateGatePaused :exec
UPDATE gate_state
SET paused = ?, paused_at = ?, updated_at = ?, updated_by = ?
WHERE id = 1;

-- name: UpdateGateExecutorType :exec
UPDATE gate_state
SET executor_type = ?, updated_at = ?, updated_by = ?
WHERE id = 1;

-- name: UpdateGateRadarMode :exec
UPDATE gate_state
SET radar_mode = ?, updated_at = ?, updated_by = ?
WHERE id = 1;

-- name: CreateTask :exec
INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetTask :one
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, hop_count, coder_agent, reviewed_by, review_sha, created_at, updated_at, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
WHERE id = ?;

-- name: ListTasks :many
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, hop_count, coder_agent, reviewed_by, review_sha, created_at, updated_at, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
ORDER BY created_at DESC, id DESC
LIMIT ?;

-- name: ListTasksByStatus :many
SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, hop_count, coder_agent, reviewed_by, review_sha, created_at, updated_at, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at
FROM tasks
WHERE status = ?
ORDER BY updated_at ASC
LIMIT ?;

-- name: ListTaskIDs :many
SELECT id FROM tasks;

-- name: UpdateTaskStatus :execrows
UPDATE tasks
SET status = CASE WHEN CAST(sqlc.arg(status) AS TEXT) != '' THEN CAST(sqlc.arg(status) AS TEXT) ELSE status END,
    repo = CASE WHEN CAST(sqlc.arg(repo) AS TEXT) != '' THEN CAST(sqlc.arg(repo) AS TEXT) ELSE repo END,
    pr_number = CASE WHEN CAST(sqlc.arg(pr_number) AS INTEGER) > 0 THEN CAST(sqlc.arg(pr_number) AS INTEGER) ELSE pr_number END,
    pr_url = CASE WHEN CAST(sqlc.arg(pr_url) AS TEXT) != '' THEN CAST(sqlc.arg(pr_url) AS TEXT) ELSE pr_url END,
    worktree = CASE WHEN CAST(sqlc.arg(worktree) AS TEXT) != '' THEN CAST(sqlc.arg(worktree) AS TEXT) ELSE worktree END,
    updated_at = CAST(sqlc.arg(updated_at) AS TEXT)
WHERE id = CAST(sqlc.arg(id) AS TEXT);

-- name: UpdateTaskMetadata :execrows
UPDATE tasks
SET agent_name = CASE WHEN CAST(sqlc.arg(agent_name) AS TEXT) != '' THEN CAST(sqlc.arg(agent_name) AS TEXT) ELSE agent_name END,
    status = CASE WHEN CAST(sqlc.arg(status) AS TEXT) != '' THEN CAST(sqlc.arg(status) AS TEXT) ELSE status END,
    repo = CASE WHEN CAST(sqlc.arg(repo) AS TEXT) != '' THEN CAST(sqlc.arg(repo) AS TEXT) ELSE repo END,
    pr_number = CASE WHEN CAST(sqlc.arg(pr_number) AS INTEGER) > 0 THEN CAST(sqlc.arg(pr_number) AS INTEGER) ELSE pr_number END,
    pr_url = CASE WHEN CAST(sqlc.arg(pr_url) AS TEXT) != '' THEN CAST(sqlc.arg(pr_url) AS TEXT) ELSE pr_url END,
    worktree = CASE WHEN CAST(sqlc.arg(worktree) AS TEXT) != '' THEN CAST(sqlc.arg(worktree) AS TEXT) ELSE worktree END,
    source_ref = CASE WHEN CAST(sqlc.arg(source_ref) AS TEXT) != '' THEN CAST(sqlc.arg(source_ref) AS TEXT) ELSE source_ref END,
    external_id = CASE WHEN CAST(sqlc.arg(external_id) AS TEXT) != '' THEN CAST(sqlc.arg(external_id) AS TEXT) ELSE external_id END,
    hop_count = CASE WHEN CAST(sqlc.arg(set_hop_count) AS INTEGER) != 0 THEN CAST(sqlc.arg(hop_count) AS INTEGER) ELSE hop_count END,
    coder_agent = CASE WHEN CAST(sqlc.arg(coder_agent) AS TEXT) != '' THEN CAST(sqlc.arg(coder_agent) AS TEXT) ELSE coder_agent END,
    reviewed_by = CASE WHEN CAST(sqlc.arg(reviewed_by) AS TEXT) != '' THEN CAST(sqlc.arg(reviewed_by) AS TEXT) ELSE reviewed_by END,
    review_sha = CASE WHEN CAST(sqlc.arg(review_sha) AS TEXT) != '' THEN CAST(sqlc.arg(review_sha) AS TEXT) ELSE review_sha END,
    review_verdict = CASE WHEN CAST(sqlc.arg(review_verdict) AS TEXT) != '' THEN CAST(sqlc.arg(review_verdict) AS TEXT) ELSE review_verdict END,
    policy_version = CASE WHEN TRIM(policy_version) = '' AND CAST(sqlc.arg(policy_version) AS TEXT) != '' THEN CAST(sqlc.arg(policy_version) AS TEXT) ELSE policy_version END,
    mandate_basis_json = CASE WHEN TRIM(mandate_basis_json) = '' AND CAST(sqlc.arg(mandate_basis_json) AS TEXT) != '' THEN CAST(sqlc.arg(mandate_basis_json) AS TEXT) ELSE mandate_basis_json END,
    paused_at = CASE WHEN CAST(sqlc.arg(set_paused_at) AS INTEGER) != 0 THEN CAST(sqlc.arg(paused_at) AS TEXT) ELSE paused_at END,
    pause_accumulated_ms = CASE WHEN CAST(sqlc.arg(set_pause_accumulated_ms) AS INTEGER) != 0 THEN CAST(sqlc.arg(pause_accumulated_ms) AS INTEGER) ELSE pause_accumulated_ms END,
    deadline_at = CASE WHEN CAST(sqlc.arg(set_deadline_at) AS INTEGER) != 0 THEN CAST(sqlc.arg(deadline_at) AS TEXT) ELSE deadline_at END,
    updated_at = CAST(sqlc.arg(updated_at) AS TEXT)
WHERE id = CAST(sqlc.arg(id) AS TEXT);

-- name: GetSlotHolder :one
SELECT holder FROM slots WHERE resource = ?;

-- name: UpdateSlot :exec
UPDATE slots
SET agent_name = ?, stage = ?, updated_at = ?
WHERE resource = ?;

-- name: InsertSlot :exec
INSERT INTO slots (resource, holder, agent_name, stage, updated_at)
VALUES (?, ?, ?, ?, ?);

-- name: DeleteSlot :exec
DELETE FROM slots WHERE resource = ?;

-- name: InsertAuditLog :exec
INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListAuditLogs :many
SELECT id, request_id, actor, action, target, status, summary, duration_ms, created_at
FROM audit_logs
ORDER BY id DESC
LIMIT ?;

-- name: GetSyncCursor :one
SELECT cursor_time, cursor_id
FROM sync_cursors
WHERE key = ?;

-- name: UpsertSyncCursor :exec
INSERT INTO sync_cursors (key, cursor_time, cursor_id, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(key) DO UPDATE SET
	cursor_time = excluded.cursor_time,
	cursor_id = excluded.cursor_id,
	updated_at = excluded.updated_at;

-- name: ListSyncCursors :many
SELECT key, cursor_time, cursor_id, updated_at
FROM sync_cursors
ORDER BY key ASC;

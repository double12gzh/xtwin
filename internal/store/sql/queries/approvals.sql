-- name: CreateApproval :exec
INSERT INTO approvals (
	id, kind, status, target_agent, subject, payload_json, target_fingerprint,
	channel, thread_id, external_ref, decided_by, decided_at, request_id,
	policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at,
	created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListApprovalIDs :many
SELECT id FROM approvals;

-- name: GetApproval :one
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
WHERE id = ?;

-- name: ListApprovals :many
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
ORDER BY created_at DESC, id DESC
LIMIT ?;

-- name: ListApprovalsByStatus :many
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
WHERE status = ?
ORDER BY created_at DESC, id DESC
LIMIT ?;

-- name: TransitionApproval :execrows
UPDATE approvals
SET status = CAST(sqlc.arg(new_status) AS TEXT),
    decided_by = CAST(sqlc.arg(decided_by) AS TEXT),
    decided_at = CAST(sqlc.arg(decided_at) AS TEXT),
    updated_at = CAST(sqlc.arg(updated_at) AS TEXT)
WHERE id = CAST(sqlc.arg(id) AS TEXT)
  AND status = CAST(sqlc.arg(expected_status) AS TEXT);

-- name: SetApprovalExternalRef :exec
UPDATE approvals
SET external_ref = ?, updated_at = ?
WHERE id = ?;

-- name: ReopenApproval :exec
UPDATE approvals
SET status = ?, decided_by = '', decided_at = '', updated_at = ?
WHERE id = ? AND status = 'approved';

-- name: ListLegacyApprovalsWithoutFingerprint :many
SELECT id, kind, target_agent, payload_json
FROM approvals
WHERE TRIM(target_fingerprint) = '';

-- name: BackfillApprovalTargetFingerprint :exec
UPDATE approvals
SET target_fingerprint = ?
WHERE id = ? AND TRIM(target_fingerprint) = '';

-- name: GetAlertCooldownLastSent :one
SELECT last_sent_at
FROM alert_cooldowns
WHERE alert_key = ?;

-- name: UpsertAlertCooldown :exec
INSERT INTO alert_cooldowns (alert_key, last_sent_at, last_summary)
VALUES (?, ?, ?)
ON CONFLICT(alert_key) DO UPDATE SET
	last_sent_at = excluded.last_sent_at,
	last_summary = excluded.last_summary;

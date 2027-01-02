-- name: CreateApproval :exec
INSERT INTO approvals (
	id, kind, status, target_agent, subject, payload_json, target_fingerprint,
	channel, thread_id, external_ref, decided_by, decided_at, request_id,
	policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at,
	created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, '', '', $11, $12, $13, $14, $15, $16, $17, $18);

-- name: ListApprovalIDs :many
SELECT id FROM approvals;

-- name: GetApproval :one
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
WHERE id = $1;

-- name: ListApprovals :many
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
ORDER BY created_at DESC, id DESC
LIMIT $1;

-- name: ListApprovalsByStatus :many
SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint,
       channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at,
       policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at
FROM approvals
WHERE status = $1
ORDER BY created_at DESC, id DESC
LIMIT $2;

-- name: TransitionApproval :execrows
UPDATE approvals
SET status = sqlc.arg(new_status)::text,
    decided_by = sqlc.arg(decided_by)::text,
    decided_at = sqlc.arg(decided_at)::text,
    updated_at = sqlc.arg(updated_at)::text
WHERE id = sqlc.arg(id)::text
  AND status = sqlc.arg(expected_status)::text;

-- name: SetApprovalExternalRef :exec
UPDATE approvals
SET external_ref = $1, updated_at = $2
WHERE id = $3;

-- name: ReopenApproval :exec
UPDATE approvals
SET status = $1, decided_by = '', decided_at = '', updated_at = $2
WHERE id = $3 AND status = 'approved';

-- name: GetAlertCooldownLastSent :one
SELECT last_sent_at
FROM alert_cooldowns
WHERE alert_key = $1;

-- name: UpsertAlertCooldown :exec
INSERT INTO alert_cooldowns (alert_key, last_sent_at, last_summary)
VALUES ($1, $2, $3)
ON CONFLICT (alert_key) DO UPDATE SET
	last_sent_at = EXCLUDED.last_sent_at,
	last_summary = EXCLUDED.last_summary;

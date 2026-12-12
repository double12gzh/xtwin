-- name: ClaimPendingDeferredEventsSkipLocked :many
UPDATE deferred_events
SET lease_until = sqlc.arg(lease_until)::text
WHERE id IN (
	SELECT id
	FROM deferred_events
	WHERE status = 'pending'
	  AND replayed_at = ''
	  AND expires_at > sqlc.arg(now_time)::text
	  AND (not_before_at = '' OR not_before_at <= sqlc.arg(now_time)::text)
	  AND (lease_until = '' OR lease_until <= sqlc.arg(now_time)::text)
	ORDER BY created_at ASC, id ASC
	LIMIT sqlc.arg(batch_limit)::integer
	FOR UPDATE SKIP LOCKED
)
RETURNING id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at;

-- name: ListPendingDeferredEvents :many
SELECT id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at
FROM deferred_events
WHERE status = 'pending'
  AND replayed_at = ''
  AND expires_at > $1
  AND (not_before_at = '' OR not_before_at <= $1)
ORDER BY created_at ASC, id ASC
LIMIT $2;

-- name: ListDeadLetterDeferredEvents :many
SELECT id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at
FROM deferred_events
WHERE status = 'dead_letter' AND expires_at > $1
ORDER BY created_at ASC, id ASC
LIMIT $2;

-- name: MarkDeferredReplayed :exec
UPDATE deferred_events
SET replayed_at = $1, status = 'replayed', lease_until = '', not_before_at = ''
WHERE id = $2;

-- name: IncrementDeferredAttempt :exec
UPDATE deferred_events
SET attempts = attempts + 1,
    defer_reason = $1,
    lease_until = '',
    not_before_at = '',
    status = CASE
        WHEN (attempts + 1) >= (CASE WHEN max_attempts <= 0 THEN 12 ELSE max_attempts END)
        THEN 'dead_letter'
        ELSE status
    END
WHERE id = $2;

-- name: PruneExpiredDeferredEvents :execrows
DELETE FROM deferred_events
WHERE expires_at <= $1 OR replayed_at != '';

-- name: PruneExpiredDedup :execrows
DELETE FROM inbound_dedup
WHERE expires_at <= $1;

-- name: PruneTerminalEffects :execrows
DELETE FROM effects
WHERE status IN ('succeeded', 'dropped') AND updated_at < $1;

-- name: InsertWebLoginTicket :exec
INSERT INTO web_login_tickets (ticket_hash, expires_at, consumed_at)
VALUES ($1, $2, '');

-- name: ConsumeWebLoginTicket :execrows
UPDATE web_login_tickets
SET consumed_at = $1
WHERE ticket_hash = $2 AND consumed_at = '' AND expires_at > $1;

-- name: PruneWebLoginTickets :exec
DELETE FROM web_login_tickets
WHERE expires_at <= $1 OR consumed_at != '';

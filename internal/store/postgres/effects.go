package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultDedupChannel   = "default"
	defaultReliabilityTTL = 24 * time.Hour
	defaultWebTicketTTL   = 30 * time.Second
	defaultDeferredCap    = 200
	effectSelectColumns   = `id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at`
	deferredSelectColumns = `id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at`
)

// RecordInboundDedup atomically records an inbound event ID for ttl and reports whether it was already active.
func (s *Store) RecordInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, error) {
	dup, _, err := s.ClaimInboundDedup(ctx, channel, eventID, decision, ttl)
	return dup, err
}

// ClaimInboundDedup atomically claims (channel, eventID) in inbound_dedup under a row lock.
func (s *Store) ClaimInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, string, error) {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultDedupChannel
	}
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return false, "", errcode.ErrParamMissing.WithMsg("inbound dedup event_id is required")
	}
	if ttl <= 0 {
		ttl = defaultReliabilityTTL
	}
	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)
	dedupKey := ch + ":" + evID

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingExp, existingDec string
	err = tx.QueryRowContext(
		ctx,
		`SELECT expires_at, decision FROM inbound_dedup WHERE dedup_key = $1 FOR UPDATE`,
		dedupKey,
	).Scan(&existingExp, &existingDec)
	switch {
	case err == nil && existingExp > nowStr:
		return true, existingDec, nil
	case err == nil:
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE inbound_dedup SET channel = $1, event_id = $2, decision = $3, expires_at = $4, created_at = $5 WHERE dedup_key = $6`,
			ch, evID, strings.TrimSpace(decision), expiresAt, nowStr, dedupKey,
		); updErr != nil {
			return false, "", errcode.ErrInternal.Wrap(updErr)
		}
	case errors.Is(err, sql.ErrNoRows):
		res, insErr := tx.ExecContext(
			ctx,
			`INSERT INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6)
			 ON CONFLICT (dedup_key) DO NOTHING`,
			dedupKey, ch, evID, strings.TrimSpace(decision), expiresAt, nowStr,
		)
		if insErr != nil {
			return false, "", errcode.ErrInternal.Wrap(insErr)
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			// Another concurrent node inserted the same dedup_key first; re-read under row lock.
			if reErr := tx.QueryRowContext(
				ctx,
				`SELECT expires_at, decision FROM inbound_dedup WHERE dedup_key = $1 FOR UPDATE`,
				dedupKey,
			).Scan(&existingExp, &existingDec); reErr != nil {
				return false, "", errcode.ErrInternal.Wrap(reErr)
			}
			if existingExp > nowStr {
				return true, existingDec, nil
			}
			if _, updErr := tx.ExecContext(
				ctx,
				`UPDATE inbound_dedup SET channel = $1, event_id = $2, decision = $3, expires_at = $4, created_at = $5 WHERE dedup_key = $6`,
				ch, evID, strings.TrimSpace(decision), expiresAt, nowStr, dedupKey,
			); updErr != nil {
				return false, "", errcode.ErrInternal.Wrap(updErr)
			}
		}
	default:
		return false, "", errcode.ErrInternal.Wrap(err)
	}

	if err := tx.Commit(); err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	return false, "", nil
}

// PromoteInboundDedup transitions an inbound_dedup claim and refreshes its TTL.
func (s *Store) PromoteInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) error {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultDedupChannel
	}
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return errcode.ErrParamMissing.WithMsg("inbound dedup event_id is required")
	}
	if ttl <= 0 {
		ttl = defaultReliabilityTTL
	}
	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)
	dedupKey := ch + ":" + evID

	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (dedup_key) DO UPDATE SET
		   decision = EXCLUDED.decision,
		   expires_at = EXCLUDED.expires_at`,
		dedupKey, ch, evID, strings.TrimSpace(decision), expiresAt, nowStr,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// HasInboundDedup reports whether an unexpired inbound_dedup record exists for (channel, eventID).
func (s *Store) HasInboundDedup(ctx context.Context, channel, eventID string) (bool, error) {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultDedupChannel
	}
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return false, nil
	}
	var count int
	err := s.db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = $1 AND expires_at > $2`,
		ch+":"+evID, nowRFC3339(),
	).Scan(&count)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return count > 0, nil
}

// DeleteInboundDedup removes one inbound deduplication record.
func (s *Store) DeleteInboundDedup(ctx context.Context, channel, eventID string) error {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultDedupChannel
	}
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM inbound_dedup WHERE dedup_key = $1`, ch+":"+evID); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// PruneExpiredDedup deletes expired inbound_dedup records.
func (s *Store) PruneExpiredDedup(ctx context.Context) (int64, error) {
	n, err := s.queries.PruneExpiredDedup(ctx, nowRFC3339())
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return n, nil
}

// ReserveEffect atomically reserves an Outbox effect record using PostgreSQL row-level FOR UPDATE locking.
func (s *Store) ReserveEffect(ctx context.Context, effectKind, idempotencyKey, payloadJSON string, maxAttempts int, allowRetryDropped bool) (store.Effect, bool, error) {
	kind := strings.TrimSpace(effectKind)
	key := strings.TrimSpace(idempotencyKey)
	if kind == "" || key == "" {
		return store.Effect{}, false, errcode.ErrParamMissing.WithMsg("effect_kind and idempotency_key are required")
	}
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	nowStr := nowRFC3339()
	reqID := logger.RequestIDFromContext(ctx)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Effect{}, false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanEffectRow(tx.QueryRowContext(
		ctx,
		`SELECT `+effectSelectColumns+` FROM effects WHERE effect_kind = $1 AND idempotency_key = $2 FOR UPDATE`,
		kind, key,
	))
	if errors.Is(err, sql.ErrNoRows) {
		eff := store.Effect{
			ID:                "EFF-" + uuid.NewString(),
			EffectKind:        kind,
			IdempotencyKey:    key,
			Status:            store.EffectStatusRunning,
			MaxAttempts:       maxAttempts,
			AttemptCount:      1,
			PayloadJSON:       payloadJSON,
			PriorDroppedAudit: "[]",
			RequestID:         reqID,
			CreatedAt:         nowStr,
			UpdatedAt:         nowStr,
		}
		if _, insErr := tx.ExecContext(
			ctx,
			`INSERT INTO effects (
				id, effect_kind, idempotency_key, status, max_attempts, attempt_count,
				payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by,
				request_id, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, '', '[]', '', '', $8, $9, $10)`,
			eff.ID, eff.EffectKind, eff.IdempotencyKey, eff.Status, eff.MaxAttempts, eff.AttemptCount,
			eff.PayloadJSON, eff.RequestID, eff.CreatedAt, eff.UpdatedAt,
		); insErr != nil {
			if isPGUniqueViolation(insErr) {
				return store.Effect{}, false, errcode.ErrEffectUncertain.WithMsg("effect reserved concurrently").Wrap(insErr)
			}
			return store.Effect{}, false, errcode.ErrInternal.Wrap(insErr)
		}
		if err := tx.Commit(); err != nil {
			return store.Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return eff, false, nil
	}
	if err != nil {
		return store.Effect{}, false, errcode.ErrInternal.Wrap(err)
	}

	switch existing.Status {
	case store.EffectStatusSucceeded:
		return existing, true, nil
	case store.EffectStatusRunning, store.EffectStatusUnknown:
		return existing, false, errcode.ErrEffectUncertain.WithMsg(
			fmt.Sprintf("effect %s (%s:%s) is %s and requires manual reconciliation before retry", existing.ID, kind, key, existing.Status),
		)
	case store.EffectStatusDropped:
		if !allowRetryDropped || existing.AttemptCount >= existing.MaxAttempts {
			return existing, false, errcode.ErrEffectRejected.WithMsg(
				fmt.Sprintf("effect %s (%s:%s) was dropped (attempts=%d/%d)", existing.ID, kind, key, existing.AttemptCount, existing.MaxAttempts),
			)
		}
		dropReason := existing.ResultJSON
		if strings.TrimSpace(dropReason) == "" {
			dropReason = existing.ReconcileEvidence
		}
		auditList := appendPriorDroppedEntry(existing.PriorDroppedAudit, store.PriorDroppedEntry{
			Attempt:   existing.AttemptCount,
			Reason:    logger.RedactSecrets(dropReason),
			DroppedAt: existing.UpdatedAt,
		})
		existing.Status = store.EffectStatusRunning
		existing.AttemptCount++
		existing.PayloadJSON = payloadJSON
		existing.ResultJSON = ""
		existing.PriorDroppedAudit = auditList
		existing.RequestID = reqID
		existing.UpdatedAt = nowStr
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE effects
			 SET status = $1, attempt_count = $2, payload_json = $3, result_json = '',
			     prior_dropped_audit = $4, request_id = $5, updated_at = $6
			 WHERE id = $7`,
			existing.Status, existing.AttemptCount, existing.PayloadJSON,
			existing.PriorDroppedAudit, existing.RequestID, existing.UpdatedAt, existing.ID,
		); updErr != nil {
			return store.Effect{}, false, errcode.ErrInternal.Wrap(updErr)
		}
		if err := tx.Commit(); err != nil {
			return store.Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return existing, false, nil
	default:
		existing.Status = store.EffectStatusRunning
		existing.AttemptCount++
		existing.UpdatedAt = nowStr
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE effects SET status = $1, attempt_count = $2, updated_at = $3 WHERE id = $4`,
			existing.Status, existing.AttemptCount, existing.UpdatedAt, existing.ID,
		); updErr != nil {
			return store.Effect{}, false, errcode.ErrInternal.Wrap(updErr)
		}
		if err := tx.Commit(); err != nil {
			return store.Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return existing, false, nil
	}
}

// FinalizeEffect transitions a running effect to succeeded, dropped, or unknown.
func (s *Store) FinalizeEffect(ctx context.Context, id, newStatus, resultJSON string) (store.Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return store.Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	status := strings.ToLower(strings.TrimSpace(newStatus))
	switch status {
	case store.EffectStatusSucceeded, store.EffectStatusDropped, store.EffectStatusUnknown:
	default:
		return store.Effect{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid finalize status %q", newStatus))
	}
	nowStr := nowRFC3339()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	eff, err := scanEffectRow(tx.QueryRowContext(
		ctx,
		`SELECT `+effectSelectColumns+` FROM effects WHERE id = $1 FOR UPDATE`,
		effectID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return store.Effect{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("effect %s not found", effectID))
	}
	if err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	if eff.Status != store.EffectStatusRunning {
		return store.Effect{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("cannot finalize effect %s from status %q", effectID, eff.Status))
	}
	eff.Status = status
	eff.ResultJSON = logger.RedactSecrets(resultJSON)
	eff.UpdatedAt = nowStr
	if _, updErr := tx.ExecContext(
		ctx,
		`UPDATE effects SET status = $1, result_json = $2, updated_at = $3 WHERE id = $4`,
		eff.Status, eff.ResultJSON, eff.UpdatedAt, eff.ID,
	); updErr != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(updErr)
	}
	if err := tx.Commit(); err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return eff, nil
}

// GetEffect fetches one Outbox effect by ID.
func (s *Store) GetEffect(ctx context.Context, id string) (store.Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return store.Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	eff, err := scanEffectRow(s.db.QueryRowContext(ctx, `SELECT `+effectSelectColumns+` FROM effects WHERE id = $1`, effectID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.Effect{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("effect %s not found", effectID))
	}
	if err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return eff, nil
}

// ListEffects lists Outbox effects filtered by statusFilter.
func (s *Store) ListEffects(ctx context.Context, statusFilter string, limit int) ([]store.Effect, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filter := strings.ToLower(strings.TrimSpace(statusFilter))
	if filter == "" {
		filter = store.EffectFilterAll
	}
	var (
		rows *sql.Rows
		err  error
	)
	switch filter {
	case store.EffectFilterAll:
		rows, err = s.db.QueryContext(ctx, `SELECT `+effectSelectColumns+` FROM effects ORDER BY updated_at DESC, id DESC LIMIT $1`, limit)
	case store.EffectFilterUncertain:
		rows, err = s.db.QueryContext(ctx, `SELECT `+effectSelectColumns+` FROM effects WHERE status IN ('running', 'unknown') ORDER BY updated_at ASC, id ASC LIMIT $1`, limit)
	case store.EffectStatusPending, store.EffectStatusRunning, store.EffectStatusSucceeded, store.EffectStatusUnknown, store.EffectStatusDropped:
		rows, err = s.db.QueryContext(ctx, `SELECT `+effectSelectColumns+` FROM effects WHERE status = $1 ORDER BY updated_at DESC, id DESC LIMIT $2`, filter, limit)
	default:
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported effect status filter %q", statusFilter))
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.Effect, 0)
	for rows.Next() {
		eff, scanErr := scanEffectRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, eff)
	}
	return out, rows.Err()
}

// ReconcileEffect manually resolves a running or unknown effect to succeeded or dropped.
func (s *Store) ReconcileEffect(ctx context.Context, id, targetStatus, evidence, reconciledBy string) (store.Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return store.Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	target := strings.ToLower(strings.TrimSpace(targetStatus))
	if target != store.EffectStatusSucceeded && target != store.EffectStatusDropped {
		return store.Effect{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("reconcile target status must be succeeded or dropped, got %q", targetStatus))
	}
	cleanEvidence := strings.TrimSpace(logger.RedactSecrets(evidence))
	if cleanEvidence == "" {
		return store.Effect{}, errcode.ErrParamMissing.WithMsg("non-empty reconciliation evidence is required")
	}
	actor := strings.TrimSpace(reconciledBy)
	if actor == "" {
		return store.Effect{}, errcode.ErrParamMissing.WithMsg("reconciled_by actor id is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	eff, err := scanEffectRow(tx.QueryRowContext(ctx, `SELECT `+effectSelectColumns+` FROM effects WHERE id = $1 FOR UPDATE`, effectID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.Effect{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("effect %s not found", effectID))
	}
	if err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	if eff.Status != store.EffectStatusRunning && eff.Status != store.EffectStatusUnknown {
		return store.Effect{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("effect %s in status %q cannot be reconciled", effectID, eff.Status))
	}

	eff.Status = target
	eff.ReconcileEvidence = cleanEvidence
	eff.ReconciledBy = actor
	eff.UpdatedAt = nowRFC3339()
	if _, updErr := tx.ExecContext(
		ctx,
		`UPDATE effects SET status = $1, reconcile_evidence = $2, reconciled_by = $3, updated_at = $4 WHERE id = $5`,
		eff.Status, eff.ReconcileEvidence, eff.ReconciledBy, eff.UpdatedAt, eff.ID,
	); updErr != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(updErr)
	}

	linkedApprovalID := store.ExtractLinkedApprovalID(eff.IdempotencyKey, eff.PayloadJSON)
	var aprChanged bool
	if linkedApprovalID != "" {
		var aprKind, aprPayload string
		scanErr := tx.QueryRowContext(
			ctx,
			`SELECT kind, payload_json FROM approvals WHERE id = $1 AND status = $2 FOR UPDATE`,
			linkedApprovalID, store.ApprovalUncertain,
		).Scan(&aprKind, &aprPayload)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return store.Effect{}, errcode.ErrInternal.Wrap(scanErr)
		}
		if scanErr == nil {
			var aprRes sql.Result
			var aprErr error
			if target == store.EffectStatusSucceeded {
				aprRes, aprErr = tx.ExecContext(
					ctx,
					`UPDATE approvals
					 SET status = $1,
					     decided_by = CASE WHEN BTRIM(decided_by) = '' THEN $2::text ELSE decided_by END,
					     decided_at = CASE WHEN BTRIM(decided_at) = '' THEN $3::text ELSE decided_at END,
					     updated_at = $4
					 WHERE id = $5 AND status = $6`,
					store.ApprovalApproved, actor, eff.UpdatedAt, eff.UpdatedAt, linkedApprovalID, store.ApprovalUncertain,
				)
				if aprErr == nil && !strings.EqualFold(strings.TrimSpace(aprKind), store.ApprovalKindKBPromote) {
					var parsed store.ApprovalPayload
					if json.Unmarshal([]byte(aprPayload), &parsed) == nil && strings.TrimSpace(parsed.TaskID) != "" {
						if _, tErr := tx.ExecContext(
							ctx,
							`UPDATE tasks SET status = $1, updated_at = $2 WHERE id = $3 AND status = $4`,
							store.TaskStatusInProgress, eff.UpdatedAt, strings.TrimSpace(parsed.TaskID), store.TaskStatusPending,
						); tErr != nil {
							return store.Effect{}, errcode.ErrInternal.Wrap(tErr)
						}
					}
				}
			} else {
				aprRes, aprErr = tx.ExecContext(
					ctx,
					`UPDATE approvals
					 SET status = $1, decided_by = '', decided_at = '', updated_at = $2
					 WHERE id = $3 AND status = $4`,
					store.ApprovalPending, eff.UpdatedAt, linkedApprovalID, store.ApprovalUncertain,
				)
			}
			if aprErr != nil {
				return store.Effect{}, errcode.ErrInternal.Wrap(aprErr)
			}
			if n, rowsErr := aprRes.RowsAffected(); rowsErr == nil && n > 0 {
				aprChanged = true
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return store.Effect{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventEffectReconciled, eff.ID, actor)
	if aprChanged {
		aprEvent := store.ChangeEventApprovalTransitioned
		if target == store.EffectStatusDropped {
			aprEvent = store.ChangeEventApprovalReopened
		}
		_ = s.NotifyChange(ctx, aprEvent, linkedApprovalID, actor)
	}
	return eff, nil
}

// PruneTerminalEffects deletes terminal ('succeeded' or 'dropped') effects older than olderThan.
func (s *Store) PruneTerminalEffects(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, errcode.ErrParamInvalid.WithMsg("olderThan must be positive")
	}
	cutoff := time.Now().UTC().Add(-olderThan).Format(time.RFC3339)
	n, err := s.queries.PruneTerminalEffects(ctx, cutoff)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return n, nil
}

// EnqueueDeferredEvent persists a transiently deferred inbound event with bounded capacity and deduplication.
func (s *Store) EnqueueDeferredEvent(ctx context.Context, source, externalEventID, eventJSON, deferReason string, ttl time.Duration, maxItems int) (store.DeferredEvent, bool, error) {
	src := strings.TrimSpace(source)
	extID := strings.TrimSpace(externalEventID)
	evJSON := strings.TrimSpace(eventJSON)
	if src == "" || extID == "" || evJSON == "" {
		return store.DeferredEvent{}, false, errcode.ErrParamMissing.WithMsg("source, external_event_id, and event_json are required")
	}
	if ttl <= 0 {
		ttl = defaultReliabilityTTL
	}
	if maxItems <= 0 {
		maxItems = defaultDeferredCap
	}
	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanDeferredRow(tx.QueryRowContext(
		ctx,
		`SELECT `+deferredSelectColumns+` FROM deferred_events WHERE source = $1 AND external_event_id = $2 FOR UPDATE`,
		src, extID,
	))
	if err == nil {
		if existing.Status == store.DeferredStatusPending && existing.ReplayedAt == "" && existing.ExpiresAt > nowStr {
			return existing, false, nil
		}
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM deferred_events WHERE id = $1`, existing.ID); delErr != nil {
			return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(delErr)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}

	var pendingCount int
	if cntErr := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM deferred_events WHERE status = $1 AND replayed_at = '' AND expires_at > $2`,
		store.DeferredStatusPending,
		nowStr,
	).Scan(&pendingCount); cntErr != nil {
		return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(cntErr)
	}
	if pendingCount >= maxItems {
		return store.DeferredEvent{}, false, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("deferred_events queue full (%d/%d)", pendingCount, maxItems))
	}

	ev := store.DeferredEvent{
		ID:              "DEF-" + uuid.NewString(),
		Source:          src,
		ExternalEventID: extID,
		EventJSON:       evJSON,
		DeferReason:     logger.RedactSecrets(strings.TrimSpace(deferReason)),
		Status:          store.DeferredStatusPending,
		MaxAttempts:     store.DefaultDeferredMaxAttempts,
		Attempts:        0,
		ExpiresAt:       expiresAt,
		CreatedAt:       nowStr,
	}
	if _, insErr := tx.ExecContext(
		ctx,
		`INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, '', '', $9)`,
		ev.ID, ev.Source, ev.ExternalEventID, ev.EventJSON, ev.DeferReason, ev.Status, ev.MaxAttempts, ev.ExpiresAt, ev.CreatedAt,
	); insErr != nil {
		return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(insErr)
	}
	if err := tx.Commit(); err != nil {
		return store.DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventDeferredEnqueued, ev.ID, src)
	return ev, true, nil
}

// ListPendingDeferredEvents returns unexpired, un-replayed deferred events in FIFO order.
func (s *Store) ListPendingDeferredEvents(ctx context.Context, limit int) ([]store.DeferredEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.queries.ListPendingDeferredEvents(ctx, sqlcgen.ListPendingDeferredEventsParams{
		ExpiresAt: nowRFC3339(),
		Limit:     int32(limit),
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return deferredFromSQLC(rows), nil
}

// ListDeadLetterDeferredEvents returns unexpired dead-lettered deferred events that exhausted max_attempts.
func (s *Store) ListDeadLetterDeferredEvents(ctx context.Context, limit int) ([]store.DeferredEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.queries.ListDeadLetterDeferredEvents(ctx, sqlcgen.ListDeadLetterDeferredEventsParams{
		ExpiresAt: nowRFC3339(),
		Limit:     int32(limit),
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.DeferredEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.DeferredEvent{
			ID:              r.ID,
			Source:          r.Source,
			ExternalEventID: r.ExternalEventID,
			EventJSON:       r.EventJson,
			DeferReason:     r.DeferReason,
			Status:          r.Status,
			MaxAttempts:     int(r.MaxAttempts),
			Attempts:        int(r.Attempts),
			ExpiresAt:       r.ExpiresAt,
			NotBeforeAt:     r.NotBeforeAt,
			ReplayedAt:      r.ReplayedAt,
			CreatedAt:       r.CreatedAt,
		})
	}
	return out, nil
}

// ClaimPendingDeferredEvents atomically claims up to limit pending deferred events using
// PostgreSQL FOR UPDATE SKIP LOCKED and persists a lease_until timestamp in the same statement
// so concurrent multi-node replayers never duplicate work even after the short claim transaction commits.
func (s *Store) ClaimPendingDeferredEvents(ctx context.Context, limit int) ([]store.DeferredEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	nowUTC := time.Now().UTC()
	leaseTTL := s.deferredLeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultDeferredLeaseTTL
	}
	rows, err := s.queries.ClaimPendingDeferredEventsSkipLocked(ctx, sqlcgen.ClaimPendingDeferredEventsSkipLockedParams{
		LeaseUntil: nowUTC.Add(leaseTTL).Format(time.RFC3339),
		NowTime:    nowUTC.Format(time.RFC3339),
		BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.DeferredEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.DeferredEvent{
			ID:              r.ID,
			Source:          r.Source,
			ExternalEventID: r.ExternalEventID,
			EventJSON:       r.EventJson,
			DeferReason:     r.DeferReason,
			Status:          r.Status,
			MaxAttempts:     int(r.MaxAttempts),
			Attempts:        int(r.Attempts),
			ExpiresAt:       r.ExpiresAt,
			NotBeforeAt:     r.NotBeforeAt,
			ReplayedAt:      r.ReplayedAt,
			CreatedAt:       r.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// MarkDeferredReplayed marks a deferred event as successfully replayed and clears any active lease.
func (s *Store) MarkDeferredReplayed(ctx context.Context, id string) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE deferred_events SET replayed_at = $1, status = $2, attempts = attempts + 1, lease_until = '', not_before_at = '' WHERE id = $3 AND replayed_at = ''`,
		nowRFC3339(), store.DeferredStatusReplayed, defID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var marker int
		chkErr := s.db.QueryRowContext(ctx, `SELECT 1 FROM deferred_events WHERE id = $1`, defID).Scan(&marker)
		if errors.Is(chkErr, sql.ErrNoRows) {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("deferred event %s not found", defID))
		}
		if chkErr != nil {
			return errcode.ErrInternal.Wrap(chkErr)
		}
	}
	return nil
}

// IncrementDeferredAttempt records a failed replay attempt, transitioning to dead_letter when
// attempts >= max_attempts (default 12), and releases its lease.
func (s *Store) IncrementDeferredAttempt(ctx context.Context, id, reason string) error {
	return s.ScheduleDeferredRetry(ctx, id, reason, time.Time{})
}

// ScheduleDeferredRetry records a failed replay attempt, sets an optional not_before_at backoff
// timestamp, transitions to dead_letter when attempts >= max_attempts, and releases its lease.
func (s *Store) ScheduleDeferredRetry(ctx context.Context, id, reason string, notBeforeAt time.Time) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE deferred_events
		 SET attempts = attempts + 1,
		     defer_reason = $1,
		     lease_until = '',
		     not_before_at = $2,
		     status = CASE
		         WHEN (attempts + 1) >= (CASE WHEN max_attempts <= 0 THEN $3 ELSE max_attempts END)
		         THEN $4
		         ELSE status
		     END
		 WHERE id = $5 AND replayed_at = ''`,
		logger.RedactSecrets(strings.TrimSpace(reason)),
		formatPGDeferredNotBefore(notBeforeAt),
		store.DefaultDeferredMaxAttempts,
		store.DeferredStatusDeadLetter,
		defID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var marker int
		chkErr := s.db.QueryRowContext(ctx, `SELECT 1 FROM deferred_events WHERE id = $1`, defID).Scan(&marker)
		if errors.Is(chkErr, sql.ErrNoRows) {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("deferred event %s not found", defID))
		}
		if chkErr != nil {
			return errcode.ErrInternal.Wrap(chkErr)
		}
	}
	return nil
}

// SetDeferredNotBefore updates not_before_at on a pending deferred event without altering attempts.
func (s *Store) SetDeferredNotBefore(ctx context.Context, id string, notBeforeAt time.Time) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE deferred_events SET not_before_at = $1 WHERE id = $2 AND replayed_at = ''`,
		formatPGDeferredNotBefore(notBeforeAt),
		defID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var marker int
		chkErr := s.db.QueryRowContext(ctx, `SELECT 1 FROM deferred_events WHERE id = $1`, defID).Scan(&marker)
		if errors.Is(chkErr, sql.ErrNoRows) {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("deferred event %s not found", defID))
		}
		if chkErr != nil {
			return errcode.ErrInternal.Wrap(chkErr)
		}
	}
	return nil
}

func formatPGDeferredNotBefore(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	u := t.UTC()
	if u.Nanosecond() > 0 {
		u = u.Truncate(time.Second).Add(time.Second)
	}
	return u.Format(time.RFC3339)
}

// PruneExpiredDeferredEvents removes expired or already-replayed deferred events.
func (s *Store) PruneExpiredDeferredEvents(ctx context.Context) (int64, error) {
	n, err := s.queries.PruneExpiredDeferredEvents(ctx, nowRFC3339())
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return n, nil
}

// CreateWebLoginTicket mints a single-use web console login ticket, persisting only its SHA-256 hash.
func (s *Store) CreateWebLoginTicket(ctx context.Context, ttl time.Duration) (rawTicket, expiresAt string, err error) {
	if ttl <= 0 {
		ttl = defaultWebTicketTTL
	}
	var buf [32]byte
	if _, randErr := rand.Read(buf[:]); randErr != nil {
		return "", "", errcode.ErrInternal.Wrap(randErr)
	}
	rawTicket = base64.RawURLEncoding.EncodeToString(buf[:])
	sum := sha256.Sum256([]byte(rawTicket))
	ticketHash := hex.EncodeToString(sum[:])

	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt = nowUTC.Add(ttl).Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	_ = qtx.PruneWebLoginTickets(ctx, nowStr)
	if err := qtx.InsertWebLoginTicket(ctx, sqlcgen.InsertWebLoginTicketParams{
		TicketHash: ticketHash,
		ExpiresAt:  expiresAt,
	}); err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	return rawTicket, expiresAt, nil
}

// ConsumeWebLoginTicket atomically consumes a single-use login ticket once.
func (s *Store) ConsumeWebLoginTicket(ctx context.Context, rawTicket string) (bool, error) {
	trimmed := strings.TrimSpace(rawTicket)
	if trimmed == "" {
		return false, nil
	}
	sum := sha256.Sum256([]byte(trimmed))
	n, err := s.queries.ConsumeWebLoginTicket(ctx, sqlcgen.ConsumeWebLoginTicketParams{
		ConsumedAt: nowRFC3339(),
		TicketHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return n > 0, nil
}

// ReadWebMetrics aggregates low-cardinality Prometheus/Web Console metrics from PostgreSQL.
func (s *Store) ReadWebMetrics(ctx context.Context) (store.WebMetricsSnapshot, error) {
	nowUTC := time.Now().UTC()
	nowStr := nowUTC.Format(time.RFC3339)

	snap := store.WebMetricsSnapshot{
		EffectsByStatus: make(map[string]int64),
		AuditCounts:     make([]store.AuditMetricCount, 0),
	}

	effRows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM effects GROUP BY status`)
	if err != nil {
		return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for effRows.Next() {
		var status string
		var cnt int64
		if scanErr := effRows.Scan(&status, &cnt); scanErr != nil {
			_ = effRows.Close()
			return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.EffectsByStatus[status] = cnt
		if status == store.EffectStatusUnknown {
			snap.OutboxUnknownCount = cnt
		}
		if status == store.EffectStatusRunning {
			snap.OutboxRunningCount = cnt
		}
	}
	if closeErr := effRows.Close(); closeErr != nil {
		return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(closeErr)
	}

	var oldestUnknown sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(updated_at) FROM effects WHERE status = 'unknown'`).Scan(&oldestUnknown); err == nil && oldestUnknown.Valid {
		if ts, parseErr := time.Parse(time.RFC3339, oldestUnknown.String); parseErr == nil && nowUTC.After(ts) {
			snap.OutboxUnknownOldestAgeSec = nowUTC.Sub(ts).Seconds()
		}
	}

	var oldestDeferred sql.NullString
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT COUNT(*), MIN(created_at) FROM deferred_events WHERE status = $1 AND replayed_at = '' AND expires_at > $2`,
		store.DeferredStatusPending,
		nowStr,
	).Scan(&snap.DeferredPending, &oldestDeferred); err != nil {
		return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	if oldestDeferred.Valid {
		if ts, parseErr := time.Parse(time.RFC3339, oldestDeferred.String); parseErr == nil && nowUTC.After(ts) {
			snap.DeferredOldestAgeSec = nowUTC.Sub(ts).Seconds()
		}
	}

	audRows, err := s.db.QueryContext(ctx, `SELECT action, status, COUNT(*) FROM audit_logs GROUP BY action, status ORDER BY action ASC, status ASC`)
	if err != nil {
		return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for audRows.Next() {
		var item store.AuditMetricCount
		if scanErr := audRows.Scan(&item.Action, &item.Status, &item.Count); scanErr != nil {
			_ = audRows.Close()
			return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.AuditCounts = append(snap.AuditCounts, item)
	}
	if closeErr := audRows.Close(); closeErr != nil {
		return store.WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(closeErr)
	}

	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_notes`).Scan(&snap.KBNotesTotal)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT request_id), COUNT(*) FROM kb_telemetry`).Scan(&snap.KBSearchQueriesTotal, &snap.KBSearchHitsTotal)
	return snap, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanEffectRow(sc rowScanner) (store.Effect, error) {
	var e store.Effect
	err := sc.Scan(
		&e.ID, &e.EffectKind, &e.IdempotencyKey, &e.Status, &e.MaxAttempts, &e.AttemptCount,
		&e.PayloadJSON, &e.ResultJSON, &e.PriorDroppedAudit, &e.ReconcileEvidence, &e.ReconciledBy,
		&e.RequestID, &e.CreatedAt, &e.UpdatedAt,
	)
	return e, err
}

func scanDeferredRow(sc rowScanner) (store.DeferredEvent, error) {
	var d store.DeferredEvent
	err := sc.Scan(
		&d.ID, &d.Source, &d.ExternalEventID, &d.EventJSON, &d.DeferReason,
		&d.Status, &d.MaxAttempts, &d.Attempts, &d.ExpiresAt, &d.NotBeforeAt, &d.ReplayedAt, &d.CreatedAt,
	)
	return d, err
}

func deferredFromSQLC(rows []sqlcgen.ListPendingDeferredEventsRow) []store.DeferredEvent {
	out := make([]store.DeferredEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.DeferredEvent{
			ID:              r.ID,
			Source:          r.Source,
			ExternalEventID: r.ExternalEventID,
			EventJSON:       r.EventJson,
			DeferReason:     r.DeferReason,
			Status:          r.Status,
			MaxAttempts:     int(r.MaxAttempts),
			Attempts:        int(r.Attempts),
			ExpiresAt:       r.ExpiresAt,
			NotBeforeAt:     r.NotBeforeAt,
			ReplayedAt:      r.ReplayedAt,
			CreatedAt:       r.CreatedAt,
		})
	}
	return out
}

func appendPriorDroppedEntry(existingJSON string, entry store.PriorDroppedEntry) string {
	var entries []store.PriorDroppedEntry
	_ = json.Unmarshal([]byte(existingJSON), &entries)
	entries = append(entries, entry)
	raw, err := json.Marshal(entries)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

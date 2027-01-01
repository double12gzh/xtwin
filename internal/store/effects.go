package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Outbox effect status constants.
const (
	EffectStatusPending   = "pending"
	EffectStatusRunning   = "running"
	EffectStatusSucceeded = "succeeded"
	EffectStatusUnknown   = "unknown"
	EffectStatusDropped   = "dropped"
)

// Outbox effect list filter constants.
const (
	EffectFilterAll       = "all"
	EffectFilterUncertain = "uncertain"
)

// Inbound deduplication claim states stored in inbound_dedup.decision.
const (
	InboundDedupInFlight = "in_flight"
	InboundDedupAccepted = "accepted"
)

// Deferred event lifecycle status constants and default retry budget.
const (
	DeferredStatusPending      = "pending"
	DeferredStatusReplayed     = "replayed"
	DeferredStatusDeadLetter   = "dead_letter"
	DefaultDeferredMaxAttempts = 12
)

const (
	defaultDedupChannel   = "default"
	defaultReliabilityTTL = 24 * time.Hour
	defaultWebTicketTTL   = 30 * time.Second
	defaultDeferredCap    = 200
	effectSelectColumns   = `id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at`
	deferredSelectColumns = `id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at`
)

// Effect represents one Outbox ledger record tracking an external side effect.
type Effect struct {
	ID                string `json:"id"`
	EffectKind        string `json:"effect_kind"`
	IdempotencyKey    string `json:"idempotency_key"`
	Status            string `json:"status"`
	MaxAttempts       int    `json:"max_attempts"`
	AttemptCount      int    `json:"attempt_count"`
	PayloadJSON       string `json:"payload_json"`
	ResultJSON        string `json:"result_json,omitempty"`
	PriorDroppedAudit string `json:"prior_dropped_audit,omitempty"`
	ReconcileEvidence string `json:"reconcile_evidence,omitempty"`
	ReconciledBy      string `json:"reconciled_by,omitempty"`
	RequestID         string `json:"request_id,omitempty"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

// PriorDroppedEntry captures an audit summary for a previously dropped effect attempt prior to retry.
type PriorDroppedEntry struct {
	Attempt   int    `json:"attempt"`
	Reason    string `json:"reason"`
	DroppedAt string `json:"dropped_at"`
}

const reliabilityMigrationErrMsg = "reliability migration failed"

func (s *Store) migrateReliability(ctx context.Context) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(reliabilityMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateReliabilityTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(reliabilityMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateReliabilityTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationReliability, reliabilityMigrationErrMsg); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "deferred_events", "max_attempts", "INTEGER NOT NULL DEFAULT 12"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "deferred_events", "status", "TEXT NOT NULL DEFAULT 'pending'"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE deferred_events SET status = ? WHERE replayed_at != '' AND status = ?`,
		DeferredStatusReplayed,
		DeferredStatusPending,
	); err != nil {
		return errcode.ErrInternal.WithMsg(reliabilityMigrationErrMsg).Wrap(err)
	}
	return nil
}

// ReserveEffect atomically reserves an Outbox effect record prior to executing an external side effect.
// It returns cached=true when the effect already succeeded, ErrEffectUncertain for running/unknown,
// and ErrEffectRejected when a dropped effect cannot be retried.
func (s *Store) ReserveEffect(ctx context.Context, effectKind, idempotencyKey, payloadJSON string, maxAttempts int, allowRetryDropped bool) (Effect, bool, error) {
	return s.reserveEffectAt(ctx, effectKind, idempotencyKey, payloadJSON, maxAttempts, allowRetryDropped, time.Now().UTC())
}

func (s *Store) reserveEffectAt(ctx context.Context, effectKind, idempotencyKey, payloadJSON string, maxAttempts int, allowRetryDropped bool, now time.Time) (Effect, bool, error) {
	kind := strings.TrimSpace(effectKind)
	key := strings.TrimSpace(idempotencyKey)
	if kind == "" || key == "" {
		return Effect{}, false, errcode.ErrParamMissing.WithMsg("effect_kind and idempotency_key are required")
	}
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	reqID := logger.RequestIDFromContext(ctx)
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return Effect{}, false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanEffectRow(tx.QueryRowContext(
		ctx,
		`SELECT `+effectSelectColumns+` FROM effects WHERE effect_kind = ? AND idempotency_key = ?`,
		kind,
		key,
	))
	if errors.Is(err, sql.ErrNoRows) {
		eff := Effect{
			ID:                "EFF-" + shortUUID(),
			EffectKind:        kind,
			IdempotencyKey:    key,
			Status:            EffectStatusRunning,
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
				payload_json, result_json, prior_dropped_audit, reconcile_evidence,
				reconciled_by, request_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, '', '', ?, ?, ?)`,
			eff.ID, eff.EffectKind, eff.IdempotencyKey, eff.Status, eff.MaxAttempts, eff.AttemptCount,
			eff.PayloadJSON, eff.PriorDroppedAudit, eff.RequestID, eff.CreatedAt, eff.UpdatedAt,
		); insErr != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(insErr)
		}
		if err := tx.Commit(); err != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return eff, false, nil
	}
	if err != nil {
		return Effect{}, false, errcode.ErrInternal.Wrap(err)
	}

	switch existing.Status {
	case EffectStatusSucceeded:
		if err := tx.Commit(); err != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return existing, true, nil
	case EffectStatusRunning, EffectStatusUnknown:
		return existing, false, errcode.ErrEffectUncertain.WithMsg(
			fmt.Sprintf("effect %s (%s) is already %s", existing.ID, existing.EffectKind, existing.Status),
		)
	case EffectStatusPending:
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE effects
			 SET status = ?, attempt_count = attempt_count + 1, payload_json = ?, request_id = ?, updated_at = ?
			 WHERE id = ? AND status = ?`,
			EffectStatusRunning, payloadJSON, reqID, nowStr, existing.ID, EffectStatusPending,
		); updErr != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(updErr)
		}
		updated, getErr := getEffectTx(ctx, tx, existing.ID)
		if getErr != nil {
			return Effect{}, false, getErr
		}
		if err := tx.Commit(); err != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return updated, false, nil
	case EffectStatusDropped:
		if !allowRetryDropped || existing.AttemptCount >= existing.MaxAttempts {
			return existing, false, errcode.ErrEffectRejected.WithMsg(
				fmt.Sprintf("effect %s (%s) dropped after %d/%d attempts", existing.ID, existing.EffectKind, existing.AttemptCount, existing.MaxAttempts),
			)
		}
		auditJSON := appendPriorDroppedAudit(existing.PriorDroppedAudit, PriorDroppedEntry{
			Attempt:   existing.AttemptCount,
			Reason:    logger.RedactSecrets(firstNonEmpty(existing.ResultJSON, existing.ReconcileEvidence)),
			DroppedAt: existing.UpdatedAt,
		})
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE effects
			 SET status = ?, attempt_count = attempt_count + 1, payload_json = ?, result_json = '',
			     prior_dropped_audit = ?, request_id = ?, updated_at = ?
			 WHERE id = ? AND status = ?`,
			EffectStatusRunning, payloadJSON, auditJSON, reqID, nowStr, existing.ID, EffectStatusDropped,
		); updErr != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(updErr)
		}
		updated, getErr := getEffectTx(ctx, tx, existing.ID)
		if getErr != nil {
			return Effect{}, false, getErr
		}
		if err := tx.Commit(); err != nil {
			return Effect{}, false, errcode.ErrInternal.Wrap(err)
		}
		return updated, false, nil
	default:
		return Effect{}, false, errcode.ErrInternal.WithMsg(fmt.Sprintf("unexpected effect status %q", existing.Status))
	}
}

// FinalizeEffect transitions a running Outbox effect to a post-execution status (succeeded, dropped, or unknown).
func (s *Store) FinalizeEffect(ctx context.Context, id, newStatus, resultJSON string) (Effect, error) {
	return s.finalizeEffectAt(ctx, id, newStatus, resultJSON, time.Now().UTC())
}

func (s *Store) finalizeEffectAt(ctx context.Context, id, newStatus, resultJSON string, now time.Time) (Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	status := strings.ToLower(strings.TrimSpace(newStatus))
	switch status {
	case EffectStatusSucceeded, EffectStatusDropped, EffectStatusUnknown:
	default:
		return Effect{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid finalize status %q", newStatus))
	}
	redactedResult := logger.RedactSecrets(resultJSON)
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE effects SET status = ?, result_json = ?, updated_at = ? WHERE id = ? AND status = ?`,
		status,
		redactedResult,
		nowStr,
		effectID,
		EffectStatusRunning,
	)
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		existing, getErr := getEffectTx(ctx, tx, effectID)
		if getErr != nil {
			return Effect{}, getErr
		}
		return Effect{}, errcode.ErrParamInvalid.WithMsg(
			fmt.Sprintf("effect %s is %s, expected %s", effectID, existing.Status, EffectStatusRunning),
		)
	}

	updated, err := getEffectTx(ctx, tx, effectID)
	if err != nil {
		return Effect{}, err
	}
	if err := tx.Commit(); err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return updated, nil
}

// GetEffect fetches a single Outbox effect record by ID.
func (s *Store) GetEffect(ctx context.Context, id string) (Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return Effect{}, err
	}
	eff, err := scanEffectRow(db.QueryRowContext(
		ctx,
		`SELECT `+effectSelectColumns+` FROM effects WHERE id = ?`,
		effectID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Effect{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("effect %s not found", effectID))
	}
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return eff, nil
}

// ListEffects returns Outbox effect records filtered by statusFilter ("", "all", "uncertain", or an exact status).
func (s *Store) ListEffects(ctx context.Context, statusFilter string, limit int) ([]Effect, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filter := strings.ToLower(strings.TrimSpace(statusFilter))

	var (
		query string
		args  []any
	)
	switch filter {
	case "", EffectFilterAll:
		query = `SELECT ` + effectSelectColumns + ` FROM effects
		         ORDER BY CASE WHEN status IN ('running', 'unknown') THEN 0 ELSE 1 END ASC, updated_at DESC, id DESC LIMIT ?`
		args = []any{limit}
	case EffectFilterUncertain:
		query = `SELECT ` + effectSelectColumns + ` FROM effects
		         WHERE status IN ('running', 'unknown') ORDER BY updated_at ASC, id ASC LIMIT ?`
		args = []any{limit}
	case EffectStatusPending, EffectStatusRunning, EffectStatusSucceeded, EffectStatusUnknown, EffectStatusDropped:
		query = `SELECT ` + effectSelectColumns + ` FROM effects
		         WHERE status = ? ORDER BY updated_at DESC, id DESC LIMIT ?`
		args = []any{filter, limit}
	default:
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported effect status filter %q", statusFilter))
	}

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Effect, 0, limit)
	for rows.Next() {
		eff, scanErr := scanEffectRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, eff)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// ReconcileEffect manually resolves a running or unknown Outbox effect to succeeded or dropped with required evidence.
func (s *Store) ReconcileEffect(ctx context.Context, id, targetStatus, evidence, reconciledBy string) (Effect, error) {
	return s.reconcileEffectAt(ctx, id, targetStatus, evidence, reconciledBy, time.Now().UTC())
}

func (s *Store) reconcileEffectAt(ctx context.Context, id, targetStatus, evidence, reconciledBy string, now time.Time) (Effect, error) {
	effectID := strings.TrimSpace(id)
	if effectID == "" {
		return Effect{}, errcode.ErrParamMissing.WithMsg("effect id is required")
	}
	toStatus := strings.ToLower(strings.TrimSpace(targetStatus))
	if toStatus != EffectStatusSucceeded && toStatus != EffectStatusDropped {
		return Effect{}, errcode.ErrParamInvalid.WithMsg(
			fmt.Sprintf("reconcile target status must be %s or %s, got %q", EffectStatusSucceeded, EffectStatusDropped, targetStatus),
		)
	}
	trimmedEvidence := strings.TrimSpace(evidence)
	if trimmedEvidence == "" {
		return Effect{}, errcode.ErrParamMissing.WithMsg("non-empty reconciliation evidence is required")
	}
	actor := strings.TrimSpace(reconciledBy)
	if actor == "" {
		return Effect{}, errcode.ErrParamMissing.WithMsg("reconciled_by actor id is required")
	}
	redactedEvidence := logger.RedactSecrets(trimmedEvidence)
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE effects
		 SET status = ?, reconcile_evidence = ?, reconciled_by = ?, updated_at = ?
		 WHERE id = ? AND status IN ('running', 'unknown')`,
		toStatus,
		redactedEvidence,
		actor,
		nowStr,
		effectID,
	)
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		existing, getErr := getEffectTx(ctx, tx, effectID)
		if getErr != nil {
			return Effect{}, getErr
		}
		return Effect{}, errcode.ErrParamInvalid.WithMsg(
			fmt.Sprintf("effect %s is already terminal (%s)", effectID, existing.Status),
		)
	}

	updated, err := getEffectTx(ctx, tx, effectID)
	if err != nil {
		return Effect{}, err
	}
	if linkedApprovalID := ExtractLinkedApprovalID(updated.IdempotencyKey, updated.PayloadJSON); linkedApprovalID != "" {
		if err := reconcileUncertainApprovalTx(ctx, tx, linkedApprovalID, toStatus, actor, nowStr); err != nil {
			return Effect{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return updated, nil
}

// ExtractLinkedApprovalID extracts an approval ID from an "approval:<APR-ID>[:<fp>]" idempotency key
// or from payload_json["approval_id"].
func ExtractLinkedApprovalID(idempotencyKey, payloadJSON string) string {
	trimmedKey := strings.TrimSpace(idempotencyKey)
	if strings.HasPrefix(trimmedKey, "approval:") {
		rest := strings.TrimPrefix(trimmedKey, "approval:")
		aprID, _, _ := strings.Cut(rest, ":")
		if id := strings.TrimSpace(aprID); id != "" {
			return id
		}
	}
	if raw := strings.TrimSpace(payloadJSON); raw != "" && strings.HasPrefix(raw, "{") {
		var meta struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal([]byte(raw), &meta); err == nil {
			if id := strings.TrimSpace(meta.ApprovalID); id != "" {
				return id
			}
		}
	}
	return ""
}

func reconcileUncertainApprovalTx(ctx context.Context, tx *sql.Tx, approvalID, targetEffectStatus, actor, nowStr string) error {
	var aprKind, aprPayload string
	err := tx.QueryRowContext(
		ctx,
		`SELECT kind, payload_json FROM approvals WHERE id = ? AND status = ?`,
		approvalID,
		ApprovalUncertain,
	).Scan(&aprKind, &aprPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}

	if targetEffectStatus == EffectStatusSucceeded {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE approvals
			 SET status = ?,
			     decided_by = CASE WHEN TRIM(decided_by) = '' THEN ? ELSE decided_by END,
			     decided_at = CASE WHEN TRIM(decided_at) = '' THEN ? ELSE decided_at END,
			     updated_at = ?
			 WHERE id = ? AND status = ?`,
			ApprovalApproved,
			actor,
			nowStr,
			nowStr,
			approvalID,
			ApprovalUncertain,
		); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		if taskID := extractLinkedApprovalTaskID(aprKind, aprPayload); taskID != "" {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE tasks SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
				TaskStatusInProgress,
				nowStr,
				taskID,
				TaskStatusPending,
			); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
		}
		return nil
	}
	// When verified not executed (dropped), reopen the uncertain approval back to pending inside the same TX
	// so AllowRetryDropped retries (or explicit rejection) remain auditable and unblocked.
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE approvals
		 SET status = ?, decided_by = '', decided_at = '', updated_at = ?
		 WHERE id = ? AND status = ?`,
		ApprovalPending,
		nowStr,
		approvalID,
		ApprovalUncertain,
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func extractLinkedApprovalTaskID(kind, payloadJSON string) string {
	if strings.EqualFold(strings.TrimSpace(kind), ApprovalKindKBPromote) {
		return ""
	}
	raw := strings.TrimSpace(payloadJSON)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return ""
	}
	var payload ApprovalPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.TaskID)
}

// PruneTerminalEffects deletes terminal (succeeded/dropped) effect rows older than olderThan.
// It permanently excludes 'running' and 'unknown' rows directly in SQL.
// Timestamps use UTC RFC3339 (1-second resolution), so olderThan values >= 1s are expected.
func (s *Store) PruneTerminalEffects(ctx context.Context, olderThan time.Duration) (int64, error) {
	return s.pruneTerminalEffectsAt(ctx, olderThan, time.Now().UTC())
}

func (s *Store) pruneTerminalEffectsAt(ctx context.Context, olderThan time.Duration, now time.Time) (int64, error) {
	if olderThan <= 0 {
		return 0, errcode.ErrParamInvalid.WithMsg("olderThan must be positive")
	}
	cutoff := now.UTC().Add(-olderThan).Format(time.RFC3339)
	db, err := s.openDB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(
		ctx,
		`DELETE FROM effects
		 WHERE status NOT IN ('running', 'unknown')
		   AND status IN ('succeeded', 'dropped')
		   AND updated_at <= ?`,
		cutoff,
	)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return affected, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanEffectRow(row rowScanner) (Effect, error) {
	var e Effect
	err := row.Scan(
		&e.ID,
		&e.EffectKind,
		&e.IdempotencyKey,
		&e.Status,
		&e.MaxAttempts,
		&e.AttemptCount,
		&e.PayloadJSON,
		&e.ResultJSON,
		&e.PriorDroppedAudit,
		&e.ReconcileEvidence,
		&e.ReconciledBy,
		&e.RequestID,
		&e.CreatedAt,
		&e.UpdatedAt,
	)
	return e, err
}

func getEffectTx(ctx context.Context, tx *sql.Tx, id string) (Effect, error) {
	eff, err := scanEffectRow(tx.QueryRowContext(
		ctx,
		`SELECT `+effectSelectColumns+` FROM effects WHERE id = ?`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Effect{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("effect %s not found", id))
	}
	if err != nil {
		return Effect{}, errcode.ErrInternal.Wrap(err)
	}
	return eff, nil
}

func appendPriorDroppedAudit(existingJSON string, entry PriorDroppedEntry) string {
	var entries []PriorDroppedEntry
	if trimmed := strings.TrimSpace(existingJSON); trimmed != "" {
		_ = json.Unmarshal([]byte(trimmed), &entries)
	}
	entries = append(entries, entry)
	raw, err := json.Marshal(entries)
	if err != nil {
		return existingJSON
	}
	return string(raw)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func shortUUID() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

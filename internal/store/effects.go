package store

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
	deferredSelectColumns = `id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, replayed_at, created_at`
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

// DeferredEvent represents a queued inbound event deferred while a read-only dependency was unreachable.
type DeferredEvent struct {
	ID              string `json:"id"`
	Source          string `json:"source"`
	ExternalEventID string `json:"external_event_id"`
	EventJSON       string `json:"event_json"`
	DeferReason     string `json:"defer_reason"`
	Status          string `json:"status"`
	MaxAttempts     int    `json:"max_attempts"`
	Attempts        int    `json:"attempts"`
	ExpiresAt       string `json:"expires_at"`
	ReplayedAt      string `json:"replayed_at,omitempty"`
	CreatedAt       string `json:"created_at"`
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

// RecordInboundDedup atomically records an inbound event ID for ttl and reports whether it was already active.
// Timestamps are stored in UTC RFC3339 (1-second resolution), so ttl values >= 1s are expected.
func (s *Store) RecordInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, error) {
	dup, _, err := s.claimInboundDedupAt(ctx, channel, eventID, decision, ttl, time.Now().UTC())
	return dup, err
}

// ClaimInboundDedup atomically claims (channel, eventID) in inbound_dedup with decision.
// If an unexpired record already exists, it returns (true, existingDecision, nil).
func (s *Store) ClaimInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) (bool, string, error) {
	return s.claimInboundDedupAt(ctx, channel, eventID, decision, ttl, time.Now().UTC())
}

// PromoteInboundDedup transitions an inbound_dedup claim (e.g. from "in_flight" to "accepted") and refreshes its TTL.
func (s *Store) PromoteInboundDedup(ctx context.Context, channel, eventID, decision string, ttl time.Duration) error {
	return s.promoteInboundDedupAt(ctx, channel, eventID, decision, ttl, time.Now().UTC())
}

func (s *Store) recordInboundDedupAt(ctx context.Context, channel, eventID, decision string, ttl time.Duration, now time.Time) (bool, error) {
	dup, _, err := s.claimInboundDedupAt(ctx, channel, eventID, decision, ttl, now)
	return dup, err
}

func (s *Store) claimInboundDedupAt(ctx context.Context, channel, eventID, decision string, ttl time.Duration, now time.Time) (bool, string, error) {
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
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)
	dedupKey := ch + ":" + evID

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM inbound_dedup WHERE dedup_key = ? AND expires_at <= ?`,
		dedupKey,
		nowStr,
	); err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		dedupKey,
		ch,
		evID,
		strings.TrimSpace(decision),
		expiresAt,
		nowStr,
	)
	if err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	var existingDecision string
	if affected == 0 {
		if qErr := tx.QueryRowContext(
			ctx,
			`SELECT decision FROM inbound_dedup WHERE dedup_key = ?`,
			dedupKey,
		).Scan(&existingDecision); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return false, "", errcode.ErrInternal.Wrap(qErr)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, "", errcode.ErrInternal.Wrap(err)
	}
	return affected == 0, strings.TrimSpace(existingDecision), nil
}

func (s *Store) promoteInboundDedupAt(ctx context.Context, channel, eventID, decision string, ttl time.Duration, now time.Time) error {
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
	dec := strings.TrimSpace(decision)
	if dec == "" {
		dec = InboundDedupAccepted
	}
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)
	dedupKey := ch + ":" + evID

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE inbound_dedup SET decision = ?, expires_at = ? WHERE dedup_key = ?`,
		dec,
		expiresAt,
		dedupKey,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		if _, insErr := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			dedupKey,
			ch,
			evID,
			dec,
			expiresAt,
			nowStr,
		); insErr != nil {
			return errcode.ErrInternal.Wrap(insErr)
		}
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// HasInboundDedup checks whether an unexpired inbound deduplication record exists.
func (s *Store) HasInboundDedup(ctx context.Context, channel, eventID string) (bool, error) {
	return s.hasInboundDedupAt(ctx, channel, eventID, time.Now().UTC())
}

// DeleteInboundDedup removes an inbound deduplication record for (channel, eventID) so a failed
// processing attempt does not poison subsequent retries.
func (s *Store) DeleteInboundDedup(ctx context.Context, channel, eventID string) error {
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return nil
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultDedupChannel
	}
	dedupKey := ch + ":" + evID
	db, err := s.openDB()
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM inbound_dedup WHERE dedup_key = ?`, dedupKey); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func (s *Store) hasInboundDedupAt(ctx context.Context, channel, eventID string, now time.Time) (bool, error) {
	evID := strings.TrimSpace(eventID)
	if evID == "" {
		return false, nil
	}
	nowStr := now.UTC().Format(time.RFC3339)
	ch := strings.TrimSpace(channel)

	db, err := s.openDB()
	if err != nil {
		return false, err
	}
	var marker int
	if ch != "" {
		err = db.QueryRowContext(
			ctx,
			`SELECT 1 FROM inbound_dedup WHERE dedup_key = ? AND expires_at > ? LIMIT 1`,
			ch+":"+evID,
			nowStr,
		).Scan(&marker)
	} else {
		err = db.QueryRowContext(
			ctx,
			`SELECT 1 FROM inbound_dedup WHERE event_id = ? AND expires_at > ? LIMIT 1`,
			evID,
			nowStr,
		).Scan(&marker)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

// PruneExpiredDedup removes expired inbound_dedup entries and returns the deleted row count.
func (s *Store) PruneExpiredDedup(ctx context.Context) (int64, error) {
	return s.pruneExpiredDedupAt(ctx, time.Now().UTC())
}

func (s *Store) pruneExpiredDedupAt(ctx context.Context, now time.Time) (int64, error) {
	db, err := s.openDB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(
		ctx,
		`DELETE FROM inbound_dedup WHERE expires_at <= ?`,
		now.UTC().Format(time.RFC3339),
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
	db, err := s.openDB()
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

	db, err := s.openDB()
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

// EnqueueDeferredEvent persists an inbound event for later replay when a remote dependency is unreachable.
// Expiry timestamps use UTC RFC3339 (1-second resolution), so ttl values >= 1s are expected.
func (s *Store) EnqueueDeferredEvent(ctx context.Context, source, externalEventID, eventJSON, deferReason string, ttl time.Duration, maxItems int) (DeferredEvent, bool, error) {
	return s.enqueueDeferredEventAt(ctx, source, externalEventID, eventJSON, deferReason, ttl, maxItems, time.Now().UTC())
}

func (s *Store) enqueueDeferredEventAt(ctx context.Context, source, externalEventID, eventJSON, deferReason string, ttl time.Duration, maxItems int, now time.Time) (DeferredEvent, bool, error) {
	src := strings.TrimSpace(source)
	extID := strings.TrimSpace(externalEventID)
	rawEvent := strings.TrimSpace(eventJSON)
	if src == "" || extID == "" || rawEvent == "" {
		return DeferredEvent{}, false, errcode.ErrParamMissing.WithMsg("source, external_event_id, and event_json are required")
	}
	if ttl <= 0 {
		ttl = defaultReliabilityTTL
	}
	if maxItems <= 0 {
		maxItems = defaultDeferredCap
	}
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt := nowUTC.Add(ttl).Format(time.RFC3339)
	redactedReason := logger.RedactSecrets(strings.TrimSpace(deferReason))

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanDeferredRow(tx.QueryRowContext(
		ctx,
		`SELECT `+deferredSelectColumns+` FROM deferred_events WHERE source = ? AND external_event_id = ?`,
		src,
		extID,
	))
	if err == nil {
		if existing.Status == DeferredStatusPending && existing.ReplayedAt == "" && existing.ExpiresAt > nowStr {
			if err := tx.Commit(); err != nil {
				return DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
			}
			return existing, false, nil
		}
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM deferred_events WHERE id = ?`, existing.ID); delErr != nil {
			return DeferredEvent{}, false, errcode.ErrInternal.Wrap(delErr)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}

	var activeCount int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM deferred_events WHERE status = ? AND replayed_at = '' AND expires_at > ?`,
		DeferredStatusPending,
		nowStr,
	).Scan(&activeCount); err != nil {
		return DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}
	if activeCount >= maxItems {
		return DeferredEvent{}, false, errcode.ErrGateBlocked.WithMsg(
			fmt.Sprintf("deferred_events queue full (%d/%d)", activeCount, maxItems),
		)
	}

	ev := DeferredEvent{
		ID:              "DEF-" + shortUUID(),
		Source:          src,
		ExternalEventID: extID,
		EventJSON:       rawEvent,
		DeferReason:     redactedReason,
		Status:          DeferredStatusPending,
		MaxAttempts:     DefaultDeferredMaxAttempts,
		Attempts:        0,
		ExpiresAt:       expiresAt,
		ReplayedAt:      "",
		CreatedAt:       nowStr,
	}
	if _, insErr := tx.ExecContext(
		ctx,
		`INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, replayed_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
		ev.ID, ev.Source, ev.ExternalEventID, ev.EventJSON, ev.DeferReason, ev.Status, ev.MaxAttempts, ev.Attempts, ev.ExpiresAt, ev.CreatedAt,
	); insErr != nil {
		return DeferredEvent{}, false, errcode.ErrInternal.Wrap(insErr)
	}
	if err := tx.Commit(); err != nil {
		return DeferredEvent{}, false, errcode.ErrInternal.Wrap(err)
	}
	return ev, true, nil
}

// ListPendingDeferredEvents returns unexpired, un-replayed pending deferred events in FIFO creation order.
func (s *Store) ListPendingDeferredEvents(ctx context.Context, limit int) ([]DeferredEvent, error) {
	return s.listPendingDeferredEventsAt(ctx, limit, time.Now().UTC())
}

func (s *Store) listPendingDeferredEventsAt(ctx context.Context, limit int, now time.Time) ([]DeferredEvent, error) {
	return s.listDeferredEventsByStatusAt(ctx, DeferredStatusPending, limit, now)
}

// ListDeadLetterDeferredEvents returns unexpired dead-lettered deferred events that exhausted max_attempts.
func (s *Store) ListDeadLetterDeferredEvents(ctx context.Context, limit int) ([]DeferredEvent, error) {
	return s.listDeferredEventsByStatusAt(ctx, DeferredStatusDeadLetter, limit, time.Now().UTC())
}

func (s *Store) listDeferredEventsByStatusAt(ctx context.Context, status string, limit int, now time.Time) ([]DeferredEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	nowStr := now.UTC().Format(time.RFC3339)
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT `+deferredSelectColumns+` FROM deferred_events
		 WHERE status = ? AND replayed_at = '' AND expires_at > ?
		 ORDER BY created_at ASC, id ASC LIMIT ?`,
		status,
		nowStr,
		limit,
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]DeferredEvent, 0, limit)
	for rows.Next() {
		ev, scanErr := scanDeferredRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// MarkDeferredReplayed atomically marks a deferred event as replayed and increments its attempt counter.
func (s *Store) MarkDeferredReplayed(ctx context.Context, id string) error {
	return s.markDeferredReplayedAt(ctx, id, time.Now().UTC())
}

func (s *Store) markDeferredReplayedAt(ctx context.Context, id string, now time.Time) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE deferred_events SET replayed_at = ?, status = ?, attempts = attempts + 1 WHERE id = ? AND replayed_at = ''`,
		nowStr,
		DeferredStatusReplayed,
		defID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		var marker int
		chkErr := tx.QueryRowContext(ctx, `SELECT 1 FROM deferred_events WHERE id = ?`, defID).Scan(&marker)
		if errors.Is(chkErr, sql.ErrNoRows) {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("deferred event %s not found", defID))
		}
		if chkErr != nil {
			return errcode.ErrInternal.Wrap(chkErr)
		}
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// IncrementDeferredAttempt increments the retry attempt count, transitioning status to dead_letter
// when attempts >= max_attempts (default 12 when max_attempts <= 0).
func (s *Store) IncrementDeferredAttempt(ctx context.Context, id, reason string) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	db, err := s.openDB()
	if err != nil {
		return err
	}
	res, err := db.ExecContext(
		ctx,
		`UPDATE deferred_events
		 SET attempts = attempts + 1,
		     defer_reason = ?,
		     status = CASE
		         WHEN (attempts + 1) >= (CASE WHEN max_attempts <= 0 THEN ? ELSE max_attempts END)
		         THEN ?
		         ELSE status
		     END
		 WHERE id = ? AND replayed_at = ''`,
		logger.RedactSecrets(strings.TrimSpace(reason)),
		DefaultDeferredMaxAttempts,
		DeferredStatusDeadLetter,
		defID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		var marker int
		chkErr := db.QueryRowContext(ctx, `SELECT 1 FROM deferred_events WHERE id = ?`, defID).Scan(&marker)
		if errors.Is(chkErr, sql.ErrNoRows) {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("deferred event %s not found", defID))
		}
		if chkErr != nil {
			return errcode.ErrInternal.Wrap(chkErr)
		}
	}
	return nil
}

// PruneExpiredDeferredEvents deletes expired deferred_events rows and returns the deleted count.
func (s *Store) PruneExpiredDeferredEvents(ctx context.Context) (int64, error) {
	return s.pruneExpiredDeferredEventsAt(ctx, time.Now().UTC())
}

func (s *Store) pruneExpiredDeferredEventsAt(ctx context.Context, now time.Time) (int64, error) {
	db, err := s.openDB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(
		ctx,
		`DELETE FROM deferred_events WHERE expires_at <= ?`,
		now.UTC().Format(time.RFC3339),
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

func scanDeferredRow(row rowScanner) (DeferredEvent, error) {
	var d DeferredEvent
	err := row.Scan(
		&d.ID,
		&d.Source,
		&d.ExternalEventID,
		&d.EventJSON,
		&d.DeferReason,
		&d.Status,
		&d.MaxAttempts,
		&d.Attempts,
		&d.ExpiresAt,
		&d.ReplayedAt,
		&d.CreatedAt,
	)
	return d, err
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

// AuditMetricCount captures low-cardinality audit_logs aggregates without PII.
type AuditMetricCount struct {
	Action string
	Status string
	Count  int64
}

// WebMetricsSnapshot captures zero-PII store metrics for Prometheus exposition.
type WebMetricsSnapshot struct {
	EffectsByStatus           map[string]int64
	OutboxUnknownCount        int64
	OutboxRunningCount        int64
	OutboxUnknownOldestAgeSec float64
	DeferredPending           int64
	DeferredOldestAgeSec      float64
	AuditCounts               []AuditMetricCount
	KBNotesTotal              int64
	KBSearchQueriesTotal      int64
	KBSearchHitsTotal         int64
}

// CreateWebLoginTicket mints a single-use web console login ticket, storing only its SHA-256 hash.
func (s *Store) CreateWebLoginTicket(ctx context.Context, ttl time.Duration) (rawTicket, expiresAt string, err error) {
	return s.createWebLoginTicketAt(ctx, ttl, time.Now().UTC())
}

func (s *Store) createWebLoginTicketAt(ctx context.Context, ttl time.Duration, now time.Time) (rawTicket, expiresAt string, err error) {
	if ttl <= 0 {
		ttl = defaultWebTicketTTL
	}
	var buf [32]byte
	if _, randErr := rand.Read(buf[:]); randErr != nil {
		return "", "", errcode.ErrInternal.Wrap(randErr)
	}
	rawTicket = base64.RawURLEncoding.EncodeToString(buf[:])
	ticketHash := sha256HexString(rawTicket)
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt = nowUTC.Add(ttl).Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, delErr := tx.ExecContext(
		ctx,
		`DELETE FROM web_login_tickets WHERE expires_at <= ?`,
		nowStr,
	); delErr != nil {
		return "", "", errcode.ErrInternal.Wrap(delErr)
	}

	if _, insErr := tx.ExecContext(
		ctx,
		`INSERT INTO web_login_tickets (ticket_hash, expires_at, consumed_at) VALUES (?, ?, '')`,
		ticketHash,
		expiresAt,
	); insErr != nil {
		return "", "", errcode.ErrInternal.Wrap(insErr)
	}

	if err := tx.Commit(); err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	return rawTicket, expiresAt, nil
}

// ConsumeWebLoginTicket atomically consumes a single-use unexpired login ticket.
func (s *Store) ConsumeWebLoginTicket(ctx context.Context, rawTicket string) (bool, error) {
	return s.consumeWebLoginTicketAt(ctx, rawTicket, time.Now().UTC())
}

func (s *Store) consumeWebLoginTicketAt(ctx context.Context, rawTicket string, now time.Time) (bool, error) {
	trimmed := strings.TrimSpace(rawTicket)
	if trimmed == "" {
		return false, nil
	}
	ticketHash := sha256HexString(trimmed)
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE web_login_tickets
		 SET consumed_at = ?
		 WHERE ticket_hash = ? AND consumed_at = '' AND expires_at > ?`,
		nowStr,
		ticketHash,
		nowStr,
	)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return affected == 1, nil
}

// ReadWebMetrics gathers zero-PII aggregate counts and ages for Prometheus /metrics exposition.
func (s *Store) ReadWebMetrics(ctx context.Context) (WebMetricsSnapshot, error) {
	return s.readWebMetricsAt(ctx, time.Now().UTC())
}

func (s *Store) readWebMetricsAt(ctx context.Context, now time.Time) (WebMetricsSnapshot, error) {
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)

	snap := WebMetricsSnapshot{
		EffectsByStatus: map[string]int64{
			EffectStatusPending:   0,
			EffectStatusRunning:   0,
			EffectStatusSucceeded: 0,
			EffectStatusUnknown:   0,
			EffectStatusDropped:   0,
		},
	}

	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	effRows, err := tx.QueryContext(ctx, `SELECT status, COUNT(*) FROM effects GROUP BY status`)
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for effRows.Next() {
		var status string
		var cnt int64
		if scanErr := effRows.Scan(&status, &cnt); scanErr != nil {
			_ = effRows.Close()
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.EffectsByStatus[status] = cnt
		switch status {
		case EffectStatusUnknown:
			snap.OutboxUnknownCount = cnt
		case EffectStatusRunning:
			snap.OutboxRunningCount = cnt
		}
	}
	if err := effRows.Err(); err != nil {
		_ = effRows.Close()
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	_ = effRows.Close()

	var oldestUnknownRaw string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COALESCE(MIN(updated_at), '') FROM effects WHERE status = ?`,
		EffectStatusUnknown,
	).Scan(&oldestUnknownRaw); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	if snap.OutboxUnknownCount > 0 {
		snap.OutboxUnknownOldestAgeSec = ageSecondsSinceRFC3339(nowUTC, oldestUnknownRaw)
	}

	var oldestDeferredRaw string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(MIN(created_at), '') FROM deferred_events WHERE status = ? AND replayed_at = '' AND expires_at > ?`,
		DeferredStatusPending,
		nowStr,
	).Scan(&snap.DeferredPending, &oldestDeferredRaw); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	if snap.DeferredPending > 0 {
		snap.DeferredOldestAgeSec = ageSecondsSinceRFC3339(nowUTC, oldestDeferredRaw)
	}

	auditRows, err := tx.QueryContext(
		ctx,
		`SELECT action, status, COUNT(*) FROM audit_logs GROUP BY action, status ORDER BY action ASC, status ASC`,
	)
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for auditRows.Next() {
		var item AuditMetricCount
		if scanErr := auditRows.Scan(&item.Action, &item.Status, &item.Count); scanErr != nil {
			_ = auditRows.Close()
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.AuditCounts = append(snap.AuditCounts, item)
	}
	if err := auditRows.Err(); err != nil {
		_ = auditRows.Close()
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	_ = auditRows.Close()

	if hasKBNotes, tblErr := tableExistsTx(ctx, tx, "kb_notes"); tblErr != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(tblErr)
	} else if hasKBNotes {
		if qErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_notes`).Scan(&snap.KBNotesTotal); qErr != nil {
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(qErr)
		}
	}

	if hasKBTelemetry, tblErr := tableExistsTx(ctx, tx, "kb_telemetry"); tblErr != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(tblErr)
	} else if hasKBTelemetry {
		if qErr := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT request_id) FROM kb_telemetry`).Scan(&snap.KBSearchHitsTotal, &snap.KBSearchQueriesTotal); qErr != nil {
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(qErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	return snap, nil
}

func tableExistsTx(ctx context.Context, tx *sql.Tx, tableName string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
		tableName,
	).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func ageSecondsSinceRFC3339(nowUTC time.Time, raw string) float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return 0
	}
	sec := nowUTC.Sub(parsed.UTC()).Seconds()
	if sec < 0 {
		return 0
	}
	return sec
}

func sha256HexString(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

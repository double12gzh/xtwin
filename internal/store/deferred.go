package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const deferredNotBeforeMigrationErrMsg = "deferred not_before migration failed"

func migrateDeferredNotBeforeTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationDeferredNotBefore, deferredNotBeforeMigrationErrMsg)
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
	NotBeforeAt     string `json:"not_before_at,omitempty"`
	ReplayedAt      string `json:"replayed_at,omitempty"`
	CreatedAt       string `json:"created_at"`
}

func formatDeferredNotBefore(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	u := t.UTC()
	// Round sub-second timestamps up to the next whole second so RFC3339 string comparisons never replay early.
	if u.Nanosecond() > 0 {
		u = u.Truncate(time.Second).Add(time.Second)
	}
	return u.Format(time.RFC3339)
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
		`INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, status, max_attempts, attempts, expires_at, not_before_at, replayed_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?)`,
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
	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + deferredSelectColumns + ` FROM deferred_events
		 WHERE status = ? AND replayed_at = '' AND expires_at > ?`
	args := []any{status, nowStr}
	if status == DeferredStatusPending {
		query += ` AND (not_before_at = '' OR not_before_at <= ?)`
		args = append(args, nowStr)
	}
	query += ` ORDER BY created_at ASC, id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, query, args...)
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
		`UPDATE deferred_events SET replayed_at = ?, status = ?, attempts = attempts + 1, not_before_at = '' WHERE id = ? AND replayed_at = ''`,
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
	return s.ScheduleDeferredRetry(ctx, id, reason, time.Time{})
}

// ScheduleDeferredRetry increments the retry attempt count, records defer_reason, and sets an
// optional not_before_at backoff timestamp (clearing it when notBeforeAt is zero).
func (s *Store) ScheduleDeferredRetry(ctx context.Context, id, reason string, notBeforeAt time.Time) error {
	defID := strings.TrimSpace(id)
	if defID == "" {
		return errcode.ErrParamMissing.WithMsg("deferred event id is required")
	}
	db, err := s.openDB()
	if err != nil {
		return err
	}
	notBeforeStr := formatDeferredNotBefore(notBeforeAt)
	res, err := db.ExecContext(
		ctx,
		`UPDATE deferred_events
		 SET attempts = attempts + 1,
		     defer_reason = ?,
		     not_before_at = ?,
		     status = CASE
		         WHEN (attempts + 1) >= (CASE WHEN max_attempts <= 0 THEN ? ELSE max_attempts END)
		         THEN ?
		         ELSE status
		     END
		 WHERE id = ? AND replayed_at = ''`,
		logger.RedactSecrets(strings.TrimSpace(reason)),
		notBeforeStr,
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

// SetDeferredNotBefore updates not_before_at on a pending deferred event without altering attempts.
func (s *Store) SetDeferredNotBefore(ctx context.Context, id string, notBeforeAt time.Time) error {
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
		`UPDATE deferred_events SET not_before_at = ? WHERE id = ? AND replayed_at = ''`,
		formatDeferredNotBefore(notBeforeAt),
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
		&d.NotBeforeAt,
		&d.ReplayedAt,
		&d.CreatedAt,
	)
	return d, err
}

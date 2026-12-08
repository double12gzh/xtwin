package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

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

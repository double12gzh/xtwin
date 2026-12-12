package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	defaultCoordLeaseTTL = 45 * time.Second
	tierInteractive      = "interactive"
	tierBackgroundPoll   = "background_poll"
)

// TryAcquireCoordinationLease atomically acquires a bounded slot lease in scope when capacity allows.
// Expired leases are pruned inside the same advisory-locked transaction for crash recovery.
func (s *Store) TryAcquireCoordinationLease(ctx context.Context, req store.CoordinationLeaseRequest) (bool, error) {
	if s == nil || s.db == nil {
		return false, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	scope := strings.TrimSpace(req.Scope)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	if scope == "" || leaseKey == "" {
		return false, errcode.ErrParamMissing.WithMsg("coordination lease scope and lease_key are required")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultCoordLeaseTTL
	}
	ttlMS := ttl.Milliseconds()
	if ttlMS < 1 {
		ttlMS = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_coord_budget'), hashtext($1))`, scope); lockErr != nil {
		return false, errcode.ErrInternal.Wrap(lockErr)
	}
	if _, pruneErr := tx.ExecContext(ctx, `DELETE FROM coordination_leases WHERE scope = $1 AND expires_at <= NOW()`, scope); pruneErr != nil {
		return false, errcode.ErrInternal.Wrap(pruneErr)
	}

	var counts store.CoordinationLeaseCounts
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COUNT(*)::int,
			COALESCE(SUM(CASE WHEN tier <> $2 THEN 1 ELSE 0 END), 0)::int,
			COALESCE(SUM(CASE WHEN tier = $3 THEN 1 ELSE 0 END), 0)::int
		FROM coordination_leases
		WHERE scope = $1`,
		scope, tierInteractive, tierBackgroundPoll,
	).Scan(&counts.Total, &counts.Background, &counts.BackgroundPoll); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}

	tier := strings.TrimSpace(req.Tier)
	if tier == "" {
		tier = "background"
	}
	if !leaseTierPermitted(tier, counts, req) {
		return false, nil
	}

	if _, insErr := tx.ExecContext(ctx, `
		INSERT INTO coordination_leases (scope, lease_key, holder_id, tier, expires_at)
		VALUES ($1, $2, $3, $4, NOW() + ($5::bigint * INTERVAL '1 millisecond'))
		ON CONFLICT (scope, lease_key) DO UPDATE SET
			holder_id = EXCLUDED.holder_id,
			tier = EXCLUDED.tier,
			expires_at = EXCLUDED.expires_at`,
		scope, leaseKey, strings.TrimSpace(req.HolderID), tier, ttlMS,
	); insErr != nil {
		return false, errcode.ErrInternal.Wrap(insErr)
	}
	if err := tx.Commit(); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

func leaseTierPermitted(tier string, counts store.CoordinationLeaseCounts, req store.CoordinationLeaseRequest) bool {
	if req.Total > 0 && counts.Total >= req.Total {
		return false
	}
	switch tier {
	case tierInteractive:
		return true
	case tierBackgroundPoll:
		if req.MaxBackgroundPoll > 0 && counts.BackgroundPoll >= req.MaxBackgroundPoll {
			return false
		}
		return req.MaxBackground <= 0 || counts.Background < req.MaxBackground
	default:
		return req.MaxBackground <= 0 || counts.Background < req.MaxBackground
	}
}

// RenewCoordinationLease extends the TTL of an existing active lease.
func (s *Store) RenewCoordinationLease(ctx context.Context, scope, leaseKey string, ttl time.Duration) (bool, error) {
	if s == nil || s.db == nil {
		return false, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	if ttl <= 0 {
		ttl = defaultCoordLeaseTTL
	}
	ttlMS := ttl.Milliseconds()
	if ttlMS < 1 {
		ttlMS = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE coordination_leases
		SET expires_at = NOW() + ($3::bigint * INTERVAL '1 millisecond')
		WHERE scope = $1 AND lease_key = $2 AND expires_at > NOW()`,
		strings.TrimSpace(scope), strings.TrimSpace(leaseKey), ttlMS,
	)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

// ReleaseCoordinationLease deletes a held coordination lease and notifies waiting replicas.
func (s *Store) ReleaseCoordinationLease(ctx context.Context, scope, leaseKey string) error {
	if s == nil || s.db == nil {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM coordination_leases WHERE scope = $1 AND lease_key = $2`,
		strings.TrimSpace(scope), strings.TrimSpace(leaseKey),
	); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventCoordinationLeaseReleased, strings.TrimSpace(scope), "")
	return nil
}

// CountCoordinationLeases returns active non-expired lease counts for scope.
func (s *Store) CountCoordinationLeases(ctx context.Context, scope string) (store.CoordinationLeaseCounts, error) {
	if s == nil || s.db == nil {
		return store.CoordinationLeaseCounts{}, nil
	}
	var counts store.CoordinationLeaseCounts
	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*)::int,
			COALESCE(SUM(CASE WHEN tier <> $2 THEN 1 ELSE 0 END), 0)::int,
			COALESCE(SUM(CASE WHEN tier = $3 THEN 1 ELSE 0 END), 0)::int
		FROM coordination_leases
		WHERE scope = $1 AND expires_at > NOW()`,
		strings.TrimSpace(scope), tierInteractive, tierBackgroundPoll,
	).Scan(&counts.Total, &counts.Background, &counts.BackgroundPoll); err != nil {
		return store.CoordinationLeaseCounts{}, errcode.ErrInternal.Wrap(err)
	}
	return counts, nil
}

// AcquireOrJoinStormFlight atomically joins an active matching storm flight in bucketKey
// or creates candidate as the single cluster-wide leader flight.
func (s *Store) AcquireOrJoinStormFlight(
	ctx context.Context,
	bucketKey string,
	now time.Time,
	candidate store.StormFlightRecord,
	participantJSON string,
	matchFn func(existingSignatureJSON string) bool,
) (store.StormFlightRecord, bool, bool, error) {
	if s == nil || s.db == nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_coord_storm'), hashtext($1))`, bucketKey); lockErr != nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(lockErr)
	}
	if _, pruneErr := tx.ExecContext(ctx, `DELETE FROM coordination_storm_flights WHERE bucket_key = $1 AND expires_at <= $2`, bucketKey, now); pruneErr != nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(pruneErr)
	}

	candidates, err := queryActiveStormFlightsTx(ctx, tx, bucketKey, now)
	if err != nil {
		return store.StormFlightRecord{}, false, false, err
	}

	for _, cand := range candidates {
		if matchFn == nil || !matchFn(cand.SignatureJSON) {
			continue
		}
		updatedParts, appendErr := appendParticipantJSON(cand.ParticipantsJSON, participantJSON)
		if appendErr != nil {
			return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(appendErr)
		}
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE coordination_storm_flights SET participants_json = $2 WHERE flight_id = $1`,
			cand.FlightID, updatedParts,
		); updErr != nil {
			return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(updErr)
		}
		cand.ParticipantsJSON = updatedParts
		if err := tx.Commit(); err != nil {
			return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(err)
		}
		return cand, false, true, nil
	}

	if strings.TrimSpace(candidate.ParticipantsJSON) == "" {
		candidate.ParticipantsJSON = "[]"
	}
	if strings.TrimSpace(candidate.ResultJSON) == "" {
		candidate.ResultJSON = "{}"
	}
	if candidate.StartedAt.IsZero() {
		candidate.StartedAt = now
	}
	if candidate.ExpiresAt.IsZero() {
		candidate.ExpiresAt = now.Add(time.Minute)
	}

	if _, insErr := tx.ExecContext(ctx, `
		INSERT INTO coordination_storm_flights (
			flight_id, bucket_key, leader_json, sig_json, participants_json,
			completed, result_json, reply, error_text, started_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, FALSE, $6, '', '', $7, $8)`,
		candidate.FlightID, bucketKey, candidate.LeaderJSON, candidate.SignatureJSON, candidate.ParticipantsJSON,
		candidate.ResultJSON, candidate.StartedAt.UTC(), candidate.ExpiresAt.UTC(),
	); insErr != nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(insErr)
	}
	if err := tx.Commit(); err != nil {
		return store.StormFlightRecord{}, false, false, errcode.ErrInternal.Wrap(err)
	}
	return candidate, true, false, nil
}

// CompleteStormFlight atomically finalizes flightID with all participants collected up to completion.
func (s *Store) CompleteStormFlight(
	ctx context.Context,
	flightID string,
	bucketKey string,
	finalizeFn func(participantsJSON string) (resultJSON, reply, errText string, err error),
) (store.StormFlightRecord, error) {
	if s == nil || s.db == nil {
		return store.StormFlightRecord{}, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.StormFlightRecord{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_coord_storm'), hashtext($1))`, bucketKey); lockErr != nil {
		return store.StormFlightRecord{}, errcode.ErrInternal.Wrap(lockErr)
	}

	rec, found, err := scanStormFlightRow(tx.QueryRowContext(ctx, `
		SELECT flight_id, bucket_key, leader_json, sig_json, participants_json,
			completed, result_json, reply, error_text, started_at, expires_at
		FROM coordination_storm_flights
		WHERE flight_id = $1
		FOR UPDATE`, flightID))
	if err != nil {
		return store.StormFlightRecord{}, err
	}
	if !found {
		return store.StormFlightRecord{}, errcode.ErrInternal.WithMsg("storm flight not found")
	}
	if rec.Completed {
		return rec, nil
	}

	resultJSON, reply, errText, finErr := finalizeFn(rec.ParticipantsJSON)
	if finErr != nil {
		return store.StormFlightRecord{}, finErr
	}
	if strings.TrimSpace(resultJSON) == "" {
		resultJSON = "{}"
	}
	if _, updErr := tx.ExecContext(ctx, `
		UPDATE coordination_storm_flights
		SET completed = TRUE, result_json = $2, reply = $3, error_text = $4
		WHERE flight_id = $1`,
		flightID, resultJSON, reply, errText,
	); updErr != nil {
		return store.StormFlightRecord{}, errcode.ErrInternal.Wrap(updErr)
	}
	rec.Completed = true
	rec.ResultJSON = resultJSON
	rec.Reply = reply
	rec.ErrorText = errText

	if err := tx.Commit(); err != nil {
		return store.StormFlightRecord{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventStormFlightCompleted, flightID, "")
	return rec, nil
}

// GetStormFlight reads a single distributed storm flight by ID.
func (s *Store) GetStormFlight(ctx context.Context, flightID string) (store.StormFlightRecord, bool, error) {
	if s == nil || s.db == nil {
		return store.StormFlightRecord{}, false, nil
	}
	return scanStormFlightRow(s.db.QueryRowContext(ctx, `
		SELECT flight_id, bucket_key, leader_json, sig_json, participants_json,
			completed, result_json, reply, error_text, started_at, expires_at
		FROM coordination_storm_flights
		WHERE flight_id = $1`, flightID))
}

// ListActiveStormFlights returns uncompleted non-expired flights (scoped to bucketKey when non-empty).
func (s *Store) ListActiveStormFlights(ctx context.Context, bucketKey string, now time.Time) ([]store.StormFlightRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	return queryActiveStormFlights(ctx, s.db, bucketKey, now)
}

func queryActiveStormFlightsTx(ctx context.Context, tx *sql.Tx, bucketKey string, now time.Time) ([]store.StormFlightRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT flight_id, bucket_key, leader_json, sig_json, participants_json,
			completed, result_json, reply, error_text, started_at, expires_at
		FROM coordination_storm_flights
		WHERE bucket_key = $1 AND completed = FALSE AND expires_at > $2
		ORDER BY started_at ASC`, bucketKey, now)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()
	return collectStormFlightRows(rows)
}

func queryActiveStormFlights(ctx context.Context, db *sql.DB, bucketKey string, now time.Time) ([]store.StormFlightRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if bucketKey == "" {
		rows, err = db.QueryContext(ctx, `
			SELECT flight_id, bucket_key, leader_json, sig_json, participants_json,
				completed, result_json, reply, error_text, started_at, expires_at
			FROM coordination_storm_flights
			WHERE completed = FALSE AND expires_at > $1
			ORDER BY started_at ASC`, now)
	} else {
		rows, err = db.QueryContext(ctx, `
			SELECT flight_id, bucket_key, leader_json, sig_json, participants_json,
				completed, result_json, reply, error_text, started_at, expires_at
			FROM coordination_storm_flights
			WHERE bucket_key = $1 AND completed = FALSE AND expires_at > $2
			ORDER BY started_at ASC`, bucketKey, now)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()
	return collectStormFlightRows(rows)
}

func collectStormFlightRows(rows *sql.Rows) ([]store.StormFlightRecord, error) {
	var out []store.StormFlightRecord
	for rows.Next() {
		var rec store.StormFlightRecord
		if err := rows.Scan(
			&rec.FlightID,
			&rec.BucketKey,
			&rec.LeaderJSON,
			&rec.SignatureJSON,
			&rec.ParticipantsJSON,
			&rec.Completed,
			&rec.ResultJSON,
			&rec.Reply,
			&rec.ErrorText,
			&rec.StartedAt,
			&rec.ExpiresAt,
		); err != nil {
			return nil, errcode.ErrInternal.Wrap(err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

func scanStormFlightRow(row *sql.Row) (store.StormFlightRecord, bool, error) {
	var rec store.StormFlightRecord
	err := row.Scan(
		&rec.FlightID,
		&rec.BucketKey,
		&rec.LeaderJSON,
		&rec.SignatureJSON,
		&rec.ParticipantsJSON,
		&rec.Completed,
		&rec.ResultJSON,
		&rec.Reply,
		&rec.ErrorText,
		&rec.StartedAt,
		&rec.ExpiresAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.StormFlightRecord{}, false, nil
	}
	if err != nil {
		return store.StormFlightRecord{}, false, errcode.ErrInternal.Wrap(err)
	}
	return rec, true, nil
}

func appendParticipantJSON(existingJSON, participantJSON string) (string, error) {
	var list []json.RawMessage
	if trimmed := strings.TrimSpace(existingJSON); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			list = nil
		}
	}
	list = append(list, json.RawMessage(participantJSON))
	raw, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const mandatePauseMigrationErrMsg = "mandate_pause migration failed"

func migrateMandatePauseTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationMandatePause, mandatePauseMigrationErrMsg)
}

// ParseTimestampFlexible parses an RFC3339Nano or RFC3339 timestamp string in UTC.
func ParseTimestampFlexible(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errcode.ErrParamMissing.WithMsg("timestamp is empty")
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}

// FormatTimestampFlexible formats t in UTC RFC3339, preserving sub-second precision when present.
func FormatTimestampFlexible(t time.Time) string {
	u := t.UTC()
	if u.Nanosecond() == 0 {
		return u.Format(time.RFC3339)
	}
	return u.Format(time.RFC3339Nano)
}

// ShiftTimestampByPause shifts an unexpired RFC3339 deadline forward by (resumeAt - pauseStart).
// Deadlines that were already at or before pauseStart are left untouched.
func ShiftTimestampByPause(raw string, pauseStart, resumeAt time.Time, secondAligned bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || pauseStart.IsZero() || !resumeAt.After(pauseStart) {
		return trimmed, false
	}
	ts, err := ParseTimestampFlexible(trimmed)
	if err != nil {
		return trimmed, false
	}
	if !ts.After(pauseStart) {
		return trimmed, false
	}
	dur := resumeAt.Sub(pauseStart)
	if secondAligned {
		shift := dur
		if rem := shift % time.Second; rem != 0 {
			shift = shift - rem + time.Second
		}
		return ts.Add(shift).UTC().Format(time.RFC3339), true
	}
	return FormatTimestampFlexible(ts.Add(dur)), true
}

func isTerminalPauseTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case TaskStatusClosed, TaskStatusMerged, TaskStatusExpired,
		ScheduledActionStatusCancelled, "canceled", "done", ScheduledActionStatusFailed:
		return true
	default:
		return false
	}
}

// SetPausedAt toggles the global emergency pause flag using timestamp at, recording paused_at on
// active tasks and pending approvals when pausing and shifting active deadlines forward on resume.
func (s *Store) SetPausedAt(ctx context.Context, paused bool, actor string, at time.Time) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	atSec := at.Format(time.RFC3339)
	atFlex := FormatTimestampFlexible(at)

	err := s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		gs, gsErr := q.GetGateState(ctx)
		if gsErr != nil {
			return s.wrapSQLiteErr(gsErr)
		}

		if paused {
			effectivePausedAt := strings.TrimSpace(gs.PausedAt)
			if gs.Paused == 0 || effectivePausedAt == "" {
				effectivePausedAt = atFlex
			}
			if updErr := q.UpdateGatePaused(ctx, sqlcgen.UpdateGatePausedParams{
				Paused:    1,
				PausedAt:  effectivePausedAt,
				UpdatedAt: atSec,
				UpdatedBy: actor,
			}); updErr != nil {
				return s.wrapSQLiteErr(updErr)
			}
			if _, tErr := tx.ExecContext(ctx, `
				UPDATE tasks
				SET paused_at = ?, updated_at = ?
				WHERE LOWER(TRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
				  AND TRIM(paused_at) = ''`,
				effectivePausedAt, atSec,
			); tErr != nil {
				return s.wrapSQLiteErr(tErr)
			}
			if _, aErr := tx.ExecContext(ctx, `
				UPDATE approvals
				SET paused_at = ?, updated_at = ?
				WHERE status = ? AND TRIM(paused_at) = ''`,
				effectivePausedAt, atSec, ApprovalPending,
			); aErr != nil {
				return s.wrapSQLiteErr(aErr)
			}
			return nil
		}

		globalPausedAt, globalErr := ParseTimestampFlexible(gs.PausedAt)
		hasGlobalPause := globalErr == nil
		if updErr := q.UpdateGatePaused(ctx, sqlcgen.UpdateGatePausedParams{
			Paused:    0,
			PausedAt:  "",
			UpdatedAt: atSec,
			UpdatedBy: actor,
		}); updErr != nil {
			return s.wrapSQLiteErr(updErr)
		}

		if err := resumePausedTasksSQLiteTx(ctx, tx, at, atSec, globalPausedAt, hasGlobalPause); err != nil {
			return s.wrapSQLiteErr(err)
		}
		if err := resumePausedApprovalsSQLiteTx(ctx, tx, at, atSec, globalPausedAt, hasGlobalPause); err != nil {
			return s.wrapSQLiteErr(err)
		}
		if hasGlobalPause && at.After(globalPausedAt) {
			if err := shiftTableExpiriesSQLiteTx(ctx, tx, "scheduled_actions", `status = ? AND TRIM(expires_at) != ''`, []any{ScheduledActionStatusPending}, globalPausedAt, at, atSec); err != nil {
				return s.wrapSQLiteErr(err)
			}
			if err := shiftTableExpiriesSQLiteTx(ctx, tx, "awaiting_clues", `status = ? AND TRIM(expires_at) != ''`, []any{AwaitingClueStatusPending}, globalPausedAt, at, atSec); err != nil {
				return s.wrapSQLiteErr(err)
			}
			if err := shiftTableExpiriesSQLiteTx(ctx, tx, "deferred_events", `status = ? AND replayed_at = '' AND TRIM(expires_at) != ''`, []any{DeferredStatusPending}, globalPausedAt, at, ""); err != nil {
				return s.wrapSQLiteErr(err)
			}
		}
		return nil
	})
	if err != nil {
		return GateState{}, err
	}
	return s.GetGateState(ctx)
}

func resumePausedTasksSQLiteTx(ctx context.Context, tx *sql.Tx, resumeAt time.Time, resumeSec string, globalPausedAt time.Time, hasGlobalPause bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, paused_at, pause_accumulated_ms, deadline_at
		FROM tasks
		WHERE LOWER(TRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
		  AND (TRIM(paused_at) != '' OR TRIM(deadline_at) != '')`)
	if err != nil {
		return err
	}
	type taskPauseRow struct {
		id         string
		pausedAt   string
		accumMS    int64
		deadlineAt string
	}
	var list []taskPauseRow
	for rows.Next() {
		var r taskPauseRow
		if scanErr := rows.Scan(&r.id, &r.pausedAt, &r.accumMS, &r.deadlineAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		list = append(list, r)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, r := range list {
		pauseStart, startErr := ParseTimestampFlexible(r.pausedAt)
		hasStart := startErr == nil
		if !hasStart && hasGlobalPause {
			pauseStart = globalPausedAt
			hasStart = true
		}
		newAccum := r.accumMS
		newDeadline := r.deadlineAt
		if hasStart && resumeAt.After(pauseStart) {
			newAccum += resumeAt.Sub(pauseStart).Milliseconds()
			if shifted, ok := ShiftTimestampByPause(r.deadlineAt, pauseStart, resumeAt, false); ok {
				newDeadline = shifted
			}
		}
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE tasks
			SET paused_at = '', pause_accumulated_ms = ?, deadline_at = ?, updated_at = ?
			WHERE id = ?`,
			newAccum, newDeadline, resumeSec, r.id,
		); updErr != nil {
			return updErr
		}
	}
	return nil
}

func resumePausedApprovalsSQLiteTx(ctx context.Context, tx *sql.Tx, resumeAt time.Time, resumeSec string, globalPausedAt time.Time, hasGlobalPause bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, paused_at, pause_accumulated_ms, expires_at
		FROM approvals
		WHERE status = ?
		  AND (TRIM(paused_at) != '' OR TRIM(expires_at) != '')`, ApprovalPending)
	if err != nil {
		return err
	}
	type aprPauseRow struct {
		id        string
		pausedAt  string
		accumMS   int64
		expiresAt string
	}
	var list []aprPauseRow
	for rows.Next() {
		var r aprPauseRow
		if scanErr := rows.Scan(&r.id, &r.pausedAt, &r.accumMS, &r.expiresAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		list = append(list, r)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, r := range list {
		pauseStart, startErr := ParseTimestampFlexible(r.pausedAt)
		hasStart := startErr == nil
		if !hasStart && hasGlobalPause {
			pauseStart = globalPausedAt
			hasStart = true
		}
		newAccum := r.accumMS
		newExp := r.expiresAt
		if hasStart && resumeAt.After(pauseStart) {
			newAccum += resumeAt.Sub(pauseStart).Milliseconds()
			if shifted, ok := ShiftTimestampByPause(r.expiresAt, pauseStart, resumeAt, false); ok {
				newExp = shifted
			}
		}
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE approvals
			SET paused_at = '', pause_accumulated_ms = ?, expires_at = ?, updated_at = ?
			WHERE id = ?`,
			newAccum, newExp, resumeSec, r.id,
		); updErr != nil {
			return updErr
		}
	}
	return nil
}

func shiftTableExpiriesSQLiteTx(
	ctx context.Context,
	tx *sql.Tx,
	table string,
	where string,
	args []any,
	pauseStart time.Time,
	resumeAt time.Time,
	updatedAt string,
) error {
	// #nosec G202 -- static internal table names and WHERE predicates with parameterized values.
	rows, err := tx.QueryContext(ctx, `SELECT id, expires_at FROM `+table+` WHERE `+where, args...)
	if err != nil {
		return err
	}
	type expRow struct {
		id  string
		exp string
	}
	var items []expRow
	for rows.Next() {
		var item expRow
		if scanErr := rows.Scan(&item.id, &item.exp); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		items = append(items, item)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range items {
		shifted, ok := ShiftTimestampByPause(item.exp, pauseStart, resumeAt, true)
		if !ok {
			continue
		}
		if updatedAt != "" {
			// #nosec G202 -- static internal table name.
			if _, updErr := tx.ExecContext(ctx, `UPDATE `+table+` SET expires_at = ?, updated_at = ? WHERE id = ?`, shifted, updatedAt, item.id); updErr != nil {
				return updErr
			}
		} else {
			// #nosec G202 -- static internal table name.
			if _, updErr := tx.ExecContext(ctx, `UPDATE `+table+` SET expires_at = ? WHERE id = ?`, shifted, item.id); updErr != nil {
				return updErr
			}
		}
	}
	return nil
}

// ExpireOverdueTasks transitions non-terminal, unpaused tasks whose deadline_at <= now to `expired`.
// While the workspace is paused, no tasks are expired.
func (s *Store) ExpireOverdueTasks(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowSec := now.Format(time.RFC3339)

	var expired int64
	err := s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		gs, gsErr := q.GetGateState(ctx)
		if gsErr == nil && gs.Paused != 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, deadline_at
			FROM tasks
			WHERE LOWER(TRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
			  AND TRIM(paused_at) = ''
			  AND TRIM(deadline_at) != ''`)
		if err != nil {
			return s.wrapSQLiteErr(err)
		}
		var overdueIDs []string
		for rows.Next() {
			var id, dl string
			if scanErr := rows.Scan(&id, &dl); scanErr != nil {
				_ = rows.Close()
				return s.wrapSQLiteErr(scanErr)
			}
			if parsed, pErr := ParseTimestampFlexible(dl); pErr == nil && !parsed.After(now) {
				overdueIDs = append(overdueIDs, id)
			}
		}
		if closeErr := rows.Close(); closeErr != nil {
			return s.wrapSQLiteErr(closeErr)
		}
		if err := rows.Err(); err != nil {
			return s.wrapSQLiteErr(err)
		}
		for _, id := range overdueIDs {
			res, updErr := tx.ExecContext(ctx,
				`UPDATE tasks SET status = ?, updated_at = ? WHERE id = ? AND TRIM(paused_at) = ''`,
				TaskStatusExpired, nowSec, id,
			)
			if updErr != nil {
				return s.wrapSQLiteErr(updErr)
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				expired += n
				if row, getErr := q.GetTask(ctx, id); getErr == nil {
					_ = upsertTaskFTSTx(ctx, tx, taskFromSQLC(row))
				}
			}
		}
		return nil
	})
	return expired, err
}

// ExpireOverdueApprovals transitions pending, unpaused approvals whose expires_at <= now to `expired`.
// While the workspace is paused, no approvals are expired.
func (s *Store) ExpireOverdueApprovals(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowSec := now.Format(time.RFC3339)

	var expired int64
	err := s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		gs, gsErr := q.GetGateState(ctx)
		if gsErr == nil && gs.Paused != 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, expires_at
			FROM approvals
			WHERE status = ?
			  AND TRIM(paused_at) = ''
			  AND TRIM(expires_at) != ''`, ApprovalPending)
		if err != nil {
			return s.wrapSQLiteErr(err)
		}
		var overdueIDs []string
		for rows.Next() {
			var id, exp string
			if scanErr := rows.Scan(&id, &exp); scanErr != nil {
				_ = rows.Close()
				return s.wrapSQLiteErr(scanErr)
			}
			if parsed, pErr := ParseTimestampFlexible(exp); pErr == nil && !parsed.After(now) {
				overdueIDs = append(overdueIDs, id)
			}
		}
		if closeErr := rows.Close(); closeErr != nil {
			return s.wrapSQLiteErr(closeErr)
		}
		if err := rows.Err(); err != nil {
			return s.wrapSQLiteErr(err)
		}
		for _, id := range overdueIDs {
			res, updErr := tx.ExecContext(ctx,
				`UPDATE approvals
				 SET status = ?, decided_by = 'system', decided_at = ?, updated_at = ?
				 WHERE id = ? AND status = ? AND TRIM(paused_at) = ''`,
				ApprovalExpired, nowSec, nowSec, id, ApprovalPending,
			)
			if updErr != nil {
				return s.wrapSQLiteErr(updErr)
			}
			n, _ := res.RowsAffected()
			expired += n
		}
		return nil
	})
	return expired, err
}

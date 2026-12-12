package postgres

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func isTerminalPauseTaskStatusPG(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusClosed, store.TaskStatusMerged, store.TaskStatusExpired,
		store.ScheduledActionStatusCancelled, "canceled", "done", store.ScheduledActionStatusFailed:
		return true
	default:
		return false
	}
}

// SetPausedAt toggles the global emergency pause flag using timestamp at, recording paused_at on
// active tasks and pending approvals when pausing and shifting active deadlines forward on resume.
func (s *Store) SetPausedAt(ctx context.Context, paused bool, actor string, at time.Time) (store.GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	atSec := at.Format(time.RFC3339)
	atFlex := store.FormatTimestampFlexible(at)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	gs, gsErr := qtx.GetGateState(ctx)
	if gsErr != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(gsErr)
	}

	if paused {
		effectivePausedAt := strings.TrimSpace(gs.PausedAt)
		if gs.Paused == 0 || effectivePausedAt == "" {
			effectivePausedAt = atFlex
		}
		if err := qtx.UpdateGatePaused(ctx, sqlcgen.UpdateGatePausedParams{
			Paused:    1,
			PausedAt:  effectivePausedAt,
			UpdatedAt: atSec,
			UpdatedBy: actor,
		}); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET paused_at = $1, updated_at = $2
			WHERE LOWER(BTRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
			  AND BTRIM(paused_at) = ''`,
			effectivePausedAt, atSec,
		); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals
			SET paused_at = $1, updated_at = $2
			WHERE status = $3 AND BTRIM(paused_at) = ''`,
			effectivePausedAt, atSec, store.ApprovalPending,
		); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
	} else {
		globalPausedAt, globalErr := store.ParseTimestampFlexible(gs.PausedAt)
		hasGlobalPause := globalErr == nil
		if err := qtx.UpdateGatePaused(ctx, sqlcgen.UpdateGatePausedParams{
			Paused:    0,
			PausedAt:  "",
			UpdatedAt: atSec,
			UpdatedBy: actor,
		}); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
		if err := resumePausedTasksPGTx(ctx, tx, at, atSec, globalPausedAt, hasGlobalPause); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
		if err := resumePausedApprovalsPGTx(ctx, tx, at, atSec, globalPausedAt, hasGlobalPause); err != nil {
			return store.GateState{}, errcode.ErrInternal.Wrap(err)
		}
		if hasGlobalPause && at.After(globalPausedAt) {
			if err := shiftTableExpiriesPGTx(ctx, tx, "scheduled_actions", `status = $1 AND BTRIM(expires_at) != ''`, []any{store.ScheduledActionStatusPending}, globalPausedAt, at, atSec); err != nil {
				return store.GateState{}, errcode.ErrInternal.Wrap(err)
			}
			if err := shiftTableExpiriesPGTx(ctx, tx, "awaiting_clues", `status = $1 AND BTRIM(expires_at) != ''`, []any{store.AwaitingClueStatusPending}, globalPausedAt, at, atSec); err != nil {
				return store.GateState{}, errcode.ErrInternal.Wrap(err)
			}
			if err := shiftTableExpiriesPGTx(ctx, tx, "deferred_events", `status = $1 AND replayed_at = '' AND BTRIM(expires_at) != ''`, []any{store.DeferredStatusPending}, globalPausedAt, at, ""); err != nil {
				return store.GateState{}, errcode.ErrInternal.Wrap(err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventGatePausedChanged, strconv.FormatBool(paused), actor)
	return s.GetGateState(ctx)
}

func resumePausedTasksPGTx(ctx context.Context, tx *sql.Tx, resumeAt time.Time, resumeSec string, globalPausedAt time.Time, hasGlobalPause bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, paused_at, pause_accumulated_ms, deadline_at
		FROM tasks
		WHERE LOWER(BTRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
		  AND (BTRIM(paused_at) != '' OR BTRIM(deadline_at) != '')
		FOR UPDATE`)
	if err != nil {
		return err
	}
	type rowItem struct {
		id         string
		pausedAt   string
		accumMS    int64
		deadlineAt string
	}
	var items []rowItem
	for rows.Next() {
		var r rowItem
		if scanErr := rows.Scan(&r.id, &r.pausedAt, &r.accumMS, &r.deadlineAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		items = append(items, r)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range items {
		pauseStart, startErr := store.ParseTimestampFlexible(r.pausedAt)
		hasStart := startErr == nil
		if !hasStart && hasGlobalPause {
			pauseStart = globalPausedAt
			hasStart = true
		}
		newAccum := r.accumMS
		newDeadline := r.deadlineAt
		if hasStart && resumeAt.After(pauseStart) {
			newAccum += resumeAt.Sub(pauseStart).Milliseconds()
			if shifted, ok := store.ShiftTimestampByPause(r.deadlineAt, pauseStart, resumeAt, false); ok {
				newDeadline = shifted
			}
		}
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE tasks
			SET paused_at = '', pause_accumulated_ms = $1, deadline_at = $2, updated_at = $3
			WHERE id = $4`,
			newAccum, newDeadline, resumeSec, r.id,
		); updErr != nil {
			return updErr
		}
	}
	return nil
}

func resumePausedApprovalsPGTx(ctx context.Context, tx *sql.Tx, resumeAt time.Time, resumeSec string, globalPausedAt time.Time, hasGlobalPause bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, paused_at, pause_accumulated_ms, expires_at
		FROM approvals
		WHERE status = $1
		  AND (BTRIM(paused_at) != '' OR BTRIM(expires_at) != '')
		FOR UPDATE`, store.ApprovalPending)
	if err != nil {
		return err
	}
	type rowItem struct {
		id        string
		pausedAt  string
		accumMS   int64
		expiresAt string
	}
	var items []rowItem
	for rows.Next() {
		var r rowItem
		if scanErr := rows.Scan(&r.id, &r.pausedAt, &r.accumMS, &r.expiresAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		items = append(items, r)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range items {
		pauseStart, startErr := store.ParseTimestampFlexible(r.pausedAt)
		hasStart := startErr == nil
		if !hasStart && hasGlobalPause {
			pauseStart = globalPausedAt
			hasStart = true
		}
		newAccum := r.accumMS
		newExp := r.expiresAt
		if hasStart && resumeAt.After(pauseStart) {
			newAccum += resumeAt.Sub(pauseStart).Milliseconds()
			if shifted, ok := store.ShiftTimestampByPause(r.expiresAt, pauseStart, resumeAt, false); ok {
				newExp = shifted
			}
		}
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE approvals
			SET paused_at = '', pause_accumulated_ms = $1, expires_at = $2, updated_at = $3
			WHERE id = $4`,
			newAccum, newExp, resumeSec, r.id,
		); updErr != nil {
			return updErr
		}
	}
	return nil
}

func shiftTableExpiriesPGTx(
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
	rows, err := tx.QueryContext(ctx, `SELECT id, expires_at FROM `+table+` WHERE `+where+` FOR UPDATE`, args...)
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
		shifted, ok := store.ShiftTimestampByPause(item.exp, pauseStart, resumeAt, true)
		if !ok {
			continue
		}
		if updatedAt != "" {
			// #nosec G202 -- static internal table name.
			if _, updErr := tx.ExecContext(ctx, `UPDATE `+table+` SET expires_at = $1, updated_at = $2 WHERE id = $3`, shifted, updatedAt, item.id); updErr != nil {
				return updErr
			}
		} else {
			// #nosec G202 -- static internal table name.
			if _, updErr := tx.ExecContext(ctx, `UPDATE `+table+` SET expires_at = $1 WHERE id = $2`, shifted, item.id); updErr != nil {
				return updErr
			}
		}
	}
	return nil
}

// ExpireOverdueTasks transitions non-terminal, unpaused tasks whose deadline_at <= now to `expired`.
func (s *Store) ExpireOverdueTasks(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowSec := now.Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	if gs, gsErr := qtx.GetGateState(ctx); gsErr == nil && gs.Paused != 0 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, deadline_at
		FROM tasks
		WHERE LOWER(BTRIM(status)) NOT IN ('closed', 'merged', 'cancelled', 'canceled', 'done', 'failed', 'expired')
		  AND BTRIM(paused_at) = ''
		  AND BTRIM(deadline_at) != ''
		FOR UPDATE`)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	var overdueIDs []string
	for rows.Next() {
		var id, dl string
		if scanErr := rows.Scan(&id, &dl); scanErr != nil {
			_ = rows.Close()
			return 0, errcode.ErrInternal.Wrap(scanErr)
		}
		if parsed, pErr := store.ParseTimestampFlexible(dl); pErr == nil && !parsed.After(now) {
			overdueIDs = append(overdueIDs, id)
		}
	}
	if closeErr := rows.Close(); closeErr != nil {
		return 0, errcode.ErrInternal.Wrap(closeErr)
	}
	if err := rows.Err(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}

	var expired int64
	for _, id := range overdueIDs {
		res, updErr := tx.ExecContext(ctx,
			`UPDATE tasks SET status = $1, updated_at = $2 WHERE id = $3 AND BTRIM(paused_at) = ''`,
			store.TaskStatusExpired, nowSec, id,
		)
		if updErr != nil {
			return 0, errcode.ErrInternal.Wrap(updErr)
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			expired += n
			if row, getErr := qtx.GetTask(ctx, id); getErr == nil {
				_ = upsertTaskFTSTx(ctx, tx, taskFromSQLC(row))
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return expired, nil
}

// ExpireOverdueApprovals transitions pending, unpaused approvals whose expires_at <= now to `expired`.
func (s *Store) ExpireOverdueApprovals(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowSec := now.Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	if gs, gsErr := qtx.GetGateState(ctx); gsErr == nil && gs.Paused != 0 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, expires_at
		FROM approvals
		WHERE status = $1
		  AND BTRIM(paused_at) = ''
		  AND BTRIM(expires_at) != ''
		FOR UPDATE`, store.ApprovalPending)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	var overdueIDs []string
	for rows.Next() {
		var id, exp string
		if scanErr := rows.Scan(&id, &exp); scanErr != nil {
			_ = rows.Close()
			return 0, errcode.ErrInternal.Wrap(scanErr)
		}
		if parsed, pErr := store.ParseTimestampFlexible(exp); pErr == nil && !parsed.After(now) {
			overdueIDs = append(overdueIDs, id)
		}
	}
	if closeErr := rows.Close(); closeErr != nil {
		return 0, errcode.ErrInternal.Wrap(closeErr)
	}
	if err := rows.Err(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}

	var expired int64
	for _, id := range overdueIDs {
		res, updErr := tx.ExecContext(ctx,
			`UPDATE approvals
			 SET status = $1, decided_by = 'system', decided_at = $2, updated_at = $3
			 WHERE id = $4 AND status = $5 AND BTRIM(paused_at) = ''`,
			store.ApprovalExpired, nowSec, nowSec, id, store.ApprovalPending,
		)
		if updErr != nil {
			return 0, errcode.ErrInternal.Wrap(updErr)
		}
		n, _ := res.RowsAffected()
		expired += n
	}
	if err := tx.Commit(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return expired, nil
}

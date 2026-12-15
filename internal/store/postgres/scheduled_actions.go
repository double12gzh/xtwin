package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

var _ store.ScheduledActionExecutionStore = (*Store)(nil)

const pgScheduledActionColumns = `id, kind, target_agent, channel, thread_id, prompt, payload_json, idempotency_key, payload_sha256, run_at, expires_at, status, executed_at, result_json, post_check_delay_sec, post_check_status, card_ref, created_by, created_at, updated_at`

func scanPGScheduledAction(scanner interface{ Scan(dest ...any) error }) (store.ScheduledAction, error) {
	var a store.ScheduledAction
	err := scanner.Scan(
		&a.ID,
		&a.Kind,
		&a.TargetAgent,
		&a.Channel,
		&a.ThreadID,
		&a.Prompt,
		&a.PayloadJSON,
		&a.IdempotencyKey,
		&a.PayloadSHA256,
		&a.RunAt,
		&a.ExpiresAt,
		&a.Status,
		&a.ExecutedAt,
		&a.ResultJSON,
		&a.PostCheckDelaySec,
		&a.PostCheckStatus,
		&a.CardRef,
		&a.CreatedBy,
		&a.CreatedAt,
		&a.UpdatedAt,
	)
	return a, err
}

// CreateScheduledAction inserts a new pending scheduled action in PostgreSQL (idempotent on idempotency_key when set).
func (s *Store) CreateScheduledAction(ctx context.Context, action store.ScheduledAction) (store.ScheduledAction, error) {
	norm, err := store.NormalizeScheduledActionForInsert(action, nowRFC3339())
	if err != nil {
		return store.ScheduledAction{}, err
	}
	if norm.IdempotencyKey != "" {
		existing, found, gErr := s.GetScheduledActionByIdempotencyKey(ctx, norm.IdempotencyKey)
		if gErr != nil {
			return store.ScheduledAction{}, gErr
		}
		if found {
			if existing.PayloadSHA256 != "" && norm.PayloadSHA256 != "" && existing.PayloadSHA256 != norm.PayloadSHA256 {
				return store.ScheduledAction{}, errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("scheduled action idempotency_key %q already exists with different payload", norm.IdempotencyKey))
			}
			return existing, nil
		}
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO scheduled_actions (`+pgScheduledActionColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
		norm.ID, norm.Kind, norm.TargetAgent, norm.Channel, norm.ThreadID,
		norm.Prompt, norm.PayloadJSON, norm.IdempotencyKey, norm.PayloadSHA256,
		norm.RunAt, norm.ExpiresAt, norm.Status, norm.ExecutedAt, norm.ResultJSON,
		norm.PostCheckDelaySec, norm.PostCheckStatus, norm.CardRef,
		norm.CreatedBy, norm.CreatedAt, norm.UpdatedAt,
	)
	if err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return norm, nil
}

// GetScheduledActionByIdempotencyKey loads one scheduled action by idempotency_key from PostgreSQL.
func (s *Store) GetScheduledActionByIdempotencyKey(ctx context.Context, idempotencyKey string) (store.ScheduledAction, bool, error) {
	ik := strings.TrimSpace(idempotencyKey)
	if ik == "" {
		return store.ScheduledAction{}, false, nil
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+pgScheduledActionColumns+` FROM scheduled_actions WHERE idempotency_key = $1 LIMIT 1`, ik)
	act, err := scanPGScheduledAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ScheduledAction{}, false, nil
	}
	if err != nil {
		return store.ScheduledAction{}, false, errcode.ErrInternal.Wrap(err)
	}
	return act, true, nil
}

// GetScheduledAction loads one scheduled action by ID from PostgreSQL.
func (s *Store) GetScheduledAction(ctx context.Context, id string) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return store.ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+pgScheduledActionColumns+` FROM scheduled_actions WHERE id = $1`, cleanID)
	act, err := scanPGScheduledAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %q not found", cleanID))
	}
	if err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return act, nil
}

// ListScheduledActions returns scheduled actions filtered optionally by status in PostgreSQL.
func (s *Store) ListScheduledActions(ctx context.Context, statusFilter string, limit int) ([]store.ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	status := strings.TrimSpace(statusFilter)
	var (
		rows *sql.Rows
		err  error
	)
	if status != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+pgScheduledActionColumns+` FROM scheduled_actions WHERE status = $1 ORDER BY run_at ASC, id ASC LIMIT $2`,
			status, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+pgScheduledActionColumns+` FROM scheduled_actions ORDER BY created_at DESC, id DESC LIMIT $1`,
			limit)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.ScheduledAction, 0, 8)
	for rows.Next() {
		a, scanErr := scanPGScheduledAction(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ExpireOverdueScheduledActions deterministically transitions pending actions past expires_at to `expired` with zero execution in PostgreSQL.
func (s *Store) ExpireOverdueScheduledActions(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = $1,
		    post_check_status = CASE WHEN post_check_status = $2 THEN $3 ELSE post_check_status END,
		    updated_at = $4
		WHERE status = $5 AND expires_at != '' AND expires_at <= $6`,
		store.ScheduledActionStatusExpired, store.PostCheckStatusPending, store.PostCheckStatusNone, nowStr,
		store.ScheduledActionStatusPending, nowStr,
	)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ClaimDueScheduledActions atomically expires overdue pending actions and claims due unexpired `pending` actions using `FOR UPDATE SKIP LOCKED` in PostgreSQL.
func (s *Store) ClaimDueScheduledActions(ctx context.Context, now time.Time, limit int) ([]store.ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, expErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = $1,
		    post_check_status = CASE WHEN post_check_status = $2 THEN $3 ELSE post_check_status END,
		    updated_at = $4
		WHERE status = $5 AND expires_at != '' AND expires_at <= $6`,
		store.ScheduledActionStatusExpired, store.PostCheckStatusPending, store.PostCheckStatusNone, nowStr,
		store.ScheduledActionStatusPending, nowStr,
	); expErr != nil {
		return nil, errcode.ErrInternal.Wrap(expErr)
	}

	rows, err := tx.QueryContext(ctx, `
		WITH due AS (
			SELECT id
			FROM scheduled_actions
			WHERE status = $1 AND run_at <= $2 AND (expires_at = '' OR expires_at > $2)
			ORDER BY run_at ASC, id ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE scheduled_actions sa
		SET status = $4, executed_at = $5, updated_at = $5
		FROM due
		WHERE sa.id = due.id
		RETURNING sa.id, sa.kind, sa.target_agent, sa.channel, sa.thread_id, sa.prompt, sa.payload_json,
		          sa.idempotency_key, sa.payload_sha256, sa.run_at, sa.expires_at, sa.status,
		          sa.executed_at, sa.result_json, sa.post_check_delay_sec, sa.post_check_status,
		          sa.card_ref, sa.created_by, sa.created_at, sa.updated_at`,
		store.ScheduledActionStatusPending, nowStr, limit, store.ScheduledActionStatusConsumed, nowStr,
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	claimed := make([]store.ScheduledAction, 0, 4)
	for rows.Next() {
		a, scanErr := scanPGScheduledAction(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		claimed = append(claimed, a)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return claimed, nil
}

// ClaimScheduledActionByID atomically expires overdue pending actions and claims a specific pending action in PostgreSQL.
func (s *Store) ClaimScheduledActionByID(ctx context.Context, id string, now time.Time) (store.ScheduledAction, error) {
	return s.ClaimScheduledActionForExecution(ctx, id, now, false)
}

const pgClaimedExecutionStageJSON = `{"stage":"claimed"}`

// ClaimScheduledActionForExecution atomically claims either a `pending` action or (when allowTimerClaimed is true)
// a timer-woken `consumed` action whose `result_json` is still empty ('{}' / ”) in PostgreSQL.
func (s *Store) ClaimScheduledActionForExecution(ctx context.Context, id string, now time.Time, allowTimerClaimed bool) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return store.ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, expErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = $1,
		    post_check_status = CASE WHEN post_check_status = $2 THEN $3 ELSE post_check_status END,
		    updated_at = $4
		WHERE id = $5 AND status = $6 AND expires_at != '' AND expires_at <= $7`,
		store.ScheduledActionStatusExpired, store.PostCheckStatusPending, store.PostCheckStatusNone, nowStr,
		cleanID, store.ScheduledActionStatusPending, nowStr); expErr != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(expErr)
	}

	res, updErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = $1, executed_at = $2, result_json = $3, updated_at = $2
		WHERE id = $4 AND status = $5 AND (expires_at = '' OR expires_at > $2)`,
		store.ScheduledActionStatusConsumed, nowStr, pgClaimedExecutionStageJSON, cleanID, store.ScheduledActionStatusPending)
	if updErr != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(updErr)
	}
	n, _ := res.RowsAffected()
	if n == 0 && allowTimerClaimed {
		res2, updErr2 := tx.ExecContext(ctx, `
			UPDATE scheduled_actions
			SET result_json = $1, updated_at = $2
			WHERE id = $3 AND status = $4 AND (result_json = '' OR result_json = '{}') AND (expires_at = '' OR expires_at > $2)`,
			pgClaimedExecutionStageJSON, nowStr, cleanID, store.ScheduledActionStatusConsumed)
		if updErr2 != nil {
			return store.ScheduledAction{}, errcode.ErrInternal.Wrap(updErr2)
		}
		n, _ = res2.RowsAffected()
	}
	if n == 1 {
		row := tx.QueryRowContext(ctx, `SELECT `+pgScheduledActionColumns+` FROM scheduled_actions WHERE id = $1`, cleanID)
		claimed, scanErr := scanPGScheduledAction(row)
		if scanErr != nil {
			return store.ScheduledAction{}, errcode.ErrInternal.Wrap(scanErr)
		}
		if err := tx.Commit(); err != nil {
			return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
		}
		return claimed, nil
	}

	_ = tx.Commit()
	existing, getErr := s.GetScheduledAction(ctx, cleanID)
	if getErr != nil {
		return store.ScheduledAction{}, getErr
	}
	if existing.Status == store.ScheduledActionStatusExpired || (existing.ExpiresAt != "" && existing.ExpiresAt <= nowStr) {
		return store.ScheduledAction{}, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("scheduled action %s expired at %s", cleanID, existing.ExpiresAt))
	}
	return store.ScheduledAction{}, errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("scheduled action %s already in status %q", cleanID, existing.Status))
}

// RecordScheduledActionResult stores a JSON execution receipt (and optional terminal status) in PostgreSQL.
func (s *Store) RecordScheduledActionResult(ctx context.Context, id, status, resultJSON string) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return store.ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	trimmedJSON := strings.TrimSpace(resultJSON)
	if trimmedJSON == "" {
		trimmedJSON = "{}"
	}
	if !json.Valid([]byte(trimmedJSON)) {
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg("result_json must be valid JSON")
	}
	nextStatus := strings.ToLower(strings.TrimSpace(status))
	switch nextStatus {
	case "", "ok", store.ScheduledActionStatusConsumed:
		nextStatus = store.ScheduledActionStatusConsumed
	case "error", store.ScheduledActionStatusFailed:
		nextStatus = store.ScheduledActionStatusFailed
	default:
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid execution result status %q (expected consumed|ok|failed)", status))
	}
	nowStr := nowRFC3339()
	res, err := s.db.ExecContext(ctx,
		`UPDATE scheduled_actions SET status = $1, result_json = $2, updated_at = $3 WHERE id = $4`,
		nextStatus, trimmedJSON, nowStr, cleanID)
	if err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %q not found", cleanID))
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// CancelScheduledAction cancels a `pending` scheduled action cleanly before execution in PostgreSQL.
func (s *Store) CancelScheduledAction(ctx context.Context, id, _ string) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return store.ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	nowStr := nowRFC3339()
	res, err := s.db.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = $1,
		    post_check_status = CASE WHEN post_check_status = $2 THEN $3 ELSE post_check_status END,
		    updated_at = $4
		WHERE id = $5 AND status = $6`,
		store.ScheduledActionStatusCancelled, store.PostCheckStatusPending, store.PostCheckStatusNone, nowStr, cleanID, store.ScheduledActionStatusPending)
	if err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		existing, getErr := s.GetScheduledAction(ctx, cleanID)
		if getErr != nil {
			return store.ScheduledAction{}, getErr
		}
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %s cannot be cancelled from status %q", cleanID, existing.Status))
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// MarkScheduledActionFailed transitions a scheduled action to `failed` in PostgreSQL.
func (s *Store) MarkScheduledActionFailed(ctx context.Context, id string) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	nowStr := nowRFC3339()
	if _, err := s.db.ExecContext(ctx,
		`UPDATE scheduled_actions SET status = $1, post_check_status = CASE WHEN post_check_status = $2 THEN $3 ELSE post_check_status END, updated_at = $4 WHERE id = $5`,
		store.ScheduledActionStatusFailed, store.PostCheckStatusPending, store.PostCheckStatusFailed, nowStr, cleanID); err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// BindScheduledActionCardRef updates card_ref on a scheduled action in PostgreSQL without overwriting updated_at (which anchors post_check_delay_sec).
func (s *Store) BindScheduledActionCardRef(ctx context.Context, id, cardRef string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE scheduled_actions SET card_ref = $1 WHERE id = $2`,
		strings.TrimSpace(cardRef), strings.TrimSpace(id))
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ClaimDuePostChecks returns `consumed` scheduled actions whose `post_check_delay_sec` has elapsed and `post_check_status == 'pending'`.
func (s *Store) ClaimDuePostChecks(ctx context.Context, now time.Time, limit int) ([]store.ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pgScheduledActionColumns+`
		 FROM scheduled_actions
		 WHERE status = $1
		   AND post_check_delay_sec > 0
		   AND post_check_status = $2
		   AND (updated_at::timestamptz + (post_check_delay_sec * interval '1 second')) <= $3::timestamptz
		 ORDER BY (updated_at::timestamptz + (post_check_delay_sec * interval '1 second')) ASC, id ASC
		 LIMIT $4`,
		store.ScheduledActionStatusConsumed, store.PostCheckStatusPending, nowStr, limit)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	due := make([]store.ScheduledAction, 0, 4)
	for rows.Next() {
		a, scanErr := scanPGScheduledAction(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		if store.IsPostCheckDue(a, now) {
			due = append(due, a)
		}
	}
	return due, rows.Err()
}

// CompleteScheduledActionPostCheck updates post_check_status (`passed` | `failed`) on a scheduled action in PostgreSQL.
func (s *Store) CompleteScheduledActionPostCheck(ctx context.Context, id, postCheckStatus string) (store.ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	status := strings.TrimSpace(postCheckStatus)
	switch status {
	case store.PostCheckStatusPassed, store.PostCheckStatusFailed, store.PostCheckStatusNone:
	default:
		return store.ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid post_check_status %q", postCheckStatus))
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE scheduled_actions SET post_check_status = $1, updated_at = $2 WHERE id = $3`,
		status, nowRFC3339(), cleanID); err != nil {
		return store.ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// HandoffTask atomically increments hop_count and updates coder_agent / distinct-reviewer metadata under FOR UPDATE lock in PostgreSQL.
func (s *Store) HandoffTask(ctx context.Context, req store.TaskHandoffRequest) (store.Task, error) {
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		return store.Task{}, errcode.ErrParamMissing.WithMsg("task_id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	var cur store.Task
	var prNum, hopCnt int32
	err = tx.QueryRowContext(ctx, `
		SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref,
		       hop_count, coder_agent, reviewed_by, review_sha, review_verdict, created_at, updated_at
		FROM tasks WHERE id = $1 FOR UPDATE`, taskID).Scan(
		&cur.ID, &cur.Title, &cur.AgentName, &cur.Status, &cur.Channel, &cur.ExternalID, &cur.RequestID,
		&cur.Repo, &prNum, &cur.PRURL, &cur.Worktree, &cur.SourceRef,
		&hopCnt, &cur.CoderAgent, &cur.ReviewedBy, &cur.ReviewSHA, &cur.ReviewVerdict, &cur.CreatedAt, &cur.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Task{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", taskID))
	}
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	cur.PRNumber = int(prNum)
	cur.HopCount = int(hopCnt)

	next, ruleErr := store.ApplyTaskHandoffRules(cur, req)
	if ruleErr != nil {
		return store.Task{}, ruleErr
	}
	nowStr := nowRFC3339()
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET agent_name = $1, hop_count = $2, coder_agent = $3, reviewed_by = $4, review_sha = $5, review_verdict = $6, updated_at = $7
		WHERE id = $8`,
		next.AgentName, int32(next.HopCount), next.CoderAgent, next.ReviewedBy, next.ReviewSHA, next.ReviewVerdict, nowStr, taskID); err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	if rev, ok := store.BuildTaskReviewFromHandoff(cur, next, req, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")); ok {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_reviews (id, task_id, coder_agent, reviewed_by, review_sha, verdict, summary, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			rev.ID, rev.TaskID, rev.CoderAgent, rev.ReviewedBy, rev.ReviewSHA, rev.Verdict, rev.Summary, rev.CreatedAt); err != nil {
			return store.Task{}, errcode.ErrInternal.Wrap(err)
		}
	}
	qtx := s.queries.WithTx(tx)
	updatedRow, err := qtx.GetTask(ctx, taskID)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	updatedTask := taskFromSQLC(updatedRow)
	if err := upsertTaskFTSTx(ctx, tx, updatedTask); err != nil {
		return store.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	return updatedTask, nil
}

// ListTaskReviews returns immutable three-state review verdict records for taskID in PostgreSQL, newest first.
func (s *Store) ListTaskReviews(ctx context.Context, taskID string, limit int) ([]store.TaskReview, error) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return nil, errcode.ErrParamMissing.WithMsg("task_id is required")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_id, coder_agent, reviewed_by, review_sha, verdict, summary, created_at
		 FROM task_reviews WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		cleanID, limit)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.TaskReview, 0, 4)
	for rows.Next() {
		r, scanErr := store.ScanTaskReview(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

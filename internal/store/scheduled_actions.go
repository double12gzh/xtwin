package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Canonical scheduled_actions lifecycle and post_check statuses.
const (
	ScheduledActionStatusPending   = "pending"
	ScheduledActionStatusConsumed  = "consumed"
	ScheduledActionStatusCancelled = "cancelled"
	ScheduledActionStatusFailed    = "failed"
	ScheduledActionStatusExpired   = "expired"

	PostCheckStatusNone    = "none"
	PostCheckStatusPending = "pending"
	PostCheckStatusPassed  = "passed"
	PostCheckStatusFailed  = "failed"

	// Canonical three-state review verdicts persisted on tasks and task_reviews.
	ReviewVerdictApprove        = "APPROVE"
	ReviewVerdictRequestChanges = "REQUEST_CHANGES"
	ReviewVerdictBlocked        = "BLOCKED"

	defaultScheduledActionKind           = "agent_dispatch"
	defaultMaxHandoffHops                = 8
	handoffRoleImplement                 = "implement"
	handoffRoleReview                    = "review"
	reviewVerdictMigrationErrMsg         = "review_verdict migration failed"
	scheduledActionExpiryMigrationErrMsg = "scheduled_action_expiry migration failed"
	scheduledActionExecMigrationErrMsg   = "scheduled_action_exec migration failed"
	taskReviewColumns                    = `id, task_id, coder_agent, reviewed_by, review_sha, verdict, summary, created_at`
)

var _ ScheduledActionExecutionStore = (*Store)(nil)

// TaskReview represents a persisted three-state code review verdict record for a task commit SHA.
type TaskReview struct {
	ID         string `json:"id"`
	TaskID     string `json:"task_id"`
	CoderAgent string `json:"coder_agent,omitempty"`
	ReviewedBy string `json:"reviewed_by"`
	ReviewSHA  string `json:"review_sha"`
	Verdict    string `json:"verdict"`
	Summary    string `json:"summary,omitempty"`
	CreatedAt  string `json:"created_at"`
}

func migrateReviewVerdictTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationReviewVerdict, reviewVerdictMigrationErrMsg); err != nil {
		return err
	}
	return ensureColumnTx(ctx, tx, "tasks", "review_verdict", "TEXT NOT NULL DEFAULT ''")
}

func migrateScheduledActionExpiryTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS scheduled_actions (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL DEFAULT 'agent_dispatch',
	target_agent TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL DEFAULT '{}',
	run_at TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	post_check_delay_sec INTEGER NOT NULL DEFAULT 0,
	post_check_status TEXT NOT NULL DEFAULT 'none',
	card_ref TEXT NOT NULL DEFAULT '',
	created_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_due ON scheduled_actions(status, run_at ASC);
CREATE INDEX IF NOT EXISTS idx_scheduled_actions_post_check ON scheduled_actions(status, post_check_status, updated_at ASC);
`); err != nil {
		return errcode.ErrInternal.WithMsg(scheduledActionExpiryMigrationErrMsg).Wrap(err)
	}
	if err := execEmbeddedMigrationTx(ctx, tx, migrationScheduledActionExpiry, scheduledActionExpiryMigrationErrMsg); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "scheduled_actions", "expires_at", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_scheduled_actions_expires_at ON scheduled_actions(status, expires_at)`); err != nil {
		return errcode.ErrInternal.WithMsg(scheduledActionExpiryMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateScheduledActionExecTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationScheduledActionsExec, scheduledActionExecMigrationErrMsg); err != nil {
		return err
	}
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"idempotency_key", "TEXT NOT NULL DEFAULT ''"},
		{"payload_sha256", "TEXT NOT NULL DEFAULT ''"},
		{"executed_at", "TEXT NOT NULL DEFAULT ''"},
		{"result_json", "TEXT NOT NULL DEFAULT '{}'"},
	} {
		if err := ensureColumnTx(ctx, tx, "scheduled_actions", col.name, col.ddl); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_actions_idem ON scheduled_actions(idempotency_key) WHERE idempotency_key <> ''`); err != nil {
		return errcode.ErrInternal.WithMsg(scheduledActionExecMigrationErrMsg).Wrap(err)
	}
	return nil
}

// NewTaskReviewID generates a unique `REV-<hex>` identifier.
func NewTaskReviewID() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("REV-%d", time.Now().UTC().UnixNano())
	}
	return "REV-" + hex.EncodeToString(buf)
}

// NormalizeReviewVerdict validates and canonicalizes a three-state review verdict
// (`APPROVE` | `REQUEST_CHANGES` | `BLOCKED`).
func NormalizeReviewVerdict(raw string) (string, error) {
	norm := strings.ToUpper(strings.TrimSpace(raw))
	switch norm {
	case ReviewVerdictApprove, ReviewVerdictRequestChanges, ReviewVerdictBlocked:
		return norm, nil
	case "":
		return "", errcode.ErrParamMissing.WithMsg("review verdict is required (APPROVE | REQUEST_CHANGES | BLOCKED)")
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid review verdict %q (expected APPROVE, REQUEST_CHANGES, or BLOCKED)", raw))
	}
}

// ScanTaskReview scans a single task_reviews row from a SQL row or rows iterator.
func ScanTaskReview(scanner interface{ Scan(dest ...any) error }) (TaskReview, error) {
	var r TaskReview
	err := scanner.Scan(
		&r.ID,
		&r.TaskID,
		&r.CoderAgent,
		&r.ReviewedBy,
		&r.ReviewSHA,
		&r.Verdict,
		&r.Summary,
		&r.CreatedAt,
	)
	return r, err
}

// BuildTaskReviewFromHandoff constructs an immutable TaskReview record when a distinct reviewer
// records a valid three-state verdict on a non-empty commit SHA.
func BuildTaskReviewFromHandoff(before, next Task, req TaskHandoffRequest, now string) (TaskReview, bool) {
	if strings.ToLower(strings.TrimSpace(req.Role)) != handoffRoleReview {
		return TaskReview{}, false
	}
	actor := strings.TrimSpace(req.ActorAgent)
	if actor == "" {
		actor = strings.TrimSpace(before.AgentName)
	}
	if actor == "" || actor == next.CoderAgent || next.ReviewedBy != actor || next.ReviewSHA == "" || next.ReviewVerdict == "" {
		return TaskReview{}, false
	}
	createdAt := strings.TrimSpace(now)
	if createdAt == "" {
		createdAt = time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	}
	return TaskReview{
		ID:         NewTaskReviewID(),
		TaskID:     next.ID,
		CoderAgent: next.CoderAgent,
		ReviewedBy: next.ReviewedBy,
		ReviewSHA:  next.ReviewSHA,
		Verdict:    next.ReviewVerdict,
		Summary:    strings.TrimSpace(req.Summary),
		CreatedAt:  createdAt,
	}, true
}

var reClockHHMM = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)$`)

// ScheduledAction represents a persisted one-shot future action and optional delayed post-check.
type ScheduledAction struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	TargetAgent       string `json:"target_agent"`
	Channel           string `json:"channel,omitempty"`
	ThreadID          string `json:"thread_id,omitempty"`
	Prompt            string `json:"prompt"`
	PayloadJSON       string `json:"payload_json,omitempty"`
	IdempotencyKey    string `json:"idempotency_key,omitempty"`
	PayloadSHA256     string `json:"payload_sha256,omitempty"`
	RunAt             string `json:"run_at"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	Status            string `json:"status"`
	ExecutedAt        string `json:"executed_at,omitempty"`
	ResultJSON        string `json:"result_json,omitempty"`
	PostCheckDelaySec int    `json:"post_check_delay_sec,omitempty"`
	PostCheckStatus   string `json:"post_check_status"`
	CardRef           string `json:"card_ref,omitempty"`
	CreatedBy         string `json:"created_by,omitempty"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

// ParseScheduleTime parses a natural delay (`+10m`, `+2h`), a 24h clock (`HH:MM`), or an RFC3339 timestamp relative to now.
func ParseScheduleTime(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errcode.ErrParamMissing.WithMsg("schedule time (--at) is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if strings.HasPrefix(s, "+") {
		dur, err := time.ParseDuration(strings.TrimSpace(s[1:]))
		if err != nil || dur <= 0 {
			return time.Time{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid relative schedule delay %q (expected e.g. +15m or +2h)", raw))
		}
		return now.Add(dur).UTC(), nil
	}
	if m := reClockHHMM.FindStringSubmatch(s); len(m) == 3 {
		hour, _ := strconv.Atoi(m[1])
		minute, _ := strconv.Atoi(m[2])
		loc := now.Location()
		target := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		if !target.After(now) {
			target = target.Add(24 * time.Hour)
		}
		return target.UTC(), nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), nil
	}
	return time.Time{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported schedule time %q (expected +15m, +2h, HH:MM, or RFC3339)", raw))
}

// NewScheduledActionID generates a unique `SCH-<hex>` identifier.
func NewScheduledActionID() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("SCH-%d", time.Now().UTC().UnixNano())
	}
	return "SCH-" + hex.EncodeToString(buf)
}

// NormalizeScheduledActionForInsert validates and populates defaults on a new ScheduledAction.
func NormalizeScheduledActionForInsert(action ScheduledAction, now string) (ScheduledAction, error) {
	if strings.TrimSpace(action.ID) == "" {
		action.ID = NewScheduledActionID()
	}
	action.Kind = strings.TrimSpace(action.Kind)
	if action.Kind == "" {
		action.Kind = defaultScheduledActionKind
	}
	action.TargetAgent = strings.TrimSpace(action.TargetAgent)
	if action.TargetAgent == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action target_agent is required")
	}
	action.Prompt = strings.TrimSpace(action.Prompt)
	action.PayloadJSON = strings.TrimSpace(action.PayloadJSON)
	if action.PayloadJSON == "" {
		action.PayloadJSON = "{}"
	}
	if !json.Valid([]byte(action.PayloadJSON)) {
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg("scheduled action payload_json must be valid JSON")
	}
	sum := sha256.Sum256([]byte(action.PayloadJSON))
	computedSHA := hex.EncodeToString(sum[:])
	action.PayloadSHA256 = strings.ToLower(strings.TrimSpace(action.PayloadSHA256))
	if action.PayloadSHA256 == "" {
		action.PayloadSHA256 = computedSHA
	} else if action.PayloadSHA256 != computedSHA {
		return ScheduledAction{}, errcode.ErrFingerprintMismatch.WithMsg("scheduled action payload_sha256 does not match payload_json")
	}
	action.IdempotencyKey = strings.TrimSpace(action.IdempotencyKey)
	action.ResultJSON = strings.TrimSpace(action.ResultJSON)
	if action.ResultJSON == "" {
		action.ResultJSON = "{}"
	}
	if !json.Valid([]byte(action.ResultJSON)) {
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg("scheduled action result_json must be valid JSON")
	}
	action.ExecutedAt = ""
	action.RunAt = strings.TrimSpace(action.RunAt)
	if action.RunAt == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action run_at is required")
	}
	parsedRunAt, err := time.Parse(time.RFC3339Nano, action.RunAt)
	if err != nil {
		parsedRunAt, err = time.Parse(time.RFC3339, action.RunAt)
		if err != nil {
			return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action run_at %q must be RFC3339", action.RunAt))
		}
	}
	action.RunAt = parsedRunAt.UTC().Format(time.RFC3339)
	action.ExpiresAt = strings.TrimSpace(action.ExpiresAt)
	if action.ExpiresAt != "" {
		parsedExpiresAt, expErr := time.Parse(time.RFC3339Nano, action.ExpiresAt)
		if expErr != nil {
			parsedExpiresAt, expErr = time.Parse(time.RFC3339, action.ExpiresAt)
			if expErr != nil {
				return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action expires_at %q must be RFC3339", action.ExpiresAt))
			}
		}
		if !parsedExpiresAt.After(parsedRunAt) {
			return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg("scheduled action expires_at must be after run_at")
		}
		action.ExpiresAt = parsedExpiresAt.UTC().Format(time.RFC3339)
	}
	action.Status = ScheduledActionStatusPending
	if action.PostCheckDelaySec < 0 {
		action.PostCheckDelaySec = 0
	}
	if action.PostCheckDelaySec > 0 {
		action.PostCheckStatus = PostCheckStatusPending
	} else {
		action.PostCheckStatus = PostCheckStatusNone
	}
	action.Channel = strings.TrimSpace(action.Channel)
	action.ThreadID = strings.TrimSpace(action.ThreadID)
	action.CardRef = strings.TrimSpace(action.CardRef)
	action.CreatedBy = strings.TrimSpace(action.CreatedBy)
	action.CreatedAt = now
	action.UpdatedAt = now
	return action, nil
}

const scheduledActionColumns = `id, kind, target_agent, channel, thread_id, prompt, payload_json, idempotency_key, payload_sha256, run_at, expires_at, status, executed_at, result_json, post_check_delay_sec, post_check_status, card_ref, created_by, created_at, updated_at`

func scanScheduledActionRow(scanner interface{ Scan(dest ...any) error }) (ScheduledAction, error) {
	var a ScheduledAction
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

// CreateScheduledAction inserts a new pending scheduled action in SQLite (idempotent on idempotency_key when set).
func (s *Store) CreateScheduledAction(ctx context.Context, action ScheduledAction) (ScheduledAction, error) {
	norm, err := NormalizeScheduledActionForInsert(action, nowRFC3339())
	if err != nil {
		return ScheduledAction{}, err
	}
	if norm.IdempotencyKey != "" {
		existing, found, gErr := s.GetScheduledActionByIdempotencyKey(ctx, norm.IdempotencyKey)
		if gErr != nil {
			return ScheduledAction{}, gErr
		}
		if found {
			if existing.PayloadSHA256 != "" && norm.PayloadSHA256 != "" && existing.PayloadSHA256 != norm.PayloadSHA256 {
				return ScheduledAction{}, errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("scheduled action idempotency_key %q already exists with different payload", norm.IdempotencyKey))
			}
			return existing, nil
		}
	}
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO scheduled_actions (`+scheduledActionColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		norm.ID, norm.Kind, norm.TargetAgent, norm.Channel, norm.ThreadID,
		norm.Prompt, norm.PayloadJSON, norm.IdempotencyKey, norm.PayloadSHA256,
		norm.RunAt, norm.ExpiresAt, norm.Status, norm.ExecutedAt, norm.ResultJSON,
		norm.PostCheckDelaySec, norm.PostCheckStatus, norm.CardRef,
		norm.CreatedBy, norm.CreatedAt, norm.UpdatedAt,
	)
	if err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return norm, nil
}

// GetScheduledActionByIdempotencyKey loads one scheduled action by idempotency_key from SQLite.
func (s *Store) GetScheduledActionByIdempotencyKey(ctx context.Context, idempotencyKey string) (ScheduledAction, bool, error) {
	ik := strings.TrimSpace(idempotencyKey)
	if ik == "" {
		return ScheduledAction{}, false, nil
	}
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, false, err
	}
	row := db.QueryRowContext(ctx, `SELECT `+scheduledActionColumns+` FROM scheduled_actions WHERE idempotency_key = ? LIMIT 1`, ik)
	act, err := scanScheduledActionRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledAction{}, false, nil
	}
	if err != nil {
		return ScheduledAction{}, false, errcode.ErrInternal.Wrap(err)
	}
	return act, true, nil
}

// GetScheduledAction loads one scheduled action by ID from SQLite.
func (s *Store) GetScheduledAction(ctx context.Context, id string) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	row := db.QueryRowContext(ctx, `SELECT `+scheduledActionColumns+` FROM scheduled_actions WHERE id = ?`, cleanID)
	act, err := scanScheduledActionRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %q not found", cleanID))
	}
	if err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return act, nil
}

// ListScheduledActions returns scheduled actions filtered optionally by status.
func (s *Store) ListScheduledActions(ctx context.Context, statusFilter string, limit int) ([]ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	status := strings.TrimSpace(statusFilter)
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	if status != "" {
		rows, err = db.QueryContext(ctx,
			`SELECT `+scheduledActionColumns+` FROM scheduled_actions WHERE status = ? ORDER BY run_at ASC, id ASC LIMIT ?`,
			status, limit)
	} else {
		rows, err = db.QueryContext(ctx,
			`SELECT `+scheduledActionColumns+` FROM scheduled_actions ORDER BY created_at DESC, id DESC LIMIT ?`,
			limit)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]ScheduledAction, 0, 8)
	for rows.Next() {
		a, scanErr := scanScheduledActionRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ExpireOverdueScheduledActions deterministically transitions pending actions past expires_at to `expired` with zero execution.
func (s *Store) ExpireOverdueScheduledActions(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)
	db, err := s.openDB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = ?,
		    post_check_status = CASE WHEN post_check_status = ? THEN ? ELSE post_check_status END,
		    updated_at = ?
		WHERE status = ? AND expires_at != '' AND expires_at <= ?`,
		ScheduledActionStatusExpired, PostCheckStatusPending, PostCheckStatusNone, nowStr,
		ScheduledActionStatusPending, nowStr)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ClaimDueScheduledActions atomically expires overdue pending actions and transitions due unexpired `pending` actions to `consumed` in SQLite so an action never fires twice.
func (s *Store) ClaimDueScheduledActions(ctx context.Context, now time.Time, limit int) ([]ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, expErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = ?,
		    post_check_status = CASE WHEN post_check_status = ? THEN ? ELSE post_check_status END,
		    updated_at = ?
		WHERE status = ? AND expires_at != '' AND expires_at <= ?`,
		ScheduledActionStatusExpired, PostCheckStatusPending, PostCheckStatusNone, nowStr,
		ScheduledActionStatusPending, nowStr); expErr != nil {
		return nil, errcode.ErrInternal.Wrap(expErr)
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT `+scheduledActionColumns+` FROM scheduled_actions WHERE status = ? AND run_at <= ? AND (expires_at = '' OR expires_at > ?) ORDER BY run_at ASC, id ASC LIMIT ?`,
		ScheduledActionStatusPending, nowStr, nowStr, limit)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	candidates := make([]ScheduledAction, 0, 4)
	for rows.Next() {
		a, scanErr := scanScheduledActionRow(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		candidates = append(candidates, a)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	claimed := make([]ScheduledAction, 0, len(candidates))
	for _, cand := range candidates {
		res, updErr := tx.ExecContext(ctx,
			`UPDATE scheduled_actions SET status = ?, executed_at = ?, updated_at = ? WHERE id = ? AND status = ? AND (expires_at = '' OR expires_at > ?)`,
			ScheduledActionStatusConsumed, nowStr, nowStr, cand.ID, ScheduledActionStatusPending, nowStr)
		if updErr != nil {
			return nil, errcode.ErrInternal.Wrap(updErr)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			cand.Status = ScheduledActionStatusConsumed
			cand.ExecutedAt = nowStr
			cand.UpdatedAt = nowStr
			claimed = append(claimed, cand)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return claimed, nil
}

// ClaimScheduledActionByID atomically expires overdue pending actions and claims a specific pending action
// for at-most-once execution (even before run_at, as long as not expired or already consumed/cancelled).
func (s *Store) ClaimScheduledActionByID(ctx context.Context, id string, now time.Time) (ScheduledAction, error) {
	return s.ClaimScheduledActionForExecution(ctx, id, now, false)
}

const claimedExecutionStageJSON = `{"stage":"claimed"}`

// ClaimScheduledActionForExecution atomically claims either a `pending` action or (when allowTimerClaimed is true)
// a timer-woken `consumed` action whose `result_json` is still empty ('{}' / ”), guaranteeing at-most-once execution.
func (s *Store) ClaimScheduledActionForExecution(ctx context.Context, id string, now time.Time, allowTimerClaimed bool) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, expErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = ?,
		    post_check_status = CASE WHEN post_check_status = ? THEN ? ELSE post_check_status END,
		    updated_at = ?
		WHERE id = ? AND status = ? AND expires_at != '' AND expires_at <= ?`,
		ScheduledActionStatusExpired, PostCheckStatusPending, PostCheckStatusNone, nowStr,
		cleanID, ScheduledActionStatusPending, nowStr); expErr != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(expErr)
	}

	res, updErr := tx.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = ?, executed_at = ?, result_json = ?, updated_at = ?
		WHERE id = ? AND status = ? AND (expires_at = '' OR expires_at > ?)`,
		ScheduledActionStatusConsumed, nowStr, claimedExecutionStageJSON, nowStr, cleanID, ScheduledActionStatusPending, nowStr)
	if updErr != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(updErr)
	}
	n, _ := res.RowsAffected()
	if n == 0 && allowTimerClaimed {
		res2, updErr2 := tx.ExecContext(ctx, `
			UPDATE scheduled_actions
			SET result_json = ?, updated_at = ?
			WHERE id = ? AND status = ? AND (result_json = '' OR result_json = '{}') AND (expires_at = '' OR expires_at > ?)`,
			claimedExecutionStageJSON, nowStr, cleanID, ScheduledActionStatusConsumed, nowStr)
		if updErr2 != nil {
			return ScheduledAction{}, errcode.ErrInternal.Wrap(updErr2)
		}
		n, _ = res2.RowsAffected()
	}
	if n == 1 {
		row := tx.QueryRowContext(ctx, `SELECT `+scheduledActionColumns+` FROM scheduled_actions WHERE id = ?`, cleanID)
		claimed, scanErr := scanScheduledActionRow(row)
		if scanErr != nil {
			return ScheduledAction{}, errcode.ErrInternal.Wrap(scanErr)
		}
		if err := tx.Commit(); err != nil {
			return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
		}
		return claimed, nil
	}

	_ = tx.Commit()
	existing, getErr := s.GetScheduledAction(ctx, cleanID)
	if getErr != nil {
		return ScheduledAction{}, getErr
	}
	if existing.Status == ScheduledActionStatusExpired || (existing.ExpiresAt != "" && existing.ExpiresAt <= nowStr) {
		return ScheduledAction{}, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("scheduled action %s expired at %s", cleanID, existing.ExpiresAt))
	}
	return ScheduledAction{}, errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("scheduled action %s already in status %q", cleanID, existing.Status))
}

// RecordScheduledActionResult stores a JSON execution receipt (and optional terminal status) on a scheduled action.
func (s *Store) RecordScheduledActionResult(ctx context.Context, id, status, resultJSON string) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	trimmedJSON := strings.TrimSpace(resultJSON)
	if trimmedJSON == "" {
		trimmedJSON = "{}"
	}
	if !json.Valid([]byte(trimmedJSON)) {
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg("result_json must be valid JSON")
	}
	nextStatus := strings.ToLower(strings.TrimSpace(status))
	switch nextStatus {
	case "", "ok", ScheduledActionStatusConsumed:
		nextStatus = ScheduledActionStatusConsumed
	case "error", ScheduledActionStatusFailed:
		nextStatus = ScheduledActionStatusFailed
	default:
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid execution result status %q (expected consumed|ok|failed)", status))
	}
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	nowStr := nowRFC3339()
	res, err := db.ExecContext(ctx,
		`UPDATE scheduled_actions SET status = ?, result_json = ?, updated_at = ? WHERE id = ?`,
		nextStatus, trimmedJSON, nowStr, cleanID)
	if err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %q not found", cleanID))
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// CancelScheduledAction cancels a `pending` scheduled action cleanly before execution.
func (s *Store) CancelScheduledAction(ctx context.Context, id, _ string) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ScheduledAction{}, errcode.ErrParamMissing.WithMsg("scheduled action id is required")
	}
	nowStr := nowRFC3339()
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	res, err := db.ExecContext(ctx, `
		UPDATE scheduled_actions
		SET status = ?,
		    post_check_status = CASE WHEN post_check_status = ? THEN ? ELSE post_check_status END,
		    updated_at = ?
		WHERE id = ? AND status = ?`,
		ScheduledActionStatusCancelled, PostCheckStatusPending, PostCheckStatusNone, nowStr, cleanID, ScheduledActionStatusPending)
	if err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		existing, getErr := s.GetScheduledAction(ctx, cleanID)
		if getErr != nil {
			return ScheduledAction{}, getErr
		}
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("scheduled action %s cannot be cancelled from status %q", cleanID, existing.Status))
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// MarkScheduledActionFailed transitions a scheduled action to `failed`.
func (s *Store) MarkScheduledActionFailed(ctx context.Context, id string) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	nowStr := nowRFC3339()
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE scheduled_actions SET status = ?, post_check_status = CASE WHEN post_check_status = ? THEN ? ELSE post_check_status END, updated_at = ? WHERE id = ?`,
		ScheduledActionStatusFailed, PostCheckStatusPending, PostCheckStatusFailed, nowStr, cleanID); err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// BindScheduledActionCardRef updates card_ref on a scheduled action without overwriting updated_at (which anchors post_check_delay_sec).
func (s *Store) BindScheduledActionCardRef(ctx context.Context, id, cardRef string) error {
	db, err := s.openDB()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`UPDATE scheduled_actions SET card_ref = ? WHERE id = ?`,
		strings.TrimSpace(cardRef), strings.TrimSpace(id))
	if err != nil {
		return s.wrapSQLiteErr(err)
	}
	return nil
}

// ClaimDuePostChecks returns `consumed` scheduled actions whose `post_check_delay_sec` has elapsed and `post_check_status == 'pending'`.
func (s *Store) ClaimDuePostChecks(ctx context.Context, now time.Time, limit int) ([]ScheduledAction, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUnix := now.UTC().Unix()
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT `+scheduledActionColumns+`
		 FROM scheduled_actions
		 WHERE status = ?
		   AND post_check_delay_sec > 0
		   AND post_check_status = ?
		   AND (CAST(strftime('%s', updated_at) AS INTEGER) + post_check_delay_sec) <= ?
		 ORDER BY (CAST(strftime('%s', updated_at) AS INTEGER) + post_check_delay_sec) ASC, id ASC
		 LIMIT ?`,
		ScheduledActionStatusConsumed, PostCheckStatusPending, nowUnix, limit)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	defer rows.Close()

	due := make([]ScheduledAction, 0, 4)
	for rows.Next() {
		a, scanErr := scanScheduledActionRow(rows)
		if scanErr != nil {
			return nil, s.wrapSQLiteErr(scanErr)
		}
		if IsPostCheckDue(a, now) {
			due = append(due, a)
		}
	}
	return due, s.wrapSQLiteErr(rows.Err())
}

// IsPostCheckDue reports whether a consumed action's post-check delay has elapsed as of now.
func IsPostCheckDue(a ScheduledAction, now time.Time) bool {
	if a.Status != ScheduledActionStatusConsumed || a.PostCheckDelaySec <= 0 || a.PostCheckStatus != PostCheckStatusPending {
		return false
	}
	consumedAt, err := time.Parse(time.RFC3339Nano, a.UpdatedAt)
	if err != nil {
		consumedAt, err = time.Parse(time.RFC3339, a.UpdatedAt)
		if err != nil {
			return false
		}
	}
	return !now.Before(consumedAt.Add(time.Duration(a.PostCheckDelaySec) * time.Second))
}

// CompleteScheduledActionPostCheck updates post_check_status (`passed` | `failed`) on a scheduled action.
func (s *Store) CompleteScheduledActionPostCheck(ctx context.Context, id, postCheckStatus string) (ScheduledAction, error) {
	cleanID := strings.TrimSpace(id)
	status := strings.TrimSpace(postCheckStatus)
	switch status {
	case PostCheckStatusPassed, PostCheckStatusFailed, PostCheckStatusNone:
	default:
		return ScheduledAction{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid post_check_status %q", postCheckStatus))
	}
	db, err := s.openDB()
	if err != nil {
		return ScheduledAction{}, err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE scheduled_actions SET post_check_status = ?, updated_at = ? WHERE id = ?`,
		status, nowRFC3339(), cleanID); err != nil {
		return ScheduledAction{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetScheduledAction(ctx, cleanID)
}

// ApplyTaskHandoffRules computes the next task state under hop_count and distinct-reviewer invariants.
func ApplyTaskHandoffRules(current Task, req TaskHandoffRequest) (Task, error) {
	toAgent := strings.TrimSpace(req.ToAgent)
	if toAgent == "" {
		return Task{}, errcode.ErrParamMissing.WithMsg("to_agent is required")
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role != handoffRoleImplement && role != handoffRoleReview {
		return Task{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid handoff role %q (expected implement or review)", req.Role))
	}
	maxHops := req.MaxHops
	if maxHops <= 0 {
		maxHops = defaultMaxHandoffHops
	}
	if current.HopCount >= maxHops {
		return Task{}, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s exceeded maximum handoff hops (%d)", current.ID, maxHops)).
			WithHint("escalate to human operator or increase gate.max_handoff_hops in config.yaml")
	}

	actor := strings.TrimSpace(req.ActorAgent)
	if actor == "" {
		actor = strings.TrimSpace(current.AgentName)
	}
	sha := strings.TrimSpace(req.CommitSHA)

	next := current
	next.AgentName = toAgent
	next.HopCount = current.HopCount + 1

	switch role {
	case handoffRoleImplement:
		if actor != "" {
			next.CoderAgent = actor
		}
		if sha == "" || sha != next.ReviewSHA {
			next.ReviewedBy = ""
			next.ReviewSHA = ""
			next.ReviewVerdict = ""
		}
	case handoffRoleReview:
		verdict := ReviewVerdictApprove
		if strings.TrimSpace(req.Verdict) != "" {
			var vErr error
			verdict, vErr = NormalizeReviewVerdict(req.Verdict)
			if vErr != nil {
				return Task{}, vErr
			}
		}
		if actor != "" && actor != next.CoderAgent && sha != "" {
			next.ReviewedBy = actor
			next.ReviewSHA = sha
			next.ReviewVerdict = verdict
		}
	}
	return next, nil
}

// HandoffTask atomically increments hop_count and updates coder_agent / distinct-reviewer metadata in SQLite.
func (s *Store) HandoffTask(ctx context.Context, req TaskHandoffRequest) (Task, error) {
	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		return Task{}, errcode.ErrParamMissing.WithMsg("task_id is required")
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.q().WithTx(tx)
	row, err := qtx.GetTask(ctx, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", taskID))
	}
	if err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	before := taskFromSQLC(row)
	next, ruleErr := ApplyTaskHandoffRules(before, req)
	if ruleErr != nil {
		return Task{}, ruleErr
	}
	nowStr := nowRFC3339()
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET agent_name = ?, hop_count = ?, coder_agent = ?, reviewed_by = ?, review_sha = ?, review_verdict = ?, updated_at = ?
		WHERE id = ?`,
		next.AgentName, next.HopCount, next.CoderAgent, next.ReviewedBy, next.ReviewSHA, next.ReviewVerdict, nowStr, taskID); err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	if rev, ok := BuildTaskReviewFromHandoff(before, next, req, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")); ok {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_reviews (`+taskReviewColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			rev.ID, rev.TaskID, rev.CoderAgent, rev.ReviewedBy, rev.ReviewSHA, rev.Verdict, rev.Summary, rev.CreatedAt); err != nil {
			return Task{}, errcode.ErrInternal.Wrap(err)
		}
	}
	updatedRow, err := qtx.GetTask(ctx, taskID)
	if err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	updatedTask := taskFromSQLC(updatedRow)
	if err := upsertTaskFTSTx(ctx, tx, updatedTask); err != nil {
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	return updatedTask, nil
}

// ListTaskReviews returns immutable three-state review verdict records for taskID, newest first.
func (s *Store) ListTaskReviews(ctx context.Context, taskID string, limit int) ([]TaskReview, error) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return nil, errcode.ErrParamMissing.WithMsg("task_id is required")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT `+taskReviewColumns+` FROM task_reviews WHERE task_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		cleanID, limit)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	defer rows.Close()

	out := make([]TaskReview, 0, 4)
	for rows.Next() {
		r, scanErr := ScanTaskReview(rows)
		if scanErr != nil {
			return nil, s.wrapSQLiteErr(scanErr)
		}
		out = append(out, r)
	}
	return out, s.wrapSQLiteErr(rows.Err())
}

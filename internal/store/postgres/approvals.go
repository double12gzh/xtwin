package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const defaultApprovalKind = store.ApprovalKindTaskDispatch

func approvalFromSQLC(row sqlcgen.Approval) store.Approval {
	return store.Approval{
		ID:                 row.ID,
		Kind:               row.Kind,
		Status:             row.Status,
		TargetAgent:        row.TargetAgent,
		Subject:            row.Subject,
		PayloadJSON:        row.PayloadJson,
		TargetFingerprint:  row.TargetFingerprint,
		Channel:            row.Channel,
		ThreadID:           row.ThreadID,
		ExternalRef:        row.ExternalRef,
		DecidedBy:          row.DecidedBy,
		DecidedAt:          row.DecidedAt,
		RequestID:          row.RequestID,
		PolicyVersion:      row.PolicyVersion,
		MandateBasisJSON:   row.MandateBasisJson,
		PausedAt:           row.PausedAt,
		PauseAccumulatedMS: row.PauseAccumulatedMs,
		ExpiresAt:          row.ExpiresAt,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}

// GetTask retrieves a single task by ID from PostgreSQL.
func (s *Store) GetTask(ctx context.Context, taskID string) (store.Task, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return store.Task{}, errcode.ErrParamMissing.WithMsg("task id is required")
	}
	row, err := s.queries.GetTask(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Task{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", id))
	}
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	return taskFromSQLC(row), nil
}

// UpdateTaskStatus transitions a task's canonical status and optionally updates PR metadata.
func (s *Store) UpdateTaskStatus(ctx context.Context, taskID, status, repo string, prNumber int, prURL, worktree string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	n, err := qtx.UpdateTaskStatus(ctx, sqlcgen.UpdateTaskStatusParams{
		Status:    status,
		Repo:      repo,
		PrNumber:  int32(prNumber),
		PrUrl:     prURL,
		Worktree:  worktree,
		UpdatedAt: nowRFC3339(),
		ID:        taskID,
	})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if n == 0 {
		return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", taskID))
	}
	row, err := qtx.GetTask(ctx, taskID)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := upsertTaskFTSTx(ctx, tx, taskFromSQLC(row)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// UpdateTask updates non-empty status, repo, PR, worktree, source_ref, external_id, and handoff fields on a task and returns the updated record.
func (s *Store) UpdateTask(ctx context.Context, taskID string, patch store.TaskPatch) (store.Task, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return store.Task{}, errcode.ErrParamMissing.WithMsg("task id is required")
	}
	var setHop, hopVal int32
	if patch.HopCount != nil {
		setHop = 1
		hopVal = int32(*patch.HopCount)
	}
	reviewVerdict := ""
	if strings.TrimSpace(patch.ReviewVerdict) != "" {
		var vErr error
		reviewVerdict, vErr = store.NormalizeReviewVerdict(patch.ReviewVerdict)
		if vErr != nil {
			return store.Task{}, vErr
		}
	}

	var (
		setPausedAt, setPauseAccum, setDeadline int32
		pausedAtVal, deadlineAtVal              string
		pauseAccumVal                           int64
	)
	if patch.PausedAt != nil {
		setPausedAt = 1
		pausedAtVal = strings.TrimSpace(*patch.PausedAt)
	}
	if patch.PauseAccumulatedMS != nil {
		setPauseAccum = 1
		pauseAccumVal = *patch.PauseAccumulatedMS
	}
	if patch.DeadlineAt != nil {
		setDeadline = 1
		deadlineAtVal = strings.TrimSpace(*patch.DeadlineAt)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	n, err := qtx.UpdateTaskMetadata(ctx, sqlcgen.UpdateTaskMetadataParams{
		AgentName:             strings.TrimSpace(patch.AgentName),
		Status:                strings.TrimSpace(patch.Status),
		Repo:                  strings.TrimSpace(patch.Repo),
		PrNumber:              int32(patch.PRNumber),
		PrUrl:                 strings.TrimSpace(patch.PRURL),
		Worktree:              strings.TrimSpace(patch.Worktree),
		SourceRef:             strings.TrimSpace(patch.SourceRef),
		ExternalID:            strings.TrimSpace(patch.ExternalID),
		SetHopCount:           setHop,
		HopCount:              hopVal,
		CoderAgent:            strings.TrimSpace(patch.CoderAgent),
		ReviewedBy:            strings.TrimSpace(patch.ReviewedBy),
		ReviewSha:             strings.TrimSpace(patch.ReviewSHA),
		ReviewVerdict:         reviewVerdict,
		PolicyVersion:         strings.TrimSpace(patch.PolicyVersion),
		MandateBasisJson:      strings.TrimSpace(patch.MandateBasisJSON),
		SetPausedAt:           setPausedAt,
		PausedAt:              pausedAtVal,
		SetPauseAccumulatedMs: setPauseAccum,
		PauseAccumulatedMs:    pauseAccumVal,
		SetDeadlineAt:         setDeadline,
		DeadlineAt:            deadlineAtVal,
		UpdatedAt:             nowRFC3339(),
		ID:                    id,
	})
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	if n == 0 {
		return store.Task{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", id))
	}
	row, err := qtx.GetTask(ctx, id)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	updated := taskFromSQLC(row)
	if err := upsertTaskFTSTx(ctx, tx, updated); err != nil {
		return store.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	return updated, nil
}

// ListTasksByStatus returns tasks matching canonical status (e.g. "pr_open").
func (s *Store) ListTasksByStatus(ctx context.Context, status string, limit int) ([]store.Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.queries.ListTasksByStatus(ctx, sqlcgen.ListTasksByStatusParams{
		Status: status,
		Limit:  int32(limit),
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskFromSQLC(row))
	}
	return out, nil
}

// CreateApproval inserts a new pending Approval with a cluster-safe monotonic APR-NNN ID.
func (s *Store) CreateApproval(ctx context.Context, req store.Approval) (store.Approval, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_approvals_id_seq'))`); lockErr != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(lockErr)
	}

	qtx := s.queries.WithTx(tx)
	ids, err := qtx.ListApprovalIDs(ctx)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	maxNum := 0
	for _, id := range ids {
		if m := reApprovalNum.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}

	now := nowRFC3339()
	if req.Kind == "" {
		req.Kind = defaultApprovalKind
	}
	if req.PayloadJSON == "" {
		req.PayloadJSON = "{}"
	}
	if strings.TrimSpace(req.TargetFingerprint) == "" {
		if fp, fpErr := store.ComputeApprovalTargetFingerprintFromJSON(req.Kind, req.TargetAgent, req.PayloadJSON); fpErr == nil {
			req.TargetFingerprint = fp
		}
	}
	if req.RequestID == "" {
		req.RequestID = logger.RequestIDFromContext(ctx)
	}
	req.ID = fmt.Sprintf("APR-%03d", maxNum+1)
	req.Status = store.ApprovalPending
	req.PolicyVersion = strings.TrimSpace(req.PolicyVersion)
	req.MandateBasisJSON = strings.TrimSpace(req.MandateBasisJSON)
	req.PausedAt = strings.TrimSpace(req.PausedAt)
	req.ExpiresAt = strings.TrimSpace(req.ExpiresAt)
	if req.ExpiresAt != "" {
		if parsedExp, expErr := store.ParseTimestampFlexible(req.ExpiresAt); expErr == nil {
			req.ExpiresAt = store.FormatTimestampFlexible(parsedExp)
		}
	}
	if req.PausedAt == "" {
		if gs, gsErr := qtx.GetGateState(ctx); gsErr == nil && gs.Paused != 0 {
			req.PausedAt = strings.TrimSpace(gs.PausedAt)
			if req.PausedAt == "" {
				req.PausedAt = store.FormatTimestampFlexible(time.Now().UTC())
			}
		}
	}
	req.CreatedAt = now
	req.UpdatedAt = now

	if err := qtx.CreateApproval(ctx, sqlcgen.CreateApprovalParams{
		ID:                 req.ID,
		Kind:               req.Kind,
		Status:             req.Status,
		TargetAgent:        req.TargetAgent,
		Subject:            req.Subject,
		PayloadJson:        req.PayloadJSON,
		TargetFingerprint:  req.TargetFingerprint,
		Channel:            req.Channel,
		ThreadID:           req.ThreadID,
		ExternalRef:        req.ExternalRef,
		RequestID:          req.RequestID,
		PolicyVersion:      req.PolicyVersion,
		MandateBasisJson:   req.MandateBasisJSON,
		PausedAt:           req.PausedAt,
		PauseAccumulatedMs: req.PauseAccumulatedMS,
		ExpiresAt:          req.ExpiresAt,
		CreatedAt:          req.CreatedAt,
		UpdatedAt:          req.UpdatedAt,
	}); err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventApprovalCreated, req.ID, req.TargetAgent)
	return req, nil
}

// GetApproval fetches one Approval by ID.
func (s *Store) GetApproval(ctx context.Context, id string) (store.Approval, error) {
	row, err := s.queries.GetApproval(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Approval{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval %q not found", id))
	}
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	return approvalFromSQLC(row), nil
}

// ListApprovals lists approvals optionally filtered by status.
func (s *Store) ListApprovals(ctx context.Context, status string, limit int) ([]store.Approval, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows []sqlcgen.Approval
		err  error
	)
	if strings.TrimSpace(status) != "" {
		rows, err = s.queries.ListApprovalsByStatus(ctx, sqlcgen.ListApprovalsByStatusParams{
			Status: status,
			Limit:  int32(limit),
		})
	} else {
		rows, err = s.queries.ListApprovals(ctx, int32(limit))
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.Approval, 0, len(rows))
	for _, row := range rows {
		out = append(out, approvalFromSQLC(row))
	}
	return out, nil
}

// TransitionApproval atomically transitions a pending approval and emits a real-time notification.
func (s *Store) TransitionApproval(ctx context.Context, id, newStatus, actor string) (store.Approval, bool, error) {
	now := nowRFC3339()
	if actor == "" {
		actor = "operator"
	}
	n, err := s.queries.TransitionApproval(ctx, sqlcgen.TransitionApprovalParams{
		NewStatus:      newStatus,
		DecidedBy:      actor,
		DecidedAt:      now,
		UpdatedAt:      now,
		ID:             id,
		ExpectedStatus: store.ApprovalPending,
	})
	if err != nil {
		return store.Approval{}, false, errcode.ErrInternal.Wrap(err)
	}
	updated, getErr := s.GetApproval(ctx, id)
	if getErr != nil {
		return store.Approval{}, false, getErr
	}
	if n > 0 {
		_ = s.NotifyChange(ctx, store.ChangeEventApprovalTransitioned, id, actor)
	}
	return updated, n > 0, nil
}

// SetApprovalExternalRef binds an external card/message ID to an approval record.
func (s *Store) SetApprovalExternalRef(ctx context.Context, id, externalRef string) error {
	return s.queries.SetApprovalExternalRef(ctx, sqlcgen.SetApprovalExternalRefParams{
		ExternalRef: externalRef,
		UpdatedAt:   nowRFC3339(),
		ID:          id,
	})
}

// MarkApprovalUncertain moves an approval into uncertain status and broadcasts ChangeEventApprovalTransitioned.
func (s *Store) MarkApprovalUncertain(ctx context.Context, id, actor, externalRef string) (store.Approval, error) {
	aprID := strings.TrimSpace(id)
	if aprID == "" {
		return store.Approval{}, errcode.ErrParamMissing.WithMsg("approval id is required")
	}
	now := nowRFC3339()
	trimmedActor := strings.TrimSpace(actor)
	trimmedRef := strings.TrimSpace(externalRef)

	res, err := s.db.ExecContext(
		ctx,
		`UPDATE approvals
		 SET status = $1,
		     decided_by = CASE WHEN $2::text != '' THEN $2::text ELSE decided_by END,
		     decided_at = CASE WHEN BTRIM(decided_at) = '' THEN $3::text ELSE decided_at END,
		     external_ref = CASE WHEN $4::text != '' THEN $4::text ELSE external_ref END,
		     updated_at = $5
		 WHERE id = $6`,
		store.ApprovalUncertain,
		trimmedActor,
		now,
		trimmedRef,
		now,
		aprID,
	)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		return store.Approval{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval %q not found", aprID))
	}
	updated, err := s.GetApproval(ctx, aprID)
	if err != nil {
		return store.Approval{}, err
	}
	notifyActor := trimmedActor
	if notifyActor == "" {
		notifyActor = defaultSystemActor
	}
	_ = s.NotifyChange(ctx, store.ChangeEventApprovalTransitioned, aprID, notifyActor)
	return updated, nil
}

// ReopenApproval reverts an approval back to pending if external delivery fails transiently.
func (s *Store) ReopenApproval(ctx context.Context, id string) error {
	if err := s.queries.ReopenApproval(ctx, sqlcgen.ReopenApprovalParams{
		Status:    store.ApprovalPending,
		UpdatedAt: nowRFC3339(),
		ID:        id,
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventApprovalReopened, id, defaultSystemActor)
	return nil
}

// ShouldSendAlert returns true if alertKey has not fired within cooldown.
func (s *Store) ShouldSendAlert(ctx context.Context, alertKey string, cooldown time.Duration) (bool, error) {
	if cooldown <= 0 {
		cooldown = 12 * time.Hour
	}
	lastSent, err := s.queries.GetAlertCooldownLastSent(ctx, alertKey)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if ts, parseErr := time.Parse(time.RFC3339, lastSent); parseErr == nil {
		return time.Since(ts) >= cooldown, nil
	}
	return true, nil
}

// MarkAlertSent records alertKey as sent right now.
func (s *Store) MarkAlertSent(ctx context.Context, alertKey, summary string) error {
	if err := s.queries.UpsertAlertCooldown(ctx, sqlcgen.UpsertAlertCooldownParams{
		AlertKey:    alertKey,
		LastSentAt:  nowRFC3339(),
		LastSummary: logger.RedactSecrets(summary),
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

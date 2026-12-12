package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Supported ThreadSubscription roles.
const (
	ThreadSubscriptionRoleOwner       = "owner"
	ThreadSubscriptionRoleContextOnly = "context_only"

	threadSubscriptionsMigrationErrMsg = "thread_subscriptions migration failed"
)

// ThreadSubscription binds an external conversation thread to a tracked XTwin task
// with explicit ownership semantics (`owner` vs `context_only`) and permanent human revocation state.
type ThreadSubscription struct {
	Channel        string `json:"channel"`
	ThreadID       string `json:"thread_id"`
	TaskID         string `json:"task_id"`
	Role           string `json:"role"` // owner | context_only
	AgentName      string `json:"agent_name,omitempty"`
	StoppedByHuman bool   `json:"stopped_by_human"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

func migrateThreadSubscriptionsTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationThreadSubscriptions, threadSubscriptionsMigrationErrMsg)
}

// NormalizeThreadSubscriptionForUpsert validates required keys/role and populates default timestamps.
func NormalizeThreadSubscriptionForUpsert(sub ThreadSubscription, now time.Time) (ThreadSubscription, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	sub.Channel = strings.TrimSpace(sub.Channel)
	sub.ThreadID = strings.TrimSpace(sub.ThreadID)
	sub.TaskID = strings.TrimSpace(sub.TaskID)
	sub.AgentName = strings.TrimSpace(sub.AgentName)
	if sub.Channel == "" {
		return ThreadSubscription{}, errcode.ErrParamMissing.WithMsg("thread_subscription channel is required")
	}
	if sub.ThreadID == "" {
		return ThreadSubscription{}, errcode.ErrParamMissing.WithMsg("thread_subscription thread_id is required")
	}
	if sub.TaskID == "" {
		return ThreadSubscription{}, errcode.ErrParamMissing.WithMsg("thread_subscription task_id is required")
	}

	role := strings.ToLower(strings.TrimSpace(sub.Role))
	if role == "" {
		role = ThreadSubscriptionRoleOwner
	}
	switch role {
	case ThreadSubscriptionRoleOwner, ThreadSubscriptionRoleContextOnly:
		sub.Role = role
	default:
		return ThreadSubscription{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid thread_subscription role %q", sub.Role))
	}

	nowStr := now.Format(time.RFC3339Nano)
	if strings.TrimSpace(sub.CreatedAt) == "" {
		sub.CreatedAt = nowStr
	} else {
		sub.CreatedAt = strings.TrimSpace(sub.CreatedAt)
	}
	if strings.TrimSpace(sub.UpdatedAt) == "" {
		sub.UpdatedAt = nowStr
	} else {
		sub.UpdatedAt = strings.TrimSpace(sub.UpdatedAt)
	}
	return sub, nil
}

func threadSubscriptionFromSQLC(row sqlcgen.ThreadSubscription) ThreadSubscription {
	return ThreadSubscription{
		Channel:        row.Channel,
		ThreadID:       row.ThreadID,
		TaskID:         row.TaskID,
		Role:           row.Role,
		AgentName:      row.AgentName,
		StoppedByHuman: row.StoppedByHuman != 0,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
}

// UpsertThreadSubscription idempotently creates or updates a thread subscription in SQLite.
// Once stopped_by_human=true is recorded for (channel, thread_id, task_id), subsequent upserts preserve it.
func (s *Store) UpsertThreadSubscription(ctx context.Context, sub ThreadSubscription) (ThreadSubscription, error) {
	norm, err := NormalizeThreadSubscriptionForUpsert(sub, time.Now().UTC())
	if err != nil {
		return ThreadSubscription{}, err
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return ThreadSubscription{}, s.wrapSQLiteErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.q().WithTx(tx)
	var stoppedInt int64
	if norm.StoppedByHuman {
		stoppedInt = 1
	}
	if err := qtx.UpsertThreadSubscription(ctx, sqlcgen.UpsertThreadSubscriptionParams{
		Channel:        norm.Channel,
		ThreadID:       norm.ThreadID,
		TaskID:         norm.TaskID,
		Role:           norm.Role,
		AgentName:      norm.AgentName,
		StoppedByHuman: stoppedInt,
		CreatedAt:      norm.CreatedAt,
		UpdatedAt:      norm.UpdatedAt,
	}); err != nil {
		return ThreadSubscription{}, s.wrapSQLiteErr(err)
	}
	row, err := qtx.GetThreadSubscription(ctx, sqlcgen.GetThreadSubscriptionParams{
		Channel:  norm.Channel,
		ThreadID: norm.ThreadID,
		TaskID:   norm.TaskID,
	})
	if err != nil {
		return ThreadSubscription{}, s.wrapSQLiteErr(err)
	}
	if err := tx.Commit(); err != nil {
		return ThreadSubscription{}, s.wrapSQLiteErr(err)
	}
	return threadSubscriptionFromSQLC(row), nil
}

// GetThreadSubscription returns the persisted subscription for (channel, threadID, taskID).
func (s *Store) GetThreadSubscription(ctx context.Context, channel, threadID, taskID string) (ThreadSubscription, bool, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" || tid == "" {
		return ThreadSubscription{}, false, nil
	}
	row, err := s.q().GetThreadSubscription(ctx, sqlcgen.GetThreadSubscriptionParams{
		Channel:  ch,
		ThreadID: th,
		TaskID:   tid,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ThreadSubscription{}, false, nil
	}
	if err != nil {
		return ThreadSubscription{}, false, s.wrapSQLiteErr(err)
	}
	return threadSubscriptionFromSQLC(row), true, nil
}

// ListThreadSubscriptions returns all subscriptions bound to (channel, threadID), ordered newest first.
func (s *Store) ListThreadSubscriptions(ctx context.Context, channel, threadID string) ([]ThreadSubscription, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return nil, nil
	}
	rows, err := s.q().ListThreadSubscriptions(ctx, sqlcgen.ListThreadSubscriptionsParams{
		Channel:  ch,
		ThreadID: th,
	})
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	out := make([]ThreadSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, threadSubscriptionFromSQLC(row))
	}
	return out, nil
}

// ListThreadSubscriptionsByTask returns all thread subscriptions referencing taskID.
func (s *Store) ListThreadSubscriptionsByTask(ctx context.Context, taskID string) ([]ThreadSubscription, error) {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return nil, nil
	}
	rows, err := s.q().ListThreadSubscriptionsByTask(ctx, tid)
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	out := make([]ThreadSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, threadSubscriptionFromSQLC(row))
	}
	return out, nil
}

// StopThreadSubscriptions permanently marks matching subscriptions on (channel, threadID) as stopped_by_human=true.
// When taskID is empty, all subscriptions on (channel, threadID) are stopped.
func (s *Store) StopThreadSubscriptions(ctx context.Context, channel, threadID, taskID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if tid != "" {
		n, err := s.q().StopThreadSubscriptionByTask(ctx, sqlcgen.StopThreadSubscriptionByTaskParams{
			UpdatedAt: now,
			Channel:   ch,
			ThreadID:  th,
			TaskID:    tid,
		})
		if err != nil {
			return 0, s.wrapSQLiteErr(err)
		}
		return n, nil
	}
	n, err := s.q().StopThreadSubscriptionsByThread(ctx, sqlcgen.StopThreadSubscriptionsByThreadParams{
		UpdatedAt: now,
		Channel:   ch,
		ThreadID:  th,
	})
	if err != nil {
		return 0, s.wrapSQLiteErr(err)
	}
	return n, nil
}

// DeleteThreadSubscription removes active (non-stopped) subscription(s) for (channel, threadID),
// preserving any permanent stopped_by_human revocations.
func (s *Store) DeleteThreadSubscription(ctx context.Context, channel, threadID, taskID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, nil
	}
	if tid != "" {
		n, err := s.q().DeleteThreadSubscriptionByTask(ctx, sqlcgen.DeleteThreadSubscriptionByTaskParams{
			Channel:  ch,
			ThreadID: th,
			TaskID:   tid,
		})
		if err != nil {
			return 0, s.wrapSQLiteErr(err)
		}
		return n, nil
	}
	n, err := s.q().DeleteThreadSubscriptionsByThread(ctx, sqlcgen.DeleteThreadSubscriptionsByThreadParams{
		Channel:  ch,
		ThreadID: th,
	})
	if err != nil {
		return 0, s.wrapSQLiteErr(err)
	}
	return n, nil
}

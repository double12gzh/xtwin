package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func threadSubscriptionFromSQLC(row sqlcgen.ThreadSubscription) store.ThreadSubscription {
	return store.ThreadSubscription{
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

// UpsertThreadSubscription idempotently creates or updates a thread subscription in PostgreSQL.
// Once stopped_by_human=true is recorded for (channel, thread_id, task_id), subsequent upserts preserve it.
func (s *Store) UpsertThreadSubscription(ctx context.Context, sub store.ThreadSubscription) (store.ThreadSubscription, error) {
	norm, err := store.NormalizeThreadSubscriptionForUpsert(sub, time.Now().UTC())
	if err != nil {
		return store.ThreadSubscription{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.ThreadSubscription{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	var stoppedInt int32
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
		return store.ThreadSubscription{}, errcode.ErrInternal.Wrap(err)
	}
	row, err := qtx.GetThreadSubscription(ctx, sqlcgen.GetThreadSubscriptionParams{
		Channel:  norm.Channel,
		ThreadID: norm.ThreadID,
		TaskID:   norm.TaskID,
	})
	if err != nil {
		return store.ThreadSubscription{}, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return store.ThreadSubscription{}, errcode.ErrInternal.Wrap(err)
	}
	return threadSubscriptionFromSQLC(row), nil
}

// GetThreadSubscription returns the persisted subscription for (channel, threadID, taskID) in PostgreSQL.
func (s *Store) GetThreadSubscription(ctx context.Context, channel, threadID, taskID string) (store.ThreadSubscription, bool, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" || tid == "" {
		return store.ThreadSubscription{}, false, nil
	}
	row, err := s.queries.GetThreadSubscription(ctx, sqlcgen.GetThreadSubscriptionParams{
		Channel:  ch,
		ThreadID: th,
		TaskID:   tid,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return store.ThreadSubscription{}, false, nil
	}
	if err != nil {
		return store.ThreadSubscription{}, false, errcode.ErrInternal.Wrap(err)
	}
	return threadSubscriptionFromSQLC(row), true, nil
}

// ListThreadSubscriptions returns all subscriptions bound to (channel, threadID) in PostgreSQL, ordered newest first.
func (s *Store) ListThreadSubscriptions(ctx context.Context, channel, threadID string) ([]store.ThreadSubscription, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return nil, nil
	}
	rows, err := s.queries.ListThreadSubscriptions(ctx, sqlcgen.ListThreadSubscriptionsParams{
		Channel:  ch,
		ThreadID: th,
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.ThreadSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, threadSubscriptionFromSQLC(row))
	}
	return out, nil
}

// ListThreadSubscriptionsByTask returns all thread subscriptions referencing taskID in PostgreSQL.
func (s *Store) ListThreadSubscriptionsByTask(ctx context.Context, taskID string) ([]store.ThreadSubscription, error) {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return nil, nil
	}
	rows, err := s.queries.ListThreadSubscriptionsByTask(ctx, tid)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.ThreadSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, threadSubscriptionFromSQLC(row))
	}
	return out, nil
}

// StopThreadSubscriptions permanently marks matching subscriptions on (channel, threadID) as stopped_by_human=true in PostgreSQL.
func (s *Store) StopThreadSubscriptions(ctx context.Context, channel, threadID, taskID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if tid != "" {
		n, err := s.queries.StopThreadSubscriptionByTask(ctx, sqlcgen.StopThreadSubscriptionByTaskParams{
			UpdatedAt: now,
			Channel:   ch,
			ThreadID:  th,
			TaskID:    tid,
		})
		if err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		return n, nil
	}
	n, err := s.queries.StopThreadSubscriptionsByThread(ctx, sqlcgen.StopThreadSubscriptionsByThreadParams{
		UpdatedAt: now,
		Channel:   ch,
		ThreadID:  th,
	})
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return n, nil
}

// DeleteThreadSubscription removes active (non-stopped) subscription(s) for (channel, threadID) in PostgreSQL,
// preserving any permanent stopped_by_human revocations.
func (s *Store) DeleteThreadSubscription(ctx context.Context, channel, threadID, taskID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, nil
	}
	if tid != "" {
		n, err := s.queries.DeleteThreadSubscriptionByTask(ctx, sqlcgen.DeleteThreadSubscriptionByTaskParams{
			Channel:  ch,
			ThreadID: th,
			TaskID:   tid,
		})
		if err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		return n, nil
	}
	n, err := s.queries.DeleteThreadSubscriptionsByThread(ctx, sqlcgen.DeleteThreadSubscriptionsByThreadParams{
		Channel:  ch,
		ThreadID: th,
	})
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return n, nil
}

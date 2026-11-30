package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// NotifyChange broadcasts a lightweight JSON event via PostgreSQL pg_notify so other
// horizontally scaled XTwin instances can react in real time without Redis or a message broker.
func (s *Store) NotifyChange(ctx context.Context, event, target, actor string) error {
	if s == nil || s.db == nil {
		return nil
	}
	msg := store.ChangeNotification{
		Channel:   s.notifyChannel,
		Event:     event,
		Target:    target,
		Actor:     actor,
		Timestamp: nowRFC3339(),
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := s.db.ExecContext(ctx, `SELECT pg_notify($1, $2)`, s.notifyChannel, string(raw)); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ListenChanges opens a dedicated pgx connection running LISTEN <notify_channel> and streams
// notifications to handler until ctx is canceled, automatically reconnecting on transient drops.
func (s *Store) ListenChanges(ctx context.Context, handler func(store.ChangeNotification)) error {
	if s == nil || s.dsn == "" {
		return errcode.ErrConfigInvalid.WithMsg("postgres listener requires initialized store")
	}
	if handler == nil {
		return errcode.ErrParamMissing.WithMsg("change notification handler is required")
	}

	backoff := 250 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := s.listenOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logger.Warn(ctx, "postgres listen connection dropped; retrying",
			zap.String("channel", s.notifyChannel),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 5*time.Second {
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
		}
	}
}

func (s *Store) listenOnce(ctx context.Context, handler func(store.ChangeNotification)) error {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	// s.notifyChannel is validated against reSQLIdent at Open().
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{s.notifyChannel}.Sanitize()); err != nil {
		return err
	}

	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var parsed store.ChangeNotification
		if unmarshalErr := json.Unmarshal([]byte(n.Payload), &parsed); unmarshalErr != nil {
			parsed = store.ChangeNotification{
				Channel:   n.Channel,
				Event:     "raw",
				Target:    n.Payload,
				Timestamp: nowRFC3339(),
			}
		}
		if parsed.Channel == "" {
			parsed.Channel = n.Channel
		}
		handler(parsed)
	}
}

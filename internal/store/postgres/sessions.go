package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func agentSessionFromSQLC(row sqlcgen.AgentSession) store.AgentSession {
	return store.AgentSession{
		SessionKey:       row.SessionKey,
		Executor:         row.Executor,
		AgentName:        row.AgentName,
		SessionID:        row.SessionID,
		CWD:              row.Cwd,
		InstructionsHash: row.InstructionsHash,
		TurnCount:        int(row.TurnCount),
		UpdatedAt:        row.UpdatedAt,
	}
}

// GetSession returns the persisted AgentSession for sessionKey, or found=false if none exists.
func (s *Store) GetSession(ctx context.Context, sessionKey string) (store.AgentSession, bool, error) {
	row, err := s.queries.GetAgentSession(ctx, strings.TrimSpace(sessionKey))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.AgentSession{}, false, nil
		}
		return store.AgentSession{}, false, errcode.ErrInternal.Wrap(err)
	}
	return agentSessionFromSQLC(row), true, nil
}

// UpsertSession inserts or updates a stateful executor session record and increments turn_count.
func (s *Store) UpsertSession(ctx context.Context, sess store.AgentSession) error {
	now := nowRFC3339()
	if sess.UpdatedAt != "" {
		now = sess.UpdatedAt
	}
	if err := s.queries.UpsertAgentSession(ctx, sqlcgen.UpsertAgentSessionParams{
		SessionKey:       strings.TrimSpace(sess.SessionKey),
		Executor:         strings.TrimSpace(sess.Executor),
		AgentName:        strings.TrimSpace(sess.AgentName),
		SessionID:        strings.TrimSpace(sess.SessionID),
		Cwd:              strings.TrimSpace(sess.CWD),
		InstructionsHash: strings.TrimSpace(sess.InstructionsHash),
		UpdatedAt:        now,
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSession removes one persisted session mapping.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	if err := s.queries.DeleteAgentSession(ctx, strings.TrimSpace(sessionKey)); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSessionsByThread removes all persisted sessions matching channel and threadID.
func (s *Store) DeleteSessionsByThread(ctx context.Context, channel, threadID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return 0, nil
	}
	prefix := ch + ":" + th + ":"
	n1, err := s.queries.DeleteAgentSessionsByPrefix(ctx, prefix)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n2, err := s.queries.DeleteAgentSessionsByPrefix(ctx, "pi:"+prefix)
	if err != nil {
		return n1, errcode.ErrInternal.Wrap(err)
	}
	return n1 + n2, nil
}

// ListSessions lists recent persisted sessions ordered by updated_at descending.
func (s *Store) ListSessions(ctx context.Context, limit int) ([]store.AgentSession, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.queries.ListAgentSessions(ctx, int32(limit))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.AgentSession, 0, len(rows))
	for _, row := range rows {
		out = append(out, agentSessionFromSQLC(row))
	}
	return out, nil
}

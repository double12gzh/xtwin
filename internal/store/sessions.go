package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

// AgentSession persists the mapping between an IM/CLI conversation thread and a stateful executor session.
type AgentSession struct {
	SessionKey       string `json:"session_key"`
	Executor         string `json:"executor"`
	AgentName        string `json:"agent_name"`
	SessionID        string `json:"session_id"`
	CWD              string `json:"cwd"`
	InstructionsHash string `json:"instructions_hash,omitempty"`
	TurnCount        int    `json:"turn_count"`
	UpdatedAt        string `json:"updated_at"`
}

const sessionsMigrationErrMsg = "agent_sessions migration failed"

func (s *Store) migrateSessions(ctx context.Context) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(sessionsMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateSessionsTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(sessionsMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateSessionsTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationSessions, sessionsMigrationErrMsg); err != nil {
		return err
	}
	if err := execEmbeddedMigrationTx(ctx, tx, migrationSessionsInstructionsHash, sessionsMigrationErrMsg); err != nil {
		return err
	}
	return ensureColumnTx(ctx, tx, "agent_sessions", "instructions_hash", "TEXT NOT NULL DEFAULT ''")
}

func agentSessionFromSQLC(row sqlcgen.AgentSession) AgentSession {
	return AgentSession{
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
func (s *Store) GetSession(ctx context.Context, sessionKey string) (AgentSession, bool, error) {
	row, err := s.q().GetAgentSession(ctx, strings.TrimSpace(sessionKey))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentSession{}, false, nil
		}
		return AgentSession{}, false, errcode.ErrInternal.Wrap(err)
	}
	return agentSessionFromSQLC(row), true, nil
}

// UpsertSession inserts or updates a stateful executor session record and increments turn_count.
func (s *Store) UpsertSession(ctx context.Context, sess AgentSession) error {
	now := nowRFC3339()
	if sess.UpdatedAt != "" {
		now = sess.UpdatedAt
	}
	err := s.q().UpsertAgentSession(ctx, sqlcgen.UpsertAgentSessionParams{
		SessionKey:       strings.TrimSpace(sess.SessionKey),
		Executor:         strings.TrimSpace(sess.Executor),
		AgentName:        strings.TrimSpace(sess.AgentName),
		SessionID:        strings.TrimSpace(sess.SessionID),
		Cwd:              strings.TrimSpace(sess.CWD),
		InstructionsHash: strings.TrimSpace(sess.InstructionsHash),
		UpdatedAt:        now,
	})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSession removes one persisted session mapping.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	if err := s.q().DeleteAgentSession(ctx, strings.TrimSpace(sessionKey)); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSessionsByThread removes all persisted sessions matching channel and threadID, returning rows deleted.
func (s *Store) DeleteSessionsByThread(ctx context.Context, channel, threadID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return 0, nil
	}
	prefix := ch + ":" + th + ":"
	n1, err := s.q().DeleteAgentSessionsByPrefix(ctx, prefix)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n2, err := s.q().DeleteAgentSessionsByPrefix(ctx, "pi:"+prefix)
	if err != nil {
		return n1, errcode.ErrInternal.Wrap(err)
	}
	return n1 + n2, nil
}

// ListSessions lists recent persisted sessions ordered by updated_at descending.
func (s *Store) ListSessions(ctx context.Context, limit int) ([]AgentSession, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.q().ListAgentSessions(ctx, int64(limit))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]AgentSession, 0, len(rows))
	for _, row := range rows {
		out = append(out, agentSessionFromSQLC(row))
	}
	return out, nil
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// AgentSession persists the mapping between an IM/CLI conversation thread and a stateful executor session.
type AgentSession struct {
	SessionKey string `json:"session_key"`
	Executor   string `json:"executor"`
	AgentName  string `json:"agent_name"`
	SessionID  string `json:"session_id"`
	CWD        string `json:"cwd"`
	TurnCount  int    `json:"turn_count"`
	UpdatedAt  string `json:"updated_at"`
}

const sessionsMigrationErrMsg = "agent_sessions migration failed"

func (s *Store) migrateSessions(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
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
	const ddl = `
CREATE TABLE IF NOT EXISTS agent_sessions (
	session_key TEXT PRIMARY KEY,
	executor TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	session_id TEXT NOT NULL,
	cwd TEXT NOT NULL DEFAULT '',
	turn_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_updated ON agent_sessions(updated_at DESC);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return errcode.ErrInternal.WithMsg(sessionsMigrationErrMsg).Wrap(err)
	}
	return nil
}

// GetSession returns the persisted AgentSession for sessionKey, or found=false if none exists.
func (s *Store) GetSession(ctx context.Context, sessionKey string) (AgentSession, bool, error) {
	var sess AgentSession
	err := s.db.QueryRowContext(
		ctx,
		`SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at
		 FROM agent_sessions WHERE session_key = ?`,
		strings.TrimSpace(sessionKey),
	).Scan(
		&sess.SessionKey,
		&sess.Executor,
		&sess.AgentName,
		&sess.SessionID,
		&sess.CWD,
		&sess.TurnCount,
		&sess.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentSession{}, false, nil
		}
		return AgentSession{}, false, errcode.ErrInternal.Wrap(err)
	}
	return sess, true, nil
}

// UpsertSession inserts or updates a stateful executor session record and increments turn_count.
func (s *Store) UpsertSession(ctx context.Context, sess AgentSession) error {
	now := nowRFC3339()
	if sess.UpdatedAt != "" {
		now = sess.UpdatedAt
	}
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO agent_sessions (session_key, executor, agent_name, session_id, cwd, turn_count, updated_at)
		 VALUES (?, ?, ?, ?, ?, 1, ?)
		 ON CONFLICT(session_key) DO UPDATE SET
			executor = excluded.executor,
			agent_name = excluded.agent_name,
			session_id = excluded.session_id,
			cwd = excluded.cwd,
			turn_count = agent_sessions.turn_count + 1,
			updated_at = excluded.updated_at`,
		strings.TrimSpace(sess.SessionKey),
		strings.TrimSpace(sess.Executor),
		strings.TrimSpace(sess.AgentName),
		strings.TrimSpace(sess.SessionID),
		strings.TrimSpace(sess.CWD),
		now,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSession removes one persisted session mapping.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agent_sessions WHERE session_key = ?`, strings.TrimSpace(sessionKey))
	if err != nil {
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
	res, err := s.db.ExecContext(ctx, `DELETE FROM agent_sessions WHERE session_key LIKE ?`, prefix+"%")
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListSessions lists recent persisted sessions ordered by updated_at descending.
func (s *Store) ListSessions(ctx context.Context, limit int) ([]AgentSession, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at
		 FROM agent_sessions ORDER BY updated_at DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]AgentSession, 0)
	for rows.Next() {
		var sess AgentSession
		if scanErr := rows.Scan(
			&sess.SessionKey,
			&sess.Executor,
			&sess.AgentName,
			&sess.SessionID,
			&sess.CWD,
			&sess.TurnCount,
			&sess.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

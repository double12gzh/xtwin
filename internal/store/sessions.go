package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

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

// SessionMessage persists one conversation turn or tool exchange message for a stateful session.
type SessionMessage struct {
	ID            int64  `json:"id,omitempty"`
	SessionKey    string `json:"session_key,omitempty"`
	Role          string `json:"role"`
	Content       string `json:"content,omitempty"`
	Name          string `json:"name,omitempty"`
	ToolCallID    string `json:"tool_call_id,omitempty"`
	ToolCallsJSON string `json:"tool_calls_json,omitempty"`
	CharCount     int    `json:"char_count,omitempty"`
	TokenEstimate int    `json:"token_estimate,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
}

// SessionMemory holds the rolling compaction summary and recent persisted messages for a session key.
type SessionMemory struct {
	SessionKey     string           `json:"session_key"`
	Summary        string           `json:"summary,omitempty"`
	CompactedTurns int              `json:"compacted_turns,omitempty"`
	SummaryUpdated string           `json:"summary_updated_at,omitempty"`
	Messages       []SessionMessage `json:"messages,omitempty"`
}

const (
	sessionsMigrationErrMsg    = "agent_sessions migration failed"
	defaultSessionMessageLimit = 200
)

// EstimateTextTokens returns a fast deterministic token estimate for mixed ASCII/CJK text.
func EstimateTextTokens(text string) int {
	n := len(strings.TrimSpace(text))
	if n == 0 {
		return 0
	}
	est := (n + 3) / 4
	if est < 1 {
		return 1
	}
	return est
}

// MeasureSessionMessage populates CharCount and TokenEstimate when unset on a SessionMessage.
func MeasureSessionMessage(msg SessionMessage) (charCount, tokenEst int) {
	charCount = msg.CharCount
	if charCount <= 0 {
		charCount = utf8.RuneCountInString(msg.Content) + utf8.RuneCountInString(msg.ToolCallsJSON)
	}
	tokenEst = msg.TokenEstimate
	if tokenEst <= 0 {
		tokenEst = EstimateTextTokens(msg.Content) + EstimateTextTokens(msg.ToolCallsJSON) + 4
	}
	return charCount, tokenEst
}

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
	if err := ensureColumnTx(ctx, tx, "agent_sessions", "instructions_hash", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	return execEmbeddedMigrationTx(ctx, tx, migrationSessionMemory, sessionsMigrationErrMsg)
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

func sessionMessageFromSQLC(row sqlcgen.AgentSessionMessage) SessionMessage {
	return SessionMessage{
		ID:            row.ID,
		SessionKey:    row.SessionKey,
		Role:          row.Role,
		Content:       row.Content,
		Name:          row.Name,
		ToolCallID:    row.ToolCallID,
		ToolCallsJSON: row.ToolCallsJson,
		CharCount:     int(row.CharCount),
		TokenEstimate: int(row.TokenEstimate),
		CreatedAt:     row.CreatedAt,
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

// DeleteSession removes one persisted session mapping along with its message history and rolling summary.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return nil
	}
	return s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.DeleteSessionMessagesByKey(ctx, key); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		if err := q.DeleteSessionSummary(ctx, key); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		if err := q.DeleteAgentSession(ctx, key); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		return nil
	})
}

// DeleteSessionsByThread removes all persisted sessions, message histories, and summaries
// matching channel and threadID, returning agent_sessions rows deleted.
func (s *Store) DeleteSessionsByThread(ctx context.Context, channel, threadID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return 0, nil
	}
	prefix := ch + ":" + th + ":"
	prefixes := []string{prefix, "pi:" + prefix, "openai:" + prefix}
	var total int64
	if err := s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		for _, p := range prefixes {
			if err := q.DeleteSessionMessagesByPrefix(ctx, p); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			if err := q.DeleteSessionSummariesByPrefix(ctx, p); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			n, err := q.DeleteAgentSessionsByPrefix(ctx, p)
			if err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			total += n
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return total, nil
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

// GetSessionMemory loads the rolling compaction summary and most recent bounded messages for sessionKey.
func (s *Store) GetSessionMemory(ctx context.Context, sessionKey string, limit int) (SessionMemory, error) {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return SessionMemory{}, nil
	}
	if limit <= 0 {
		limit = defaultSessionMessageLimit
	}
	mem := SessionMemory{SessionKey: key}
	sumRow, err := s.q().GetSessionSummary(ctx, key)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return SessionMemory{}, errcode.ErrInternal.Wrap(err)
		}
	} else {
		mem.Summary = sumRow.Summary
		mem.CompactedTurns = int(sumRow.CompactedTurns)
		mem.SummaryUpdated = sumRow.UpdatedAt
	}
	msgRows, err := s.q().ListRecentSessionMessages(ctx, sqlcgen.ListRecentSessionMessagesParams{
		SessionKey: key,
		Limit:      int64(limit),
	})
	if err != nil {
		return SessionMemory{}, errcode.ErrInternal.Wrap(err)
	}
	mem.Messages = make([]SessionMessage, 0, len(msgRows))
	for _, row := range msgRows {
		mem.Messages = append(mem.Messages, sessionMessageFromSQLC(row))
	}
	return mem, nil
}

// AppendSessionMessages appends messages for sessionKey in chronological order and trims oldest
// rows when maxMessages > 0.
func (s *Store) AppendSessionMessages(ctx context.Context, sessionKey string, msgs []SessionMessage, maxMessages int) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" || len(msgs) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		now := nowRFC3339()
		for _, m := range msgs {
			role := strings.TrimSpace(m.Role)
			if role == "" {
				continue
			}
			charCount, tokenEst := MeasureSessionMessage(m)
			createdAt := strings.TrimSpace(m.CreatedAt)
			if createdAt == "" {
				createdAt = now
			}
			if err := q.InsertSessionMessage(ctx, sqlcgen.InsertSessionMessageParams{
				SessionKey:    key,
				Role:          role,
				Content:       m.Content,
				Name:          strings.TrimSpace(m.Name),
				ToolCallID:    strings.TrimSpace(m.ToolCallID),
				ToolCallsJson: m.ToolCallsJSON,
				CharCount:     int64(charCount),
				TokenEstimate: int64(tokenEst),
				CreatedAt:     createdAt,
			}); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
		}
		if maxMessages > 0 {
			kept, err := q.ListRecentSessionMessages(ctx, sqlcgen.ListRecentSessionMessagesParams{
				SessionKey: key,
				Limit:      int64(maxMessages),
			})
			if err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			if len(kept) >= maxMessages {
				if err := q.DeleteSessionMessagesBeforeID(ctx, sqlcgen.DeleteSessionMessagesBeforeIDParams{
					SessionKey: key,
					ID:         kept[0].ID,
				}); err != nil {
					return errcode.ErrInternal.Wrap(err)
				}
			}
		}
		return nil
	})
}

// CompactSessionMemory atomically updates the rolling compaction summary for sessionKey and removes
// compacted messages strictly older than keepFromID (or all messages if keepFromID <= 0).
func (s *Store) CompactSessionMemory(ctx context.Context, sessionKey, summary string, keepFromID int64, compactedTurns int) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return nil
	}
	return s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.UpsertSessionSummary(ctx, sqlcgen.UpsertSessionSummaryParams{
			SessionKey:     key,
			Summary:        strings.TrimSpace(summary),
			CompactedTurns: int64(compactedTurns),
			UpdatedAt:      nowRFC3339(),
		}); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		if keepFromID > 0 {
			if err := q.DeleteSessionMessagesBeforeID(ctx, sqlcgen.DeleteSessionMessagesBeforeIDParams{
				SessionKey: key,
				ID:         keepFromID,
			}); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
		} else {
			if err := q.DeleteSessionMessagesByKey(ctx, key); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
		}
		return nil
	})
}

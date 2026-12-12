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

const defaultSessionMessageLimit = 200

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

func sessionMessageFromSQLC(row sqlcgen.AgentSessionMessage) store.SessionMessage {
	return store.SessionMessage{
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

// DeleteSession removes one persisted session mapping along with its message history and rolling summary.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	if err := qtx.DeleteSessionMessagesByKey(ctx, key); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := qtx.DeleteSessionSummary(ctx, key); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := qtx.DeleteAgentSession(ctx, key); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// DeleteSessionsByThread removes all persisted sessions, message histories, and summaries
// matching channel and threadID.
func (s *Store) DeleteSessionsByThread(ctx context.Context, channel, threadID string) (int64, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return 0, nil
	}
	prefix := ch + ":" + th + ":"
	prefixes := []string{prefix, "pi:" + prefix, "openai:" + prefix}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	var total int64
	for _, p := range prefixes {
		if err := qtx.DeleteSessionMessagesByPrefix(ctx, p); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		if err := qtx.DeleteSessionSummariesByPrefix(ctx, p); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		n, err := qtx.DeleteAgentSessionsByPrefix(ctx, p)
		if err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		total += n
	}
	if err := tx.Commit(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return total, nil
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

// GetSessionMemory loads the rolling compaction summary and most recent bounded messages for sessionKey.
func (s *Store) GetSessionMemory(ctx context.Context, sessionKey string, limit int) (store.SessionMemory, error) {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return store.SessionMemory{}, nil
	}
	if limit <= 0 {
		limit = defaultSessionMessageLimit
	}
	mem := store.SessionMemory{SessionKey: key}
	sumRow, err := s.queries.GetSessionSummary(ctx, key)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return store.SessionMemory{}, errcode.ErrInternal.Wrap(err)
		}
	} else {
		mem.Summary = sumRow.Summary
		mem.CompactedTurns = int(sumRow.CompactedTurns)
		mem.SummaryUpdated = sumRow.UpdatedAt
	}
	msgRows, err := s.queries.ListRecentSessionMessages(ctx, sqlcgen.ListRecentSessionMessagesParams{
		SessionKey: key,
		Limit:      int32(limit),
	})
	if err != nil {
		return store.SessionMemory{}, errcode.ErrInternal.Wrap(err)
	}
	mem.Messages = make([]store.SessionMessage, 0, len(msgRows))
	for _, row := range msgRows {
		mem.Messages = append(mem.Messages, sessionMessageFromSQLC(row))
	}
	return mem, nil
}

// AppendSessionMessages appends messages for sessionKey in chronological order and trims oldest
// rows when maxMessages > 0.
func (s *Store) AppendSessionMessages(ctx context.Context, sessionKey string, msgs []store.SessionMessage, maxMessages int) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" || len(msgs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	now := nowRFC3339()
	for _, m := range msgs {
		role := strings.TrimSpace(m.Role)
		if role == "" {
			continue
		}
		charCount, tokenEst := store.MeasureSessionMessage(m)
		createdAt := strings.TrimSpace(m.CreatedAt)
		if createdAt == "" {
			createdAt = now
		}
		if err := qtx.InsertSessionMessage(ctx, sqlcgen.InsertSessionMessageParams{
			SessionKey:    key,
			Role:          role,
			Content:       m.Content,
			Name:          strings.TrimSpace(m.Name),
			ToolCallID:    strings.TrimSpace(m.ToolCallID),
			ToolCallsJson: m.ToolCallsJSON,
			CharCount:     int32(charCount),
			TokenEstimate: int32(tokenEst),
			CreatedAt:     createdAt,
		}); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
	}
	if maxMessages > 0 {
		kept, err := qtx.ListRecentSessionMessages(ctx, sqlcgen.ListRecentSessionMessagesParams{
			SessionKey: key,
			Limit:      int32(maxMessages),
		})
		if err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		if len(kept) >= maxMessages {
			if err := qtx.DeleteSessionMessagesBeforeID(ctx, sqlcgen.DeleteSessionMessagesBeforeIDParams{
				SessionKey: key,
				ID:         kept[0].ID,
			}); err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// CompactSessionMemory atomically updates the rolling compaction summary for sessionKey and removes
// compacted messages strictly older than keepFromID (or all messages if keepFromID <= 0).
func (s *Store) CompactSessionMemory(ctx context.Context, sessionKey, summary string, keepFromID int64, compactedTurns int) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	if err := qtx.UpsertSessionSummary(ctx, sqlcgen.UpsertSessionSummaryParams{
		SessionKey:     key,
		Summary:        strings.TrimSpace(summary),
		CompactedTurns: int32(compactedTurns),
		UpdatedAt:      nowRFC3339(),
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if keepFromID > 0 {
		if err := qtx.DeleteSessionMessagesBeforeID(ctx, sqlcgen.DeleteSessionMessagesBeforeIDParams{
			SessionKey: key,
			ID:         keepFromID,
		}); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
	} else {
		if err := qtx.DeleteSessionMessagesByKey(ctx, key); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const pgAwaitingClueColumns = `id, channel, thread_id, actor_id, agent_name, original_intent, original_text, question_summary, missing_clues_json, metadata_json, status, expires_at, created_at, updated_at`

func scanPGAwaitingClue(scanner interface{ Scan(dest ...any) error }) (store.AwaitingClue, error) {
	var c store.AwaitingClue
	err := scanner.Scan(
		&c.ID,
		&c.Channel,
		&c.ThreadID,
		&c.ActorID,
		&c.AgentName,
		&c.OriginalIntent,
		&c.OriginalText,
		&c.QuestionSummary,
		&c.MissingCluesJSON,
		&c.MetadataJSON,
		&c.Status,
		&c.ExpiresAt,
		&c.CreatedAt,
		&c.UpdatedAt,
	)
	return c, err
}

// UpsertAwaitingClue expires any older pending clue for the same (channel, thread_id, actor_id)
// and persists a fresh short-window pending awaiting_clue record in PostgreSQL.
func (s *Store) UpsertAwaitingClue(ctx context.Context, clue store.AwaitingClue) (store.AwaitingClue, error) {
	now := time.Now().UTC()
	norm, err := store.NormalizeAwaitingClueForInsert(clue, now)
	if err != nil {
		return store.AwaitingClue{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.AwaitingClue{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE awaiting_clues SET status = $1, updated_at = $2 WHERE channel = $3 AND thread_id = $4 AND actor_id = $5 AND status = $6`,
		store.AwaitingClueStatusExpired, norm.UpdatedAt, norm.Channel, norm.ThreadID, norm.ActorID, store.AwaitingClueStatusPending,
	); err != nil {
		return store.AwaitingClue{}, errcode.ErrInternal.Wrap(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO awaiting_clues (`+pgAwaitingClueColumns+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		norm.ID, norm.Channel, norm.ThreadID, norm.ActorID, norm.AgentName,
		norm.OriginalIntent, norm.OriginalText, norm.QuestionSummary,
		norm.MissingCluesJSON, norm.MetadataJSON, norm.Status,
		norm.ExpiresAt, norm.CreatedAt, norm.UpdatedAt,
	); err != nil {
		return store.AwaitingClue{}, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return store.AwaitingClue{}, errcode.ErrInternal.Wrap(err)
	}
	return norm, nil
}

// GetPendingAwaitingClue returns the newest unexpired pending awaiting_clue for (channel, threadID, actorID) in PostgreSQL.
func (s *Store) GetPendingAwaitingClue(ctx context.Context, channel, threadID, actorID string, now time.Time) (store.AwaitingClue, bool, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	act := strings.TrimSpace(actorID)
	if ch == "" || th == "" || act == "" {
		return store.AwaitingClue{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	row := s.db.QueryRowContext(ctx,
		`SELECT `+pgAwaitingClueColumns+` FROM awaiting_clues WHERE channel = $1 AND thread_id = $2 AND actor_id = $3 AND status = $4 AND expires_at > $5 ORDER BY created_at DESC, id DESC LIMIT 1`,
		ch, th, act, store.AwaitingClueStatusPending, nowStr,
	)
	c, err := scanPGAwaitingClue(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AwaitingClue{}, false, nil
	}
	if err != nil {
		return store.AwaitingClue{}, false, errcode.ErrInternal.Wrap(err)
	}
	return c, true, nil
}

// ClaimAwaitingClue atomically transitions an unexpired pending awaiting_clue record to `consumed` in PostgreSQL.
func (s *Store) ClaimAwaitingClue(ctx context.Context, id string, now time.Time) (store.AwaitingClue, bool, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return store.AwaitingClue{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	row := s.db.QueryRowContext(ctx,
		`UPDATE awaiting_clues SET status = $1, updated_at = $2 WHERE id = $3 AND status = $4 AND expires_at > $5 RETURNING `+pgAwaitingClueColumns,
		store.AwaitingClueStatusConsumed, nowStr, cleanID, store.AwaitingClueStatusPending, nowStr,
	)
	claimed, err := scanPGAwaitingClue(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AwaitingClue{}, false, nil
	}
	if err != nil {
		return store.AwaitingClue{}, false, errcode.ErrInternal.Wrap(err)
	}
	return claimed, true, nil
}

// PruneExpiredAwaitingClues marks expired pending awaiting_clue records as `expired` in PostgreSQL.
func (s *Store) PruneExpiredAwaitingClues(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	res, err := s.db.ExecContext(ctx,
		`UPDATE awaiting_clues SET status = $1, updated_at = $2 WHERE status = $3 AND expires_at <= $4`,
		store.AwaitingClueStatusExpired, nowStr, store.AwaitingClueStatusPending, nowStr,
	)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

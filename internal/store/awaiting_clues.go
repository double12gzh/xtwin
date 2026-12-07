package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Canonical awaiting_clues lifecycle status constants.
const (
	AwaitingClueStatusPending  = "pending"
	AwaitingClueStatusConsumed = "consumed"
	AwaitingClueStatusExpired  = "expired"

	// DefaultAwaitingClueTTL is the 10-minute short window during which a follow-up clue
	// (screenshot or log text) from the same actor in the same thread wakes triage automatically.
	DefaultAwaitingClueTTL = 10 * time.Minute

	awaitingCluesMigrationErrMsg = "awaiting_clues migration failed"
	awaitingClueColumns          = `id, channel, thread_id, actor_id, agent_name, original_intent, original_text, question_summary, missing_clues_json, metadata_json, status, expires_at, created_at, updated_at`
)

// AwaitingClue represents a short-window pending request waiting for missing troubleshooting clues.
type AwaitingClue struct {
	ID               string `json:"id"`
	Channel          string `json:"channel"`
	ThreadID         string `json:"thread_id"`
	ActorID          string `json:"actor_id"`
	AgentName        string `json:"agent_name,omitempty"`
	OriginalIntent   string `json:"original_intent,omitempty"`
	OriginalText     string `json:"original_text,omitempty"`
	QuestionSummary  string `json:"question_summary,omitempty"`
	MissingCluesJSON string `json:"missing_clues_json,omitempty"`
	MetadataJSON     string `json:"metadata_json,omitempty"`
	Status           string `json:"status"`
	ExpiresAt        string `json:"expires_at"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

func migrateAwaitingCluesTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationAwaitingClues, awaitingCluesMigrationErrMsg)
}

// NewAwaitingClueID generates a unique `AC-<hex>` identifier.
func NewAwaitingClueID() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("AC-%d", time.Now().UTC().UnixNano())
	}
	return "AC-" + hex.EncodeToString(buf)
}

// NormalizeAwaitingClueForInsert validates required fields and applies default status and TTL timestamps.
func NormalizeAwaitingClueForInsert(clue AwaitingClue, now time.Time) (AwaitingClue, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	clue.Channel = strings.TrimSpace(clue.Channel)
	clue.ThreadID = strings.TrimSpace(clue.ThreadID)
	clue.ActorID = strings.TrimSpace(clue.ActorID)
	if clue.Channel == "" {
		return AwaitingClue{}, errcode.ErrParamMissing.WithMsg("awaiting_clue channel is required")
	}
	if clue.ThreadID == "" {
		return AwaitingClue{}, errcode.ErrParamMissing.WithMsg("awaiting_clue thread_id is required")
	}
	if clue.ActorID == "" {
		return AwaitingClue{}, errcode.ErrParamMissing.WithMsg("awaiting_clue actor_id is required")
	}
	if strings.TrimSpace(clue.ID) == "" {
		clue.ID = NewAwaitingClueID()
	} else {
		clue.ID = strings.TrimSpace(clue.ID)
	}
	clue.AgentName = strings.TrimSpace(clue.AgentName)
	clue.OriginalIntent = strings.TrimSpace(clue.OriginalIntent)
	clue.OriginalText = strings.TrimSpace(clue.OriginalText)
	clue.QuestionSummary = strings.TrimSpace(clue.QuestionSummary)
	if clue.QuestionSummary == "" {
		clue.QuestionSummary = clue.OriginalText
	}
	if strings.TrimSpace(clue.MissingCluesJSON) == "" {
		clue.MissingCluesJSON = defaultEmptyJSONArray
	}
	if strings.TrimSpace(clue.MetadataJSON) == "" {
		clue.MetadataJSON = "{}"
	}
	clue.Status = AwaitingClueStatusPending

	if strings.TrimSpace(clue.ExpiresAt) == "" {
		clue.ExpiresAt = now.Add(DefaultAwaitingClueTTL).Format(time.RFC3339)
	} else {
		parsedExp, err := parseRFC3339Flexible(clue.ExpiresAt)
		if err != nil {
			return AwaitingClue{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("awaiting_clue expires_at %q must be RFC3339", clue.ExpiresAt))
		}
		clue.ExpiresAt = parsedExp.UTC().Format(time.RFC3339)
	}
	nowStr := now.Format(time.RFC3339)
	if strings.TrimSpace(clue.CreatedAt) == "" {
		clue.CreatedAt = nowStr
	}
	clue.UpdatedAt = nowStr
	return clue, nil
}

func parseRFC3339Flexible(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, s)
}

func scanAwaitingClueRow(scanner interface{ Scan(dest ...any) error }) (AwaitingClue, error) {
	var c AwaitingClue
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
// and persists a fresh short-window pending awaiting_clue record in SQLite.
func (s *Store) UpsertAwaitingClue(ctx context.Context, clue AwaitingClue) (AwaitingClue, error) {
	now := time.Now().UTC()
	norm, err := NormalizeAwaitingClueForInsert(clue, now)
	if err != nil {
		return AwaitingClue{}, err
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return AwaitingClue{}, s.wrapSQLiteErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE awaiting_clues SET status = ?, updated_at = ? WHERE channel = ? AND thread_id = ? AND actor_id = ? AND status = ?`,
		AwaitingClueStatusExpired, norm.UpdatedAt, norm.Channel, norm.ThreadID, norm.ActorID, AwaitingClueStatusPending,
	); err != nil {
		return AwaitingClue{}, s.wrapSQLiteErr(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO awaiting_clues (`+awaitingClueColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		norm.ID, norm.Channel, norm.ThreadID, norm.ActorID, norm.AgentName,
		norm.OriginalIntent, norm.OriginalText, norm.QuestionSummary,
		norm.MissingCluesJSON, norm.MetadataJSON, norm.Status,
		norm.ExpiresAt, norm.CreatedAt, norm.UpdatedAt,
	); err != nil {
		return AwaitingClue{}, s.wrapSQLiteErr(err)
	}
	if err := tx.Commit(); err != nil {
		return AwaitingClue{}, s.wrapSQLiteErr(err)
	}
	return norm, nil
}

// GetPendingAwaitingClue returns the newest unexpired pending awaiting_clue for (channel, threadID, actorID).
func (s *Store) GetPendingAwaitingClue(ctx context.Context, channel, threadID, actorID string, now time.Time) (AwaitingClue, bool, error) {
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	act := strings.TrimSpace(actorID)
	if ch == "" || th == "" || act == "" {
		return AwaitingClue{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	db, err := s.openDB()
	if err != nil {
		return AwaitingClue{}, false, err
	}
	row := db.QueryRowContext(ctx,
		`SELECT `+awaitingClueColumns+` FROM awaiting_clues WHERE channel = ? AND thread_id = ? AND actor_id = ? AND status = ? AND expires_at > ? ORDER BY created_at DESC, id DESC LIMIT 1`,
		ch, th, act, AwaitingClueStatusPending, nowStr,
	)
	c, err := scanAwaitingClueRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AwaitingClue{}, false, nil
	}
	if err != nil {
		return AwaitingClue{}, false, s.wrapSQLiteErr(err)
	}
	return c, true, nil
}

// ClaimAwaitingClue atomically transitions an unexpired pending awaiting_clue record to `consumed`.
func (s *Store) ClaimAwaitingClue(ctx context.Context, id string, now time.Time) (AwaitingClue, bool, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return AwaitingClue{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return AwaitingClue{}, false, s.wrapSQLiteErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE awaiting_clues SET status = ?, updated_at = ? WHERE id = ? AND status = ? AND expires_at > ?`,
		AwaitingClueStatusConsumed, nowStr, cleanID, AwaitingClueStatusPending, nowStr,
	)
	if err != nil {
		return AwaitingClue{}, false, s.wrapSQLiteErr(err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return AwaitingClue{}, false, nil
	}
	row := tx.QueryRowContext(ctx, `SELECT `+awaitingClueColumns+` FROM awaiting_clues WHERE id = ?`, cleanID)
	claimed, scanErr := scanAwaitingClueRow(row)
	if scanErr != nil {
		return AwaitingClue{}, false, s.wrapSQLiteErr(scanErr)
	}
	if err := tx.Commit(); err != nil {
		return AwaitingClue{}, false, s.wrapSQLiteErr(err)
	}
	return claimed, true, nil
}

// PruneExpiredAwaitingClues marks expired pending awaiting_clue records as `expired`.
func (s *Store) PruneExpiredAwaitingClues(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := now.UTC().Format(time.RFC3339)

	db, err := s.openDB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx,
		`UPDATE awaiting_clues SET status = ?, updated_at = ? WHERE status = ? AND expires_at <= ?`,
		AwaitingClueStatusExpired, nowStr, AwaitingClueStatusPending, nowStr,
	)
	if err != nil {
		return 0, s.wrapSQLiteErr(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

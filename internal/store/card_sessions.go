package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const cardSessionsMigrationErrMsg = "sqlite card_sessions migration failed"

var reSafeCardMetaKey = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ValidateCardMetaKey verifies a top-level metadata key before building a JSON query expression.
func ValidateCardMetaKey(key string) (string, error) {
	trimmed := strings.TrimSpace(key)
	if !reSafeCardMetaKey.MatchString(trimmed) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid metadata key %q (expected [A-Za-z0-9_.-]+)", key))
	}
	return trimmed, nil
}

var _ CardSessionStore = (*Store)(nil)

func migrateCardSessionsTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationCardSessions, cardSessionsMigrationErrMsg)
}

func normalizeCardMetadataJSON(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}", nil
	}
	if !json.Valid([]byte(trimmed)) {
		return "", errcode.ErrParamInvalid.WithMsg("metadata_json must be valid JSON")
	}
	return trimmed, nil
}

// UpsertCardSession persists or updates a card session keyed by (channel, correlation_key).
func (s *Store) UpsertCardSession(ctx context.Context, sess CardSession) (CardSession, error) {
	ch := strings.ToLower(strings.TrimSpace(sess.Channel))
	corr := strings.TrimSpace(sess.CorrelationKey)
	if ch == "" || corr == "" {
		return CardSession{}, errcode.ErrParamMissing.WithMsg("channel and correlation_key are required")
	}
	metaJSON, err := normalizeCardMetadataJSON(sess.MetadataJSON)
	if err != nil {
		return CardSession{}, err
	}
	db, err := s.openDB()
	if err != nil {
		return CardSession{}, err
	}
	now := nowRFC3339()

	existing, found, gErr := s.GetCardSessionByCorrelation(ctx, ch, corr)
	if gErr != nil {
		return CardSession{}, gErr
	}
	if found {
		cardID := nonEmptyCardField(sess.CardID, existing.CardID)
		surfaceID := nonEmptyCardField(sess.SurfaceID, existing.SurfaceID)
		target := nonEmptyCardField(sess.Target, existing.Target)
		status := nonEmptyCardField(strings.ToLower(strings.TrimSpace(sess.Status)), existing.Status)
		title := nonEmptyCardField(sess.Title, existing.Title)
		if strings.TrimSpace(sess.MetadataJSON) == "" {
			metaJSON = existing.MetadataJSON
		}
		if _, err := db.ExecContext(
			ctx,
			`UPDATE card_sessions
			 SET card_id = ?, surface_id = ?, target = ?, status = ?, title = ?, metadata_json = ?, updated_at = ?
			 WHERE id = ?`,
			cardID, surfaceID, target, status, title, metaJSON, now, existing.ID,
		); err != nil {
			return CardSession{}, errcode.ErrInternal.WithMsg("update card_session failed").Wrap(err)
		}
		existing.CardID = cardID
		existing.SurfaceID = surfaceID
		existing.Target = target
		existing.Status = status
		existing.Title = title
		existing.MetadataJSON = metaJSON
		existing.UpdatedAt = now
		return existing, nil
	}

	id := strings.TrimSpace(sess.ID)
	if id == "" {
		id = fmt.Sprintf("CRD-%s", uuid.NewString()[:8])
	}
	status := strings.ToLower(strings.TrimSpace(sess.Status))
	if status == "" {
		status = "processing"
	}
	createdAt := nonEmptyCardField(sess.CreatedAt, now)
	cardID := strings.TrimSpace(sess.CardID)
	surfaceID := strings.TrimSpace(sess.SurfaceID)
	target := strings.TrimSpace(sess.Target)
	title := strings.TrimSpace(sess.Title)

	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO card_sessions (
		   id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ch, corr, cardID, surfaceID, target, status, title, metaJSON, createdAt, now,
	); err != nil {
		return CardSession{}, errcode.ErrInternal.WithMsg("insert card_session failed").Wrap(err)
	}
	return CardSession{
		ID:             id,
		Channel:        ch,
		CorrelationKey: corr,
		CardID:         cardID,
		SurfaceID:      surfaceID,
		Target:         target,
		Status:         status,
		Title:          title,
		MetadataJSON:   metaJSON,
		CreatedAt:      createdAt,
		UpdatedAt:      now,
	}, nil
}

// GetCardSessionByCorrelation fetches a card session by (channel, correlationKey).
func (s *Store) GetCardSessionByCorrelation(ctx context.Context, channel, correlationKey string) (CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	corr := strings.TrimSpace(correlationKey)
	if ch == "" || corr == "" {
		return CardSession{}, false, nil
	}
	db, err := s.openDB()
	if err != nil {
		return CardSession{}, false, err
	}
	var out CardSession
	err = db.QueryRowContext(
		ctx,
		`SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 FROM card_sessions WHERE channel = ? AND correlation_key = ? LIMIT 1`,
		ch, corr,
	).Scan(
		&out.ID, &out.Channel, &out.CorrelationKey, &out.CardID, &out.SurfaceID,
		&out.Target, &out.Status, &out.Title, &out.MetadataJSON, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return CardSession{}, false, nil
	}
	if err != nil {
		return CardSession{}, false, errcode.ErrInternal.WithMsg("get card_session by correlation failed").Wrap(err)
	}
	return out, true, nil
}

// GetCardSessionByCardID fetches a card session by (channel, cardID).
func (s *Store) GetCardSessionByCardID(ctx context.Context, channel, cardID string) (CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	cid := strings.TrimSpace(cardID)
	if ch == "" || cid == "" {
		return CardSession{}, false, nil
	}
	db, err := s.openDB()
	if err != nil {
		return CardSession{}, false, err
	}
	var out CardSession
	err = db.QueryRowContext(
		ctx,
		`SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 FROM card_sessions WHERE channel = ? AND card_id = ? LIMIT 1`,
		ch, cid,
	).Scan(
		&out.ID, &out.Channel, &out.CorrelationKey, &out.CardID, &out.SurfaceID,
		&out.Target, &out.Status, &out.Title, &out.MetadataJSON, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return CardSession{}, false, nil
	}
	if err != nil {
		return CardSession{}, false, errcode.ErrInternal.WithMsg("get card_session by card_id failed").Wrap(err)
	}
	return out, true, nil
}

// ListCardSessions lists stored card sessions matching optional channel, status, and correlation_key prefix filters.
func (s *Store) ListCardSessions(ctx context.Context, channel, status, prefix string, limit int) ([]CardSession, error) {
	return s.QueryCardSessions(ctx, CardSessionFilter{
		Channel: channel,
		Status:  status,
		Prefix:  prefix,
		Limit:   limit,
	})
}

// QueryCardSessions lists stored card sessions with channel, status, open-only, prefix, and metadata JSON filters.
func (s *Store) QueryCardSessions(ctx context.Context, filter CardSessionFilter) ([]CardSession, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	ch := strings.ToLower(strings.TrimSpace(filter.Channel))
	st := strings.ToLower(strings.TrimSpace(filter.Status))
	pfx := strings.TrimSpace(filter.Prefix)

	var clauses []string
	var args []any
	if ch != "" {
		clauses = append(clauses, "channel = ?")
		args = append(args, ch)
	}
	if st != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}
	if filter.OpenOnly {
		clauses = append(clauses, "status NOT IN ('finish', 'error', 'cancelled', 'canceled')")
	}
	if pfx != "" {
		clauses = append(clauses, `correlation_key LIKE ? ESCAPE '\'`)
		args = append(args, escapeSQLLike(pfx)+"%")
	}
	if len(filter.MetaEquals) > 0 {
		keys := make([]string, 0, len(filter.MetaEquals))
		for k := range filter.MetaEquals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, rawKey := range keys {
			k, kErr := ValidateCardMetaKey(rawKey)
			if kErr != nil {
				return nil, kErr
			}
			jsonPath := fmt.Sprintf("$.%q", k)
			clauses = append(clauses, `CASE json_type(metadata_json, ?) WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST(json_extract(metadata_json, ?) AS TEXT) END = ?`)
			args = append(args, jsonPath, jsonPath, filter.MetaEquals[rawKey])
		}
	}
	query := `SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		FROM card_sessions`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("list card_sessions failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]CardSession, 0)
	for rows.Next() {
		var item CardSession
		if scanErr := rows.Scan(
			&item.ID, &item.Channel, &item.CorrelationKey, &item.CardID, &item.SurfaceID,
			&item.Target, &item.Status, &item.Title, &item.MetadataJSON, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("scan card_session failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("iterate card_sessions failed").Wrap(err)
	}
	return out, nil
}

// UpdateCardSessionStatus updates status (and non-empty title/metadata_json) for a session matched by correlation_key or card_id.
func (s *Store) UpdateCardSessionStatus(ctx context.Context, channel, keyOrCardID, status, title, metadataJSON string) (CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	needle := strings.TrimSpace(keyOrCardID)
	if ch == "" || needle == "" {
		return CardSession{}, false, nil
	}
	if strings.TrimSpace(metadataJSON) != "" {
		if _, err := normalizeCardMetadataJSON(metadataJSON); err != nil {
			return CardSession{}, false, err
		}
	}

	existing, found, err := s.GetCardSessionByCorrelation(ctx, ch, needle)
	if err != nil {
		return CardSession{}, false, err
	}
	if !found {
		existing, found, err = s.GetCardSessionByCardID(ctx, ch, needle)
		if err != nil {
			return CardSession{}, false, err
		}
	}
	if !found {
		return CardSession{}, false, nil
	}

	db, err := s.openDB()
	if err != nil {
		return CardSession{}, false, err
	}
	now := nowRFC3339()
	nextStatus := nonEmptyCardField(strings.ToLower(strings.TrimSpace(status)), existing.Status)
	nextTitle := nonEmptyCardField(title, existing.Title)
	nextMeta := existing.MetadataJSON
	if strings.TrimSpace(metadataJSON) != "" {
		nextMeta = strings.TrimSpace(metadataJSON)
	}
	if _, err := db.ExecContext(
		ctx,
		`UPDATE card_sessions SET status = ?, title = ?, metadata_json = ?, updated_at = ? WHERE id = ?`,
		nextStatus, nextTitle, nextMeta, now, existing.ID,
	); err != nil {
		return CardSession{}, false, errcode.ErrInternal.WithMsg("update card_session status failed").Wrap(err)
	}
	existing.Status = nextStatus
	existing.Title = nextTitle
	existing.MetadataJSON = nextMeta
	existing.UpdatedAt = now
	return existing, true, nil
}

func nonEmptyCardField(candidate, fallback string) string {
	if trimmed := strings.TrimSpace(candidate); trimmed != "" {
		return trimmed
	}
	return fallback
}

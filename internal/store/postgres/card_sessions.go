package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

var _ store.CardSessionStore = (*Store)(nil)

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
func (s *Store) UpsertCardSession(ctx context.Context, sess store.CardSession) (store.CardSession, error) {
	ch := strings.ToLower(strings.TrimSpace(sess.Channel))
	corr := strings.TrimSpace(sess.CorrelationKey)
	if ch == "" || corr == "" {
		return store.CardSession{}, errcode.ErrParamMissing.WithMsg("channel and correlation_key are required")
	}
	metaJSON, err := normalizeCardMetadataJSON(sess.MetadataJSON)
	if err != nil {
		return store.CardSession{}, err
	}
	now := nowRFC3339()

	existing, found, gErr := s.GetCardSessionByCorrelation(ctx, ch, corr)
	if gErr != nil {
		return store.CardSession{}, gErr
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
		if _, err := s.db.ExecContext(
			ctx,
			`UPDATE card_sessions
			 SET card_id = $1, surface_id = $2, target = $3, status = $4, title = $5, metadata_json = $6, updated_at = $7
			 WHERE id = $8`,
			cardID, surfaceID, target, status, title, metaJSON, now, existing.ID,
		); err != nil {
			return store.CardSession{}, errcode.ErrInternal.WithMsg("postgres update card_session failed").Wrap(err)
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

	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO card_sessions (
		   id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, ch, corr, cardID, surfaceID, target, status, title, metaJSON, createdAt, now,
	); err != nil {
		return store.CardSession{}, errcode.ErrInternal.WithMsg("postgres insert card_session failed").Wrap(err)
	}
	return store.CardSession{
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
func (s *Store) GetCardSessionByCorrelation(ctx context.Context, channel, correlationKey string) (store.CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	corr := strings.TrimSpace(correlationKey)
	if ch == "" || corr == "" {
		return store.CardSession{}, false, nil
	}
	var out store.CardSession
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 FROM card_sessions WHERE channel = $1 AND correlation_key = $2 LIMIT 1`,
		ch, corr,
	).Scan(
		&out.ID, &out.Channel, &out.CorrelationKey, &out.CardID, &out.SurfaceID,
		&out.Target, &out.Status, &out.Title, &out.MetadataJSON, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CardSession{}, false, nil
	}
	if err != nil {
		return store.CardSession{}, false, errcode.ErrInternal.WithMsg("postgres get card_session by correlation failed").Wrap(err)
	}
	return out, true, nil
}

// GetCardSessionByCardID fetches a card session by (channel, cardID).
func (s *Store) GetCardSessionByCardID(ctx context.Context, channel, cardID string) (store.CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	cid := strings.TrimSpace(cardID)
	if ch == "" || cid == "" {
		return store.CardSession{}, false, nil
	}
	var out store.CardSession
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		 FROM card_sessions WHERE channel = $1 AND card_id = $2 LIMIT 1`,
		ch, cid,
	).Scan(
		&out.ID, &out.Channel, &out.CorrelationKey, &out.CardID, &out.SurfaceID,
		&out.Target, &out.Status, &out.Title, &out.MetadataJSON, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CardSession{}, false, nil
	}
	if err != nil {
		return store.CardSession{}, false, errcode.ErrInternal.WithMsg("postgres get card_session by card_id failed").Wrap(err)
	}
	return out, true, nil
}

// ListCardSessions lists stored card sessions matching optional channel, status, and correlation_key prefix filters.
func (s *Store) ListCardSessions(ctx context.Context, channel, status, prefix string, limit int) ([]store.CardSession, error) {
	return s.QueryCardSessions(ctx, store.CardSessionFilter{
		Channel: channel,
		Status:  status,
		Prefix:  prefix,
		Limit:   limit,
	})
}

// QueryCardSessions lists stored card sessions with channel, status, open-only, prefix, and metadata JSON filters.
func (s *Store) QueryCardSessions(ctx context.Context, filter store.CardSessionFilter) ([]store.CardSession, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	ch := strings.ToLower(strings.TrimSpace(filter.Channel))
	st := strings.ToLower(strings.TrimSpace(filter.Status))
	pfx := strings.TrimSpace(filter.Prefix)

	var clauses []string
	var args []any
	addParam := func(val any) string {
		args = append(args, val)
		return fmt.Sprintf("$%d", len(args))
	}
	if ch != "" {
		clauses = append(clauses, "channel = "+addParam(ch))
	}
	if st != "" {
		clauses = append(clauses, "status = "+addParam(st))
	}
	if filter.OpenOnly {
		clauses = append(clauses, "status NOT IN ('finish', 'error', 'cancelled', 'canceled')")
	}
	if pfx != "" {
		clauses = append(clauses, "correlation_key LIKE "+addParam(escapePGLike(pfx)+"%"))
	}
	if len(filter.MetaEquals) > 0 {
		keys := make([]string, 0, len(filter.MetaEquals))
		for k := range filter.MetaEquals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, rawKey := range keys {
			k, kErr := store.ValidateCardMetaKey(rawKey)
			if kErr != nil {
				return nil, kErr
			}
			keyParam := addParam(k)
			valParam := addParam(filter.MetaEquals[rawKey])
			clauses = append(clauses, fmt.Sprintf("(metadata_json::jsonb ->> %s) = %s", keyParam, valParam))
		}
	}
	query := `SELECT id, channel, correlation_key, card_id, surface_id, target, status, title, metadata_json, created_at, updated_at
		FROM card_sessions`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC LIMIT " + addParam(limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres list card_sessions failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]store.CardSession, 0)
	for rows.Next() {
		var item store.CardSession
		if scanErr := rows.Scan(
			&item.ID, &item.Channel, &item.CorrelationKey, &item.CardID, &item.SurfaceID,
			&item.Target, &item.Status, &item.Title, &item.MetadataJSON, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("postgres scan card_session failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres iterate card_sessions failed").Wrap(err)
	}
	return out, nil
}

// UpdateCardSessionStatus updates status (and non-empty title/metadata_json) for a session matched by correlation_key or card_id.
func (s *Store) UpdateCardSessionStatus(ctx context.Context, channel, keyOrCardID, status, title, metadataJSON string) (store.CardSession, bool, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	needle := strings.TrimSpace(keyOrCardID)
	if ch == "" || needle == "" {
		return store.CardSession{}, false, nil
	}
	if strings.TrimSpace(metadataJSON) != "" {
		if _, err := normalizeCardMetadataJSON(metadataJSON); err != nil {
			return store.CardSession{}, false, err
		}
	}

	existing, found, err := s.GetCardSessionByCorrelation(ctx, ch, needle)
	if err != nil {
		return store.CardSession{}, false, err
	}
	if !found {
		existing, found, err = s.GetCardSessionByCardID(ctx, ch, needle)
		if err != nil {
			return store.CardSession{}, false, err
		}
	}
	if !found {
		return store.CardSession{}, false, nil
	}

	now := nowRFC3339()
	nextStatus := nonEmptyCardField(strings.ToLower(strings.TrimSpace(status)), existing.Status)
	nextTitle := nonEmptyCardField(title, existing.Title)
	nextMeta := existing.MetadataJSON
	if strings.TrimSpace(metadataJSON) != "" {
		nextMeta = strings.TrimSpace(metadataJSON)
	}
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE card_sessions SET status = $1, title = $2, metadata_json = $3, updated_at = $4 WHERE id = $5`,
		nextStatus, nextTitle, nextMeta, now, existing.ID,
	); err != nil {
		return store.CardSession{}, false, errcode.ErrInternal.WithMsg("postgres update card_session status failed").Wrap(err)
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

func escapePGLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

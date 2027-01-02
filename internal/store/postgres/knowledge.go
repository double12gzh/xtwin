package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	kbNoteSelectColumns  = `id, vault_id, rel_path, content_sha256, file_mtime_ns, title, folder, status, curation_tier, tags_json, summary, valid_until, superseded_by, wikilinks_json, body_preview, updated_at`
	kbDraftSelectColumns = `id, vault_id, approval_id, draft_rel_path, target_rel_path, status, overlap_json, created_by, reviewed_by, created_at, updated_at`
)

// UpsertKBNote atomically inserts or updates a knowledge note and refreshes its PostgreSQL tsvector row.
func (s *Store) UpsertKBNote(ctx context.Context, note store.KBNote, tokens store.KBNoteFTSTokens) (store.KBNote, error) {
	note.VaultID = strings.TrimSpace(note.VaultID)
	note.RelPath = filepath.ToSlash(strings.TrimSpace(note.RelPath))
	if note.VaultID == "" || note.RelPath == "" {
		return store.KBNote{}, errcode.ErrParamMissing.WithMsg("kb note vault_id and rel_path are required")
	}
	if strings.TrimSpace(note.ID) == "" {
		note.ID = store.KBNoteID(note.VaultID, note.RelPath)
	}
	if strings.TrimSpace(note.Status) == "" {
		note.Status = store.KBStatusPublished
	}
	if strings.TrimSpace(note.CurationTier) == "" {
		note.CurationTier = store.KBTierPublished
	}
	if strings.TrimSpace(note.TagsJSON) == "" || !json.Valid([]byte(note.TagsJSON)) {
		note.TagsJSON = "[]"
	}
	if strings.TrimSpace(note.WikiLinksJSON) == "" {
		note.WikiLinksJSON = "[]"
	}
	if strings.TrimSpace(note.UpdatedAt) == "" {
		note.UpdatedAt = nowRFC3339()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.KBNote{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO kb_notes (
			id, vault_id, rel_path, content_sha256, file_mtime_ns, title, folder,
			status, curation_tier, tags_json, summary, valid_until, superseded_by,
			wikilinks_json, body_preview, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (vault_id, rel_path) DO UPDATE SET
			id = EXCLUDED.id,
			content_sha256 = EXCLUDED.content_sha256,
			file_mtime_ns = EXCLUDED.file_mtime_ns,
			title = EXCLUDED.title,
			folder = EXCLUDED.folder,
			status = EXCLUDED.status,
			curation_tier = EXCLUDED.curation_tier,
			tags_json = EXCLUDED.tags_json,
			summary = EXCLUDED.summary,
			valid_until = EXCLUDED.valid_until,
			superseded_by = EXCLUDED.superseded_by,
			wikilinks_json = EXCLUDED.wikilinks_json,
			body_preview = EXCLUDED.body_preview,
			updated_at = EXCLUDED.updated_at`,
		note.ID, note.VaultID, note.RelPath, note.ContentSHA256, note.FileModTimeNS,
		note.Title, note.Folder, note.Status, note.CurationTier, note.TagsJSON,
		note.Summary, note.ValidUntil, note.SupersededBy, note.WikiLinksJSON, note.BodyPreview, note.UpdatedAt,
	); err != nil {
		return store.KBNote{}, errcode.ErrInternal.Wrap(err)
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO kb_notes_fts (note_id, vault_id, title_tok, tags_tok, summary_tok, body_tok, search_tsv)
		 VALUES (
			$1, $2, $3, $4, $5, $6,
			setweight(to_tsvector('simple', $3), 'A') ||
			setweight(to_tsvector('simple', $4), 'B') ||
			setweight(to_tsvector('simple', $5), 'C') ||
			setweight(to_tsvector('simple', $6), 'D')
		 )
		 ON CONFLICT (note_id) DO UPDATE SET
			vault_id = EXCLUDED.vault_id,
			title_tok = EXCLUDED.title_tok,
			tags_tok = EXCLUDED.tags_tok,
			summary_tok = EXCLUDED.summary_tok,
			body_tok = EXCLUDED.body_tok,
			search_tsv = EXCLUDED.search_tsv`,
		note.ID, note.VaultID, tokens.TitleTok, tokens.TagsTok, tokens.SummaryTok, tokens.BodyTok,
	); err != nil {
		return store.KBNote{}, errcode.ErrInternal.Wrap(err)
	}

	if err := tx.Commit(); err != nil {
		return store.KBNote{}, errcode.ErrInternal.Wrap(err)
	}
	return note, nil
}

// GetKBNote retrieves one note by (vaultID, relPath).
func (s *Store) GetKBNote(ctx context.Context, vaultID, relPath string) (store.KBNote, bool, error) {
	note, err := scanKBNoteRow(s.db.QueryRowContext(
		ctx,
		`SELECT `+kbNoteSelectColumns+` FROM kb_notes WHERE vault_id = $1 AND rel_path = $2`,
		strings.TrimSpace(vaultID), filepath.ToSlash(strings.TrimSpace(relPath)),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return store.KBNote{}, false, nil
	}
	if err != nil {
		return store.KBNote{}, false, errcode.ErrInternal.Wrap(err)
	}
	return note, true, nil
}

// GetKBNoteByID retrieves one note by ID.
func (s *Store) GetKBNoteByID(ctx context.Context, noteID string) (store.KBNote, bool, error) {
	note, err := scanKBNoteRow(s.db.QueryRowContext(
		ctx,
		`SELECT `+kbNoteSelectColumns+` FROM kb_notes WHERE id = $1`,
		strings.TrimSpace(noteID),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return store.KBNote{}, false, nil
	}
	if err != nil {
		return store.KBNote{}, false, errcode.ErrInternal.Wrap(err)
	}
	return note, true, nil
}

// ListKBNotes returns indexed notes for vaultID (or all vaults if vaultID is empty).
func (s *Store) ListKBNotes(ctx context.Context, vaultID string) ([]store.KBNote, error) {
	v := strings.TrimSpace(vaultID)
	var (
		rows *sql.Rows
		err  error
	)
	if v != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+kbNoteSelectColumns+` FROM kb_notes WHERE vault_id = $1 ORDER BY rel_path ASC`, v)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+kbNoteSelectColumns+` FROM kb_notes ORDER BY vault_id ASC, rel_path ASC`)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.KBNote, 0)
	for rows.Next() {
		n, scanErr := scanKBNoteRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// SearchKBNotesFTS executes PostgreSQL full-text search with deterministic hard filters.
func (s *Store) SearchKBNotesFTS(ctx context.Context, ftsQuery string, filter store.KBSearchFilter) ([]store.KBNoteFTSMatch, error) {
	q := strings.TrimSpace(ftsQuery)
	if q == "" {
		return []store.KBNoteFTSMatch{}, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	whereClause, args := buildKBFilterSQL(filter, "n.", 2)
	allArgs := make([]any, 0, len(args)+2)
	allArgs = append(allArgs, q)
	allArgs = append(allArgs, args...)
	allArgs = append(allArgs, limit)
	limitPlaceholder := fmt.Sprintf("$%d", len(allArgs))

	//nolint:gosec // Column names and placeholders are strictly constructed from static fragments.
	sqlQuery := `SELECT n.id, n.vault_id, n.rel_path, n.content_sha256, n.file_mtime_ns, n.title, n.folder,
	                    n.status, n.curation_tier, n.tags_json, n.summary, n.valid_until, n.superseded_by,
	                    n.wikilinks_json, n.body_preview, n.updated_at,
	                    ts_rank_cd(f.search_tsv, websearch_to_tsquery('simple', $1))::double precision AS rank_score
	             FROM kb_notes_fts f
	             JOIN kb_notes n ON n.id = f.note_id
	             WHERE f.search_tsv @@ websearch_to_tsquery('simple', $1)` + whereClause + `
	             ORDER BY rank_score DESC, n.updated_at DESC
	             LIMIT ` + limitPlaceholder

	rows, err := s.db.QueryContext(ctx, sqlQuery, allArgs...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.KBNoteFTSMatch, 0)
	for rows.Next() {
		var m store.KBNoteFTSMatch
		if scanErr := rows.Scan(
			&m.Note.ID, &m.Note.VaultID, &m.Note.RelPath, &m.Note.ContentSHA256, &m.Note.FileModTimeNS,
			&m.Note.Title, &m.Note.Folder, &m.Note.Status, &m.Note.CurationTier, &m.Note.TagsJSON,
			&m.Note.Summary, &m.Note.ValidUntil, &m.Note.SupersededBy, &m.Note.WikiLinksJSON,
			&m.Note.BodyPreview, &m.Note.UpdatedAt, &m.BM25Score,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListEligibleKBNotes returns notes matching the deterministic hard filters in filter.
func (s *Store) ListEligibleKBNotes(ctx context.Context, filter store.KBSearchFilter) ([]store.KBNote, error) {
	whereClause, args := buildKBFilterSQL(filter, "", 1)
	// #nosec G202 -- column list and WHERE clauses are constructed from static literals with parameterized placeholders.
	sqlQuery := `SELECT ` + kbNoteSelectColumns + ` FROM kb_notes WHERE 1=1` + whereClause + ` ORDER BY updated_at DESC, id ASC`
	if filter.Limit > 0 {
		args = append(args, filter.Limit)
		sqlQuery += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.KBNote, 0)
	for rows.Next() {
		n, scanErr := scanKBNoteRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteMissingKBNotes removes notes, FTS rows, and embeddings in vaultID no longer present in activeRelPaths.
func (s *Store) DeleteMissingKBNotes(ctx context.Context, vaultID string, activeRelPaths []string) (int64, error) {
	v := strings.TrimSpace(vaultID)
	if v == "" {
		return 0, errcode.ErrParamMissing.WithMsg("vault_id is required")
	}
	keep := make(map[string]struct{}, len(activeRelPaths))
	for _, p := range activeRelPaths {
		keep[filepath.ToSlash(strings.TrimSpace(p))] = struct{}{}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id, rel_path FROM kb_notes WHERE vault_id = $1`, v)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	var staleIDs []string
	for rows.Next() {
		var id, rel string
		if scanErr := rows.Scan(&id, &rel); scanErr != nil {
			_ = rows.Close()
			return 0, errcode.ErrInternal.Wrap(scanErr)
		}
		if _, ok := keep[rel]; !ok {
			staleIDs = append(staleIDs, id)
		}
	}
	if closeErr := rows.Close(); closeErr != nil {
		return 0, errcode.ErrInternal.Wrap(closeErr)
	}

	for _, id := range staleIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_notes_fts WHERE note_id = $1`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_embeddings WHERE note_id = $1`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_notes WHERE id = $1`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return int64(len(staleIDs)), nil
}

// ClearKBNotesFTS clears full-text index rows for vaultID (or all vaults when empty).
func (s *Store) ClearKBNotesFTS(ctx context.Context, vaultID string) error {
	v := strings.TrimSpace(vaultID)
	var err error
	if v != "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM kb_notes_fts WHERE vault_id = $1`, v)
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM kb_notes_fts`)
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// SaveKBEmbedding upserts a cached embedding vector for (noteID, model).
func (s *Store) SaveKBEmbedding(ctx context.Context, emb store.KBEmbedding) error {
	if strings.TrimSpace(emb.IndexedAt) == "" {
		emb.IndexedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO kb_embeddings (note_id, model, content_sha256, dim, vector_blob, indexed_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (note_id, model) DO UPDATE SET
		   content_sha256 = EXCLUDED.content_sha256,
		   dim = EXCLUDED.dim,
		   vector_blob = EXCLUDED.vector_blob,
		   indexed_at = EXCLUDED.indexed_at`,
		emb.NoteID, emb.Model, emb.ContentSHA256, emb.Dim, emb.VectorBlob, emb.IndexedAt,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// GetKBEmbedding fetches a cached embedding by (noteID, model).
func (s *Store) GetKBEmbedding(ctx context.Context, noteID, model string) (store.KBEmbedding, bool, error) {
	var e store.KBEmbedding
	err := s.db.QueryRowContext(
		ctx,
		`SELECT note_id, model, content_sha256, dim, vector_blob, indexed_at FROM kb_embeddings WHERE note_id = $1 AND model = $2`,
		strings.TrimSpace(noteID), strings.TrimSpace(model),
	).Scan(&e.NoteID, &e.Model, &e.ContentSHA256, &e.Dim, &e.VectorBlob, &e.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.KBEmbedding{}, false, nil
	}
	if err != nil {
		return store.KBEmbedding{}, false, errcode.ErrInternal.Wrap(err)
	}
	return e, true, nil
}

// GetKBEmbeddingByHash fetches any cached embedding matching (contentSHA256, model).
func (s *Store) GetKBEmbeddingByHash(ctx context.Context, contentSHA256, model string) (store.KBEmbedding, bool, error) {
	var e store.KBEmbedding
	err := s.db.QueryRowContext(
		ctx,
		`SELECT note_id, model, content_sha256, dim, vector_blob, indexed_at
		 FROM kb_embeddings WHERE content_sha256 = $1 AND model = $2 LIMIT 1`,
		strings.TrimSpace(contentSHA256), strings.TrimSpace(model),
	).Scan(&e.NoteID, &e.Model, &e.ContentSHA256, &e.Dim, &e.VectorBlob, &e.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.KBEmbedding{}, false, nil
	}
	if err != nil {
		return store.KBEmbedding{}, false, errcode.ErrInternal.Wrap(err)
	}
	return e, true, nil
}

// HasKBEmbeddings reports whether at least one cached embedding exists for the optional
// vaultID and model without loading vector BLOB payloads into memory.
func (s *Store) HasKBEmbeddings(ctx context.Context, vaultID, model string) (bool, error) {
	v := strings.TrimSpace(vaultID)
	m := strings.TrimSpace(model)
	var (
		args  []any
		conds []string
	)
	if v != "" {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf("n.vault_id = $%d", len(args)))
	}
	if m != "" {
		args = append(args, m)
		conds = append(conds, fmt.Sprintf("e.model = $%d", len(args)))
	}
	q := `SELECT 1
	      FROM kb_embeddings e JOIN kb_notes n ON n.id = e.note_id`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " LIMIT 1"

	var exists int
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

// ListKBEmbeddings returns embeddings filtered by optional vaultID and model.
func (s *Store) ListKBEmbeddings(ctx context.Context, vaultID, model string) ([]store.KBEmbedding, error) {
	v := strings.TrimSpace(vaultID)
	m := strings.TrimSpace(model)
	var (
		args  []any
		conds []string
	)
	if v != "" {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf("n.vault_id = $%d", len(args)))
	}
	if m != "" {
		args = append(args, m)
		conds = append(conds, fmt.Sprintf("e.model = $%d", len(args)))
	}
	q := `SELECT e.note_id, e.model, e.content_sha256, e.dim, e.vector_blob, e.indexed_at
	      FROM kb_embeddings e JOIN kb_notes n ON n.id = e.note_id`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.KBEmbedding, 0)
	for rows.Next() {
		var e store.KBEmbedding
		if scanErr := rows.Scan(&e.NoteID, &e.Model, &e.ContentSHA256, &e.Dim, &e.VectorBlob, &e.IndexedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecordKBTelemetry appends zero-PII knowledge retrieval telemetry rows.
func (s *Store) RecordKBTelemetry(ctx context.Context, entries ...store.KBTelemetryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	reqIDFallback := logger.RequestIDFromContext(ctx)
	nowStr := nowRFC3339()
	for _, e := range entries {
		reqID := strings.TrimSpace(e.RequestID)
		if reqID == "" {
			reqID = reqIDFallback
		}
		src := strings.TrimSpace(e.Source)
		if src == "" {
			src = store.KBTelemetrySourceInject
		}
		created := strings.TrimSpace(e.CreatedAt)
		if created == "" {
			created = nowStr
		}
		if _, insErr := tx.ExecContext(
			ctx,
			`INSERT INTO kb_telemetry (request_id, vault_id, rel_path, score, source, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6)`,
			reqID, strings.TrimSpace(e.VaultID), filepath.ToSlash(strings.TrimSpace(e.RelPath)),
			e.Score, src, created,
		); insErr != nil {
			return errcode.ErrInternal.Wrap(insErr)
		}
	}
	return tx.Commit()
}

// ListKBTelemetryCounts returns hit counts per rel_path in vaultID since the given cutoff timestamp.
func (s *Store) ListKBTelemetryCounts(ctx context.Context, vaultID string, since time.Time) (map[string]int64, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT rel_path, COUNT(*) FROM kb_telemetry WHERE vault_id = $1 AND created_at >= $2 GROUP BY rel_path`,
		strings.TrimSpace(vaultID), since.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var rel string
		var cnt int64
		if scanErr := rows.Scan(&rel, &cnt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		counts[rel] = cnt
	}
	return counts, rows.Err()
}

// ListKBNoteDistinctRequestHits returns distinct non-empty request_id hit counts keyed by note_id.
func (s *Store) ListKBNoteDistinctRequestHits(ctx context.Context, vaultID string) (map[string]int64, error) {
	v := strings.TrimSpace(vaultID)
	var (
		rows *sql.Rows
		err  error
	)
	if v != "" {
		rows, err = s.db.QueryContext(
			ctx,
			`SELECT n.id, COUNT(DISTINCT BTRIM(t.request_id))
			 FROM kb_telemetry t
			 JOIN kb_notes n ON n.vault_id = t.vault_id AND n.rel_path = t.rel_path
			 WHERE BTRIM(t.request_id) != '' AND n.vault_id = $1
			 GROUP BY n.id`,
			v,
		)
	} else {
		rows, err = s.db.QueryContext(
			ctx,
			`SELECT n.id, COUNT(DISTINCT BTRIM(t.request_id))
			 FROM kb_telemetry t
			 JOIN kb_notes n ON n.vault_id = t.vault_id AND n.rel_path = t.rel_path
			 WHERE BTRIM(t.request_id) != ''
			 GROUP BY n.id`,
		)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var noteID string
		var cnt int64
		if scanErr := rows.Scan(&noteID, &cnt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		counts[noteID] = cnt
	}
	return counts, rows.Err()
}

// InsertKBDraft persists a new knowledge curation draft record.
func (s *Store) InsertKBDraft(ctx context.Context, draft store.KBDraft) (store.KBDraft, error) {
	draft.VaultID = strings.TrimSpace(draft.VaultID)
	draft.DraftRelPath = filepath.ToSlash(strings.TrimSpace(draft.DraftRelPath))
	if draft.VaultID == "" || draft.DraftRelPath == "" {
		return store.KBDraft{}, errcode.ErrParamMissing.WithMsg("kb draft vault_id and draft_rel_path are required")
	}
	if strings.TrimSpace(draft.ID) == "" {
		draft.ID = "KBD-" + uuid.NewString()
	}
	if strings.TrimSpace(draft.Status) == "" {
		draft.Status = store.KBDraftStatusPendingReview
	}
	if strings.TrimSpace(draft.OverlapJSON) == "" {
		draft.OverlapJSON = "[]"
	}
	nowStr := nowRFC3339()
	if strings.TrimSpace(draft.CreatedAt) == "" {
		draft.CreatedAt = nowStr
	}
	if strings.TrimSpace(draft.UpdatedAt) == "" {
		draft.UpdatedAt = nowStr
	}
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO kb_drafts (
			id, vault_id, approval_id, draft_rel_path, target_rel_path, status,
			overlap_json, created_by, reviewed_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		draft.ID, draft.VaultID, draft.ApprovalID, draft.DraftRelPath,
		filepath.ToSlash(strings.TrimSpace(draft.TargetRelPath)),
		draft.Status, draft.OverlapJSON, draft.CreatedBy, draft.ReviewedBy, draft.CreatedAt, draft.UpdatedAt,
	)
	if err != nil {
		return store.KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	return draft, nil
}

// GetKBDraft retrieves a curation draft by ID.
func (s *Store) GetKBDraft(ctx context.Context, id string) (store.KBDraft, error) {
	draftID := strings.TrimSpace(id)
	if draftID == "" {
		return store.KBDraft{}, errcode.ErrParamMissing.WithMsg("kb draft id is required")
	}
	d, err := scanKBDraftRow(s.db.QueryRowContext(ctx, `SELECT `+kbDraftSelectColumns+` FROM kb_drafts WHERE id = $1`, draftID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.KBDraft{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("kb draft %s not found", draftID))
	}
	if err != nil {
		return store.KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	return d, nil
}

// ListKBDrafts lists curation drafts optionally filtered by vaultID and status.
func (s *Store) ListKBDrafts(ctx context.Context, vaultID, status string, limit int) ([]store.KBDraft, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		args  []any
		conds []string
	)
	if v := strings.TrimSpace(vaultID); v != "" {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf("vault_id = $%d", len(args)))
	}
	if st := strings.TrimSpace(status); st != "" {
		args = append(args, st)
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	q := `SELECT ` + kbDraftSelectColumns + ` FROM kb_drafts`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]store.KBDraft, 0)
	for rows.Next() {
		d, scanErr := scanKBDraftRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpdateKBDraft updates non-empty status/target/approval/reviewer metadata on a curation draft.
func (s *Store) UpdateKBDraft(ctx context.Context, id, status, targetRelPath, approvalID, reviewedBy string) (store.KBDraft, error) {
	draftID := strings.TrimSpace(id)
	if draftID == "" {
		return store.KBDraft{}, errcode.ErrParamMissing.WithMsg("kb draft id is required")
	}
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE kb_drafts
		 SET status = CASE WHEN $1 != '' THEN $1 ELSE status END,
		     target_rel_path = CASE WHEN $2 != '' THEN $2 ELSE target_rel_path END,
		     approval_id = CASE WHEN $3 != '' THEN $3 ELSE approval_id END,
		     reviewed_by = CASE WHEN $4 != '' THEN $4 ELSE reviewed_by END,
		     updated_at = $5
		 WHERE id = $6`,
		strings.TrimSpace(status),
		filepath.ToSlash(strings.TrimSpace(targetRelPath)),
		strings.TrimSpace(approvalID),
		strings.TrimSpace(reviewedBy),
		nowRFC3339(),
		draftID,
	)
	if err != nil {
		return store.KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.KBDraft{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("kb draft %s not found", draftID))
	}
	return s.GetKBDraft(ctx, draftID)
}

func buildKBFilterSQL(filter store.KBSearchFilter, prefix string, startIdx int) (string, []any) {
	today := strings.TrimSpace(filter.Today)
	if today == "" {
		today = time.Now().UTC().Format("2006-01-02")
	}
	var (
		b    strings.Builder
		args []any
	)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", startIdx+len(args)-1)
	}

	if v := strings.TrimSpace(filter.VaultID); v != "" {
		b.WriteString(" AND " + prefix + "vault_id = " + nextArg(v))
	}
	if filter.IncludeDrafts {
		b.WriteString(" AND " + prefix + "status IN ('published', 'draft')")
	} else {
		b.WriteString(" AND " + prefix + "status = 'published'")
	}
	if filter.ExcludeCuratedDrafts {
		b.WriteString(" AND " + prefix + "curation_tier NOT IN ('raw_candidate', 'curated', 'superseded')")
	} else {
		b.WriteString(" AND " + prefix + "curation_tier NOT IN ('raw_candidate', 'superseded')")
	}
	b.WriteString(" AND (" + prefix + "valid_until = '' OR " + prefix + "valid_until >= " + nextArg(today) + ")")
	for _, rawTag := range filter.Tags {
		tag := strings.ToLower(strings.TrimSpace(rawTag))
		if tag == "" {
			continue
		}
		b.WriteString(
			" AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(" +
				"CASE WHEN jsonb_typeof(COALESCE(NULLIF(BTRIM(" + prefix + "tags_json), ''), '[]')::jsonb) = 'array' " +
				"THEN COALESCE(NULLIF(BTRIM(" + prefix + "tags_json), ''), '[]')::jsonb ELSE '[]'::jsonb END" +
				") AS elem WHERE LOWER(BTRIM(elem)) = " + nextArg(tag) + ")",
		)
	}
	return b.String(), args
}

func scanKBNoteRow(sc rowScanner) (store.KBNote, error) {
	var n store.KBNote
	err := sc.Scan(
		&n.ID, &n.VaultID, &n.RelPath, &n.ContentSHA256, &n.FileModTimeNS,
		&n.Title, &n.Folder, &n.Status, &n.CurationTier, &n.TagsJSON,
		&n.Summary, &n.ValidUntil, &n.SupersededBy, &n.WikiLinksJSON, &n.BodyPreview, &n.UpdatedAt,
	)
	return n, err
}

func scanKBDraftRow(sc rowScanner) (store.KBDraft, error) {
	var d store.KBDraft
	err := sc.Scan(
		&d.ID, &d.VaultID, &d.ApprovalID, &d.DraftRelPath, &d.TargetRelPath,
		&d.Status, &d.OverlapJSON, &d.CreatedBy, &d.ReviewedBy, &d.CreatedAt, &d.UpdatedAt,
	)
	return d, err
}

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Knowledge note status values.
const (
	KBStatusDraft      = "draft"
	KBStatusPublished  = "published"
	KBStatusArchived   = "archived"
	KBStatusSuperseded = "superseded"
)

// Knowledge curation tier values.
const (
	KBTierRawCandidate = "raw_candidate"
	KBTierCurated      = "curated"
	KBTierPublished    = "published"
	KBTierSuperseded   = "superseded"
)

// Knowledge draft ledger status values.
const (
	KBDraftStatusPendingReview = "pending_review"
	KBDraftStatusPromoted      = "promoted"
	KBDraftStatusRejected      = "rejected"
	KBDraftStatusSuperseded    = "superseded"
)

// Knowledge telemetry source values.
const (
	KBTelemetrySourceInject = "inject"
	KBTelemetrySourceTool   = "tool"
	KBTelemetrySourceSearch = "search"
)

const (
	knowledgeMigrationErrMsg = "knowledge migration failed"
	defaultEmptyJSONArray    = "[]"
	defaultDraftListLimit    = 50
	maxDraftListLimit        = 200
	kbNoteSelectColumns      = `id, vault_id, rel_path, content_sha256, file_mtime_ns, title, folder, status, curation_tier, tags_json, summary, valid_until, superseded_by, wikilinks_json, body_preview, updated_at`
	kbDraftSelectColumns     = `id, vault_id, approval_id, draft_rel_path, target_rel_path, status, overlap_json, created_by, reviewed_by, created_at, updated_at`
)

// KBNote represents an indexed Markdown knowledge note in SQLite.
type KBNote struct {
	ID            string `json:"id"`
	VaultID       string `json:"vault_id"`
	RelPath       string `json:"rel_path"`
	ContentSHA256 string `json:"content_sha256"`
	FileModTimeNS int64  `json:"file_mtime_ns"`
	Title         string `json:"title"`
	Folder        string `json:"folder"`
	Status        string `json:"status"`
	CurationTier  string `json:"curation_tier"`
	TagsJSON      string `json:"tags_json"`
	Summary       string `json:"summary"`
	ValidUntil    string `json:"valid_until"`
	SupersededBy  string `json:"superseded_by"`
	WikiLinksJSON string `json:"wikilinks_json"`
	BodyPreview   string `json:"body_preview"`
	UpdatedAt     string `json:"updated_at"`
}

// KBNoteFTSTokens holds pre-tokenized text fields inserted into kb_notes_fts.
type KBNoteFTSTokens struct {
	TitleTok   string `json:"title_tok"`
	TagsTok    string `json:"tags_tok"`
	SummaryTok string `json:"summary_tok"`
	BodyTok    string `json:"body_tok"`
}

// KBNoteFTSMatch pairs a hard-filtered knowledge note with its positive FTS5 BM25 score.
type KBNoteFTSMatch struct {
	Note      KBNote  `json:"note"`
	BM25Score float64 `json:"bm25_score"`
}

// KBSearchFilter defines deterministic hard filters shared across FTS5 and candidate-note queries.
type KBSearchFilter struct {
	VaultID              string
	Tags                 []string
	IncludeDrafts        bool
	ExcludeCuratedDrafts bool
	Today                string // YYYY-MM-DD UTC; defaults to time.Now().UTC().Format("2006-01-02")
	Limit                int
}

// KBEmbedding stores a cached dense embedding vector (little-endian float32) for a knowledge note.
type KBEmbedding struct {
	NoteID        string `json:"note_id"`
	Model         string `json:"model"`
	ContentSHA256 string `json:"content_sha256"`
	Dim           int    `json:"dim"`
	VectorBlob    []byte `json:"vector_blob"`
	IndexedAt     string `json:"indexed_at"`
}

// KBTelemetryEntry captures one knowledge retrieval or injection hit event.
type KBTelemetryEntry struct {
	ID        int64   `json:"id"`
	RequestID string  `json:"request_id"`
	VaultID   string  `json:"vault_id"`
	RelPath   string  `json:"rel_path"`
	Score     float64 `json:"score"`
	Source    string  `json:"source"`
	CreatedAt string  `json:"created_at"`
}

// KBDraft tracks a governed knowledge draft awaiting review or promoted to published notes.
type KBDraft struct {
	ID            string `json:"id"`
	VaultID       string `json:"vault_id"`
	ApprovalID    string `json:"approval_id"`
	DraftRelPath  string `json:"draft_rel_path"`
	TargetRelPath string `json:"target_rel_path"`
	Status        string `json:"status"`
	OverlapJSON   string `json:"overlap_json"`
	CreatedBy     string `json:"created_by"`
	ReviewedBy    string `json:"reviewed_by"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

func (s *Store) migrateKnowledge(ctx context.Context) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(knowledgeMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateKnowledgeTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(knowledgeMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateKnowledgeTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationKnowledge, knowledgeMigrationErrMsg)
}

// KBNoteID computes the deterministic 16-hex-char note identifier for (vaultID, relPath).
func KBNoteID(vaultID, relPath string) string {
	v := strings.TrimSpace(vaultID)
	r := filepath.ToSlash(strings.TrimSpace(relPath))
	sum := sha256.Sum256([]byte(v + ":" + r))
	return hex.EncodeToString(sum[:8])
}

// UpsertKBNote atomically inserts or updates a knowledge note and refreshes its FTS5 index row.
func (s *Store) UpsertKBNote(ctx context.Context, note KBNote, tokens KBNoteFTSTokens) (KBNote, error) {
	note.VaultID = strings.TrimSpace(note.VaultID)
	note.RelPath = filepath.ToSlash(strings.TrimSpace(note.RelPath))
	note.ContentSHA256 = strings.TrimSpace(note.ContentSHA256)
	note.Title = strings.TrimSpace(note.Title)
	note.Folder = filepath.ToSlash(strings.TrimSpace(note.Folder))
	if note.Folder == "." {
		note.Folder = ""
	}
	if note.VaultID == "" || note.RelPath == "" || note.ContentSHA256 == "" || note.Title == "" {
		return KBNote{}, errcode.ErrParamMissing.WithMsg("vault_id, rel_path, content_sha256, and title are required")
	}

	note.Status = strings.TrimSpace(note.Status)
	if note.Status == "" {
		note.Status = KBStatusPublished
	}
	if !isValidKBStatus(note.Status) {
		return KBNote{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid kb_notes status %q", note.Status))
	}

	note.CurationTier = strings.TrimSpace(note.CurationTier)
	if note.CurationTier == "" {
		switch note.Status {
		case KBStatusDraft:
			note.CurationTier = KBTierRawCandidate
		case KBStatusSuperseded:
			note.CurationTier = KBTierSuperseded
		default:
			note.CurationTier = KBTierPublished
		}
	}
	if !isValidKBCurationTier(note.CurationTier) {
		return KBNote{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid kb_notes curation_tier %q", note.CurationTier))
	}

	if strings.TrimSpace(note.TagsJSON) == "" {
		note.TagsJSON = defaultEmptyJSONArray
	}
	if strings.TrimSpace(note.WikiLinksJSON) == "" {
		note.WikiLinksJSON = defaultEmptyJSONArray
	}
	note.UpdatedAt = strings.TrimSpace(note.UpdatedAt)
	if note.UpdatedAt == "" {
		note.UpdatedAt = nowRFC3339()
	}
	note.ID = KBNoteID(note.VaultID, note.RelPath)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return KBNote{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO kb_notes (
			id, vault_id, rel_path, content_sha256, file_mtime_ns, title, folder,
			status, curation_tier, tags_json, summary, valid_until, superseded_by,
			wikilinks_json, body_preview, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(vault_id, rel_path) DO UPDATE SET
			content_sha256 = excluded.content_sha256,
			file_mtime_ns = excluded.file_mtime_ns,
			title = excluded.title,
			folder = excluded.folder,
			status = excluded.status,
			curation_tier = excluded.curation_tier,
			tags_json = excluded.tags_json,
			summary = excluded.summary,
			valid_until = excluded.valid_until,
			superseded_by = excluded.superseded_by,
			wikilinks_json = excluded.wikilinks_json,
			body_preview = excluded.body_preview,
			updated_at = excluded.updated_at`,
		note.ID,
		note.VaultID,
		note.RelPath,
		note.ContentSHA256,
		note.FileModTimeNS,
		note.Title,
		note.Folder,
		note.Status,
		note.CurationTier,
		note.TagsJSON,
		note.Summary,
		note.ValidUntil,
		note.SupersededBy,
		note.WikiLinksJSON,
		note.BodyPreview,
		note.UpdatedAt,
	); err != nil {
		return KBNote{}, errcode.ErrInternal.Wrap(err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM kb_notes_fts WHERE note_id = ?`, note.ID); err != nil {
		return KBNote{}, errcode.ErrInternal.Wrap(err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO kb_notes_fts (note_id, vault_id, title_tok, tags_tok, summary_tok, body_tok) VALUES (?, ?, ?, ?, ?, ?)`,
		note.ID,
		note.VaultID,
		tokens.TitleTok,
		tokens.TagsTok,
		tokens.SummaryTok,
		tokens.BodyTok,
	); err != nil {
		return KBNote{}, errcode.ErrInternal.Wrap(err)
	}

	if err := tx.Commit(); err != nil {
		return KBNote{}, errcode.ErrInternal.Wrap(err)
	}
	return note, nil
}

// GetKBNote retrieves one knowledge note by (vaultID, relPath).
func (s *Store) GetKBNote(ctx context.Context, vaultID, relPath string) (KBNote, bool, error) {
	v := strings.TrimSpace(vaultID)
	r := filepath.ToSlash(strings.TrimSpace(relPath))
	if v == "" || r == "" {
		return KBNote{}, false, errcode.ErrParamMissing.WithMsg("vault_id and rel_path are required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return KBNote{}, false, err
	}
	row := db.QueryRowContext(
		ctx,
		`SELECT `+kbNoteSelectColumns+` FROM kb_notes WHERE vault_id = ? AND rel_path = ?`,
		v,
		r,
	)
	note, err := scanKBNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return KBNote{}, false, nil
	}
	if err != nil {
		return KBNote{}, false, errcode.ErrInternal.Wrap(err)
	}
	return note, true, nil
}

// GetKBNoteByID retrieves one knowledge note by deterministic ID.
func (s *Store) GetKBNoteByID(ctx context.Context, noteID string) (KBNote, bool, error) {
	id := strings.TrimSpace(noteID)
	if id == "" {
		return KBNote{}, false, errcode.ErrParamMissing.WithMsg("note_id is required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return KBNote{}, false, err
	}
	row := db.QueryRowContext(
		ctx,
		`SELECT `+kbNoteSelectColumns+` FROM kb_notes WHERE id = ?`,
		id,
	)
	note, err := scanKBNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return KBNote{}, false, nil
	}
	if err != nil {
		return KBNote{}, false, errcode.ErrInternal.Wrap(err)
	}
	return note, true, nil
}

// ListKBNotes returns all indexed notes for vaultID, or across all vaults when vaultID is empty.
func (s *Store) ListKBNotes(ctx context.Context, vaultID string) ([]KBNote, error) {
	v := strings.TrimSpace(vaultID)
	query := `SELECT ` + kbNoteSelectColumns + ` FROM kb_notes`
	var args []any
	if v != "" {
		query += ` WHERE vault_id = ?`
		args = append(args, v)
	}
	query += ` ORDER BY vault_id ASC, rel_path ASC`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	var out []KBNote
	for rows.Next() {
		note, scanErr := scanKBNote(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, note)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// SearchKBNotesFTS executes a weighted FTS5 BM25 query (title=8, tags=5, summary=4, body=1)
// with SQL-level hard filters applied prior to LIMIT.
func (s *Store) SearchKBNotesFTS(ctx context.Context, ftsQuery string, filter KBSearchFilter) ([]KBNoteFTSMatch, error) {
	q := strings.TrimSpace(ftsQuery)
	if q == "" {
		return nil, nil
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	clauses, filterArgs := buildKBSearchFilterClauses("n", filter)
	where := make([]string, 0, 1+len(clauses))
	where = append(where, `kb_notes_fts MATCH ?`)
	where = append(where, clauses...)

	args := make([]any, 0, 1+len(filterArgs)+1)
	args = append(args, q)
	args = append(args, filterArgs...)
	args = append(args, limit)

	// #nosec G202 -- static column list and static WHERE predicates; all runtime values use ? bindings
	sqlQuery := `SELECT ` + qualifiedKBNoteColumns("n") + `,
		-bm25(kb_notes_fts, 0.0, 0.0, 8.0, 5.0, 4.0, 1.0) AS bm25_score
	FROM kb_notes_fts
	JOIN kb_notes n ON n.id = kb_notes_fts.note_id
	WHERE ` + strings.Join(where, ` AND `) + `
	ORDER BY bm25_score DESC, n.rel_path ASC
	LIMIT ?`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]KBNoteFTSMatch, 0, min(limit, 32))
	for rows.Next() {
		var m KBNoteFTSMatch
		if scanErr := rows.Scan(
			&m.Note.ID,
			&m.Note.VaultID,
			&m.Note.RelPath,
			&m.Note.ContentSHA256,
			&m.Note.FileModTimeNS,
			&m.Note.Title,
			&m.Note.Folder,
			&m.Note.Status,
			&m.Note.CurationTier,
			&m.Note.TagsJSON,
			&m.Note.Summary,
			&m.Note.ValidUntil,
			&m.Note.SupersededBy,
			&m.Note.WikiLinksJSON,
			&m.Note.BodyPreview,
			&m.Note.UpdatedAt,
			&m.BM25Score,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// ListEligibleKBNotes returns all notes passing hard filters for exact-identifier and vector scoring.
func (s *Store) ListEligibleKBNotes(ctx context.Context, filter KBSearchFilter) ([]KBNote, error) {
	clauses, args := buildKBSearchFilterClauses("n", filter)
	// #nosec G202 -- static column list and static WHERE predicates; all runtime values use ? bindings
	sqlQuery := `SELECT ` + qualifiedKBNoteColumns("n") + `
	FROM kb_notes n
	WHERE ` + strings.Join(clauses, ` AND `) + `
	ORDER BY n.vault_id ASC, n.rel_path ASC`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	var out []KBNote
	for rows.Next() {
		note, scanErr := scanKBNote(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, note)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

func buildKBSearchFilterClauses(alias string, f KBSearchFilter) ([]string, []any) {
	today := strings.TrimSpace(f.Today)
	if today == "" {
		today = time.Now().UTC().Format("2006-01-02")
	}
	clauses := []string{
		alias + `.status NOT IN ('archived', 'superseded')`,
		alias + `.curation_tier != 'superseded'`,
		`(` + alias + `.valid_until = '' OR ` + alias + `.valid_until >= ?)`,
	}
	args := []any{today}

	if v := strings.TrimSpace(f.VaultID); v != "" {
		clauses = append(clauses, alias+`.vault_id = ?`)
		args = append(args, v)
	}
	if !f.IncludeDrafts {
		clauses = append(clauses, alias+`.curation_tier != 'raw_candidate'`)
		if f.ExcludeCuratedDrafts {
			clauses = append(clauses, alias+`.status != 'draft'`, alias+`.curation_tier != 'curated'`)
		}
	}
	if normTags := normalizeKBFilterTags(f.Tags); len(normTags) > 0 {
		placeholders := make([]string, len(normTags))
		for i, tag := range normTags {
			placeholders[i] = "?"
			args = append(args, tag)
		}
		clauses = append(
			clauses,
			`CASE WHEN json_valid(`+alias+`.tags_json) THEN CASE WHEN json_type(`+alias+`.tags_json) = 'array' THEN EXISTS (`+
				`SELECT 1 FROM json_each(`+alias+`.tags_json) AS jt `+
				`WHERE jt.type = 'text' AND replace(lower(trim(replace(replace(replace(jt.value, char(9), ' '), char(10), ' '), char(13), ' '))), '_', '-') IN (`+strings.Join(placeholders, `, `)+`)`+
				`) ELSE 0 END ELSE 0 END`,
		)
	}
	return clauses, args
}

func normalizeKBFilterTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		norm := strings.ReplaceAll(strings.TrimSpace(strings.ToLower(raw)), "_", "-")
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func qualifiedKBNoteColumns(alias string) string {
	cols := []string{
		"id", "vault_id", "rel_path", "content_sha256", "file_mtime_ns",
		"title", "folder", "status", "curation_tier", "tags_json",
		"summary", "valid_until", "superseded_by", "wikilinks_json",
		"body_preview", "updated_at",
	}
	qualified := make([]string, len(cols))
	for i, c := range cols {
		qualified[i] = alias + "." + c
	}
	return strings.Join(qualified, ", ")
}

// DeleteMissingKBNotes removes notes for vaultID whose rel_path is not in activeRelPaths,
// cascading deletes to kb_notes_fts and kb_embeddings in one short transaction.
func (s *Store) DeleteMissingKBNotes(ctx context.Context, vaultID string, activeRelPaths []string) (int64, error) {
	v := strings.TrimSpace(vaultID)
	if v == "" {
		return 0, errcode.ErrParamMissing.WithMsg("vault_id is required")
	}

	activeSet := make(map[string]struct{}, len(activeRelPaths))
	for _, p := range activeRelPaths {
		norm := filepath.ToSlash(strings.TrimSpace(p))
		if norm != "" {
			activeSet[norm] = struct{}{}
		}
	}

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id, rel_path FROM kb_notes WHERE vault_id = ?`, v)
	if err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	var staleIDs []string
	for rows.Next() {
		var id, relPath string
		if scanErr := rows.Scan(&id, &relPath); scanErr != nil {
			_ = rows.Close()
			return 0, errcode.ErrInternal.Wrap(scanErr)
		}
		if _, keep := activeSet[relPath]; !keep {
			staleIDs = append(staleIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, errcode.ErrInternal.Wrap(err)
	}
	_ = rows.Close()

	for _, id := range staleIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_notes_fts WHERE note_id = ?`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_embeddings WHERE note_id = ?`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_notes WHERE id = ?`, id); err != nil {
			return 0, errcode.ErrInternal.Wrap(err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return int64(len(staleIDs)), nil
}

// ClearKBNotesFTS deletes rows from kb_notes_fts for vaultID, or all rows when vaultID is empty.
func (s *Store) ClearKBNotesFTS(ctx context.Context, vaultID string) error {
	db, err := s.openDB()
	if err != nil {
		return err
	}
	v := strings.TrimSpace(vaultID)
	if v != "" {
		_, err = db.ExecContext(ctx, `DELETE FROM kb_notes_fts WHERE vault_id = ?`, v)
	} else {
		_, err = db.ExecContext(ctx, `DELETE FROM kb_notes_fts`)
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// SaveKBEmbedding inserts or updates a cached dense vector embedding for (note_id, model).
func (s *Store) SaveKBEmbedding(ctx context.Context, emb KBEmbedding) error {
	emb.NoteID = strings.TrimSpace(emb.NoteID)
	emb.Model = strings.TrimSpace(emb.Model)
	emb.ContentSHA256 = strings.TrimSpace(emb.ContentSHA256)
	if emb.NoteID == "" || emb.Model == "" || emb.ContentSHA256 == "" {
		return errcode.ErrParamMissing.WithMsg("note_id, model, and content_sha256 are required")
	}
	if emb.Dim <= 0 || len(emb.VectorBlob) != emb.Dim*4 {
		return errcode.ErrParamInvalid.WithMsg("embedding dim must be positive and match float32 little-endian vector_blob length")
	}
	emb.IndexedAt = strings.TrimSpace(emb.IndexedAt)
	if emb.IndexedAt == "" {
		emb.IndexedAt = nowRFC3339()
	}

	db, err := s.openDB()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(
		ctx,
		`INSERT INTO kb_embeddings (note_id, model, content_sha256, dim, vector_blob, indexed_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(note_id, model) DO UPDATE SET
			content_sha256 = excluded.content_sha256,
			dim = excluded.dim,
			vector_blob = excluded.vector_blob,
			indexed_at = excluded.indexed_at`,
		emb.NoteID,
		emb.Model,
		emb.ContentSHA256,
		emb.Dim,
		emb.VectorBlob,
		emb.IndexedAt,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// GetKBEmbedding fetches a cached embedding by (noteID, model).
func (s *Store) GetKBEmbedding(ctx context.Context, noteID, model string) (KBEmbedding, bool, error) {
	id := strings.TrimSpace(noteID)
	m := strings.TrimSpace(model)
	if id == "" || m == "" {
		return KBEmbedding{}, false, errcode.ErrParamMissing.WithMsg("note_id and model are required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return KBEmbedding{}, false, err
	}
	var emb KBEmbedding
	err = db.QueryRowContext(
		ctx,
		`SELECT note_id, model, content_sha256, dim, vector_blob, indexed_at
		 FROM kb_embeddings WHERE note_id = ? AND model = ?`,
		id,
		m,
	).Scan(&emb.NoteID, &emb.Model, &emb.ContentSHA256, &emb.Dim, &emb.VectorBlob, &emb.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return KBEmbedding{}, false, nil
	}
	if err != nil {
		return KBEmbedding{}, false, errcode.ErrInternal.Wrap(err)
	}
	return emb, true, nil
}

// GetKBEmbeddingByHash fetches any cached embedding matching (contentSHA256, model) for reuse.
func (s *Store) GetKBEmbeddingByHash(ctx context.Context, contentSHA256, model string) (KBEmbedding, bool, error) {
	sha := strings.TrimSpace(contentSHA256)
	m := strings.TrimSpace(model)
	if sha == "" || m == "" {
		return KBEmbedding{}, false, errcode.ErrParamMissing.WithMsg("content_sha256 and model are required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return KBEmbedding{}, false, err
	}
	var emb KBEmbedding
	err = db.QueryRowContext(
		ctx,
		`SELECT note_id, model, content_sha256, dim, vector_blob, indexed_at
		 FROM kb_embeddings WHERE content_sha256 = ? AND model = ? LIMIT 1`,
		sha,
		m,
	).Scan(&emb.NoteID, &emb.Model, &emb.ContentSHA256, &emb.Dim, &emb.VectorBlob, &emb.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return KBEmbedding{}, false, nil
	}
	if err != nil {
		return KBEmbedding{}, false, errcode.ErrInternal.Wrap(err)
	}
	return emb, true, nil
}

// HasKBEmbeddings reports whether at least one cached embedding exists for the optional
// vaultID and model without loading vector BLOB payloads into memory.
func (s *Store) HasKBEmbeddings(ctx context.Context, vaultID, model string) (bool, error) {
	query := `SELECT 1
		FROM kb_embeddings e
		JOIN kb_notes n ON n.id = e.note_id`
	var clauses []string
	var args []any
	if v := strings.TrimSpace(vaultID); v != "" {
		clauses = append(clauses, `n.vault_id = ?`)
		args = append(args, v)
	}
	if m := strings.TrimSpace(model); m != "" {
		clauses = append(clauses, `e.model = ?`)
		args = append(args, m)
	}
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	query += ` LIMIT 1`

	db, err := s.openReadDB()
	if err != nil {
		return false, err
	}
	var exists int
	err = db.QueryRowContext(ctx, query, args...).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

// ListKBEmbeddings returns cached embeddings optionally filtered by vaultID and model.
func (s *Store) ListKBEmbeddings(ctx context.Context, vaultID, model string) ([]KBEmbedding, error) {
	query := `SELECT e.note_id, e.model, e.content_sha256, e.dim, e.vector_blob, e.indexed_at
		FROM kb_embeddings e
		JOIN kb_notes n ON n.id = e.note_id`
	var clauses []string
	var args []any
	if v := strings.TrimSpace(vaultID); v != "" {
		clauses = append(clauses, `n.vault_id = ?`)
		args = append(args, v)
	}
	if m := strings.TrimSpace(model); m != "" {
		clauses = append(clauses, `e.model = ?`)
		args = append(args, m)
	}
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	query += ` ORDER BY e.note_id ASC`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	var out []KBEmbedding
	for rows.Next() {
		var emb KBEmbedding
		if scanErr := rows.Scan(&emb.NoteID, &emb.Model, &emb.ContentSHA256, &emb.Dim, &emb.VectorBlob, &emb.IndexedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, emb)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// RecordKBTelemetry appends one or more retrieval/injection telemetry rows in a single short transaction.
func (s *Store) RecordKBTelemetry(ctx context.Context, entries ...KBTelemetryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	normalized := make([]KBTelemetryEntry, 0, len(entries))
	ctxReqID := logger.RequestIDFromContext(ctx)
	now := nowRFC3339()
	for _, e := range entries {
		e.VaultID = strings.TrimSpace(e.VaultID)
		e.RelPath = filepath.ToSlash(strings.TrimSpace(e.RelPath))
		if e.VaultID == "" || e.RelPath == "" {
			return errcode.ErrParamMissing.WithMsg("vault_id and rel_path are required for telemetry")
		}
		e.RequestID = strings.TrimSpace(firstNonEmpty(e.RequestID, ctxReqID))
		e.Source = firstNonEmpty(e.Source, KBTelemetrySourceInject)
		e.CreatedAt = firstNonEmpty(e.CreatedAt, now)
		normalized = append(normalized, e)
	}

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, e := range normalized {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO kb_telemetry (request_id, vault_id, rel_path, score, source, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			e.RequestID,
			e.VaultID,
			e.RelPath,
			e.Score,
			e.Source,
			e.CreatedAt,
		); err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
	}

	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ListKBTelemetryCounts returns hit counts keyed by rel_path for vaultID (optionally filtered since a timestamp).
func (s *Store) ListKBTelemetryCounts(ctx context.Context, vaultID string, since time.Time) (map[string]int64, error) {
	v := strings.TrimSpace(vaultID)
	if v == "" {
		return nil, errcode.ErrParamMissing.WithMsg("vault_id is required")
	}

	query := `SELECT rel_path, COUNT(*) FROM kb_telemetry WHERE vault_id = ?`
	args := []any{v}
	if !since.IsZero() {
		query += ` AND created_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339))
	}
	query += ` GROUP BY rel_path`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var relPath string
		var cnt int64
		if scanErr := rows.Scan(&relPath, &cnt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		counts[relPath] = cnt
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return counts, nil
}

// ListKBNoteDistinctRequestHits returns distinct non-empty request_id hit counts keyed by note_id.
func (s *Store) ListKBNoteDistinctRequestHits(ctx context.Context, vaultID string) (map[string]int64, error) {
	v := strings.TrimSpace(vaultID)
	query := `SELECT n.id, COUNT(DISTINCT TRIM(t.request_id))
		FROM kb_telemetry t
		JOIN kb_notes n ON n.vault_id = t.vault_id AND n.rel_path = t.rel_path
		WHERE TRIM(t.request_id) != ''`
	var args []any
	if v != "" {
		query += ` AND n.vault_id = ?`
		args = append(args, v)
	}
	query += ` GROUP BY n.id`

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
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
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return counts, nil
}

// InsertKBDraft creates a new governed knowledge draft ledger row.
func (s *Store) InsertKBDraft(ctx context.Context, draft KBDraft) (KBDraft, error) {
	draft.VaultID = strings.TrimSpace(draft.VaultID)
	draft.DraftRelPath = filepath.ToSlash(strings.TrimSpace(draft.DraftRelPath))
	draft.TargetRelPath = filepath.ToSlash(strings.TrimSpace(draft.TargetRelPath))
	if draft.VaultID == "" || draft.DraftRelPath == "" {
		return KBDraft{}, errcode.ErrParamMissing.WithMsg("vault_id and draft_rel_path are required")
	}
	if strings.TrimSpace(draft.ID) == "" {
		draft.ID = "KBD-" + shortUUID()
	}
	draft.Status = strings.TrimSpace(draft.Status)
	if draft.Status == "" {
		draft.Status = KBDraftStatusPendingReview
	}
	if !isValidKBDraftStatus(draft.Status) {
		return KBDraft{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid kb_drafts status %q", draft.Status))
	}
	if strings.TrimSpace(draft.OverlapJSON) == "" {
		draft.OverlapJSON = defaultEmptyJSONArray
	}
	now := nowRFC3339()
	draft.CreatedAt = firstNonEmpty(draft.CreatedAt, now)
	draft.UpdatedAt = firstNonEmpty(draft.UpdatedAt, now)

	db, err := s.openDB()
	if err != nil {
		return KBDraft{}, err
	}
	_, err = db.ExecContext(
		ctx,
		`INSERT INTO kb_drafts (
			id, vault_id, approval_id, draft_rel_path, target_rel_path,
			status, overlap_json, created_by, reviewed_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		draft.ID,
		draft.VaultID,
		draft.ApprovalID,
		draft.DraftRelPath,
		draft.TargetRelPath,
		draft.Status,
		draft.OverlapJSON,
		draft.CreatedBy,
		draft.ReviewedBy,
		draft.CreatedAt,
		draft.UpdatedAt,
	)
	if err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	return draft, nil
}

// GetKBDraft retrieves a draft record by ID, returning ErrTaskNotFound when absent.
func (s *Store) GetKBDraft(ctx context.Context, id string) (KBDraft, error) {
	draftID := strings.TrimSpace(id)
	if draftID == "" {
		return KBDraft{}, errcode.ErrParamMissing.WithMsg("draft id is required")
	}
	db, err := s.openReadDB()
	if err != nil {
		return KBDraft{}, err
	}
	row := db.QueryRowContext(
		ctx,
		`SELECT `+kbDraftSelectColumns+` FROM kb_drafts WHERE id = ?`,
		draftID,
	)
	draft, err := scanKBDraft(row)
	if errors.Is(err, sql.ErrNoRows) {
		return KBDraft{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("kb draft %q not found", draftID))
	}
	if err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	return draft, nil
}

// ListKBDrafts lists draft ledger rows optionally filtered by vaultID and status.
func (s *Store) ListKBDrafts(ctx context.Context, vaultID, status string, limit int) ([]KBDraft, error) {
	if limit <= 0 || limit > maxDraftListLimit {
		limit = defaultDraftListLimit
	}
	query := `SELECT ` + kbDraftSelectColumns + ` FROM kb_drafts`
	var clauses []string
	var args []any
	if v := strings.TrimSpace(vaultID); v != "" {
		clauses = append(clauses, `vault_id = ?`)
		args = append(args, v)
	}
	if st := strings.TrimSpace(status); st != "" {
		if !isValidKBDraftStatus(st) {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid kb_drafts status %q", st))
		}
		clauses = append(clauses, `status = ?`)
		args = append(args, st)
	}
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]KBDraft, 0, limit)
	for rows.Next() {
		draft, scanErr := scanKBDraft(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, draft)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return out, nil
}

// UpdateKBDraft updates non-empty status/target/approval/reviewer fields on a draft record.
func (s *Store) UpdateKBDraft(ctx context.Context, id, status, targetRelPath, approvalID, reviewedBy string) (KBDraft, error) {
	draftID := strings.TrimSpace(id)
	if draftID == "" {
		return KBDraft{}, errcode.ErrParamMissing.WithMsg("draft id is required")
	}
	status = strings.TrimSpace(status)
	if status != "" && !isValidKBDraftStatus(status) {
		return KBDraft{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid kb_drafts status %q", status))
	}

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	draft, err := scanKBDraft(tx.QueryRowContext(
		ctx,
		`SELECT `+kbDraftSelectColumns+` FROM kb_drafts WHERE id = ?`,
		draftID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return KBDraft{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("kb draft %q not found", draftID))
	}
	if err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}

	if status != "" {
		draft.Status = status
	}
	if normTarget := filepath.ToSlash(strings.TrimSpace(targetRelPath)); normTarget != "" {
		draft.TargetRelPath = normTarget
	}
	if appID := strings.TrimSpace(approvalID); appID != "" {
		draft.ApprovalID = appID
	}
	if rev := strings.TrimSpace(reviewedBy); rev != "" {
		draft.ReviewedBy = rev
	}
	draft.UpdatedAt = nowRFC3339()

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE kb_drafts
		 SET status = ?, target_rel_path = ?, approval_id = ?, reviewed_by = ?, updated_at = ?
		 WHERE id = ?`,
		draft.Status,
		draft.TargetRelPath,
		draft.ApprovalID,
		draft.ReviewedBy,
		draft.UpdatedAt,
		draft.ID,
	); err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}

	if err := tx.Commit(); err != nil {
		return KBDraft{}, errcode.ErrInternal.Wrap(err)
	}
	return draft, nil
}

func scanKBNote(s rowScanner) (KBNote, error) {
	var n KBNote
	err := s.Scan(
		&n.ID,
		&n.VaultID,
		&n.RelPath,
		&n.ContentSHA256,
		&n.FileModTimeNS,
		&n.Title,
		&n.Folder,
		&n.Status,
		&n.CurationTier,
		&n.TagsJSON,
		&n.Summary,
		&n.ValidUntil,
		&n.SupersededBy,
		&n.WikiLinksJSON,
		&n.BodyPreview,
		&n.UpdatedAt,
	)
	return n, err
}

func scanKBDraft(s rowScanner) (KBDraft, error) {
	var d KBDraft
	err := s.Scan(
		&d.ID,
		&d.VaultID,
		&d.ApprovalID,
		&d.DraftRelPath,
		&d.TargetRelPath,
		&d.Status,
		&d.OverlapJSON,
		&d.CreatedBy,
		&d.ReviewedBy,
		&d.CreatedAt,
		&d.UpdatedAt,
	)
	return d, err
}

func isValidKBStatus(s string) bool {
	switch s {
	case KBStatusDraft, KBStatusPublished, KBStatusArchived, KBStatusSuperseded:
		return true
	default:
		return false
	}
}

func isValidKBCurationTier(t string) bool {
	switch t {
	case KBTierRawCandidate, KBTierCurated, KBTierPublished, KBTierSuperseded:
		return true
	default:
		return false
	}
}

func isValidKBDraftStatus(s string) bool {
	switch s {
	case KBDraftStatusPendingReview, KBDraftStatusPromoted, KBDraftStatusRejected, KBDraftStatusSuperseded:
		return true
	default:
		return false
	}
}

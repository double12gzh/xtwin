package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// TokenizerFunc transforms raw text into space-separated pre-tokenized FTS5 tokens.
type TokenizerFunc func(text string) string

// EmbedFunc optionally generates and persists a dense embedding for an indexed note (Fail-Open).
type EmbedFunc func(ctx context.Context, note store.KBNote, rawContent []byte) error

// SyncOption configures optional dependencies on Syncer.
type SyncOption func(*Syncer)

// WithTokenizer overrides the FTS5 pre-tokenizer used during SyncVault.
func WithTokenizer(fn TokenizerFunc) SyncOption {
	return func(s *Syncer) {
		if fn != nil {
			s.tokenize = fn
		}
	}
}

// WithEmbedder attaches a Fail-Open embedding hook invoked after each note upsert.
func WithEmbedder(fn EmbedFunc) SyncOption {
	return func(s *Syncer) {
		if fn != nil {
			s.embedFn = fn
		}
	}
}

// SyncStats summarizes the outcome of one SyncVault execution.
type SyncStats struct {
	VaultID    string   `json:"vault_id"`
	Rebuild    bool     `json:"rebuild"`
	Scanned    int      `json:"scanned"`
	Indexed    int      `json:"indexed"`
	Skipped    int      `json:"skipped"`
	Deleted    int      `json:"deleted"`
	Errors     int      `json:"errors"`
	Warnings   []string `json:"warnings,omitempty"`
	DurationMS int64    `json:"duration_ms"`
}

// Syncer incrementally synchronizes a VaultProvider into SQLite kb_notes, kb_notes_fts, and optional kb_embeddings.
type Syncer struct {
	store    *store.Store
	tokenize TokenizerFunc
	embedFn  EmbedFunc
}

// NewSyncer constructs a Syncer backed by st using the pure-Go CJK+ASCII Tokenize function by default.
func NewSyncer(st *store.Store, opts ...SyncOption) *Syncer {
	s := &Syncer{
		store:    st,
		tokenize: Tokenize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// NewConfiguredSyncer constructs a Syncer wired with pure-Go Tokenize and an optional
// Fail-Open Embedder when cfg.Embedding.Enabled is true.
func NewConfiguredSyncer(st *store.Store, cfg config.KnowledgeConfig, opts ...SyncOption) *Syncer {
	allOpts := make([]SyncOption, 0, len(opts)+2)
	allOpts = append(allOpts, WithTokenizer(Tokenize))
	if cfg.Embedding.Enabled {
		emb := NewEmbedder(cfg.Embedding, st)
		allOpts = append(allOpts, WithEmbedder(emb.SyncHook()))
	}
	allOpts = append(allOpts, opts...)
	return NewSyncer(st, allOpts...)
}

// SyncVault scans vault, skips unchanged notes by (file_mtime_ns, content_sha256) unless rebuild is true,
// upserts modified/new notes into kb_notes + kb_notes_fts, and deletes removed notes.
func (s *Syncer) SyncVault(ctx context.Context, vault VaultProvider, rebuild bool) (SyncStats, error) {
	if s == nil || s.store == nil {
		return SyncStats{}, errcode.ErrParamMissing.WithMsg("syncer store is required")
	}
	if vault == nil {
		return SyncStats{}, errcode.ErrParamMissing.WithMsg("vault provider is required")
	}

	start := time.Now()
	stats := SyncStats{
		VaultID: vault.ID(),
		Rebuild: rebuild,
	}

	var (
		inboundSyncer InboundSyncer
		inboundState  InboundSyncState
		hasInbound    bool
	)
	if is, ok := vault.(InboundSyncer); ok {
		inboundSyncer = is
		state, prepErr := is.PrepareInboundSync(ctx, rebuild)
		if prepErr != nil {
			return stats, prepErr
		}
		inboundState = state
		hasInbound = true
	}

	existingNotes, err := s.store.ListKBNotes(ctx, vault.ID())
	if err != nil {
		return stats, err
	}
	existingMap := make(map[string]store.KBNote, len(existingNotes))
	for _, n := range existingNotes {
		existingMap[n.RelPath] = n
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return stats, err
	}

	activeRelPaths := make([]string, 0, len(files))
	for _, vf := range files {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return stats, ctxErr
		}
		stats.Scanned++
		activeRelPaths = append(activeRelPaths, vf.RelPath)

		prev, hasPrev := existingMap[vf.RelPath]
		if !rebuild && hasPrev && vf.ModTimeNS != 0 && prev.FileModTimeNS == vf.ModTimeNS &&
			(vf.ContentSHA256 == "" || prev.ContentSHA256 == vf.ContentSHA256) {
			stats.Skipped++
			continue
		}

		if len(vf.Content) == 0 {
			full, readErr := vault.ReadFile(ctx, vf.RelPath)
			if readErr != nil {
				stats.Errors++
				warnMsg := fmt.Sprintf("%s: %s", vf.RelPath, logger.RedactSecrets(readErr.Error()))
				stats.Warnings = append(stats.Warnings, warnMsg)
				logger.Warn(ctx, "failed to read vault file during sync", zap.String("vault_id", vault.ID()), zap.String("rel_path", vf.RelPath), zap.String("error", logger.RedactSecrets(readErr.Error())))
				continue
			}
			vf = full
		}
		if vf.ContentSHA256 == "" {
			vf.ContentSHA256 = ComputeSHA256Hex(vf.Content)
		}

		if !rebuild && hasPrev && prev.ContentSHA256 == vf.ContentSHA256 {
			stats.Skipped++
			continue
		}

		doc, parseErr := ParseDocument(vf.Content)
		if parseErr != nil {
			stats.Errors++
			redactedErr := logger.RedactSecrets(parseErr.Error())
			stats.Warnings = append(stats.Warnings, fmt.Sprintf("%s: %s", vf.RelPath, redactedErr))
			logger.Warn(ctx, "skipping malformed frontmatter during vault sync", zap.String("vault_id", vault.ID()), zap.String("rel_path", vf.RelPath), zap.String("error", redactedErr))
			doc = Document{
				Body: stripBrokenFrontmatter(string(vf.Content)),
			}
		}

		note, tokens := buildStoreNote(vault.ID(), vf, doc, s.tokenize)
		upserted, upsertErr := s.store.UpsertKBNote(ctx, note, tokens)
		if upsertErr != nil {
			return stats, upsertErr
		}
		stats.Indexed++

		if s.embedFn != nil {
			if embErr := s.embedFn(ctx, upserted, vf.Content); embErr != nil {
				logger.Warn(ctx, "fail-open embedding hook failed during sync", zap.String("vault_id", vault.ID()), zap.String("rel_path", vf.RelPath), zap.String("error", logger.RedactSecrets(embErr.Error())))
			}
		}
	}

	deleted, err := s.store.DeleteMissingKBNotes(ctx, vault.ID(), activeRelPaths)
	if err != nil {
		return stats, err
	}
	if hasInbound {
		if commitErr := inboundSyncer.CommitInboundSync(ctx, inboundState); commitErr != nil {
			return stats, commitErr
		}
	}
	stats.Deleted = int(deleted)
	stats.DurationMS = time.Since(start).Milliseconds()
	return stats, nil
}

func buildStoreNote(vaultID string, vf VaultFile, doc Document, tokenize TokenizerFunc) (store.KBNote, store.KBNoteFTSTokens) {
	title := strings.TrimSpace(doc.Frontmatter.Title)
	if title == "" {
		title = extractFirstMarkdownHeading(doc.Body)
	}
	if title == "" {
		title = filenameStem(vf.RelPath)
	}

	folder := path.Dir(vf.RelPath)
	if folder == "." {
		folder = ""
	}

	status := strings.TrimSpace(doc.Frontmatter.Status)
	if status == "" {
		status = store.KBStatusPublished
	}
	curationTier := strings.TrimSpace(doc.Frontmatter.CurationTier)
	if curationTier == "" {
		switch status {
		case store.KBStatusDraft:
			curationTier = store.KBTierRawCandidate
		case store.KBStatusSuperseded:
			curationTier = store.KBTierSuperseded
		default:
			curationTier = store.KBTierPublished
		}
	}

	tagsJSON := marshalStringSliceJSON(doc.Frontmatter.Tags)
	wikiLinks := ExtractWikiLinkTargets(string(vf.Content))
	wikiLinksJSON := marshalStringSliceJSON(wikiLinks)
	bodyPreview := truncateRunes(strings.TrimSpace(doc.Body), 500)

	note := store.KBNote{
		VaultID:       vaultID,
		RelPath:       vf.RelPath,
		ContentSHA256: vf.ContentSHA256,
		FileModTimeNS: vf.ModTimeNS,
		Title:         title,
		Folder:        folder,
		Status:        status,
		CurationTier:  curationTier,
		TagsJSON:      tagsJSON,
		Summary:       strings.TrimSpace(doc.Frontmatter.Summary),
		ValidUntil:    strings.TrimSpace(doc.Frontmatter.ValidUntil),
		SupersededBy:  strings.TrimSpace(doc.Frontmatter.SupersededBy),
		WikiLinksJSON: wikiLinksJSON,
		BodyPreview:   bodyPreview,
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
	}

	tokFn := tokenize
	if tokFn == nil {
		tokFn = Tokenize
	}
	tokens := store.KBNoteFTSTokens{
		TitleTok:   tokFn(title),
		TagsTok:    tokFn(strings.Join(doc.Frontmatter.Tags, " ")),
		SummaryTok: tokFn(doc.Frontmatter.Summary),
		BodyTok:    tokFn(doc.Body),
	}
	return note, tokens
}

func extractFirstMarkdownHeading(body string) string {
	inFence := false
	var fenceChar byte
	fenceLen := 0

	pos := 0
	for pos < len(body) {
		lineEnd, nextPos := nextLineBounds(body, pos)
		rawLine := strings.TrimSuffix(body[pos:lineEnd], "\r")
		pos = nextPos

		if !inFence {
			if fc, fl, ok := parseFenceOpen(rawLine); ok {
				inFence = true
				fenceChar = fc
				fenceLen = fl
				continue
			}
			line := strings.TrimSpace(rawLine)
			if strings.HasPrefix(line, "# ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "# "))
			}
			continue
		}

		if isFenceClose(rawLine, fenceChar, fenceLen) {
			inFence = false
			fenceChar = 0
			fenceLen = 0
		}
	}
	return ""
}

func filenameStem(relPath string) string {
	base := path.Base(relPath)
	if len(base) >= len(markdownExtension) && strings.EqualFold(base[len(base)-len(markdownExtension):], markdownExtension) {
		return base[:len(base)-len(markdownExtension)]
	}
	return base
}

func marshalStringSliceJSON(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

func stripBrokenFrontmatter(raw string) string {
	clean := strings.TrimPrefix(raw, utf8BOM)
	_, _, bodyStart, found, _ := scanFrontmatterOffsets(clean)
	if found && bodyStart <= len(clean) {
		return clean[bodyStart:]
	}
	return clean
}

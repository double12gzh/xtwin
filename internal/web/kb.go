package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (s *Server) requireKnowledgeEnabled() error {
	cfg := s.currentConfig()
	if cfg == nil || !cfg.Knowledge.Enabled {
		return errcode.ErrConfigInvalid.
			WithMsg("knowledge engine is disabled in workspace config").
			WithHint("set knowledge.enabled: true and configure knowledge.vaults in config.yaml")
	}
	return nil
}

func (s *Server) buildKnowledgeVaults(rawVaultID string) ([]knowledge.VaultProvider, []knowledge.VaultProvider, string, error) {
	if err := s.requireKnowledgeEnabled(); err != nil {
		return nil, nil, "", err
	}
	cfg := s.currentConfig()
	allVaults, _, err := knowledge.BuildVaults(
		cfg.Knowledge,
		knowledge.WithGitStore(s.opts.Store),
		knowledge.WithGitDataDir(cfg.Workspace.DataDir),
	)
	if err != nil {
		return nil, nil, "", err
	}
	vaultID := strings.TrimSpace(rawVaultID)
	if vaultID == "" {
		return allVaults, allVaults, "", nil
	}
	for _, v := range allVaults {
		if v != nil && v.ID() == vaultID {
			return allVaults, []knowledge.VaultProvider{v}, vaultID, nil
		}
	}
	return nil, nil, "", errcode.ErrParamInvalid.
		WithMsg(fmt.Sprintf("unknown knowledge vault %q", vaultID)).
		WithHint("check knowledge.vaults[].id in config.yaml")
}

func (s *Server) handleKBSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	var req struct {
		Query         string   `json:"query"`
		VaultID       string   `json:"vault_id"`
		TopK          int      `json:"top_k"`
		Tags          []string `json:"tags"`
		IncludeDrafts bool     `json:"include_drafts"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("search query is required"))
		return
	}

	allVaults, _, vaultID, err := s.buildKnowledgeVaults(req.VaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	var cleanTags []string
	if len(req.Tags) > 0 {
		cleanTags = make([]string, 0, len(req.Tags))
		for _, tag := range req.Tags {
			if t := strings.TrimSpace(tag); t != "" {
				cleanTags = append(cleanTags, t)
			}
		}
	}

	cfg := s.currentConfig()
	searcher := knowledge.NewConfiguredSearcher(s.opts.Store, cfg.Knowledge, allVaults...)
	searcher.SetCodeRoots(cfg.CodeRoots()...)
	res, err := searcher.Search(ctx, knowledge.SearchRequest{
		Query:           query,
		VaultID:         vaultID,
		TopK:            req.TopK,
		Tags:            cleanTags,
		IncludeDrafts:   req.IncludeDrafts,
		TelemetrySource: store.KBTelemetrySourceSearch,
	})
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	hits := res.Hits
	if hits == nil {
		hits = []knowledge.SearchHit{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"query":           res.Query,
		jsonKeyVaultID:    res.VaultID,
		"hits":            hits,
		"total":           res.Total,
		"vector_used":     res.VectorUsed,
		"vector_fallback": res.VectorFallback,
	})
}

func (s *Server) handleKBSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	var req struct {
		VaultID string `json:"vault_id"`
		Rebuild bool   `json:"rebuild"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	_, selected, _, err := s.buildKnowledgeVaults(req.VaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	syncer := knowledge.NewConfiguredSyncer(s.opts.Store, s.currentConfig().Knowledge)
	results := make([]knowledge.SyncStats, 0, len(selected))
	var (
		totalScanned  int
		totalIndexed  int
		totalSkipped  int
		totalDeleted  int
		totalErrors   int
		totalDuration int64
	)
	for _, v := range selected {
		stats, syncErr := syncer.SyncVault(ctx, v, req.Rebuild)
		if syncErr != nil {
			writeFail(ctx, w, httpStatusForError(syncErr), syncErr)
			return
		}
		results = append(results, stats)
		totalScanned += stats.Scanned
		totalIndexed += stats.Indexed
		totalSkipped += stats.Skipped
		totalDeleted += stats.Deleted
		totalErrors += stats.Errors
		totalDuration += stats.DurationMS
	}

	payload := map[string]any{
		"rebuild":     req.Rebuild,
		"vault_count": len(results),
		"vaults":      results,
		"scanned":     totalScanned,
		"indexed":     totalIndexed,
		"skipped":     totalSkipped,
		"deleted":     totalDeleted,
		"errors":      totalErrors,
		"duration_ms": totalDuration,
	}
	if len(results) == 1 {
		payload[jsonKeyVaultID] = results[0].VaultID
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}

func (s *Server) handleKBLint(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	q := r.URL.Query()
	rawVaultID := strings.TrimSpace(q.Get(jsonKeyVaultID))
	if rawVaultID == "" {
		rawVaultID = strings.TrimSpace(q.Get(queryParamVault))
	}

	staleDays := knowledge.DefaultLintStaleDays
	if rawStale := strings.TrimSpace(q.Get("stale_days")); rawStale != "" {
		parsed, convErr := strconv.Atoi(rawStale)
		if convErr != nil || parsed <= 0 || parsed > knowledge.MaxLintStaleDays {
			writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("stale_days must be between 1 and %d", knowledge.MaxLintStaleDays)))
			return
		}
		staleDays = parsed
	}

	_, selected, vaultID, err := s.buildKnowledgeVaults(rawVaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	linter := knowledge.NewLinter(
		s.opts.Store,
		knowledge.WithLintVaults(selected...),
		knowledge.WithLintStaleDays(staleDays),
		knowledge.WithLintCodeRoots(s.currentConfig().CodeRoots()...),
	)
	report, err := linter.Run(ctx, vaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	issues := report.Issues
	if issues == nil {
		issues = []knowledge.LintIssue{}
	}
	vaultResults := report.Vaults
	if vaultResults == nil {
		vaultResults = []knowledge.VaultLintResult{}
	}

	payload := map[string]any{
		"vault_count": report.VaultCount,
		"vaults":      vaultResults,
		"scanned":     report.Scanned,
		"issue_count": report.IssueCount,
		"issues":      issues,
		"summary":     report.Summary,
		"stale_days":  staleDays,
		"duration_ms": report.DurationMS,
	}
	if report.VaultID != "" {
		payload[jsonKeyVaultID] = report.VaultID
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}

func (s *Server) handleKBDrafts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	q := r.URL.Query()
	rawVaultID := strings.TrimSpace(q.Get(jsonKeyVaultID))
	if rawVaultID == "" {
		rawVaultID = strings.TrimSpace(q.Get(queryParamVault))
	}
	status := strings.TrimSpace(q.Get("status"))
	limit := parseLimit(q.Get("limit"), 50, 200)

	var vaultID string
	if rawVaultID != "" {
		var err error
		_, _, vaultID, err = s.buildKnowledgeVaults(rawVaultID)
		if err != nil {
			writeFail(ctx, w, httpStatusForError(err), err)
			return
		}
	}

	items, err := s.opts.Store.ListKBDrafts(ctx, vaultID, status, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.KBDraft{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"items": items,
	})
}

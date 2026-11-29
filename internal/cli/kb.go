package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	errMsgKnowledgeDisabled  = "knowledge engine is disabled in workspace config"
	errHintKnowledgeDisabled = "set knowledge.enabled: true and configure knowledge.vaults in config.yaml"
	flagVault                = "vault"
	jsonKeyVaultID           = "vault_id"
)

func (a *app) newKBCmd() *cobra.Command {
	kbCmd := &cobra.Command{
		Use:   "kb",
		Short: "Synchronize, search, and lint workspace Markdown/Obsidian knowledge vaults",
	}

	var (
		syncVaultID string
		rebuild     bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Incrementally index configured local knowledge vaults (or --rebuild from scratch)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return errcode.ErrConfigInvalid.
					WithMsg(errMsgKnowledgeDisabled).
					WithHint(errHintKnowledgeDisabled)
			}

			vaults, _, err := knowledge.BuildLocalVaults(deps.cfg.Knowledge)
			if err != nil {
				return err
			}
			selected, err := filterVaultProviders(vaults, syncVaultID)
			if err != nil {
				return err
			}

			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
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
				stats, syncErr := syncer.SyncVault(ctx, v, rebuild)
				if syncErr != nil {
					return syncErr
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
				"rebuild":     rebuild,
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
			return response.OK(ctx, payload)
		},
	}
	syncCmd.Flags().StringVar(&syncVaultID, flagVault, "", "Optional vault ID to synchronize (defaults to all configured vaults)")
	syncCmd.Flags().BoolVar(&rebuild, "rebuild", false, "Force full re-index even when file mtime and SHA-256 are unchanged")

	var (
		searchVaultID string
		topK          int
		includeDrafts bool
		rawTags       []string
	)
	searchCmd := &cobra.Command{
		Use:   "search [query...]",
		Short: "Execute 3-way hybrid (FTS5 + exact + optional semantic) search across knowledge vaults",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			query := strings.TrimSpace(strings.Join(args, " "))
			if query == "" {
				return errcode.ErrParamMissing.WithMsg("search query is required")
			}

			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return errcode.ErrConfigInvalid.
					WithMsg(errMsgKnowledgeDisabled).
					WithHint(errHintKnowledgeDisabled)
			}

			vaults, _, err := knowledge.BuildLocalVaults(deps.cfg.Knowledge)
			if err != nil {
				return err
			}
			if strings.TrimSpace(searchVaultID) != "" {
				if _, filterErr := filterVaultProviders(vaults, searchVaultID); filterErr != nil {
					return filterErr
				}
			}

			searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, vaults...)
			res, err := searcher.Search(ctx, knowledge.SearchRequest{
				Query:           query,
				VaultID:         strings.TrimSpace(searchVaultID),
				TopK:            topK,
				Tags:            normalizeTagFlags(rawTags),
				IncludeDrafts:   includeDrafts,
				TelemetrySource: store.KBTelemetrySourceSearch,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"query":           res.Query,
				jsonKeyVaultID:    res.VaultID,
				"hits":            res.Hits,
				"total":           res.Total,
				"vector_used":     res.VectorUsed,
				"vector_fallback": res.VectorFallback,
			})
		},
	}
	searchCmd.Flags().StringVar(&searchVaultID, flagVault, "", "Optional vault ID filter")
	searchCmd.Flags().IntVar(&topK, "top-k", 5, "Maximum number of ranked hits to return")
	searchCmd.Flags().BoolVar(&includeDrafts, "include-drafts", false, "Include unverified draft notes in search results")
	searchCmd.Flags().StringSliceVar(&rawTags, "tags", nil, "Optional comma-separated tag filter")

	var (
		lintVaultID string
		staleDays   int
	)
	lintCmd := &cobra.Command{
		Use:   "lint",
		Short: "Audit knowledge vaults for broken wikilinks, invalid frontmatter, expired notes, and zero-hit zombies",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if staleDays <= 0 || staleDays > knowledge.MaxLintStaleDays {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("stale-days must be between 1 and %d", knowledge.MaxLintStaleDays))
			}

			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return errcode.ErrConfigInvalid.
					WithMsg(errMsgKnowledgeDisabled).
					WithHint(errHintKnowledgeDisabled)
			}

			vaults, _, err := knowledge.BuildLocalVaults(deps.cfg.Knowledge)
			if err != nil {
				return err
			}
			selected, err := filterVaultProviders(vaults, lintVaultID)
			if err != nil {
				return err
			}

			linter := knowledge.NewLinter(
				deps.store,
				knowledge.WithLintVaults(selected...),
				knowledge.WithLintStaleDays(staleDays),
			)
			report, err := linter.Run(ctx, strings.TrimSpace(lintVaultID))
			if err != nil {
				return err
			}

			payload := map[string]any{
				"vault_count": report.VaultCount,
				"vaults":      report.Vaults,
				"scanned":     report.Scanned,
				"issue_count": report.IssueCount,
				"issues":      report.Issues,
				"summary":     report.Summary,
				"stale_days":  staleDays,
				"duration_ms": report.DurationMS,
			}
			if report.VaultID != "" {
				payload[jsonKeyVaultID] = report.VaultID
			}
			return response.OK(ctx, payload)
		},
	}
	lintCmd.Flags().StringVar(&lintVaultID, flagVault, "", "Optional vault ID to lint (defaults to all configured vaults)")
	lintCmd.Flags().IntVar(&staleDays, "stale-days", knowledge.DefaultLintStaleDays, "Age threshold in days with zero retrieval hits before flagging zombie notes")

	kbCmd.AddCommand(syncCmd, searchCmd, lintCmd)
	return kbCmd
}

func filterVaultProviders(vaults []knowledge.VaultProvider, rawVaultID string) ([]knowledge.VaultProvider, error) {
	id := strings.TrimSpace(rawVaultID)
	if id == "" {
		return vaults, nil
	}
	for _, v := range vaults {
		if v != nil && v.ID() == id {
			return []knowledge.VaultProvider{v}, nil
		}
	}
	return nil, errcode.ErrParamInvalid.
		WithMsg(fmt.Sprintf("unknown knowledge vault %q", id)).
		WithHint("check knowledge.vaults[].id in config.yaml")
}

func normalizeTagFlags(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

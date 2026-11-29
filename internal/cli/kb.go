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

func (a *app) newKBCmd() *cobra.Command {
	kbCmd := &cobra.Command{
		Use:   "kb",
		Short: "Synchronize and search workspace Markdown/Obsidian knowledge vaults",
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
					WithMsg("knowledge engine is disabled in workspace config").
					WithHint("set knowledge.enabled: true and configure knowledge.vaults in config.yaml")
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
				payload["vault_id"] = results[0].VaultID
			}
			return response.OK(ctx, payload)
		},
	}
	syncCmd.Flags().StringVar(&syncVaultID, "vault", "", "Optional vault ID to synchronize (defaults to all configured vaults)")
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
					WithMsg("knowledge engine is disabled in workspace config").
					WithHint("set knowledge.enabled: true and configure knowledge.vaults in config.yaml")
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
				"vault_id":        res.VaultID,
				"hits":            res.Hits,
				"total":           res.Total,
				"vector_used":     res.VectorUsed,
				"vector_fallback": res.VectorFallback,
			})
		},
	}
	searchCmd.Flags().StringVar(&searchVaultID, "vault", "", "Optional vault ID filter")
	searchCmd.Flags().IntVar(&topK, "top-k", 5, "Maximum number of ranked hits to return")
	searchCmd.Flags().BoolVar(&includeDrafts, "include-drafts", false, "Include unverified draft notes in search results")
	searchCmd.Flags().StringSliceVar(&rawTags, "tags", nil, "Optional comma-separated tag filter")

	kbCmd.AddCommand(syncCmd, searchCmd)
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

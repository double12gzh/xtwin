package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	errMsgKnowledgeDisabled  = "knowledge engine is disabled in workspace config"
	errHintKnowledgeDisabled = "set knowledge.enabled: true and configure knowledge.vaults in config.yaml"
	flagVault                = "vault"
	jsonKeyVaultID           = "vault_id"
	jsonKeyApprovalID        = "approval_id"
	defaultCLIKBActor        = "cli-operator"
)

func (a *app) newKBCmd() *cobra.Command {
	kbCmd := &cobra.Command{
		Use:   "kb",
		Short: "Synchronize, search, lint, and govern workspace Markdown/Obsidian knowledge vaults",
	}
	kbCmd.AddCommand(
		a.newKBSyncCmd(),
		a.newKBSearchCmd(),
		a.newKBLintCmd(),
		a.newKBDraftsCmd(),
		a.newKBPromoteCmd(),
		a.newKBArchiveCmd(),
		a.newKBIndexCmd(),
		a.newKBSupersedeCmd(),
		a.newKBDraftFromTaskCmd(),
		a.newKBGraduateCmd(),
		a.newKBSkillDraftsCmd(),
	)
	return kbCmd
}

func (a *app) newKBSyncCmd() *cobra.Command {
	var (
		syncVaultID string
		rebuild     bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Incrementally index configured local knowledge vaults (or --rebuild from scratch)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			prog := a.startProgress("Syncing knowledge base")
			defer prog.Stop()

			prog.SetStage("loading knowledge vaults")
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			vaults, err := resolveRuntimeKBVaults(deps)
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
			for i, v := range selected {
				prog.Update(i, len(selected), "indexing vault "+v.ID())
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
			prog.Stop()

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
	return syncCmd
}

func (a *app) newKBSearchCmd() *cobra.Command {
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

			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			if strings.TrimSpace(searchVaultID) != "" {
				if _, filterErr := filterVaultProviders(vaults, searchVaultID); filterErr != nil {
					return filterErr
				}
			}

			searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, vaults...)
			searcher.SetCodeRoots(deps.cfg.CodeRoots()...)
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
	return searchCmd
}

func (a *app) newKBLintCmd() *cobra.Command {
	var (
		lintVaultID string
		staleDays   int
		remoteDrift bool
	)
	lintCmd := &cobra.Command{
		Use:   "lint",
		Short: "Audit knowledge vaults for broken wikilinks, invalid frontmatter, expired notes, and zero-hit zombies",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if staleDays <= 0 || staleDays > knowledge.MaxLintStaleDays {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("stale-days must be between 1 and %d", knowledge.MaxLintStaleDays))
			}

			ctx := cmd.Context()
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			selected, err := filterVaultProviders(vaults, lintVaultID)
			if err != nil {
				return err
			}

			lintOpts := []knowledge.LintOption{
				knowledge.WithLintVaults(selected...),
				knowledge.WithLintStaleDays(staleDays),
				knowledge.WithLintCodeRoots(deps.cfg.CodeRoots()...),
				knowledge.WithLintCodeDriftSeverity(deps.cfg.Knowledge.Lint.EffectiveCodeDriftSeverity()),
				knowledge.WithLintIgnoreCodePrefixes(deps.cfg.Knowledge.Lint.IgnoreCodePrefixes...),
			}
			var remoteInvWarnings []string
			if remoteDrift && len(deps.cfg.RemoteNodes) > 0 {
				remoteFiles, warns := collectRemoteRepoInventories(ctx, deps)
				remoteInvWarnings = warns
				if len(remoteFiles) > 0 {
					lintOpts = append(lintOpts, knowledge.WithLintRemoteFiles(remoteFiles))
				}
			}
			linter := knowledge.NewLinter(deps.store, lintOpts...)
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
			if len(remoteInvWarnings) > 0 {
				payload["remote_inventory_warnings"] = remoteInvWarnings
			}
			if report.VaultID != "" {
				payload[jsonKeyVaultID] = report.VaultID
			}
			return response.OK(ctx, payload)
		},
	}
	lintCmd.Flags().StringVar(&lintVaultID, flagVault, "", "Optional vault ID to lint (defaults to all configured vaults)")
	lintCmd.Flags().IntVar(&staleDays, "stale-days", knowledge.DefaultLintStaleDays, "Age threshold in days with zero retrieval hits before flagging zombie notes")
	lintCmd.Flags().BoolVar(&remoteDrift, "remote-drift", false, "Query configured remote_nodes via repo.inventory to check cross-machine code_drift")
	return lintCmd
}

func (a *app) loadKBDeps(ctx context.Context) (*runtimeDeps, error) {
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		return nil, err
	}
	if !deps.cfg.Knowledge.Enabled {
		deps.close()
		return nil, knowledgeDisabledError()
	}
	return deps, nil
}

func resolveRuntimeKBVaults(deps *runtimeDeps) ([]knowledge.VaultProvider, error) {
	if deps == nil || deps.Container == nil {
		return nil, nil
	}
	return deps.Container.ResolveKBVaults()
}

func knowledgeDisabledError() error {
	return errcode.ErrConfigInvalid.
		WithMsg(errMsgKnowledgeDisabled).
		WithHint(errHintKnowledgeDisabled)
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

func collectRemoteRepoInventories(ctx context.Context, deps *runtimeDeps) (map[string][]string, []string) {
	if deps == nil || deps.cfg == nil || len(deps.cfg.RemoteNodes) == 0 {
		return nil, nil
	}
	filesByProject := make(map[string][]string)
	var warnings []string
	for nodeName, nodeCfg := range deps.cfg.RemoteNodes {
		if strings.TrimSpace(nodeCfg.Host) == "" {
			continue
		}
		var targets []node.RepoInventoryTarget
		for repoName, repoCfg := range deps.cfg.Repos {
			if p := strings.TrimSpace(repoCfg.Path); p != "" && strings.HasPrefix(p, "/") {
				targets = append(targets, node.RepoInventoryTarget{
					Project:  repoName,
					RepoPath: p,
				})
			}
		}
		if len(targets) == 0 {
			for _, root := range nodeCfg.EffectiveRepoRoots() {
				if clean := strings.TrimSpace(root); clean != "" {
					targets = append(targets, node.RepoInventoryTarget{
						Project:  nodeName,
						RepoPath: clean,
					})
				}
			}
		}
		if len(targets) == 0 {
			continue
		}
		cli, err := node.NewClient(nodeName, nodeCfg)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("node %s init failed: %v", nodeName, err))
			continue
		}
		inv, invErr := cli.RepoInventory(ctx, node.RepoInventoryParams{Targets: targets})
		_ = cli.Close()
		if invErr != nil {
			warnings = append(warnings, fmt.Sprintf("node %s repo.inventory failed: %v", nodeName, invErr))
			continue
		}
		for proj, pInv := range inv.Projects {
			if len(pInv.Files) > 0 {
				filesByProject[proj] = append(filesByProject[proj], pInv.Files...)
			}
		}
	}
	return filesByProject, warnings
}

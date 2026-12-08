package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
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
				return knowledgeDisabledError()
			}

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
				return knowledgeDisabledError()
			}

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
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}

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

	var (
		draftsVaultID string
		draftsStatus  string
		draftsLimit   int
	)
	draftsCmd := &cobra.Command{
		Use:   "drafts",
		Short: "List governed knowledge draft proposals and their approval status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}

			if strings.TrimSpace(draftsVaultID) != "" {
				vaults, buildErr := resolveRuntimeKBVaults(deps)
				if buildErr != nil {
					return buildErr
				}
				if _, filterErr := filterVaultProviders(vaults, draftsVaultID); filterErr != nil {
					return filterErr
				}
			}

			items, err := deps.store.ListKBDrafts(ctx, strings.TrimSpace(draftsVaultID), strings.TrimSpace(draftsStatus), draftsLimit)
			if err != nil {
				return err
			}
			if items == nil {
				items = []store.KBDraft{}
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	draftsCmd.Flags().StringVar(&draftsVaultID, flagVault, "", "Optional vault ID filter")
	draftsCmd.Flags().StringVar(&draftsStatus, "status", "", "Optional draft status filter: pending_review | promoted | rejected | superseded")
	draftsCmd.Flags().IntVar(&draftsLimit, "limit", 50, "Maximum draft rows to return")

	var (
		promoteTarget     string
		promoteActor      string
		promoteExpectedFP string
		promoteOverwrite  bool
	)
	promoteCmd := &cobra.Command{
		Use:   "promote <draft-id>",
		Short: "Approve and atomically promote a pending knowledge draft to published_dir",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}

			draft, err := deps.store.GetKBDraft(ctx, args[0])
			if err != nil {
				return err
			}

			if trimmedTarget := strings.TrimSpace(promoteTarget); trimmedTarget != "" {
				normTarget, normErr := knowledge.NormalizeRelPath(trimmedTarget)
				if normErr != nil {
					return normErr
				}
				if draft.ApprovalID != "" && draft.TargetRelPath != "" && normTarget != draft.TargetRelPath {
					return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("requested target %q does not match approved draft target %q", normTarget, draft.TargetRelPath))
				}
				promoteTarget = normTarget
			}

			if draft.ApprovalID != "" {
				var meta map[string]string
				if fp := strings.TrimSpace(promoteExpectedFP); fp != "" {
					meta = map[string]string{expectedFingerprintMeta: fp}
				}
				if promoteOverwrite {
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta["allow_overwrite"] = metaValueTrue
				}
				if !cmd.Flags().Changed("actor") {
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta[guard.MetaTrustedControlPlane] = metaValueTrue
					ctx = kernel.WithTrustedControlPlane(ctx)
				}
				eng := deps.newEngine()
				out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
					ApprovalID: draft.ApprovalID,
					Action:     "approve",
					ActorID:    promoteActor,
					Channel:    "cli",
					Metadata:   meta,
				})
				if actErr != nil {
					return actErr
				}
				if refreshed, getErr := deps.store.GetKBDraft(ctx, draft.ID); getErr == nil {
					draft = refreshed
				}
				return response.OK(ctx, map[string]any{
					"draft_id":        draft.ID,
					jsonKeyApprovalID: draft.ApprovalID,
					jsonKeyVaultID:    draft.VaultID,
					"draft_rel_path":  draft.DraftRelPath,
					"target_rel_path": draft.TargetRelPath,
					"status":          draft.Status,
					"draft":           draft,
					"outcome":         out,
				})
			}

			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, nil, syncer, vaults...)
			res, err := gov.PromoteDraft(ctx, knowledge.PromoteRequest{
				DraftID:        draft.ID,
				VaultID:        draft.VaultID,
				TargetRelPath:  promoteTarget,
				ActorID:        promoteActor,
				AllowOverwrite: promoteOverwrite,
			})
			if err != nil {
				return err
			}
			if refreshed, getErr := deps.store.GetKBDraft(ctx, draft.ID); getErr == nil {
				draft = refreshed
			}
			return response.OK(ctx, map[string]any{
				"draft_id":        draft.ID,
				jsonKeyApprovalID: draft.ApprovalID,
				jsonKeyVaultID:    res.VaultID,
				"draft_rel_path":  res.DraftRelPath,
				"target_rel_path": res.TargetRelPath,
				"status":          draft.Status,
				"rewritten_files": res.RewrittenFiles,
				"deep_link":       res.DeepLink,
				"draft":           draft,
				"result":          res,
			})
		},
	}
	promoteCmd.Flags().StringVar(&promoteTarget, "target", "", "Optional published target relative path (must match approval target when governed)")
	promoteCmd.Flags().StringVar(&promoteActor, "actor", defaultCLIKBActor, "Operator ID checked against owner_ids whitelist")
	promoteCmd.Flags().StringVar(&promoteExpectedFP, expectedFingerprintFlag, "", "Optional expected target_fingerprint to guard against target drift")
	promoteCmd.Flags().BoolVar(&promoteOverwrite, "overwrite", false, "Allow overwriting an existing file at target_rel_path")

	var (
		archiveVaultID string
		archiveActor   string
	)
	archiveCmd := &cobra.Command{
		Use:   "archive <rel-path>",
		Short: "Mark a knowledge note archived in frontmatter and refresh the search index",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}

			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, nil, syncer, vaults...)
			res, err := gov.ArchiveNote(ctx, archiveVaultID, args[0], archiveActor)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				jsonKeyVaultID: res.VaultID,
				"rel_path":     res.RelPath,
				"status":       res.Status,
				"ref":          res.Ref,
				"mode":         res.Mode,
				"deep_link":    res.DeepLink,
				"writeback":    res.Writeback,
			})
		},
	}
	archiveCmd.Flags().StringVar(&archiveVaultID, flagVault, "", "Optional vault ID (defaults when a single vault is configured)")
	archiveCmd.Flags().StringVar(&archiveActor, "actor", defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")

	var (
		indexVaultID string
		indexActor   string
	)
	indexCmd := &cobra.Command{
		Use:   "index",
		Short: "Generate or update the compact _index.md catalog of active published notes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}
			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			selected, err := filterVaultProviders(vaults, indexVaultID)
			if err != nil {
				return err
			}

			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, nil, syncer, vaults...)
			results := make([]knowledge.IndexResult, 0, len(selected))
			totalEntries := 0
			for _, v := range selected {
				res, idxErr := gov.GenerateIndex(ctx, v.ID(), indexActor)
				if idxErr != nil {
					return idxErr
				}
				results = append(results, res)
				totalEntries += res.EntryCount
			}
			payload := map[string]any{
				"vault_count":    len(results),
				"vaults":         results,
				"index_rel_path": knowledge.CatalogIndexRelPath,
				"entry_count":    totalEntries,
			}
			if len(results) == 1 {
				payload[jsonKeyVaultID] = results[0].VaultID
			}
			return response.OK(ctx, payload)
		},
	}
	indexCmd.Flags().StringVar(&indexVaultID, flagVault, "", "Optional vault ID (defaults to all configured vaults)")
	indexCmd.Flags().StringVar(&indexActor, "actor", defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")

	var (
		supersedeBy      string
		supersedeVaultID string
		supersedeActor   string
	)
	supersedeCmd := &cobra.Command{
		Use:   "supersede <old-rel-path>",
		Short: "Mark <old-rel-path> superseded by --by <new-rel-path> and rewrite active [[wikilinks]]",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(supersedeBy) == "" {
				return errcode.ErrParamMissing.WithMsg("--by <new-rel-path> is required")
			}
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}
			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, nil, syncer, vaults...)
			res, err := gov.SupersedeNote(ctx, supersedeVaultID, args[0], supersedeBy, supersedeActor)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				jsonKeyVaultID:    res.VaultID,
				"old_rel_path":    res.OldRelPath,
				"new_rel_path":    res.NewRelPath,
				"status":          res.Status,
				"superseded_by":   res.SupersededBy,
				"rewritten_files": res.RewrittenFiles,
				"ref":             res.Ref,
				"mode":            res.Mode,
				"deep_link":       res.DeepLink,
				"writeback":       res.Writeback,
			})
		},
	}
	supersedeCmd.Flags().StringVar(&supersedeBy, "by", "", "Replacement note relative path")
	supersedeCmd.Flags().StringVar(&supersedeVaultID, flagVault, "", "Optional vault ID (defaults when a single vault is configured)")
	supersedeCmd.Flags().StringVar(&supersedeActor, "actor", defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")

	var (
		dftSummary string
		dftVaultID string
	)
	draftFromTaskCmd := &cobra.Command{
		Use:   "draft-from-task <task-id>",
		Short: "Curate a secret-redacted knowledge draft from a resolved task without auto-publishing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}
			task, err := deps.store.GetTask(ctx, args[0])
			if err != nil {
				return err
			}
			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			selected, err := filterVaultProviders(vaults, dftVaultID)
			if err != nil {
				return err
			}
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, selected...)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, searcher, syncer, selected...)
			res, err := gov.CurateFromResolvedTask(ctx, task, dftSummary)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"task_id":         task.ID,
				"draft_id":        res.DraftID,
				jsonKeyVaultID:    res.VaultID,
				"draft_rel_path":  res.DraftRelPath,
				"target_rel_path": res.TargetRelPath,
				jsonKeyApprovalID: res.ApprovalID,
				"status":          res.Status,
				"overlap":         res.Overlap,
			})
		},
	}
	draftFromTaskCmd.Flags().StringVar(&dftSummary, "summary", "", "Optional resolution summary redacted before writing draft")
	draftFromTaskCmd.Flags().StringVar(&dftVaultID, flagVault, "", "Optional target vault ID")

	var (
		gradVaultID string
		gradNote    string
		gradMinHits int
		gradActor   string
	)
	graduateCmd := &cobra.Command{
		Use:   "graduate",
		Short: "Queue Rule-of-Three published notes for human-approved graduation to L1 SKILL.md packs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if gradMinHits <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--min-hits must be >= 1")
			}
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !deps.cfg.Knowledge.Enabled {
				return knowledgeDisabledError()
			}
			vaults, err := resolveRuntimeKBVaults(deps)
			if err != nil {
				return err
			}
			if strings.TrimSpace(gradVaultID) != "" {
				if _, filterErr := filterVaultProviders(vaults, gradVaultID); filterErr != nil {
					return filterErr
				}
			}
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, vaults...)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, searcher, syncer, vaults...)
			gov.SetPluginsDir(deps.cfg.Workspace.PluginsDir)
			plan, err := gov.QueueGraduations(ctx, knowledge.GraduateRequest{
				VaultID:     gradVaultID,
				NoteRelPath: gradNote,
				MinHits:     gradMinHits,
				PluginsDir:  deps.cfg.Workspace.PluginsDir,
				ActorID:     gradActor,
			})
			if err != nil {
				return err
			}
			payload := map[string]any{
				"min_hits": plan.MinHits,
				"count":    len(plan.Queued),
				"queued":   plan.Queued,
			}
			if plan.VaultID != "" {
				payload[jsonKeyVaultID] = plan.VaultID
			}
			return response.OK(ctx, payload)
		},
	}
	graduateCmd.Flags().StringVar(&gradVaultID, flagVault, "", "Optional vault ID filter")
	graduateCmd.Flags().StringVar(&gradNote, "note", "", "Optional explicit published note relative path to graduate")
	graduateCmd.Flags().IntVar(&gradMinHits, "min-hits", knowledge.DefaultGraduateMinHits, "Minimum distinct request_id hit threshold (Rule-of-Three default 3)")
	graduateCmd.Flags().StringVar(&gradActor, "actor", defaultCLIKBActor, "Operator ID recorded on queued approval audit")

	kbCmd.AddCommand(syncCmd, searchCmd, lintCmd, draftsCmd, promoteCmd, archiveCmd, indexCmd, supersedeCmd, draftFromTaskCmd, graduateCmd)
	return kbCmd
}

func resolveRuntimeKBVaults(deps *runtimeDeps) ([]knowledge.VaultProvider, error) {
	if deps != nil && deps.kbVaults != nil {
		return deps.kbVaults, nil
	}
	if deps == nil || deps.cfg == nil {
		return nil, nil
	}
	vaults, _, err := knowledge.BuildVaults(deps.cfg.Knowledge, buildGitVaultOptions(deps.cfg, deps.store)...)
	return vaults, err
}

func knowledgeDisabledError() error {
	return errcode.ErrConfigInvalid.
		WithMsg(errMsgKnowledgeDisabled).
		WithHint(errHintKnowledgeDisabled)
}

type kernelKBPromoterAdapter struct {
	gov        *knowledge.Governor
	pluginsDir string
}

func (a *kernelKBPromoterAdapter) VerifyDraft(ctx context.Context, req kernel.KBPromoteRequest) error {
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" {
		pluginsDir = a.pluginsDir
	}
	return a.gov.VerifyDraft(ctx, knowledge.PromoteRequest{
		ApprovalID:        req.ApprovalID,
		TargetFingerprint: req.TargetFingerprint,
		ActorID:           req.ActorID,
		VaultID:           req.VaultID,
		DraftID:           req.DraftID,
		DraftRelPath:      req.DraftRelPath,
		TargetRelPath:     req.TargetRelPath,
		DraftSHA256:       req.DraftSHA256,
		AllowOverwrite:    req.AllowOverwrite,
		SelectedOption:    req.SelectedOption,
		ArchiveMode:       req.ArchiveMode,
		KBDir:             req.KBDir,
		RunbooksDir:       req.RunbooksDir,
		PluginsDir:        pluginsDir,
		TargetSkill:       req.TargetSkill,
		TargetRefFile:     req.TargetRefFile,
	})
}

func (a *kernelKBPromoterAdapter) Promote(ctx context.Context, req kernel.KBPromoteRequest) (kernel.KBPromoteResult, error) {
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" {
		pluginsDir = a.pluginsDir
	}
	res, err := a.gov.PromoteDraft(ctx, knowledge.PromoteRequest{
		ApprovalID:        req.ApprovalID,
		TargetFingerprint: req.TargetFingerprint,
		ActorID:           req.ActorID,
		VaultID:           req.VaultID,
		DraftID:           req.DraftID,
		DraftRelPath:      req.DraftRelPath,
		TargetRelPath:     req.TargetRelPath,
		DraftSHA256:       req.DraftSHA256,
		AllowOverwrite:    req.AllowOverwrite,
		SelectedOption:    req.SelectedOption,
		ArchiveMode:       req.ArchiveMode,
		KBDir:             req.KBDir,
		RunbooksDir:       req.RunbooksDir,
		PluginsDir:        pluginsDir,
		TargetSkill:       req.TargetSkill,
		TargetRefFile:     req.TargetRefFile,
	})
	if err != nil {
		return kernel.KBPromoteResult{}, err
	}
	return kernel.KBPromoteResult{
		DraftID:        res.DraftID,
		VaultID:        res.VaultID,
		DraftRelPath:   res.DraftRelPath,
		TargetRelPath:  res.TargetRelPath,
		Status:         res.Status,
		ArchiveMode:    res.ArchiveMode,
		TargetSkill:    res.TargetSkill,
		SkillRefPath:   res.SkillRefPath,
		RewrittenFiles: res.RewrittenFiles,
		Ref:            res.Ref,
		Mode:           res.Mode,
		DeepLink:       res.DeepLink,
	}, nil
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

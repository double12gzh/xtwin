package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newKBDraftsCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
	return draftsCmd
}

func (a *app) newKBPromoteCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
				ctx, meta := buildApprovalActionMeta(ctx, cmd, promoteExpectedFP)
				if promoteOverwrite {
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta["allow_overwrite"] = metaValueTrue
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
	promoteCmd.Flags().StringVar(&promoteActor, flagActor, defaultCLIKBActor, "Operator ID checked against owner_ids whitelist")
	promoteCmd.Flags().StringVar(&promoteExpectedFP, expectedFingerprintFlag, "", "Optional expected target_fingerprint to guard against target drift")
	promoteCmd.Flags().BoolVar(&promoteOverwrite, "overwrite", false, "Allow overwriting an existing file at target_rel_path")
	return promoteCmd
}

func (a *app) newKBArchiveCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
	archiveCmd.Flags().StringVar(&archiveActor, flagActor, defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")
	return archiveCmd
}

func (a *app) newKBIndexCmd() *cobra.Command {
	var (
		indexVaultID string
		indexActor   string
	)
	indexCmd := &cobra.Command{
		Use:   "index",
		Short: "Generate or update the compact _index.md catalog of active published notes",
		RunE: func(cmd *cobra.Command, _ []string) error {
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
	indexCmd.Flags().StringVar(&indexActor, flagActor, defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")
	return indexCmd
}

func (a *app) newKBSupersedeCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
	supersedeCmd.Flags().StringVar(&supersedeActor, flagActor, defaultCLIKBActor, "Operator ID recorded in vault mutation metadata")
	return supersedeCmd
}

func (a *app) newKBDraftFromTaskCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
	return draftFromTaskCmd
}

func (a *app) newKBGraduateCmd() *cobra.Command {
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
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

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
	graduateCmd.Flags().StringVar(&gradActor, flagActor, defaultCLIKBActor, "Operator ID recorded on queued approval audit")
	return graduateCmd
}

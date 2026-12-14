package cli

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newKBSkillDraftsCmd() *cobra.Command {
	sdCmd := &cobra.Command{
		Use:   "skill-drafts",
		Short: "Propose, list, approve, or reject direct L1 skill-draft approvals",
	}
	sdCmd.AddCommand(
		a.newKBSkillDraftsListCmd(),
		a.newKBSkillDraftsProposeCmd(),
		a.newKBSkillDraftsApproveCmd(),
		a.newKBSkillDraftsRejectCmd(),
	)
	return sdCmd
}

func (a *app) newKBSkillDraftsListCmd() *cobra.Command {
	var (
		status string
		limit  int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List direct and graduated L1 skill-draft approval records",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			normStatus := strings.ToLower(strings.TrimSpace(status))
			if normStatus == "all" {
				normStatus = ""
			}
			items, err := deps.store.ListApprovals(ctx, normStatus, limit)
			if err != nil {
				return err
			}

			type skillDraftItem struct {
				ApprovalID    string `json:"approval_id"`
				Status        string `json:"status"`
				Subject       string `json:"subject"`
				TargetSkill   string `json:"target_skill,omitempty"`
				TargetRefFile string `json:"target_ref_file,omitempty"`
				CreatedAt     string `json:"created_at"`
			}
			filtered := make([]skillDraftItem, 0)
			for _, apr := range items {
				if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindKBGraduate) {
					continue
				}
				var payload store.ApprovalPayload
				_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
				filtered = append(filtered, skillDraftItem{
					ApprovalID:    apr.ID,
					Status:        apr.Status,
					Subject:       apr.Subject,
					TargetSkill:   guard.NonEmpty(payload.Metadata[knowledge.ApprovalMetaTargetSkill], payload.Metadata[store.ApprovalMetaPackSlug]),
					TargetRefFile: payload.Metadata[knowledge.ApprovalMetaTargetRefFile],
					CreatedAt:     apr.CreatedAt,
				})
			}
			return response.OK(ctx, map[string]any{
				"count": len(filtered),
				"items": filtered,
			})
		},
	}
	cmd.Flags().StringVar(&status, "status", store.ApprovalPending, "Filter status: pending | approved | rejected | all")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum approvals to scan")
	return cmd
}

func (a *app) newKBSkillDraftsProposeCmd() *cobra.Command {
	var (
		skillName string
		title     string
		body      string
		bodyFile  string
		refFile   string
		actor     string
		taskID    string
		sourceRef string
	)
	cmd := &cobra.Command{
		Use:   "propose",
		Short: "Queue a direct skill draft approval targeting SKILL.md or references/<file>.md",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rawBody := strings.TrimSpace(body)
			if strings.TrimSpace(bodyFile) != "" {
				data, readErr := os.ReadFile(strings.TrimSpace(bodyFile))
				if readErr != nil {
					return errcode.ErrParamInvalid.WithMsg("failed reading --file").Wrap(readErr)
				}
				rawBody = string(data)
			}
			if rawBody == "" {
				return errcode.ErrParamMissing.WithMsg("either --body or --file is required")
			}

			ctx := cmd.Context()
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			vaults, _ := resolveRuntimeKBVaults(deps)
			syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
			searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, vaults...)
			gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, searcher, syncer, vaults...)
			gov.SetPluginsDir(deps.cfg.Workspace.PluginsDir)

			res, err := gov.ProposeSkillDraft(ctx, knowledge.SkillDraftRequest{
				SkillName:     skillName,
				Title:         title,
				Body:          rawBody,
				ReferenceFile: refFile,
				Actor:         actor,
				SourceTaskID:  taskID,
				SourceRef:     sourceRef,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"skill_draft": res,
			})
		},
	}
	cmd.Flags().StringVar(&skillName, "skill", "", "Target skill pack slug (required unless derived from --title)")
	cmd.Flags().StringVar(&title, "title", "", "Short title / summary for the proposed skill draft")
	cmd.Flags().StringVar(&body, "body", "", "Markdown body (or full SKILL.md with YAML frontmatter)")
	cmd.Flags().StringVar(&bodyFile, "file", "", "Path to a local Markdown file containing the skill draft content")
	cmd.Flags().StringVar(&refFile, "reference", "", "Optional target filename inside skills/<skill>/references/<file>.md")
	cmd.Flags().StringVar(&actor, flagActor, defaultCLIKBActor, "Operator ID recorded in audit")
	cmd.Flags().StringVar(&taskID, "task-id", "", "Optional originating XTwin task ID")
	cmd.Flags().StringVar(&sourceRef, "source-ref", "", "Optional originating external reference")
	return cmd
}

func (a *app) newKBSkillDraftsApproveCmd() *cobra.Command {
	var (
		actor          string
		allowOverwrite bool
	)
	cmd := &cobra.Command{
		Use:   "approve <APR-NNN>",
		Short: "Approve and materialize a skill-draft approval into workspace plugins_dir",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			apr, err := deps.store.GetApproval(ctx, strings.TrimSpace(args[0]))
			if err != nil {
				return err
			}
			if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindKBGraduate) {
				return errcode.ErrParamInvalid.WithMsg("approval is not a skill-draft / kb_graduate record")
			}

			var payload store.ApprovalPayload
			_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
			selectedOption := ""
			if len(payload.Options) > 0 {
				selectedOption = payload.Options[0]
			}
			ctx, meta := buildApprovalActionMeta(ctx, cmd, "")
			if allowOverwrite {
				meta["allow_overwrite"] = guard.MetaFlagTrue
			}

			eng := deps.newEngine()
			out, err := eng.HandleAction(ctx, sdk.ActionEvent{
				ApprovalID:     apr.ID,
				Action:         sdk.ApprovalActionApprove,
				ActorID:        actor,
				Channel:        guard.ControlChannelCLI,
				SelectedOption: selectedOption,
				Metadata:       meta,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"outcome": out})
		},
	}
	cmd.Flags().StringVar(&actor, flagActor, defaultCLIKBActor, "Operator ID recorded in audit")
	cmd.Flags().BoolVar(&allowOverwrite, "overwrite", false, "Allow overwriting an existing skill pack directory")
	return cmd
}

func (a *app) newKBSkillDraftsRejectCmd() *cobra.Command {
	var (
		actor  string
		reason string
	)
	cmd := &cobra.Command{
		Use:   "reject <APR-NNN>",
		Short: "Reject a pending skill-draft approval",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadKBDeps(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			apr, err := deps.store.GetApproval(ctx, strings.TrimSpace(args[0]))
			if err != nil {
				return err
			}
			if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindKBGraduate) {
				return errcode.ErrParamInvalid.WithMsg("approval is not a skill-draft / kb_graduate record")
			}

			ctx, meta := buildApprovalActionMeta(ctx, cmd, "")
			if strings.TrimSpace(reason) != "" {
				meta["reason"] = strings.TrimSpace(reason)
			}
			eng := deps.newEngine()
			out, err := eng.HandleAction(ctx, sdk.ActionEvent{
				ApprovalID: apr.ID,
				Action:     sdk.ApprovalActionReject,
				ActorID:    actor,
				Channel:    guard.ControlChannelCLI,
				Metadata:   meta,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"outcome": out})
		},
	}
	cmd.Flags().StringVar(&actor, flagActor, defaultCLIKBActor, "Operator ID recorded in audit")
	cmd.Flags().StringVar(&reason, "reason", "", "Optional rejection reason")
	return cmd
}

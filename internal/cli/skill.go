package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newSkillCmd() *cobra.Command {
	skillCmd := &cobra.Command{
		Use:   "skill",
		Short: "Inspect and install built-in XTwin agent skills (xtwin-setup, xtwin-ops)",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List built-in XTwin agent skills embedded in this binary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := skills.List()
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), map[string]any{
				"count":  len(items),
				"skills": items,
			})
		},
	}

	var (
		installTarget string
		installDir    string
		installNames  []string
		installForce  bool
		installDryRun bool
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install or update built-in XTwin skills into an agent skills directory",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDir, err := skills.ResolveTargetDir(installTarget, installDir)
			if err != nil {
				return err
			}
			rep, err := skills.Install(skills.InstallOptions{
				TargetDir: targetDir,
				Names:     installNames,
				DryRun:    installDryRun,
				Force:     installForce,
			})
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), map[string]any{
				"target_dir": rep.TargetDir,
				"dry_run":    rep.DryRun,
				"count":      len(rep.Items),
				"items":      rep.Items,
			})
		},
	}
	installCmd.Flags().StringVar(&installTarget, "target", skills.DefaultTarget, "Preset target directory: agents (~/.agents/skills), claude (~/.claude/skills), pi (~/.pi/agent/skills), codex (~/.codex/skills), cursor (~/.cursor/skills)")
	installCmd.Flags().StringVar(&installDir, "dir", "", "Explicit target directory override (overrides --target)")
	installCmd.Flags().StringSliceVar(&installNames, "skill", nil, "Specific skill name(s) to install (defaults to all bundled skills)")
	installCmd.Flags().BoolVar(&installForce, "force", false, "Overwrite matching or symlinked destination directories")
	installCmd.Flags().BoolVar(&installDryRun, "dry-run", false, "Preview changes without writing files")

	var (
		statusTarget string
		statusDir    string
		statusNames  []string
	)
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether installed skills match the built-in skills in this binary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDir, err := skills.ResolveTargetDir(statusTarget, statusDir)
			if err != nil {
				return err
			}
			rep, err := skills.Status(targetDir, statusNames)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), map[string]any{
				"target_dir": rep.TargetDir,
				"count":      len(rep.Items),
				"items":      rep.Items,
			})
		},
	}
	statusCmd.Flags().StringVar(&statusTarget, "target", skills.DefaultTarget, "Preset target directory: agents, claude, pi, codex, cursor")
	statusCmd.Flags().StringVar(&statusDir, "dir", "", "Explicit target directory override (overrides --target)")
	statusCmd.Flags().StringSliceVar(&statusNames, "skill", nil, "Specific skill name(s) to check (defaults to all bundled skills)")

	var (
		uninstallTarget string
		uninstallDir    string
		uninstallNames  []string
		uninstallDryRun bool
	)
	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove installed built-in XTwin skills from an agent skills directory",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDir, err := skills.ResolveTargetDir(uninstallTarget, uninstallDir)
			if err != nil {
				return err
			}
			rep, err := skills.Uninstall(targetDir, uninstallNames, uninstallDryRun)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), map[string]any{
				"target_dir": rep.TargetDir,
				"dry_run":    rep.DryRun,
				"count":      len(rep.Items),
				"items":      rep.Items,
			})
		},
	}
	uninstallCmd.Flags().StringVar(&uninstallTarget, "target", skills.DefaultTarget, "Preset target directory: agents, claude, pi, codex, cursor")
	uninstallCmd.Flags().StringVar(&uninstallDir, "dir", "", "Explicit target directory override (overrides --target)")
	uninstallCmd.Flags().StringSliceVar(&uninstallNames, "skill", nil, "Specific skill name(s) to uninstall (defaults to all bundled skills)")
	uninstallCmd.Flags().BoolVar(&uninstallDryRun, "dry-run", false, "Preview removals without deleting directories")

	var (
		syncTargets []string
		syncDir     string
		syncDryRun  bool
		syncVerify  bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Validate and atomically sync workspace L1 skill packs into local agent skill directories",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			rep, syncErr := skills.SyncWorkspacePacks(skills.PackSyncOptions{
				PluginsDir: cfg.Workspace.PluginsDir,
				Targets:    syncTargets,
				CustomDir:  syncDir,
				DryRun:     syncDryRun,
				VerifyOnly: syncVerify,
			})
			toPayload := func(r *skills.PackSyncReport) map[string]any {
				return map[string]any{
					"dry_run":            r.DryRun,
					"verify_only":        r.VerifyOnly,
					"pack_count":         r.PackCount,
					"targets":            r.Targets,
					"updated_count":      r.UpdatedCount,
					"unchanged_count":    r.UnchangedCount,
					"removed_count":      r.RemovedCount,
					"drift_count":        r.DriftCount,
					"frontmatter_errors": r.FrontmatterErrors,
					"items":              r.Items,
				}
			}
			if syncErr != nil {
				if rep != nil {
					_ = response.OK(cmd.Context(), toPayload(rep))
				}
				return syncErr
			}
			if syncVerify && rep.DriftCount > 0 {
				_ = response.OK(cmd.Context(), toPayload(rep))
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("skill sync verify detected %d drifted file(s)", rep.DriftCount))
			}
			return response.OK(cmd.Context(), toPayload(rep))
		},
	}
	syncCmd.Flags().StringSliceVar(&syncTargets, "target", []string{skills.DefaultTarget}, "Preset target directories: agents, claude, pi, codex, cursor")
	syncCmd.Flags().StringVar(&syncDir, "dir", "", "Explicit target directory override (overrides --target)")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "Preview file sync without writing")
	syncCmd.Flags().BoolVar(&syncVerify, "verify", false, "Verify destination skill directories match workspace packs without writing")

	skillCmd.AddCommand(listCmd, installCmd, statusCmd, uninstallCmd, syncCmd)
	return skillCmd
}

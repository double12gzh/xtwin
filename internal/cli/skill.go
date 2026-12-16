package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const skillTargetFlagUsage = "Preset target directory: agents (~/.agents/skills), claude (~/.claude/skills), pi (~/.pi/agent/skills), codex (~/.codex/skills), cursor (~/.cursor/skills), or all"

func (a *app) newSkillCmd() *cobra.Command {
	skillCmd := &cobra.Command{
		Use:   "skill",
		Short: "Inspect, install, and sync built-in XTwin agent skills and workspace L1 skill packs",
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
		installTargets []string
		installDir     string
		installNames   []string
		installForce   bool
		installDryRun  bool
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install or update built-in XTwin skills into one or more agent skills directories",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDirs, err := skills.ResolveTargetDirs(installTargets, installDir)
			if err != nil {
				return err
			}
			var items []skills.SkillInstallItem
			for _, targetDir := range targetDirs {
				rep, instErr := skills.Install(skills.InstallOptions{
					TargetDir: targetDir,
					Names:     installNames,
					DryRun:    installDryRun,
					Force:     installForce,
				})
				if instErr != nil {
					return instErr
				}
				items = append(items, rep.Items...)
			}
			return response.OK(cmd.Context(), buildMultiTargetSkillPayload(targetDirs, items, &installDryRun))
		},
	}
	installCmd.Flags().StringSliceVar(&installTargets, "target", []string{skills.DefaultTarget}, skillTargetFlagUsage)
	installCmd.Flags().StringVar(&installDir, "dir", "", "Explicit target directory override (overrides --target)")
	installCmd.Flags().StringSliceVar(&installNames, "skill", nil, "Specific skill name(s) to install (defaults to all bundled skills)")
	installCmd.Flags().BoolVar(&installForce, "force", false, "Overwrite matching or symlinked destination directories")
	installCmd.Flags().BoolVar(&installDryRun, "dry-run", false, "Preview changes without writing files")

	var (
		statusTargets []string
		statusDir     string
		statusNames   []string
	)
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether installed skills match the built-in skills in this binary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDirs, err := skills.ResolveTargetDirs(statusTargets, statusDir)
			if err != nil {
				return err
			}
			var items []skills.SkillStatusItem
			for _, targetDir := range targetDirs {
				rep, stErr := skills.Status(targetDir, statusNames)
				if stErr != nil {
					return stErr
				}
				items = append(items, rep.Items...)
			}
			return response.OK(cmd.Context(), buildMultiTargetSkillPayload(targetDirs, items, nil))
		},
	}
	statusCmd.Flags().StringSliceVar(&statusTargets, "target", []string{skills.DefaultTarget}, skillTargetFlagUsage)
	statusCmd.Flags().StringVar(&statusDir, "dir", "", "Explicit target directory override (overrides --target)")
	statusCmd.Flags().StringSliceVar(&statusNames, "skill", nil, "Specific skill name(s) to check (defaults to all bundled skills)")

	var (
		uninstallTargets []string
		uninstallDir     string
		uninstallNames   []string
		uninstallDryRun  bool
	)
	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove installed built-in XTwin skills from one or more agent skills directories",
		RunE: func(cmd *cobra.Command, _ []string) error {
			targetDirs, err := skills.ResolveTargetDirs(uninstallTargets, uninstallDir)
			if err != nil {
				return err
			}
			var items []skills.SkillUninstallItem
			for _, targetDir := range targetDirs {
				rep, unErr := skills.Uninstall(targetDir, uninstallNames, uninstallDryRun)
				if unErr != nil {
					return unErr
				}
				items = append(items, rep.Items...)
			}
			return response.OK(cmd.Context(), buildMultiTargetSkillPayload(targetDirs, items, &uninstallDryRun))
		},
	}
	uninstallCmd.Flags().StringSliceVar(&uninstallTargets, "target", []string{skills.DefaultTarget}, skillTargetFlagUsage)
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
	syncCmd.Flags().StringSliceVar(&syncTargets, "target", []string{skills.DefaultTarget}, skillTargetFlagUsage)
	syncCmd.Flags().StringVar(&syncDir, "dir", "", "Explicit target directory override (overrides --target)")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "Preview file sync without writing")
	syncCmd.Flags().BoolVar(&syncVerify, "verify", false, "Verify destination skill directories match workspace packs without writing")

	skillCmd.AddCommand(listCmd, installCmd, statusCmd, uninstallCmd, syncCmd)
	return skillCmd
}

func buildMultiTargetSkillPayload[T any](targetDirs []string, items []T, dryRun *bool) map[string]any {
	payload := map[string]any{
		"target_dir": strings.Join(targetDirs, ", "),
		"count":      len(items),
		"items":      items,
	}
	if len(targetDirs) > 1 {
		payload["targets"] = targetDirs
	}
	if dryRun != nil {
		payload["dry_run"] = *dryRun
	}
	return payload
}

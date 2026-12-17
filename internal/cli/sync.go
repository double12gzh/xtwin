package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/multica"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newSyncCmd() *cobra.Command {
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Synchronize declarative workspace manifests to an external orchestrator and verify drift",
	}

	var (
		filePath    string
		workspaceID string
		profile     string
		dryRun      bool
		applyFlag   bool
		liveFlag    bool
		snapshot    string
	)

	planCmd := &cobra.Command{
		Use:   "plan",
		Short: "Render a declarative SSOT orchestrator sync plan without remote side effects",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			wsRoot, orch, closeFn, err := a.resolveSyncContext(ctx, workspaceID, profile)
			if err != nil {
				return err
			}
			defer closeFn()

			bundle, err := orchsync.Load(wsRoot, filePath)
			if err != nil {
				return err
			}
			plan := orchsync.Plan(bundle, orch.SyncCapabilities())
			return response.OK(ctx, map[string]any{
				"orchestrator": orch.Name(),
				"workspace":    wsRoot,
				"plan":         plan,
			})
		},
	}
	planCmd.Flags().StringVar(&filePath, "file", "", "Optional path to orchestrator-sync.yaml (defaults to sync/orchestrator-sync.yaml)")

	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Run SSOT preflight and synchronize workspace definitions to the configured orchestrator",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			wsRoot, orch, closeFn, err := a.resolveSyncContext(ctx, workspaceID, profile)
			if err != nil {
				return err
			}
			defer closeFn()

			effectiveDryRun := !applyFlag || (cmd.Flags().Changed("dry-run") && dryRun)
			bundle, err := orchsync.Load(wsRoot, filePath)
			if err != nil {
				return err
			}
			res, err := orchsync.Apply(ctx, bundle, orch, orchsync.ApplyOptions{DryRun: effectiveDryRun})
			if err != nil {
				return err
			}
			payload := map[string]any{
				"orchestrator": orch.Name(),
				"workspace":    wsRoot,
				"result":       res,
			}
			if !res.OK {
				return emitPartialFailure(ctx, payload, "", errcode.ErrConfigInvalid.WithMsg("orchestrator sync failed"))
			}
			return response.OK(ctx, payload)
		},
	}
	applyCmd.Flags().StringVar(&filePath, "file", "", "Optional path to orchestrator-sync.yaml")
	applyCmd.Flags().BoolVar(&dryRun, "dry-run", true, "Preview sync plan without mutating remote orchestrator")
	applyCmd.Flags().BoolVar(&applyFlag, "apply", false, "Apply changes to live orchestrator CLI")
	applyCmd.Flags().StringVar(&workspaceID, "workspace-id", "", "Optional external orchestrator workspace ID override")
	applyCmd.Flags().StringVar(&profile, "profile", "", "Optional external orchestrator profile override")

	verifyCmd := &cobra.Command{
		Use:   "verify-drift",
		Short: "Verify SSOT consistency and optional remote snapshot/live orchestrator drift",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			wsRoot, orch, closeFn, err := a.resolveSyncContext(ctx, workspaceID, profile)
			if err != nil {
				return err
			}
			defer closeFn()

			var snap *sdk.RemoteSyncSnapshot
			if sPath := strings.TrimSpace(snapshot); sPath != "" {
				raw, readErr := os.ReadFile(filepath.Clean(sPath)) // #nosec G304 -- operator-supplied local snapshot path
				if readErr != nil {
					return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed reading snapshot %q", sPath)).Wrap(readErr)
				}
				var parsed sdk.RemoteSyncSnapshot
				if jErr := json.Unmarshal(raw, &parsed); jErr != nil {
					return errcode.ErrParamInvalid.WithMsg("invalid snapshot JSON").Wrap(jErr)
				}
				snap = &parsed
			}

			bundle, err := orchsync.Load(wsRoot, filePath)
			if err != nil {
				return err
			}
			rep, err := orchsync.VerifyDrift(ctx, bundle, orch, liveFlag, snap)
			if err != nil {
				return err
			}
			payload := map[string]any{
				"orchestrator": orch.Name(),
				"report":       rep,
			}
			if !rep.OK {
				return emitPartialFailure(ctx, payload, "", errcode.ErrConfigInvalid.WithMsg("orchestrator SSOT drift detected"))
			}
			return response.OK(ctx, payload)
		},
	}
	verifyCmd.Flags().StringVar(&filePath, "file", "", "Optional path to orchestrator-sync.yaml")
	verifyCmd.Flags().StringVar(&snapshot, "snapshot", "", "Optional JSON snapshot file of observed remote state")
	verifyCmd.Flags().BoolVar(&liveFlag, "live", false, "Collect live remote snapshot via external orchestrator CLI")
	verifyCmd.Flags().StringVar(&workspaceID, "workspace-id", "", "Optional external orchestrator workspace ID override")
	verifyCmd.Flags().StringVar(&profile, "profile", "", "Optional external orchestrator profile override")

	syncCmd.AddCommand(planCmd, applyCmd, verifyCmd)
	return syncCmd
}

func (a *app) resolveSyncContext(ctx context.Context, workspaceID, profile string) (wsRoot string, orch sdk.SyncTarget, closeFn func(), err error) {
	deps, err := a.loadRuntime(ctx)
	if err == nil && deps != nil {
		wsRoot = strings.TrimSpace(deps.cfg.WorkspaceRoot)
		if wsRoot == "" && a.workspaceDir != "" {
			wsRoot = a.workspaceDir
		}
		if wsRoot == "" {
			if wd, wdErr := os.Getwd(); wdErr == nil {
				wsRoot = wd
			}
		}
		wsID := strings.TrimSpace(workspaceID)
		prof := strings.TrimSpace(profile)
		if wsID == "" && prof == "" && deps.host != nil {
			if ex, ok := deps.host.ResolveExecutor("multica"); ok {
				if so, ok := ex.(sdk.SyncTarget); ok {
					return wsRoot, so, deps.close, nil
				}
			}
		}
		var mcCfg config.MulticaExecutorConfig
		if deps.cfg != nil && deps.cfg.Executors.Multica != nil {
			mcCfg = *deps.cfg.Executors.Multica
		}
		if wsID != "" {
			mcCfg.WorkspaceID = wsID
		}
		if prof != "" {
			mcCfg.Profile = prof
		}
		return wsRoot, multica.New(mcCfg), deps.close, nil
	}

	wsRoot = strings.TrimSpace(a.workspaceDir)
	if wsRoot == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			wsRoot = wd
		}
	}
	cfg, cfgErr := config.Load(wsRoot, a.configPath)
	if cfgErr != nil {
		return "", nil, func() {}, cfgErr
	}
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		wsRoot = cfg.WorkspaceRoot
	}
	var mcCfg config.MulticaExecutorConfig
	if cfg.Executors.Multica != nil {
		mcCfg = *cfg.Executors.Multica
	}
	if wsID := strings.TrimSpace(workspaceID); wsID != "" {
		mcCfg.WorkspaceID = wsID
	}
	if prof := strings.TrimSpace(profile); prof != "" {
		mcCfg.Profile = prof
	}
	return wsRoot, multica.New(mcCfg), func() {}, nil
}

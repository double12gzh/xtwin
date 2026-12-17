package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// syncScopeFlags holds per-invocation remote scope overrides shared by sync subcommands.
type syncScopeFlags struct {
	filePath    string
	workspaceID string
	profile     string
}

func (f *syncScopeFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.filePath, "file", "", "Optional path to orchestrator-sync.yaml (defaults to sync/orchestrator-sync.yaml)")
	cmd.Flags().StringVar(&f.workspaceID, "workspace-id", "", "Optional external orchestrator workspace ID override")
	cmd.Flags().StringVar(&f.profile, "profile", "", "Optional external orchestrator profile override")
}

// syncContext is a loaded manifest bound to the sync target resolved from its target_plugin.
type syncContext struct {
	wsRoot string
	bundle *orchsync.Bundle
	target sdk.SyncTarget
	close  func()
}

func (a *app) newSyncCmd() *cobra.Command {
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Synchronize declarative workspace manifests to an external orchestrator and verify drift",
	}
	syncCmd.AddCommand(a.newSyncPlanCmd(), a.newSyncApplyCmd(), a.newSyncVerifyCmd())
	return syncCmd
}

func (a *app) newSyncPlanCmd() *cobra.Command {
	var scope syncScopeFlags
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Render a declarative SSOT orchestrator sync plan without remote side effects",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			sc, err := a.resolveSyncContext(ctx, scope)
			if err != nil {
				return err
			}
			defer sc.close()
			return response.OK(ctx, map[string]any{
				"orchestrator": sc.target.Name(),
				"workspace":    sc.wsRoot,
				"plan":         orchsync.Plan(sc.bundle, sc.target.SyncCapabilities()),
			})
		},
	}
	scope.bind(cmd)
	return cmd
}

func (a *app) newSyncApplyCmd() *cobra.Command {
	var (
		scope           syncScopeFlags
		dryRun          bool
		applyFlag       bool
		skipUnsupported bool
	)
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Run SSOT preflight and synchronize declared fields to the manifest's target_plugin orchestrator",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			prog := a.startProgress("Syncing orchestrator")
			defer prog.Stop()

			prog.SetStage("loading sync manifest")
			sc, err := a.resolveSyncContext(ctx, scope)
			if err != nil {
				return err
			}
			defer sc.close()

			effectiveDryRun := !applyFlag || (cmd.Flags().Changed("dry-run") && dryRun)
			if effectiveDryRun {
				prog.SetStage("planning dry-run sync")
			} else {
				prog.SetStage("applying manifest to " + sc.target.Name())
			}
			res, err := orchsync.Apply(ctx, sc.bundle, sc.target, orchsync.ApplyOptions{DryRun: effectiveDryRun, SkipUnsupported: skipUnsupported})
			prog.Stop()
			if err != nil {
				return err
			}
			payload := map[string]any{
				"orchestrator": sc.target.Name(),
				"workspace":    sc.wsRoot,
				"result":       res,
			}
			if !res.OK {
				return emitPartialFailure(ctx, payload, "", errcode.ErrConfigInvalid.WithMsg("orchestrator sync failed"))
			}
			return response.OK(ctx, payload)
		},
	}
	scope.bind(cmd)
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "Preview sync plan without mutating remote orchestrator")
	cmd.Flags().BoolVar(&applyFlag, "apply", false, "Apply changes to live orchestrator CLI")
	cmd.Flags().BoolVar(&skipUnsupported, "skip-unsupported", false, "Apply supported fields and list declared fields the target cannot write as skipped instead of failing")
	return cmd
}

func (a *app) newSyncVerifyCmd() *cobra.Command {
	var (
		scope    syncScopeFlags
		liveFlag bool
		snapshot string
	)
	cmd := &cobra.Command{
		Use:   "verify-drift",
		Short: "Verify SSOT consistency and optional remote snapshot/live orchestrator drift",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			var prog interface {
				SetStage(string)
				Stop()
			}
			if liveFlag {
				p := a.startProgress("Verifying orchestrator drift")
				defer p.Stop()
				p.SetStage("loading sync manifest")
				prog = p
			}

			sc, err := a.resolveSyncContext(ctx, scope)
			if err != nil {
				return err
			}
			defer sc.close()

			snap, err := readSyncSnapshot(snapshot)
			if err != nil {
				return err
			}
			if prog != nil {
				prog.SetStage("collecting live snapshot from " + sc.target.Name())
			}
			rep, err := orchsync.VerifyDrift(ctx, sc.bundle, sc.target, liveFlag, snap)
			if prog != nil {
				prog.Stop()
			}
			if err != nil {
				return err
			}
			payload := map[string]any{
				"orchestrator": sc.target.Name(),
				"report":       rep,
			}
			if !rep.OK {
				return emitPartialFailure(ctx, payload, "", errcode.ErrConfigInvalid.WithMsg("orchestrator SSOT drift detected"))
			}
			return response.OK(ctx, payload)
		},
	}
	scope.bind(cmd)
	cmd.Flags().StringVar(&snapshot, "snapshot", "", "Optional JSON snapshot file of observed remote state")
	cmd.Flags().BoolVar(&liveFlag, "live", false, "Collect live remote snapshot via external orchestrator CLI")
	return cmd
}

func readSyncSnapshot(path string) (*sdk.RemoteSyncSnapshot, error) {
	sPath := strings.TrimSpace(path)
	if sPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Clean(sPath)) // #nosec G304 -- operator-supplied local snapshot path
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed reading snapshot %q", sPath)).Wrap(err)
	}
	var parsed sdk.RemoteSyncSnapshot
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid snapshot JSON").Wrap(err)
	}
	return &parsed, nil
}

// resolveSyncContext loads the workspace runtime and sync manifest, then resolves the sync target
// strictly by the manifest's target_plugin through the plugin host. The sync target is independent
// of executor.type; there is no implicit fallback target.
func (a *app) resolveSyncContext(ctx context.Context, scope syncScopeFlags) (*syncContext, error) {
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		return nil, err
	}
	closeFn := deps.close
	wsRoot := strings.TrimSpace(deps.cfg.WorkspaceRoot)
	if wsRoot == "" {
		wsRoot = strings.TrimSpace(a.workspaceDir)
	}
	if wsRoot == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			wsRoot = wd
		}
	}
	bundle, err := orchsync.Load(wsRoot, scope.filePath)
	if err != nil {
		closeFn()
		return nil, err
	}
	target, err := resolveSyncTarget(deps, bundle.TargetPlugin(), scope)
	if err != nil {
		closeFn()
		return nil, err
	}
	return &syncContext{wsRoot: wsRoot, bundle: bundle, target: target, close: closeFn}, nil
}

func resolveSyncTarget(deps *runtimeDeps, name string, scope syncScopeFlags) (sdk.SyncTarget, error) {
	if deps.host == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("plugin host unavailable for sync target resolution")
	}
	ex, ok := deps.host.ResolveExecutor(name)
	if !ok {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf(
			"sync target_plugin %q is not mounted; enable executors.%s (or install a plugin named %q) in config.yaml", name, name, name))
	}
	target, ok := ex.(sdk.SyncTarget)
	if !ok {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("plugin %q does not implement sdk.SyncTarget and cannot be used as a sync target", name))
	}
	wsID, prof := strings.TrimSpace(scope.workspaceID), strings.TrimSpace(scope.profile)
	if wsID == "" && prof == "" {
		return target, nil
	}
	overrider, ok := target.(sdk.SyncScopeOverrider)
	if !ok {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("sync target %q does not support --workspace-id/--profile overrides", name))
	}
	return overrider.WithSyncScope(wsID, prof), nil
}

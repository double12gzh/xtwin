package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/knowledge"
	xtwinrt "github.com/double12gzh/xtwin/internal/runtime"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newWorkspaceListCmd() *cobra.Command {
	var (
		deepFlag     bool
		probeWebFlag bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Discover and inspect all XTwin workspaces on this host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			prog := a.startProgress("Discovering workspaces")
			defer prog.Stop()
			if deepFlag {
				prog.SetStage("inspecting workspaces & SQLite state")
			} else {
				prog.SetStage("probing workspaces")
			}

			rep, err := discovery.Discover(ctx, discovery.Options{
				ProbeWeb: probeWebFlag,
				Deep:     deepFlag,
			})
			prog.Stop()
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"home_dir":        rep.HomeDir,
				"current_binary":  rep.CurrentBinary,
				"count":           rep.Count,
				"running_count":   rep.RunningCount,
				"healthy_count":   rep.HealthyCount,
				"attention_total": rep.AttentionTotal,
				"workspaces":      rep.Workspaces,
				"conflicts":       rep.Conflicts,
			})
		},
	}
	cmd.Flags().BoolVar(&deepFlag, "deep", false, "Also inspect isolated SQLite gate, approval, outbox, deferred, KB, and spend summaries")
	cmd.Flags().BoolVar(&probeWebFlag, "probe-web", true, "Probe loopback Web /healthz endpoints")
	return cmd
}

func (a *app) newWorkspaceUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use <alias|path>",
		Short: "Set the default active XTwin workspace persisted in ~/.xtwin/workspaces.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			resolvedDir, alias, err := discovery.ResolveWorkspaceSelector(ctx, args[0], discovery.Options{ProbeWeb: false})
			if err != nil {
				return err
			}
			if err := discovery.WriteDefaultWorkspace("", resolvedDir); err != nil {
				return err
			}
			regPath, _ := discovery.RegistryPath("")
			out := map[string]any{
				"default_workspace": resolvedDir,
				"workspace":         resolvedDir,
				"registry_file":     regPath,
			}
			if alias != "" {
				out["alias"] = alias
			}
			return response.OK(ctx, out)
		},
	}
}

func (a *app) newWorkspaceCurrentCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "current",
		Short: "Show the currently active XTwin workspace and its resolution source",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			home, _ := os.UserHomeDir()
			home = strings.TrimSpace(home)
			regPath := ""
			if home != "" {
				regPath, _ = discovery.RegistryPath(home)
			}

			rawDefault, defDir, defAlias, defErr := "", "", "", error(nil)
			if home != "" {
				rawDefault, defDir, defAlias, defErr = discovery.ResolveDefaultWorkspace(ctx, discovery.Options{
					HomeDir:  home,
					ProbeWeb: false,
				})
			}

			var (
				activeDir  string
				source     string
				alias      string
				configPath string
			)
			switch a.workspaceSource {
			case workspaceSourceFlag:
				source = workspaceSourceFlag
				activeDir = normalizeWorkspacePath(a.workspaceDir, home)
			case workspaceSourceConfig:
				source = workspaceSourceConfig
				if absCfg, err := filepath.Abs(strings.TrimSpace(a.configPath)); err == nil {
					configPath = absCfg
					activeDir = filepath.Dir(absCfg)
				}
			case workspaceSourceEnv:
				source = workspaceSourceEnv
				if strings.TrimSpace(a.workspaceDir) != "" {
					activeDir = normalizeWorkspacePath(a.workspaceDir, home)
				} else {
					activeDir = normalizeWorkspacePath(os.Getenv("XTWIN_WORKSPACE"), home)
				}
			default:
				if defErr == nil && defDir != "" {
					source = workspaceSourceDefault
					activeDir = defDir
					alias = defAlias
				} else if wd, wdErr := os.Getwd(); wdErr == nil && discovery.HasWorkspaceConfig(wd) {
					source = workspaceSourceCWD
					activeDir = wd
				} else {
					source = workspaceSourceNone
				}
			}

			if alias == "" && activeDir != "" && home != "" {
				alias = discovery.LookupAliasByDir(ctx, activeDir, discovery.Options{
					HomeDir:  home,
					ProbeWeb: false,
				})
			}

			out := map[string]any{
				"workspace":         activeDir,
				"source":            source,
				"configured":        activeDir != "",
				"exists":            activeDir != "" && discovery.HasWorkspaceConfig(activeDir),
				"default_workspace": rawDefault,
				"registry_file":     regPath,
			}
			if alias != "" {
				out["alias"] = alias
			}
			if configPath != "" {
				out["config_path"] = configPath
			}
			if defErr != nil {
				out["default_workspace_error"] = defErr.Error()
			}
			return response.OK(ctx, out)
		},
	}
}

func normalizeWorkspacePath(raw, home string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if expanded, err := expandUserPath(trimmed, home); err == nil {
		trimmed = expanded
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(trimmed)
}

type upgradeTarget struct {
	Alias       string
	RuntimeDir  string
	SourceDir   string
	ServiceInst bool
}

func (a *app) newWorkspaceUpgradeCmd() *cobra.Command {
	var (
		upgradeAll     bool
		sourceOverride string
		dryRun         bool
		rebuildKB      bool
		skipRestart    bool
		maxPromptChars int
	)
	cmd := &cobra.Command{
		Use:   "upgrade [@alias|runtime-dir]",
		Short: "Verify SSOT source, publish snapshot, sync KB, restart service, and run doctor",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if maxPromptChars <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--max-prompt-chars must be positive")
			}
			targets, err := a.resolveUpgradeTargets(ctx, args, upgradeAll, sourceOverride)
			if err != nil {
				return err
			}

			origEnv := os.Environ()
			results := make([]map[string]any, 0, len(targets))
			failures := 0
			for _, tgt := range targets {
				res, upErr := runSingleWorkspaceUpgrade(ctx, tgt, dryRun, rebuildKB, skipRestart, maxPromptChars, a.logLevel)
				restoreProcessEnv(origEnv)
				if upErr != nil {
					failures++
					if res == nil {
						res = map[string]any{
							"alias":       tgt.Alias,
							"runtime_dir": tgt.RuntimeDir,
							"source_dir":  tgt.SourceDir,
						}
					}
					res["ok"] = false
					res["error"] = upErr.Error()
				}
				results = append(results, res)
			}

			if failures > 0 {
				errObj := errcode.ErrInternal.WithMsg(fmt.Sprintf("workspace upgrade completed with %d failure(s)", failures))
				_ = response.JSON(ctx, map[string]any{
					"ok":       false,
					"code":     errObj.Code,
					"category": errObj.Category,
					"error":    errObj.Msg,
					"dry_run":  dryRun,
					"count":    len(results),
					"failures": failures,
					"results":  results,
				})
				return &ExitError{Code: 1, Printed: true, Err: errObj}
			}
			return response.OK(ctx, map[string]any{
				"dry_run":  dryRun,
				"count":    len(results),
				"failures": 0,
				"results":  results,
			})
		},
	}
	cmd.Flags().BoolVar(&upgradeAll, "all", false, "Upgrade all discovered workspaces that have a known SSOT source directory")
	cmd.Flags().StringVar(&sourceOverride, "source", "", "Explicit SSOT source workspace directory override (single target only)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Verify SSOT source and preview upgrade steps without mutating runtime files or restarting")
	cmd.Flags().BoolVar(&rebuildKB, "rebuild-kb", false, "Force full knowledge base index rebuild during sync")
	cmd.Flags().BoolVar(&skipRestart, "skip-restart", false, "Do not restart the OS daemon after publishing")
	cmd.Flags().IntVar(&maxPromptChars, "max-prompt-chars", defaultWorkspacePromptBudget, "Maximum expanded SOUL/prompt character budget per agent")
	return cmd
}

func (a *app) resolveUpgradeTargets(ctx context.Context, args []string, upgradeAll bool, sourceOverride string) ([]upgradeTarget, error) {
	if upgradeAll && (len(args) > 0 || strings.TrimSpace(sourceOverride) != "") {
		return nil, errcode.ErrParamInvalid.WithMsg("--all cannot be combined with positional target or --source")
	}

	rep, err := discovery.Discover(ctx, discovery.Options{ProbeWeb: false})
	if err != nil {
		return nil, err
	}

	if upgradeAll {
		targets := make([]upgradeTarget, 0, len(rep.Workspaces))
		for _, ws := range rep.Workspaces {
			if strings.TrimSpace(ws.SourceDir) == "" {
				continue
			}
			targets = append(targets, upgradeTarget{
				Alias:       ws.Alias,
				RuntimeDir:  ws.RuntimeDir,
				SourceDir:   ws.SourceDir,
				ServiceInst: ws.Service.Installed,
			})
		}
		if len(targets) == 0 {
			return nil, errcode.ErrConfigNotFound.
				WithMsg("no discovered workspace has a recorded SSOT source directory").
				WithHint("run 'xtwin workspace publish --workspace <src> --target <runtime>' once or configure source_dir in ~/.xtwin/workspaces.yaml")
		}
		return targets, nil
	}

	selector := strings.TrimSpace(a.workspaceDir)
	if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
		selector = strings.TrimSpace(args[0])
	}
	if selector == "" {
		selector = strings.TrimSpace(os.Getenv("XTWIN_WORKSPACE"))
	}
	if selector == "" {
		return nil, errcode.ErrParamMissing.WithMsg("workspace target is required (pass @alias, runtime path, --workspace, or --all)")
	}

	var wsInfo discovery.WorkspaceInfo
	if strings.HasPrefix(selector, "@") {
		resolved, rErr := discovery.ResolveAlias(ctx, selector, discovery.Options{ProbeWeb: false})
		if rErr != nil {
			return nil, rErr
		}
		wsInfo = resolved
	} else {
		var matched bool
		absSel, absErr := filepath.Abs(selector)
		if absErr != nil {
			return nil, errcode.ErrParamInvalid.Wrap(absErr)
		}
		if realSel, rErr := filepath.EvalSymlinks(absSel); rErr == nil {
			absSel = realSel
		}
		absSel = filepath.Clean(absSel)
		for _, ws := range rep.Workspaces {
			if ws.RuntimeDir == absSel {
				wsInfo = ws
				matched = true
				break
			}
		}
		if !matched {
			wsInfo = discovery.WorkspaceInfo{
				Alias:      filepath.Base(absSel),
				RuntimeDir: absSel,
			}
		}
	}

	src := strings.TrimSpace(sourceOverride)
	if src == "" {
		src = wsInfo.SourceDir
	}
	if src == "" {
		return nil, errcode.ErrConfigNotFound.
			WithMsg(fmt.Sprintf("no SSOT source directory known for runtime workspace %s", wsInfo.RuntimeDir)).
			WithHint("pass --source <ssot-dir> once so publish records source_root in .xtwin-release-manifest.json")
	}
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return nil, errcode.ErrParamInvalid.Wrap(err)
	}
	return []upgradeTarget{{
		Alias:       wsInfo.Alias,
		RuntimeDir:  wsInfo.RuntimeDir,
		SourceDir:   filepath.Clean(absSrc),
		ServiceInst: wsInfo.Service.Installed,
	}}, nil
}

func runSingleWorkspaceUpgrade(
	ctx context.Context,
	tgt upgradeTarget,
	dryRun, rebuildKB, skipRestart bool,
	maxPromptChars int,
	logLevel string,
) (map[string]any, error) {
	out := map[string]any{
		"alias":       tgt.Alias,
		"runtime_dir": tgt.RuntimeDir,
		"source_dir":  tgt.SourceDir,
		"dry_run":     dryRun,
	}

	srcCfg, err := config.LoadIsolated(tgt.SourceDir, "")
	if err != nil {
		return out, err
	}
	verifyRep := verifyWorkspaceWithContext(ctx, srcCfg, maxPromptChars)
	out["verify_ok"] = verifyRep.OK
	out["violation_count"] = verifyRep.ViolationCount
	if !verifyRep.OK {
		return out, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("workspace verification failed with %d violation(s)", verifyRep.ViolationCount))
	}

	if dryRun {
		out["ok"] = true
		out["planned_steps"] = []string{"verify", "publish", "kb_sync", "service_restart", "doctor"}
		return out, nil
	}

	pubRes, _, err := publishWorkspaceSnapshot(ctx, srcCfg, tgt.RuntimeDir, maxPromptChars)
	if err != nil {
		return out, err
	}
	out["publish"] = pubRes

	rt, err := xtwinrt.Bootstrap(ctx, xtwinrt.Options{
		WorkspaceDir: tgt.RuntimeDir,
		LogLevel:     logLevel,
		ConsoleLogs:  false,
	})
	if err != nil {
		return out, err
	}
	deps := wrapRuntimeContainer(rt)
	defer deps.close()

	if deps.cfg.Knowledge.Enabled && len(deps.kbVaults) > 0 {
		syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
		kbResults := make([]knowledge.SyncStats, 0, len(deps.kbVaults))
		for _, v := range deps.kbVaults {
			stats, sErr := syncer.SyncVault(ctx, v, rebuildKB)
			if sErr != nil {
				return out, sErr
			}
			kbResults = append(kbResults, stats)
		}
		out["kb_sync"] = kbResults
	}

	docBeforeRestart := doctor.RunWithTools(ctx, deps.cfg, deps.store, deps.host, deps.tools)
	// Close runtime container (SQLite) cleanly before restarting OS daemon.
	deps.close()

	if tgt.ServiceInst && !skipRestart {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return out, errcode.ErrInternal.Wrap(exeErr)
		}
		spec, sErr := service.BuildSpec(runtime.GOOS, deps.cfg.Workspace.ServiceLabel, exe, deps.cfg.WorkspaceRoot, deps.cfg.Workspace.LogDir)
		if sErr != nil {
			return out, sErr
		}
		restRes, rErr := service.Restart(ctx, spec)
		if rErr != nil {
			return out, rErr
		}
		out["service_restart"] = restRes
	}

	out["doctor_ok"] = docBeforeRestart.OK
	out["doctor_overall_state"] = docBeforeRestart.OverallState
	out["doctor_exit_code"] = docBeforeRestart.ExitCode
	if !docBeforeRestart.OK {
		return out, errcode.ErrDoctorFailed.WithMsg("post-upgrade doctor reported errors")
	}
	out["ok"] = true
	return out, nil
}

func restoreProcessEnv(snapshot []string) {
	os.Clearenv()
	for _, kv := range snapshot {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			_ = os.Setenv(k, v)
		}
	}
}

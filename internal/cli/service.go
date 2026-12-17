package cli

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newServiceCmd() *cobra.Command {
	serviceCmd := &cobra.Command{
		Use:   "service",
		Short: "Install, inspect, or remove per-workspace OS daemon supervision (launchd / systemd)",
	}

	var (
		dryRun   bool
		loadNow  bool
		allowTCC bool
		targetOS string
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Generate (and optionally load) a launchd plist or systemd user unit for this workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			spec, err := a.buildServiceSpec(targetOS)
			if err != nil {
				return err
			}
			res, err := service.InstallWithOptions(ctx, spec, service.InstallOptions{
				DryRun:   dryRun,
				Load:     loadNow,
				AllowTCC: allowTCC,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	installCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview generated service file without writing to OS directories")
	installCmd.Flags().BoolVar(&loadNow, "load", false, "Register and start the daemon immediately via launchctl/systemctl")
	installCmd.Flags().BoolVar(&allowTCC, "allow-tcc", false, "Allow installing a macOS launchd service under TCC-protected directories (requires Full Disk Access)")
	installCmd.Flags().StringVar(&targetOS, "os", runtime.GOOS, "Target OS format: darwin | linux")

	var startAll bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Clear maintenance sentinel and start the installed OS daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if startAll {
				return a.runServiceBatch(ctx, "start", service.Start)
			}
			spec, err := a.buildServiceSpec(runtime.GOOS)
			if err != nil {
				return err
			}
			res, err := service.Start(ctx, spec)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	startCmd.Flags().BoolVar(&startAll, "all", false, "Start all installed XTwin workspace daemons on this host")

	var stopAll bool
	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the OS daemon without uninstalling it and create a .manually-stopped maintenance sentinel",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if stopAll {
				return a.runServiceBatch(ctx, "stop", service.Stop)
			}
			spec, err := a.buildServiceSpec(runtime.GOOS)
			if err != nil {
				return err
			}
			res, err := service.Stop(ctx, spec)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	stopCmd.Flags().BoolVar(&stopAll, "all", false, "Stop all installed XTwin workspace daemons on this host")

	var restartAll bool
	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart an installed workspace OS daemon (stop cleanly then start)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if restartAll {
				return a.runServiceBatch(ctx, "restart", service.Restart)
			}
			spec, err := a.buildServiceSpec(runtime.GOOS)
			if err != nil {
				return err
			}
			res, err := service.Restart(ctx, spec)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	restartCmd.Flags().BoolVar(&restartAll, "all", false, "Restart all installed XTwin workspace daemons on this host")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether this workspace's OS daemon is installed and running",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			spec, err := a.buildServiceSpec(runtime.GOOS)
			if err != nil {
				return err
			}
			return response.OK(ctx, service.Status(ctx, spec))
		},
	}

	psCmd := &cobra.Command{
		Use:   "ps",
		Short: "List all XTwin workspace daemons and Web health on this host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			rep, err := discovery.Discover(ctx, discovery.Options{ProbeWeb: true})
			if err != nil {
				return err
			}
			staleCount := 0
			for _, ws := range rep.Workspaces {
				if ws.Service.BinaryStale {
					staleCount++
				}
			}
			return response.OK(ctx, map[string]any{
				"goos":           runtime.GOOS,
				"current_binary": rep.CurrentBinary,
				"count":          rep.Count,
				"running_count":  rep.RunningCount,
				"stale_count":    staleCount,
				"workspaces":     rep.Workspaces,
				"conflicts":      rep.Conflicts,
			})
		},
	}

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Unload and delete this workspace's OS daemon service file",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			spec, err := a.buildServiceSpec(runtime.GOOS)
			if err != nil {
				return err
			}
			res, err := service.Uninstall(ctx, spec)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}

	serviceCmd.AddCommand(installCmd, startCmd, stopCmd, restartCmd, statusCmd, psCmd, uninstallCmd)
	return serviceCmd
}

func (a *app) runServiceBatch(
	ctx context.Context,
	action string,
	fn func(context.Context, service.Spec) (map[string]any, error),
) error {
	rep, err := discovery.Discover(ctx, discovery.Options{ProbeWeb: false})
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}

	results := make([]map[string]any, 0, len(rep.Workspaces))
	failures := 0
	for _, ws := range rep.Workspaces {
		if !ws.Service.Installed {
			continue
		}
		spec, specErr := buildIsolatedServiceSpec(runtime.GOOS, ws.RuntimeDir, exe)
		if specErr != nil {
			failures++
			results = append(results, map[string]any{
				"alias":       ws.Alias,
				"runtime_dir": ws.RuntimeDir,
				"ok":          false,
				"error":       specErr.Error(),
			})
			continue
		}
		res, opErr := fn(ctx, spec)
		if opErr != nil {
			failures++
			results = append(results, map[string]any{
				"alias":       ws.Alias,
				"label":       spec.Label,
				"runtime_dir": ws.RuntimeDir,
				"ok":          false,
				"error":       opErr.Error(),
			})
			continue
		}
		res["alias"] = ws.Alias
		res["runtime_dir"] = ws.RuntimeDir
		res["ok"] = true
		results = append(results, res)
	}

	if failures > 0 {
		errObj := errcode.ErrInternal.WithMsg(fmt.Sprintf("service %s --all encountered %d failure(s)", action, failures))
		_ = response.JSON(ctx, map[string]any{
			"ok":       false,
			"code":     errObj.Code,
			"category": errObj.Category,
			"error":    errObj.Msg,
			"action":   action,
			"count":    len(results),
			"failures": failures,
			"results":  results,
		})
		return &ExitError{Code: 1, Printed: true, Err: errObj}
	}
	return response.OK(ctx, map[string]any{
		"action":   action,
		"count":    len(results),
		"failures": 0,
		"results":  results,
	})
}

func buildIsolatedServiceSpec(targetOS, workspaceDir, binPath string) (service.Spec, error) {
	cfg, err := config.LoadIsolated(workspaceDir, "")
	if err != nil {
		return service.Spec{}, err
	}
	if strings.TrimSpace(binPath) == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return service.Spec{}, errcode.ErrInternal.Wrap(exeErr)
		}
		binPath = exe
	}
	return service.BuildSpec(targetOS, cfg.Workspace.ServiceLabel, binPath, cfg.WorkspaceRoot, cfg.Workspace.LogDir)
}

func (a *app) buildServiceSpec(targetOS string) (service.Spec, error) {
	cfg, err := config.Load(a.workspaceDir, a.configPath)
	if err != nil {
		return service.Spec{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return service.Spec{}, errcode.ErrInternal.Wrap(err)
	}
	return service.BuildSpec(targetOS, cfg.Workspace.ServiceLabel, exe, cfg.WorkspaceRoot, cfg.Workspace.LogDir)
}

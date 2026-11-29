package cli

import (
	"os"
	"runtime"

	"github.com/spf13/cobra"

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
		targetOS string
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Generate (and optionally load) a launchd plist or systemd user unit for this workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			exe, err := os.Executable()
			if err != nil {
				return errcode.ErrInternal.Wrap(err)
			}
			spec, err := service.BuildSpec(targetOS, deps.cfg.Workspace.ServiceLabel, exe, deps.cfg.WorkspaceRoot, deps.cfg.Workspace.LogDir)
			if err != nil {
				return err
			}
			res, err := service.Install(ctx, spec, dryRun, loadNow)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	installCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview generated service file without writing to OS directories")
	installCmd.Flags().BoolVar(&loadNow, "load", false, "Register and start the daemon immediately via launchctl/systemctl")
	installCmd.Flags().StringVar(&targetOS, "os", runtime.GOOS, "Target OS format: darwin | linux")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether this workspace's OS daemon is installed and running",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			exe, _ := os.Executable()
			spec, err := service.BuildSpec(runtime.GOOS, deps.cfg.Workspace.ServiceLabel, exe, deps.cfg.WorkspaceRoot, deps.cfg.Workspace.LogDir)
			if err != nil {
				return err
			}
			return response.OK(ctx, service.Status(ctx, spec))
		},
	}

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Unload and delete this workspace's OS daemon service file",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			exe, _ := os.Executable()
			spec, err := service.BuildSpec(runtime.GOOS, deps.cfg.Workspace.ServiceLabel, exe, deps.cfg.WorkspaceRoot, deps.cfg.Workspace.LogDir)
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

	serviceCmd.AddCommand(installCmd, statusCmd, uninstallCmd)
	return serviceCmd
}

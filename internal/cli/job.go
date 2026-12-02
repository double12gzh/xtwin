package cli

import (
	"context"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildScheduler(deps *runtimeDeps, eng *kernel.Engine) *scheduler.Runner {
	cooldown := config.ParseDurationOr(deps.cfg.Scheduler.AlertCooldown, 12*time.Hour)
	runner := scheduler.NewRunner(deps.store, deps.host.Channels(), deps.cfg.Gate.OwnerIDs, cooldown)

	trackers := deps.host.Trackers()
	watchables := make([]sdk.WatchableTracker, 0, len(trackers))
	for _, tr := range trackers {
		if wt, ok := tr.(sdk.WatchableTracker); ok {
			watchables = append(watchables, wt)
		}
	}

	var sink scheduler.TrackerEventSink
	if eng != nil {
		sink = func(ctx context.Context, ev sdk.Event) error {
			_, err := eng.HandleEvent(ctx, ev)
			return err
		}
	}

	runner.Register(scheduler.NewForgePRReconcilerJob(deps.cfg, deps.store, trackers))
	runner.Register(scheduler.NewTrackerWatcherJob(deps.cfg, deps.store, watchables, sink))
	runner.Register(scheduler.NewHealthWatchdogJob(deps.cfg, deps.store, deps.host, deps.mcp))
	runner.Register(scheduler.NewDeferredReplayerJob(deps.cfg, deps.store, deps.host, sink))
	runner.Register(scheduler.NewDataRetentionPrunerJob(deps.cfg, deps.store))
	runner.Register(scheduler.NewKBVaultSyncJob(deps.cfg, deps.store))
	runner.Register(scheduler.NewRadarAutoResolveJob(deps.cfg, deps.store, deps.host.Channels()))

	for _, customJob := range sdk.DefaultRegistry().Jobs() {
		runner.Register(customJob)
	}
	return runner
}

func (a *app) newJobCmd() *cobra.Command {
	jobCmd := &cobra.Command{
		Use:   "job",
		Short: "Inspect and run 0-Token background jobs (reconciler, watcher, watchdog, and SDK jobs)",
	}

	jobCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List all registered 0-Token background jobs and intervals",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			runner := buildScheduler(deps, nil)
			items := runner.List()
			return response.OK(ctx, map[string]any{
				"scheduler_enabled": deps.cfg.Scheduler.Enabled,
				"count":             len(items),
				"jobs":              items,
			})
		},
	})

	var dryRun bool
	runCmd := &cobra.Command{
		Use:   "run <job_name>",
		Short: "Run one 0-Token background job immediately (supports --dry-run)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			eng := deps.newEngine()
			runner := buildScheduler(deps, eng)
			res, err := runner.RunOnce(ctx, args[0], dryRun)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"result": res})
		},
	}
	runCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview job behavior without mutating state or sending notifications")

	jobCmd.AddCommand(runCmd)
	return jobCmd
}

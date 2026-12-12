package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildScheduler(deps *runtimeDeps, eng *kernel.Engine) *scheduler.Runner {
	cooldown := config.ParseDurationOr(deps.cfg.Scheduler.AlertCooldown, 12*time.Hour)
	runner := scheduler.NewRunner(deps.store, deps.host.Channels(), deps.cfg.Gate.OwnerIDs, cooldown)
	budget := execrt.DefaultSubprocessBudget()
	if eng != nil && eng.SubprocessBudget() != nil {
		budget = eng.SubprocessBudget()
	}
	runner.SetSubprocessLimiter(budget.Acquire)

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
			_, err := eng.HandleEvent(sdk.WithInteractiveExecution(ctx, false), ev)
			return err
		}
	}

	prJob := scheduler.NewForgePRReconcilerJob(deps.cfg, deps.store, trackers)
	prJob.SetChannels(deps.host.Channels())
	prJob.SetForgeResolver(deps.host.ResolveForge)
	runner.Register(prJob)
	runner.Register(scheduler.NewTrackerWatcherJob(deps.cfg, deps.store, watchables, sink))
	runner.Register(scheduler.NewHealthWatchdogJob(deps.cfg, deps.store, deps.host, deps.tools))
	runner.Register(scheduler.NewDeferredReplayerJob(deps.cfg, deps.store, deps.host, sink))
	runner.Register(scheduler.NewDataRetentionPrunerJob(deps.cfg, deps.store))
	if dlSt, ok := deps.store.(store.DeadlineExpiryStore); ok {
		runner.Register(scheduler.NewDeadlineExpiryJob(deps.cfg, dlSt))
	}
	runner.Register(scheduler.NewKBVaultSyncJob(deps.cfg, deps.store))

	radarJob := scheduler.NewRadarAutoResolveJob(deps.cfg, deps.store, deps.host.Channels())
	radarJob.SetTrackers(trackers)
	if eng != nil {
		radarJob.SetFollowupWatermarks(eng.Router().FollowupWatermarks())
	}
	runner.Register(radarJob)

	schedJob := scheduler.NewScheduledActionsJob(deps.cfg, deps.store, deps.host.Channels(), sink)
	schedJob.SetHookEvaluator(deps.host)
	postCheckTimeout := config.ParseDurationOr(deps.cfg.Scheduler.PostCheckTimeout, 30*time.Second)
	if len(deps.cfg.Scheduler.PostCheckCommand) > 0 {
		schedJob.SetPostCheckCommand(deps.cfg.Scheduler.PostCheckCommand, postCheckTimeout)
	}
	if len(deps.cfg.Scheduler.PostCheckCommands) > 0 {
		schedJob.SetPostCheckCommands(deps.cfg.Scheduler.PostCheckCommands, postCheckTimeout)
	}
	runner.Register(schedJob)

	var slaEval scheduler.SLAAlertEvaluator
	if eng != nil {
		slaEval = eng
	}
	slaJob := scheduler.NewTaskSLAReminderJob(deps.cfg, slaEval)
	slaJob.SetGateStore(deps.store)
	runner.Register(slaJob)
	registerConfiguredCronJobs(runner, deps.cfg, sink)

	runner.RegisterHostJobs(deps.host)
	for _, customJob := range sdk.DefaultRegistry().Jobs() {
		runner.Register(customJob)
	}
	return runner
}

func registerConfiguredCronJobs(runner *scheduler.Runner, cfg *config.Config, sink scheduler.TrackerEventSink) {
	if runner == nil || cfg == nil || len(cfg.Scheduler.CronJobs) == 0 {
		return
	}
	for _, cj := range cfg.Scheduler.CronJobs {
		if !cj.IsEnabled() || strings.TrimSpace(cj.Name) == "" || strings.TrimSpace(cj.Schedule) == "" {
			continue
		}
		specCopy := cj
		targetAgent := strings.TrimSpace(specCopy.TargetAgent)
		if targetAgent == "" {
			targetAgent = strings.TrimSpace(cfg.Roles.Default)
		}
		_ = runner.RegisterCron(scheduler.CronJobSpec{
			Name:     specCopy.Name,
			Schedule: specCopy.Schedule,
			Timezone: specCopy.Timezone,
			Fn: func(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
				if dryRun {
					return sdk.JobResult{
						Checked: 1,
						Summary: fmt.Sprintf("dry-run: would dispatch cron %q to %s", specCopy.Name, targetAgent),
					}, nil
				}
				if sink == nil {
					return sdk.JobResult{Checked: 1, Summary: "cron event sink not attached"}, nil
				}
				ev := sdk.Event{
					ID:        fmt.Sprintf("cron:%s:%d", strings.TrimSpace(specCopy.Name), time.Now().UTC().Unix()),
					RequestID: logger.RequestIDFromContext(ctx),
					Channel:   strings.TrimSpace(specCopy.Channel),
					ThreadID:  strings.TrimSpace(specCopy.ThreadID),
					ActorID:   "cron:" + strings.TrimSpace(specCopy.Name),
					Kind:      "trigger",
					Text:      specCopy.Prompt,
					Metadata: map[string]string{
						"cron_job":     strings.TrimSpace(specCopy.Name),
						"target_agent": targetAgent,
					},
					Timestamp: time.Now().UTC(),
				}
				if ev.Channel == "" {
					ev.Channel = "cron"
				}
				if err := sink(ctx, ev); err != nil {
					return sdk.JobResult{Checked: 1}, err
				}
				return sdk.JobResult{
					Checked: 1,
					Changed: 1,
					Summary: fmt.Sprintf("dispatched cron %q to %s", specCopy.Name, targetAgent),
				}, nil
			},
		})
	}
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

	var (
		schedAt         string
		schedExpiresAt  string
		schedAgent      string
		schedPrompt     string
		schedKind       string
		schedChannel    string
		schedThreadID   string
		schedCardRef    string
		schedPostAfter  string
		schedActor      string
		schedListStatus string
		schedListLimit  int
		cancelActor     string
	)
	scheduleCmd := &cobra.Command{
		Use:   "schedule",
		Short: "Schedule a one-shot future agent action (and optional delayed post-check)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			runAt, err := store.ParseScheduleTime(schedAt, time.Now().UTC())
			if err != nil {
				return err
			}
			expiresAtStr := ""
			if rawExp := strings.TrimSpace(schedExpiresAt); rawExp != "" {
				expTime, expErr := store.ParseScheduleTime(rawExp, time.Now().UTC())
				if expErr != nil {
					return expErr
				}
				if !expTime.After(runAt) {
					return errcode.ErrParamInvalid.WithMsg("--expires-at must be strictly after --at")
				}
				expiresAtStr = expTime.Format(time.RFC3339)
			}
			agentName := strings.TrimSpace(schedAgent)
			if agentName == "" {
				agentName = deps.cfg.Roles.Default
			}
			if resolvedAgent, _, ok := deps.newEngine().Router().ResolveAgent(agentName); ok {
				agentName = resolvedAgent
			} else {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown target agent %q", agentName))
			}
			if strings.TrimSpace(schedPrompt) == "" {
				return errcode.ErrParamMissing.WithMsg("--prompt is required")
			}
			postDelaySec := 0
			if rawAfter := strings.TrimSpace(schedPostAfter); rawAfter != "" {
				dur, dErr := time.ParseDuration(strings.TrimPrefix(rawAfter, "+"))
				if dErr != nil || dur <= 0 {
					return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --post-check-after duration %q (expected e.g. 5m)", schedPostAfter))
				}
				postDelaySec = int(dur.Seconds())
			}

			created, err := deps.store.CreateScheduledAction(ctx, store.ScheduledAction{
				Kind:              schedKind,
				TargetAgent:       agentName,
				Channel:           schedChannel,
				ThreadID:          schedThreadID,
				Prompt:            schedPrompt,
				RunAt:             runAt.Format(time.RFC3339),
				ExpiresAt:         expiresAtStr,
				PostCheckDelaySec: postDelaySec,
				CardRef:           schedCardRef,
				CreatedBy:         schedActor,
			})
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     schedActor,
				Action:    "job.schedule",
				Target:    created.ID,
				Status:    "ok",
				Summary:   fmt.Sprintf("scheduled %s for %s at %s", created.Kind, created.TargetAgent, created.RunAt),
			})
			return response.OK(ctx, map[string]any{"action": created})
		},
	}
	scheduleCmd.Flags().StringVar(&schedAt, "at", "", "Execution time: +15m, +2h, HH:MM, or RFC3339")
	scheduleCmd.Flags().StringVar(&schedExpiresAt, "expires-at", "", "Optional expiration fence (+1h, HH:MM, or RFC3339; must follow --at)")
	scheduleCmd.Flags().StringVar(&schedAgent, "agent", "", "Target agent name (defaults to workspace default role)")
	scheduleCmd.Flags().StringVar(&schedPrompt, "prompt", "", "Instruction prompt to dispatch at run_at")
	scheduleCmd.Flags().StringVar(&schedKind, "kind", "agent_dispatch", "Scheduled action kind")
	scheduleCmd.Flags().StringVar(&schedChannel, "channel", "", "Optional channel name for replies / card updates")
	scheduleCmd.Flags().StringVar(&schedThreadID, "thread", "", "Optional channel thread/chat ID")
	scheduleCmd.Flags().StringVar(&schedCardRef, "card-ref", "", "Optional progress/interactive card ref to flip on post-check")
	scheduleCmd.Flags().StringVar(&schedPostAfter, "post-check-after", "", "Optional delayed read-only post-verification delay (e.g. 5m)")
	scheduleCmd.Flags().StringVar(&schedActor, "actor", "cli-operator", "Operator ID recorded in audit logs")
	_ = scheduleCmd.MarkFlagRequired("at")
	_ = scheduleCmd.MarkFlagRequired("prompt")

	scheduledCmd := &cobra.Command{
		Use:   "scheduled",
		Short: "List one-shot scheduled actions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListScheduledActions(ctx, schedListStatus, schedListLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	scheduledCmd.Flags().StringVar(&schedListStatus, "status", "", "Optional status filter: pending | consumed | cancelled | failed")
	scheduledCmd.Flags().IntVar(&schedListLimit, "limit", 50, "Maximum number of scheduled actions to list")

	cancelCmd := &cobra.Command{
		Use:   "cancel <SCH-ID>",
		Short: "Cancel a pending one-shot scheduled action before execution",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			cancelled, err := deps.store.CancelScheduledAction(ctx, args[0], cancelActor)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     cancelActor,
				Action:    "job.cancel_scheduled",
				Target:    cancelled.ID,
				Status:    "ok",
				Summary:   "cancelled pending scheduled action via CLI",
			})
			return response.OK(ctx, map[string]any{"action": cancelled})
		},
	}
	cancelCmd.Flags().StringVar(&cancelActor, "actor", "cli-operator", "Operator ID recorded in audit logs")

	jobCmd.AddCommand(runCmd, scheduleCmd, scheduledCmd, cancelCmd)
	return jobCmd
}

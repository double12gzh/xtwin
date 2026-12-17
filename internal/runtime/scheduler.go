package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// BuildScheduler assembles the 0-Token background job runner with built-in jobs,
// configured cron jobs, plugin host jobs, and L3 SDK jobs.
func (c *Container) BuildScheduler(eng *kernel.Engine) *scheduler.Runner {
	if c == nil || c.Config == nil {
		return nil
	}
	var (
		channels []sdk.Channel
		trackers []sdk.Tracker
	)
	if c.Host != nil {
		channels = c.Host.Channels()
		trackers = c.Host.Trackers()
	}

	cooldown := config.ParseDurationOr(c.Config.Scheduler.AlertCooldown, 12*time.Hour)
	runner := scheduler.NewRunner(c.Store, channels, c.Config.Gate.OwnerIDs, cooldown)
	budget := execrt.DefaultSubprocessBudget()
	if eng != nil && eng.SubprocessBudget() != nil {
		budget = eng.SubprocessBudget()
	}
	runner.SetSubprocessLimiter(budget.Acquire)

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

	prJob := scheduler.NewForgePRReconcilerJob(c.Config, c.Store, trackers)
	prJob.SetChannels(channels)
	if c.Host != nil {
		prJob.SetForgeResolver(c.Host.ResolveForge)
	}
	runner.Register(prJob)
	runner.Register(scheduler.NewTrackerWatcherJob(c.Config, c.Store, watchables, sink))
	runner.Register(scheduler.NewHealthWatchdogJob(c.Config, c.Store, c.Host, c.ToolProvider()))
	runner.Register(scheduler.NewDeferredReplayerJob(c.Config, c.Store, c.Host, sink))
	runner.Register(scheduler.NewDataRetentionPrunerJob(c.Config, c.Store))
	if dlSt, ok := c.Store.(store.DeadlineExpiryStore); ok {
		runner.Register(scheduler.NewDeadlineExpiryJob(c.Config, dlSt))
	}
	runner.Register(scheduler.NewKBVaultSyncJob(c.Config, c.Store))

	radarJob := scheduler.NewRadarAutoResolveJob(c.Config, c.Store, channels)
	radarJob.SetTrackers(trackers)
	if eng != nil {
		radarJob.SetFollowupWatermarks(eng.Router().FollowupWatermarks())
	}
	runner.Register(radarJob)

	schedJob := scheduler.NewScheduledActionsJob(c.Config, c.Store, channels, sink)
	if c.Host != nil {
		schedJob.SetHookEvaluator(c.Host)
	}
	postCheckTimeout := config.ParseDurationOr(c.Config.Scheduler.PostCheckTimeout, 30*time.Second)
	if len(c.Config.Scheduler.PostCheckCommand) > 0 {
		schedJob.SetPostCheckCommand(c.Config.Scheduler.PostCheckCommand, postCheckTimeout)
	}
	if len(c.Config.Scheduler.PostCheckCommands) > 0 {
		schedJob.SetPostCheckCommands(c.Config.Scheduler.PostCheckCommands, postCheckTimeout)
	}
	runner.Register(schedJob)

	var slaEval scheduler.SLAAlertEvaluator
	if eng != nil {
		slaEval = eng
	}
	slaJob := scheduler.NewTaskSLAReminderJob(c.Config, slaEval)
	slaJob.SetGateStore(c.Store)
	runner.Register(slaJob)
	if c.Config.Notifications.QuietHours.Enabled {
		if eval, err := scheduler.NewQuietHoursEvaluator(c.Config.Notifications.QuietHours); err == nil {
			runner.SetQuietHours(eval, scheduler.NewQuietBatchQueue(0))
		}
	}
	if c.Config.Notifications.ValueDigest.Enabled {
		runner.Register(scheduler.NewValueDigestJob(c.Config, c.Store, channels, nil))
	}
	RegisterConfiguredCronJobs(runner, c.Config, sink)

	if c.Host != nil {
		runner.RegisterHostJobs(c.Host)
	}
	reg := c.registry
	if reg == nil {
		reg = sdk.DefaultRegistry()
	}
	for _, customJob := range reg.Jobs() {
		runner.Register(customJob)
	}
	return runner
}

// RegisterConfiguredCronJobs registers enabled cron jobs from cfg.Scheduler.CronJobs onto runner.
func RegisterConfiguredCronJobs(runner *scheduler.Runner, cfg *config.Config, sink scheduler.TrackerEventSink) {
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

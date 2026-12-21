package runtime

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// DefaultServeDrainTimeout is the fallback graceful shutdown/maintenance drain timeout.
	DefaultServeDrainTimeout = config.DefaultServeDrainTimeout

	defaultServeDrainProgressInterval  = 2 * time.Second
	defaultServeDrainPollInterval      = 50 * time.Millisecond
	minExpiredDrainGrace               = 50 * time.Millisecond
	defaultServeProgressUpdateInterval = 1500 * time.Millisecond
)

// ServeStartInfo summarizes resolved daemon components when Serve starts.
type ServeStartInfo struct {
	WorkspaceName    string
	WorkspaceRoot    string
	Preset           string
	Executor         string
	Channels         []string
	SchedulerEnabled bool
	SchedulerJobs    int
	WebEnabled       bool
	WebAddr          string
	DrainTimeout     time.Duration
}

// ServeOptions configures the long-lived daemon runtime loop.
type ServeOptions struct {
	Web              bool
	WebAddr          string
	DrainTimeout     time.Duration
	MaintenanceSigCh <-chan os.Signal
	ReloadSigCh      <-chan os.Signal
	HA               HAOptions
	OnStart          func(ServeStartInfo)
}

// Serve runs the long-lived XTwin daemon (ServeableChannels, 0-Token Scheduler, Menu Health Refresher,
// and optional embedded Web Console) until ctx is canceled or a maintenance drain finishes.
func (c *Container) Serve(ctx context.Context, opts ServeOptions) error {
	if c == nil || c.Config == nil || c.Host == nil {
		return errcode.ErrConfigInvalid.WithMsg("runtime container is not initialized")
	}
	if opts.DrainTimeout < 0 {
		return errcode.ErrParamInvalid.WithMsg("--drain-timeout must be >= 0")
	}

	serveables := make([]sdk.ServeableChannel, 0)
	for _, ch := range c.Host.Channels() {
		if sc, ok := ch.(sdk.ServeableChannel); ok {
			serveables = append(serveables, sc)
		}
	}

	webEnabled := opts.Web || strings.TrimSpace(opts.WebAddr) != "" || c.Config.Web.Enabled
	if len(serveables) == 0 && !c.Config.Scheduler.Enabled && !webEnabled {
		return errcode.ErrConfigInvalid.
			WithMsg("no serveable channels, scheduler, or web console enabled in workspace config").
			WithHint("pass --web to launch the embedded Web Console, or enable channels/scheduler in config.yaml")
	}

	serveCtx, stop := context.WithCancel(ctx)
	defer stop()

	drainTimeout := ResolveServeDrainTimeout(c.Config, opts.DrainTimeout)
	eng := c.NewEngine() //nolint:contextcheck // NewEngine constructs kernel wiring independent of daemon lifetime context.
	budget := c.SubprocessBudget()
	eng.SetSubprocessBudget(budget)
	dispatcher := c.NewServeDispatcher(eng) //nolint:contextcheck // NewServeDispatcher spawns lane workers bound to per-event contexts on Submit.
	runner := c.BuildScheduler(eng)

	webDrainCh := make(chan web.DrainTriggerRequest, 1)
	var webSrv *web.Server
	if webEnabled {
		var err error
		webSrv, err = web.New(web.Options{
			Addr:       strings.TrimSpace(opts.WebAddr),
			Config:     c.Config,
			Store:      c.Store,
			Host:       c.Host,
			Engine:     eng,
			Dispatcher: dispatcher,
			Tools:      c.Tools,
			Scheduler:  runner,
			OnDrainTrigger: func(req web.DrainTriggerRequest) {
				select {
				case webDrainCh <- req:
				default:
				}
			},
			OnReload: func(reloadCtx context.Context) (web.RuntimeReloadResult, error) {
				res, reloadErr := c.Reload(reloadCtx)
				if reloadErr != nil {
					return web.RuntimeReloadResult{}, reloadErr
				}
				return res.toWebResult(), nil
			},
		})
		if err != nil {
			return err
		}
		unregWebReload := c.registerReloadHook(func(cfg *config.Config, host *pluginhost.Host) {
			webSrv.UpdateRuntimeSnapshot(cfg, host)
		})
		defer unregWebReload()
		eng.SetActionConfirmURLMinter(webSrv.MintActionConfirmURL)
	}

	if opts.OnStart != nil {
		channelNames := make([]string, 0, len(serveables))
		for _, sc := range serveables {
			if name := strings.TrimSpace(sc.Name()); name != "" {
				channelNames = append(channelNames, name)
			}
		}
		sort.Strings(channelNames)
		schedulerJobs := 0
		if c.Config.Scheduler.Enabled && runner != nil {
			schedulerJobs = len(runner.List())
		}
		webAddr := ""
		if webSrv != nil {
			webAddr = webSrv.Addr()
		}
		opts.OnStart(ServeStartInfo{
			WorkspaceName:    c.Config.Workspace.Name,
			WorkspaceRoot:    c.Config.WorkspaceRoot,
			Preset:           c.Config.Preset,
			Executor:         c.Config.Executor.Type,
			Channels:         channelNames,
			SchedulerEnabled: c.Config.Scheduler.Enabled,
			SchedulerJobs:    schedulerJobs,
			WebEnabled:       webEnabled,
			WebAddr:          webAddr,
			DrainTimeout:     drainTimeout,
		})
	}

	logger.Info(serveCtx, "starting xtwin daemon",
		zap.String("workspace", c.Config.Workspace.Name),
		zap.Int("channels", len(serveables)),
		zap.Bool("scheduler_enabled", c.Config.Scheduler.Enabled),
		zap.Bool("web_enabled", webEnabled),
		zap.String("executor", c.Config.Executor.Type),
		zap.Duration("drain_timeout", drainTimeout),
	)

	var wg sync.WaitGroup
	if webSrv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if serveErr := webSrv.ListenAndServe(serveCtx); serveErr != nil && serveCtx.Err() == nil {
				logger.Error(serveCtx, "web console exited with error", zap.Error(serveErr))
				stop()
			}
		}()
	}

	if c.Config.Scheduler.Enabled && runner != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.Info(serveCtx, "starting 0-token background scheduler", zap.Int("jobs", len(runner.List())))
			runner.Start(serveCtx)
		}()
	}

	type asyncCardMaintainer interface {
		EnableAsyncCardMaintenance()
		DrainCardMaintenance(context.Context) error
	}
	eng.EnableAsyncSideEffects()
	for _, ch := range c.Host.Channels() {
		if am, ok := ch.(asyncCardMaintainer); ok {
			am.EnableAsyncCardMaintenance()
		}
	}

	if channels := c.Host.Channels(); len(channels) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eng.StartMenuHealthRefresher(serveCtx, channels, kernel.DefaultMenuHealthRefreshInterval)
		}()
	}

	var channelLocker store.DistributedChannelLocker
	if locker, ok := c.Store.(store.DistributedChannelLocker); ok && !store.IsNil(locker) {
		channelLocker = locker
	}
	for _, sc := range serveables {
		wg.Add(1)
		go func(channel sdk.ServeableChannel) {
			defer wg.Done()
			runServeableChannelWithHA(serveCtx, channelLocker, channel, func(evCtx context.Context, ev sdk.Event) {
				if subErr := dispatcher.Submit(evCtx, channel, ev); subErr != nil {
					logger.Warn(evCtx, "failed submitting inbound channel event to dispatcher",
						zap.String("channel", channel.Name()),
						zap.String("error", logger.RedactSecrets(subErr.Error())),
					)
				}
			}, opts.HA)
		}(sc)
	}

	if opts.ReloadSigCh != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.runReloadSignalLoop(serveCtx, opts.ReloadSigCh)
		}()
	}

	if c.NodeTasks != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, reattachErr := c.NodeTasks.ReattachPending(serveCtx, nil, func(out execrt.NodeTaskOutcome) {
				deliverReattachedNodeTaskOutcome(serveCtx, c, eng, out)
			})
			if reattachErr != nil && serveCtx.Err() == nil {
				logger.Warn(serveCtx, "failed reattaching pending node tasks",
					zap.String("error", logger.RedactSecrets(reattachErr.Error())),
				)
			}
		}()
	}

	drainDeadline := WaitForServeShutdownOrMaintenance(
		serveCtx,
		stop,
		dispatcher,
		opts.MaintenanceSigCh,
		webDrainCh,
		drainTimeout,
		defaultServeDrainProgressInterval,
		defaultServeDrainPollInterval,
		nil,
	)

	wg.Wait()
	baseCtx := context.WithoutCancel(serveCtx)
	finalTimeout := time.Until(drainDeadline)
	if finalTimeout <= 0 {
		finalTimeout = minExpiredDrainGrace
	}
	if finalTimeout > drainTimeout {
		finalTimeout = drainTimeout
	}
	if drainErr := DrainDispatcherWithProgress(baseCtx, dispatcher, finalTimeout, defaultServeDrainProgressInterval, nil); drainErr != nil {
		logger.Warn(baseCtx, "ingress dispatcher drain timed out", zap.Error(drainErr))
	}
	seTimeout := finalTimeout
	if seTimeout < 5*time.Second {
		seTimeout = 5 * time.Second
	}
	if seTimeout > 15*time.Second {
		seTimeout = 15 * time.Second
	}
	seCtx, seCancel := context.WithTimeout(baseCtx, seTimeout)
	defer seCancel()
	if seErr := eng.DrainSideEffects(seCtx); seErr != nil {
		logger.Warn(baseCtx, "engine side-effects drain timed out", zap.Error(seErr))
	}
	for _, ch := range c.Host.Channels() {
		if am, ok := ch.(asyncCardMaintainer); ok {
			if cmErr := am.DrainCardMaintenance(seCtx); cmErr != nil {
				logger.Warn(baseCtx, "channel card maintenance drain timed out",
					zap.String("channel", ch.Name()),
					zap.Error(cmErr),
				)
			}
		}
	}
	logger.Info(baseCtx, "xtwin daemon stopped gracefully")
	return nil
}

// NewServeDispatcher constructs an IngressDispatcher wired to eng and the container's config/store/budget.
func (c *Container) NewServeDispatcher(eng *kernel.Engine) *execrt.IngressDispatcher {
	if c == nil || c.Config == nil || eng == nil {
		return nil
	}
	budget := eng.SubprocessBudget()
	if budget == nil {
		budget = execrt.DefaultSubprocessBudget()
	}
	evTimeout := c.Config.EventTimeoutDuration()
	workExpressSlots := c.Config.Admission.HumanExpressSlotsValue()
	return execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:                 eng.Router(),
		VisionEnricher:         eng.VisionEnricher(),
		SubprocessLimiter:      budget.Acquire,
		DeferredStore:          c.Store,
		DeferredTTL:            c.Config.Outbox.DeferredTTLDuration(),
		DeferredMaxItems:       c.Config.Outbox.DeferredMaxItems,
		WorkWorkers:            c.Config.Admission.WorkWorkersValue(),
		WorkExpressSlots:       &workExpressSlots,
		EventTimeout:           evTimeout,
		ThreadBatchWindow:      c.Config.Admission.ThreadBatchWindowDuration(),
		ThreadBatchMaxMessages: c.Config.Admission.ThreadBatchMaxMessagesValue(),
		ProdEnvKeywords:        c.Config.EffectiveProdEnvKeywords(),
		HasActiveThreadTask:    eng.HasActiveThreadTask,
		CanSteerActiveRun:      eng.CanSteerActiveRun,
		MaintenanceMessage:     c.Config.Serve.MaintenanceNotice,
		OnDrainReject: func(nCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
			SendServeMaintenanceNotice(nCtx, c.Config.Identity.ReplyPrefix, channel, ev, deferred, msg)
		},
		Handler: func(hCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
			HandleServeChannelEvent(hCtx, evTimeout, eng, channel, ev)
			return nil
		},
	})
}

// ResolveServeDrainTimeout resolves the effective drain timeout from an explicit override or config.
func ResolveServeDrainTimeout(cfg *config.Config, flagOverride time.Duration) time.Duration {
	if flagOverride > 0 {
		return flagOverride
	}
	if cfg != nil {
		return cfg.Serve.DrainTimeoutDuration()
	}
	return DefaultServeDrainTimeout
}

// SendServeMaintenanceNotice delivers a maintenance-mode notice directly on channel without consuming Outbox keys.
func SendServeMaintenanceNotice(ctx context.Context, replyPrefix string, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
	if channel == nil || strings.TrimSpace(ev.ThreadID) == "" {
		return
	}
	reply := strings.TrimSpace(msg)
	if reply == "" {
		return
	}
	if pfx := strings.TrimSpace(replyPrefix); pfx != "" && !strings.HasPrefix(reply, pfx) {
		reply = pfx + " " + reply
	}
	// Send directly via channel instead of Engine.SendChannelReply so the Outbox idempotency key for ev.ID stays available for replay.
	if sendErr := channel.Send(ctx, ev.ThreadID, reply, replyMeta(ev)); sendErr != nil {
		logger.Warn(ctx, "failed sending maintenance drain notice",
			zap.String("channel", safeServeChannelName(channel, ev)),
			zap.Bool("deferred", deferred),
			zap.Error(sendErr),
		)
	}
}

// WaitForServeShutdownOrMaintenance blocks until ctx is canceled or a maintenance drain signal/web request triggers shutdown.
func WaitForServeShutdownOrMaintenance(
	ctx context.Context,
	stop context.CancelFunc,
	dispatcher *execrt.IngressDispatcher,
	maintSigCh <-chan os.Signal,
	webDrainCh <-chan web.DrainTriggerRequest,
	defaultTimeout time.Duration,
	progressInterval time.Duration,
	pollInterval time.Duration,
	onProgress func(event string, status execrt.DrainStatus),
) time.Time {
	if defaultTimeout <= 0 {
		defaultTimeout = DefaultServeDrainTimeout
	}
	if progressInterval <= 0 {
		progressInterval = defaultServeDrainProgressInterval
	}
	if pollInterval <= 0 {
		pollInterval = defaultServeDrainPollInterval
	}

	var (
		trigger string
		reason  string
		timeout = defaultTimeout
	)

	select {
	case <-ctx.Done():
		return time.Now().UTC().Add(defaultTimeout)
	case sig := <-maintSigCh:
		trigger = "signal"
		if sig != nil {
			reason = "signal:" + sig.String()
		} else {
			reason = "signal:SIGUSR1"
		}
	case req := <-webDrainCh:
		trigger = "web"
		reason = strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "web:" + req.Actor
		}
		if req.DrainTimeout > 0 {
			timeout = req.DrainTimeout
		}
	}

	deadline := time.Now().UTC().Add(timeout)
	dispatcher.EnterMaintenance(reason, deadline)
	baseCtx := context.WithoutCancel(ctx)
	st := dispatcher.DrainStatus()
	logger.Info(baseCtx, "entered maintenance drain mode",
		zap.String("trigger", trigger),
		zap.String("reason", reason),
		zap.Duration("drain_timeout", timeout),
		zap.Int("in_flight", st.InFlight),
		zap.Int("work_in_use", st.WorkInUse),
	)
	if onProgress != nil {
		onProgress("entered_maintenance", st)
	}

	deadlineTimer := time.NewTimer(timeout)
	defer deadlineTimer.Stop()
	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()
	progressTicker := time.NewTicker(progressInterval)
	defer progressTicker.Stop()

	for {
		st = dispatcher.DrainStatus()
		if st.InFlight == 0 {
			logger.Info(baseCtx, "maintenance drain complete; shutting down daemon",
				zap.Int("in_flight", st.InFlight),
				zap.Int64("deferred_during_drain", st.DeferredDuringDrain),
				zap.Int64("rejected_during_drain", st.RejectedDuringDrain),
			)
			if onProgress != nil {
				onProgress("maintenance_complete", st)
			}
			stop()
			return deadline
		}
		select {
		case <-ctx.Done():
			return deadline
		case <-deadlineTimer.C:
			st = dispatcher.DrainStatus()
			logger.Warn(baseCtx, "maintenance drain window timed out; shutting down daemon",
				zap.Int("in_flight", st.InFlight),
				zap.Int("work_in_use", st.WorkInUse),
				zap.Int64("deferred_during_drain", st.DeferredDuringDrain),
				zap.Int64("rejected_during_drain", st.RejectedDuringDrain),
			)
			if onProgress != nil {
				onProgress("maintenance_timeout", st)
			}
			stop()
			return deadline
		case <-pollTicker.C:
		case <-progressTicker.C:
			st = dispatcher.DrainStatus()
			if st.InFlight > 0 {
				logger.Info(baseCtx, "maintenance drain in progress",
					zap.Int("in_flight", st.InFlight),
					zap.Int("work_in_use", st.WorkInUse),
					zap.Int64("deferred_during_drain", st.DeferredDuringDrain),
					zap.Int64("rejected_during_drain", st.RejectedDuringDrain),
					zap.Duration("remaining", time.Until(deadline).Truncate(time.Millisecond)),
				)
				if onProgress != nil {
					onProgress("maintenance_progress", st)
				}
			}
		}
	}
}

// DrainDispatcherWithProgress drains dispatcher until completion or timeout while logging periodic progress.
func DrainDispatcherWithProgress(
	ctx context.Context,
	dispatcher *execrt.IngressDispatcher,
	timeout time.Duration,
	progressInterval time.Duration,
	onProgress func(event string, status execrt.DrainStatus),
) error {
	if dispatcher == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultServeDrainTimeout
	}
	if progressInterval <= 0 {
		progressInterval = defaultServeDrainProgressInterval
	}

	drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer drainCancel()

	start := time.Now().UTC()
	deadline := start.Add(timeout)
	st := dispatcher.DrainStatus()
	logger.Info(drainCtx, "draining ingress dispatcher",
		zap.Duration("drain_timeout", timeout),
		zap.Int("in_flight", st.InFlight),
		zap.Int("work_in_use", st.WorkInUse),
	)
	if onProgress != nil {
		onProgress("drain_started", st)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- dispatcher.Drain(drainCtx)
	}()

	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()

	for {
		select {
		case drainErr := <-errCh:
			final := dispatcher.DrainStatus()
			logger.Info(drainCtx, "ingress dispatcher drain finished",
				zap.Int("in_flight", final.InFlight),
				zap.Int64("deferred_during_drain", final.DeferredDuringDrain),
				zap.Int64("rejected_during_drain", final.RejectedDuringDrain),
				zap.Duration("elapsed", time.Since(start).Truncate(time.Millisecond)),
				zap.Bool("timed_out", drainErr != nil),
			)
			if onProgress != nil {
				onProgress("drain_finished", final)
			}
			return drainErr
		case <-ticker.C:
			cur := dispatcher.DrainStatus()
			logger.Info(drainCtx, "draining in-flight tasks",
				zap.Int("in_flight", cur.InFlight),
				zap.Int("work_in_use", cur.WorkInUse),
				zap.Duration("elapsed", time.Since(start).Truncate(time.Millisecond)),
				zap.Duration("remaining", time.Until(deadline).Truncate(time.Millisecond)),
			)
			if onProgress != nil {
				onProgress("drain_progress", cur)
			}
		}
	}
}

// HandleServeChannelEvent processes a single inbound channel event with the default progress card update interval.
func HandleServeChannelEvent(evCtx context.Context, eventTimeout time.Duration, eng *kernel.Engine, channel sdk.ServeableChannel, ev sdk.Event) {
	HandleServeChannelEventWithProgressInterval(evCtx, eventTimeout, eng, channel, ev, defaultServeProgressUpdateInterval)
}

// HandleServeChannelEventWithProgressInterval processes a single inbound channel event with a custom progress card throttle interval.
func HandleServeChannelEventWithProgressInterval(
	evCtx context.Context,
	eventTimeout time.Duration,
	eng *kernel.Engine,
	channel sdk.ServeableChannel,
	ev sdk.Event,
	progressInterval time.Duration,
) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error(evCtx, "panic recovered in channel event handler",
				zap.String("channel", safeServeChannelName(channel, ev)),
				zap.Any("panic", r),
			)
		}
	}()
	baseCtx := evCtx
	if !execrt.IsEventPreEnriched(evCtx) {
		baseCtx = context.WithoutCancel(evCtx)
	}
	hCtx, cancel := context.WithTimeout(baseCtx, eventTimeout)
	defer cancel()
	hCtx = kernel.WithSourceChannel(hCtx, channel)
	ev.Metadata = execrt.SanitizeInboundMetadata(ev.Metadata)
	hCtx = eng.AttachSubprocessContext(hCtx, ev)
	if ev.Kind == "action" && ev.Metadata[sdk.MetaKeyApprovalID] != "" && ev.Metadata[sdk.MetaKeyMenuIntentID] == "" && ev.Metadata[sdk.MetaKeyIntentID] == "" {
		HandleInboundAction(hCtx, eng, channel, ev)
		return
	}
	if !execrt.IsEventPreEnriched(evCtx) && channel != nil {
		if enricher, ok := channel.(sdk.EventEnricher); ok {
			enriched, keep := enricher.EnrichEvent(hCtx, ev)
			if !keep {
				return
			}
			enriched.Metadata = execrt.SanitizeInboundMetadata(enriched.Metadata)
			ev = enriched
		}
	}
	chName := safeServeChannelName(channel, ev)
	ev.Channel = chName

	route := eng.RouteEvent(ev)
	var (
		progressMu    sync.Mutex
		updateCardMu  sync.Mutex
		progressCh    sdk.ProgressChannel
		cardRef       string
		progressAgent string
		lastUpdate    time.Time
		lastStatus    string
	)
	if channel != nil && !eng.HasSeenEventFor(hCtx, chName, ev.ID) && !eng.ShouldSkipProgressContext(hCtx, ev) {
		if pc, ok := channel.(sdk.ProgressChannel); ok {
			progressCh = pc
			hCtx = kernel.WithProgressStarter(hCtx, func(startCtx context.Context, startEv sdk.Event, startRoute intake.RouteResult) string {
				if startRoute.Mode != intake.RouteModeDirect && startRoute.Mode != intake.RouteModeDefault {
					return ""
				}
				ref, startErr := pc.StartProgress(startCtx, startEv, startRoute.AgentName, startRoute.Body)
				if startErr != nil || ref == "" {
					return ""
				}
				progressMu.Lock()
				cardRef = ref
				progressAgent = startRoute.AgentName
				progressMu.Unlock()
				return ref
			})
			if updater, canUpdate := pc.(sdk.ProgressUpdateChannel); canUpdate && !shouldSuppressLiveGroupProgress(eng, ev) {
				hCtx = sdk.WithProgressFunc(hCtx, func(status string) {
					trimmed := strings.TrimSpace(status)
					if trimmed == "" {
						return
					}
					progressMu.Lock()
					ref := cardRef
					agent := progressAgent
					if ref == "" || trimmed == lastStatus {
						progressMu.Unlock()
						return
					}
					now := time.Now()
					if progressInterval > 0 && !lastUpdate.IsZero() && now.Sub(lastUpdate) < progressInterval {
						progressMu.Unlock()
						return
					}
					lastUpdate = now
					lastStatus = trimmed
					progressMu.Unlock()

					updateCardMu.Lock()
					updErr := updater.UpdateProgress(hCtx, ev, ref, agent, trimmed)
					updateCardMu.Unlock()
					if updErr != nil {
						logger.Warn(hCtx, "failed updating progress card",
							zap.String("channel", chName),
							zap.Error(updErr),
						)
					}
				})
			}
		}
	}
	res, handleErr := eng.HandleEvent(hCtx, ev)
	if ev.RequestID == "" && res.RequestID != "" {
		ev.RequestID = res.RequestID
	}
	progressMu.Lock()
	startedCardRef := cardRef
	progressMu.Unlock()
	if startedCardRef != "" && progressCh != nil {
		agentName := route.AgentName
		if res.Route.AgentName != "" {
			agentName = res.Route.AgentName
		}
		var disp sdk.DispatchResult
		switch {
		case res.Status == "coalesced":
			if strings.TrimSpace(res.Reply) != "" {
				disp.Output = res.Reply
			} else {
				disp.Output = "Coalesced into active incident response."
			}
		case res.Status == kernel.TaskStatusDispatched:
			if res.Dispatch != nil && strings.TrimSpace(res.Dispatch.Output) != "" {
				disp = *res.Dispatch
			} else {
				disp.Output = "Dispatched to " + agentName + "."
			}
		case res.SuppressSourceReply:
			if res.Approval != nil {
				disp.Output = "Escalated for owner review."
			} else {
				disp.Output = "No action required."
			}
		case res.Dispatch != nil:
			disp = *res.Dispatch
		default:
			disp.Output = res.Reply
		}
		updateCardMu.Lock()
		finishErr := progressCh.FinishProgress(hCtx, ev, startedCardRef, agentName, disp, handleErr)
		updateCardMu.Unlock()
		if finishErr == nil {
			return
		}
	}
	if handleErr != nil {
		logger.Warn(hCtx, "event handling failed",
			zap.String("channel", chName),
			zap.Error(handleErr),
		)
		if res.MenuCard != nil && !res.SuppressSourceReply {
			if DeliverServeMenuCard(hCtx, channel, ev, res.MenuCard) {
				return
			}
		}
		if channel != nil && !res.SuppressSourceReply && res.Reply != "" {
			_ = eng.SendChannelReply(hCtx, channel, ev, res.Reply, replyMeta(ev))
		}
		return
	}
	if channel == nil || res.SuppressSourceReply {
		return
	}
	if res.MenuCard != nil {
		if DeliverServeMenuCard(hCtx, channel, ev, res.MenuCard) {
			return
		}
	}
	if res.Reply != "" {
		if sendErr := eng.SendChannelReply(hCtx, channel, ev, res.Reply, replyMeta(ev)); sendErr != nil {
			logger.Warn(hCtx, "failed sending channel reply",
				zap.String("channel", chName),
				zap.Error(sendErr),
			)
		}
	}
}

// DeliverServeMenuCard sends an interactive menu card over channel if it implements InteractiveChannel.
func DeliverServeMenuCard(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, view *kernel.MenuCardView) bool {
	if channel == nil || view == nil {
		return false
	}
	ic, ok := channel.(sdk.InteractiveChannel)
	if !ok {
		return false
	}
	menuMeta := make(map[string]string, 10)
	if view.Revision > 0 {
		menuMeta["menu_revision"] = strconv.FormatUint(view.Revision, 10)
	}
	if buttonsJSON := view.ButtonsPayloadJSON(); buttonsJSON != "" {
		menuMeta[sdk.MetaKeyMenuButtonsJSON] = buttonsJSON
	}
	if view.InputField != nil && strings.TrimSpace(view.InputField.Label) != "" {
		menuMeta["menu_input_label"] = strings.TrimSpace(view.InputField.Label)
		menuMeta["menu_input_value"] = view.InputField.DefaultValue
		if view.InputField.LongText {
			menuMeta["menu_input_long"] = "true"
		}
	}
	if ev.Metadata != nil {
		if explicit := strings.TrimSpace(ev.Metadata[sdk.MetaKeyExistingMessageID]); explicit != "" {
			menuMeta[sdk.MetaKeyExistingMessageID] = explicit
		}
		if v := strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]); v != "" {
			menuMeta[sdk.MetaKeyChatType] = v
		}
	}
	if ctxCh, ok := channel.(sdk.MenuCardContextChannel); ok {
		for k, v := range ctxCh.MenuCardContext(ev) {
			if strings.TrimSpace(v) != "" {
				menuMeta[k] = v
			}
		}
	}
	_, menuErr := ic.SendApprovalCard(ctx, ev.ThreadID, sdk.ApprovalCard{
		ApprovalID: "MENU",
		Kind:       "menu",
		Title:      view.Title,
		Subject:    "Control Menu",
		Summary:    view.Markdown,
		Metadata:   menuMeta,
	})
	return menuErr == nil
}

// HandleInboundAction dispatches an interactive card callback action through eng and updates the callback card.
func HandleInboundAction(ctx context.Context, eng *kernel.Engine, ch sdk.ServeableChannel, ev sdk.Event) {
	meta := execrt.SanitizeInboundMetadata(ev.Metadata)
	editedReply := ""
	if ev.Metadata != nil {
		editedReply = strings.TrimSpace(ev.Metadata[sdk.MetaKeyEditedDraftReply])
		if editedReply == "" {
			editedReply = strings.TrimSpace(ev.Metadata[sdk.MetaKeyContextValue])
		}
	}
	act := sdk.ActionEvent{
		ApprovalID:       ev.Metadata[sdk.MetaKeyApprovalID],
		Action:           ev.Metadata["action"],
		ActorID:          ev.ActorID,
		CallbackToken:    ev.Metadata[sdk.MetaKeyCallbackToken],
		Channel:          ch.Name(),
		ThreadID:         ev.ThreadID,
		EditedDraftReply: editedReply,
		SelectedOption:   ev.Metadata[sdk.MetaKeySelectedOption],
		Metadata:         meta,
	}
	outcome, err := eng.HandleAction(ctx, act)
	if err != nil {
		logger.Warn(ctx, "approval action handling failed",
			zap.String("approval_id", act.ApprovalID),
			zap.String("action", act.Action),
			zap.Error(err),
		)
		return
	}
	if ic, ok := ch.(sdk.InteractiveChannel); ok {
		if updErr := ic.UpdateCallbackCard(ctx, act.CallbackToken, outcome, act.ActorID); updErr != nil {
			logger.Warn(ctx, "failed updating interactive callback card",
				zap.String("approval_id", act.ApprovalID),
				zap.Error(updErr),
			)
		}
	}
}

func shouldSuppressLiveGroupProgress(eng *kernel.Engine, ev sdk.Event) bool {
	if eng == nil || ev.Metadata == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return false
	}
	radar := eng.Radar()
	if radar == nil || !radar.HasOwnerDMTarget() {
		return false
	}
	return !radar.IsConfiguredOwner(ev.ActorID)
}

func safeServeChannelName(ch sdk.ServeableChannel, ev sdk.Event) string {
	if s := strings.TrimSpace(ev.Channel); s != "" {
		return s
	}
	if ch != nil {
		if s := strings.TrimSpace(ch.Name()); s != "" {
			return s
		}
	}
	return "default"
}

func replyMeta(ev sdk.Event) map[string]string {
	m := make(map[string]string, 5)
	if ev.Metadata == nil {
		return m
	}
	if v := ev.Metadata[sdk.MetaKeyMessageID]; v != "" {
		m[sdk.MetaKeyReplyTo] = v
	}
	for _, key := range []string{"sender_open_dingtalk_id", "conversation_id", "event_type", "chat_type"} {
		if v := ev.Metadata[key]; v != "" {
			m[key] = v
		}
	}
	return m
}

func deliverReattachedNodeTaskOutcome(serveCtx context.Context, c *Container, eng *kernel.Engine, out execrt.NodeTaskOutcome) {
	if serveCtx.Err() != nil || c == nil || eng == nil {
		return
	}
	chName := strings.TrimSpace(out.Channel)
	threadID := strings.TrimSpace(out.ThreadID)
	if chName == "" || threadID == "" {
		return
	}
	host := c.CurrentHost()
	if host == nil {
		return
	}
	var targetCh sdk.Channel
	for _, ch := range host.Channels() {
		if ch != nil && strings.EqualFold(strings.TrimSpace(ch.Name()), chName) {
			targetCh = ch
			break
		}
	}
	if targetCh == nil {
		return
	}
	reply := strings.TrimSpace(out.Stdout)
	if reply == "" {
		reply = strings.TrimSpace(out.Output)
	}
	if out.Status != node.TaskStateSucceeded {
		errDetail := logger.RedactSecrets(strings.TrimSpace(out.Error))
		if errDetail == "" {
			errDetail = logger.RedactSecrets(strings.TrimSpace(out.Stderr))
		}
		if errDetail == "" {
			errDetail = fmt.Sprintf("exit code %d (status=%s)", out.ExitCode, out.Status)
		}
		if reply != "" {
			reply += "\n\nerror: " + errDetail
		} else {
			reply = fmt.Sprintf("node task %s failed: %s", out.Handle, errDetail)
		}
	}
	if reply == "" {
		reply = fmt.Sprintf("node task %s completed.", out.Handle)
	}
	replyTimeout := 30 * time.Second
	if cfg := c.CurrentConfig(); cfg != nil {
		if d := cfg.EventTimeoutDuration(); d > 0 && d < replyTimeout {
			replyTimeout = d
		}
	}
	sendCtx, cancel := context.WithTimeout(serveCtx, replyTimeout)
	defer cancel()
	ev := sdk.Event{
		ID:        "node_task:" + out.Handle,
		RequestID: out.RequestID,
		Channel:   chName,
		ActorID:   out.Actor,
		ThreadID:  threadID,
	}
	if sendErr := eng.SendChannelReply(sendCtx, targetCh, ev, reply, nil); sendErr != nil {
		logger.Warn(sendCtx, "failed delivering reattached node task reply",
			zap.String("handle", out.Handle),
			zap.String("channel", chName),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

package cli

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultServeDrainTimeout          = config.DefaultServeDrainTimeout
	defaultServeDrainProgressInterval = 2 * time.Second
	defaultServeDrainPollInterval     = 50 * time.Millisecond
	minExpiredDrainGrace              = 50 * time.Millisecond
)

func (a *app) newServeCmd() *cobra.Command {
	var (
		webFlag          bool
		webAddr          string
		drainTimeoutFlag time.Duration
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run XTwin long-lived daemon (ServeableChannels + 0-Token Scheduler + optional embedded Web Console)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if drainTimeoutFlag < 0 {
				return errcode.ErrParamInvalid.WithMsg("--drain-timeout must be >= 0")
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			maintSigCh := make(chan os.Signal, 1)
			notifyMaintenanceSignal(maintSigCh)
			defer stopMaintenanceSignal(maintSigCh)

			deps, err := a.loadRuntimeForDaemon(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			serveables := make([]sdk.ServeableChannel, 0)
			for _, ch := range deps.host.Channels() {
				if sc, ok := ch.(sdk.ServeableChannel); ok {
					serveables = append(serveables, sc)
				}
			}

			webEnabled := webFlag || strings.TrimSpace(webAddr) != "" || deps.cfg.Web.Enabled
			if len(serveables) == 0 && !deps.cfg.Scheduler.Enabled && !webEnabled {
				return errcode.ErrConfigInvalid.
					WithMsg("no serveable channels, scheduler, or web console enabled in workspace config").
					WithHint("pass --web to launch the embedded Web Console, or enable channels/scheduler in config.yaml")
			}

			drainTimeout := resolveServeDrainTimeout(deps.cfg, drainTimeoutFlag)
			eng := deps.newEngine()
			budget := execrt.DefaultSubprocessBudget()
			eng.SetSubprocessBudget(budget)
			evTimeout := deps.cfg.EventTimeoutDuration()
			workExpressSlots := deps.cfg.Admission.HumanExpressSlotsValue()
			dispatcher := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
				Router:                 eng.Router(),
				VisionEnricher:         eng.VisionEnricher(),
				SubprocessLimiter:      budget.Acquire,
				DeferredStore:          deps.store,
				DeferredTTL:            deps.cfg.Outbox.DeferredTTLDuration(),
				DeferredMaxItems:       deps.cfg.Outbox.DeferredMaxItems,
				WorkWorkers:            deps.cfg.Admission.WorkWorkersValue(),
				WorkExpressSlots:       &workExpressSlots,
				EventTimeout:           evTimeout,
				ThreadBatchWindow:      deps.cfg.Admission.ThreadBatchWindowDuration(),
				ThreadBatchMaxMessages: deps.cfg.Admission.ThreadBatchMaxMessagesValue(),
				HasActiveThreadTask:    eng.HasActiveThreadTask,
				CanSteerActiveRun:      eng.CanSteerActiveRun,
				MaintenanceMessage:     deps.cfg.Serve.MaintenanceNotice,
				OnDrainReject: func(nCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
					sendServeMaintenanceNotice(nCtx, deps.cfg.Identity.ReplyPrefix, channel, ev, deferred, msg)
				},
				Handler: func(hCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
					handleServeChannelEvent(hCtx, evTimeout, eng, channel, ev)
					return nil
				},
			})
			runner := buildScheduler(deps, eng)

			webDrainCh := make(chan web.DrainTriggerRequest, 1)
			var webSrv *web.Server
			if webEnabled {
				webSrv, err = web.New(web.Options{
					Addr:       strings.TrimSpace(webAddr),
					Config:     deps.cfg,
					Store:      deps.store,
					Host:       deps.host,
					Engine:     eng,
					Dispatcher: dispatcher,
					Tools:      deps.tools,
					Scheduler:  runner,
					OnDrainTrigger: func(req web.DrainTriggerRequest) {
						select {
						case webDrainCh <- req:
						default:
						}
					},
				})
				if err != nil {
					return err
				}
				eng.SetActionConfirmURLMinter(webSrv.MintActionConfirmURL)
			}

			logger.Info(ctx, "starting xtwin daemon",
				zap.String("workspace", deps.cfg.Workspace.Name),
				zap.Int("channels", len(serveables)),
				zap.Bool("scheduler_enabled", deps.cfg.Scheduler.Enabled),
				zap.Bool("web_enabled", webEnabled),
				zap.String("executor", deps.cfg.Executor.Type),
				zap.Duration("drain_timeout", drainTimeout),
			)

			var wg sync.WaitGroup
			if webSrv != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if serveErr := webSrv.ListenAndServe(ctx); serveErr != nil && ctx.Err() == nil {
						logger.Error(ctx, "web console exited with error", zap.Error(serveErr))
						stop()
					}
				}()
			}

			if deps.cfg.Scheduler.Enabled {
				wg.Add(1)
				go func() {
					defer wg.Done()
					logger.Info(ctx, "starting 0-token background scheduler", zap.Int("jobs", len(runner.List())))
					runner.Start(ctx)
				}()
			}

			if channels := deps.host.Channels(); len(channels) > 0 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					eng.StartMenuHealthRefresher(ctx, channels, kernel.DefaultMenuHealthRefreshInterval)
				}()
			}

			for _, sc := range serveables {
				wg.Add(1)
				go func(channel sdk.ServeableChannel) {
					defer wg.Done()
					logger.Info(ctx, "channel listener starting", zap.String("channel", channel.Name()))
					listenErr := channel.Listen(ctx, func(evCtx context.Context, ev sdk.Event) {
						if subErr := dispatcher.Submit(evCtx, channel, ev); subErr != nil {
							logger.Warn(evCtx, "failed submitting inbound channel event to dispatcher",
								zap.String("channel", channel.Name()),
								zap.String("error", logger.RedactSecrets(subErr.Error())),
							)
						}
					})
					if listenErr != nil && ctx.Err() == nil {
						logger.Error(ctx, "channel listener exited with error",
							zap.String("channel", channel.Name()),
							zap.Error(listenErr),
						)
					}
				}(sc)
			}

			drainDeadline := waitForServeShutdownOrMaintenance(
				ctx,
				stop,
				dispatcher,
				maintSigCh,
				webDrainCh,
				drainTimeout,
				defaultServeDrainProgressInterval,
				defaultServeDrainPollInterval,
				nil,
			)

			wg.Wait()
			baseCtx := context.WithoutCancel(ctx)
			finalTimeout := time.Until(drainDeadline)
			if finalTimeout <= 0 {
				finalTimeout = minExpiredDrainGrace
			}
			if finalTimeout > drainTimeout {
				finalTimeout = drainTimeout
			}
			if drainErr := drainDispatcherWithProgress(baseCtx, dispatcher, finalTimeout, defaultServeDrainProgressInterval, nil); drainErr != nil {
				logger.Warn(baseCtx, "ingress dispatcher drain timed out", zap.Error(drainErr))
			}
			logger.Info(baseCtx, "xtwin daemon stopped gracefully")
			return nil
		},
	}
	cmd.Flags().BoolVar(&webFlag, "web", false, "Enable the embedded single-binary Web Console (default 127.0.0.1:8080)")
	cmd.Flags().StringVar(&webAddr, "web-addr", "", "Listen address for the embedded Web Console (implies --web, e.g. 127.0.0.1:8080)")
	cmd.Flags().DurationVar(&drainTimeoutFlag, "drain-timeout", 0, "Graceful maintenance/shutdown drain timeout (overrides serve.drain_timeout, default 20s)")
	return cmd
}

func resolveServeDrainTimeout(cfg *config.Config, flagOverride time.Duration) time.Duration {
	if flagOverride > 0 {
		return flagOverride
	}
	if cfg != nil {
		return cfg.Serve.DrainTimeoutDuration()
	}
	return defaultServeDrainTimeout
}

func sendServeMaintenanceNotice(ctx context.Context, replyPrefix string, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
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

func waitForServeShutdownOrMaintenance(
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
		defaultTimeout = defaultServeDrainTimeout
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

func drainDispatcherWithProgress(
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
		timeout = defaultServeDrainTimeout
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

const defaultServeProgressUpdateInterval = 1500 * time.Millisecond

func handleServeChannelEvent(evCtx context.Context, eventTimeout time.Duration, eng *kernel.Engine, channel sdk.ServeableChannel, ev sdk.Event) {
	handleServeChannelEventWithProgressInterval(evCtx, eventTimeout, eng, channel, ev, defaultServeProgressUpdateInterval)
}

func handleServeChannelEventWithProgressInterval(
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
	ev.Metadata = sanitizeInboundActionMetadata(ev.Metadata)
	hCtx = eng.AttachSubprocessContext(hCtx, ev)
	if ev.Kind == "action" && ev.Metadata[sdk.MetaKeyApprovalID] != "" && ev.Metadata["menu_intent_id"] == "" && ev.Metadata["intent_id"] == "" {
		handleInboundAction(hCtx, eng, channel, ev)
		return
	}
	if !execrt.IsEventPreEnriched(evCtx) && channel != nil {
		if enricher, ok := channel.(sdk.EventEnricher); ok {
			enriched, keep := enricher.EnrichEvent(hCtx, ev)
			if !keep {
				return
			}
			enriched.Metadata = sanitizeInboundActionMetadata(enriched.Metadata)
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
			if deliverServeMenuCard(hCtx, channel, ev, res.MenuCard) {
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
		if deliverServeMenuCard(hCtx, channel, ev, res.MenuCard) {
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

func replyMeta(ev sdk.Event) map[string]string {
	m := make(map[string]string, 5)
	if ev.Metadata == nil {
		return m
	}
	if v := ev.Metadata["message_id"]; v != "" {
		m[sdk.MetaKeyReplyTo] = v
	}
	for _, key := range []string{"sender_open_dingtalk_id", "conversation_id", "event_type", "chat_type"} {
		if v := ev.Metadata[key]; v != "" {
			m[key] = v
		}
	}
	return m
}

func sanitizeInboundActionMetadata(raw map[string]string) map[string]string {
	return execrt.SanitizeInboundMetadata(raw)
}

func deliverServeMenuCard(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, view *kernel.MenuCardView) bool {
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
		menuMeta["menu_buttons_json"] = buttonsJSON
	}
	if view.InputField != nil && strings.TrimSpace(view.InputField.Label) != "" {
		menuMeta["menu_input_label"] = strings.TrimSpace(view.InputField.Label)
		menuMeta["menu_input_value"] = view.InputField.DefaultValue
		if view.InputField.LongText {
			menuMeta["menu_input_long"] = "true"
		}
	}
	if ev.Metadata != nil {
		if explicit := strings.TrimSpace(ev.Metadata["existing_message_id"]); explicit != "" {
			menuMeta["existing_message_id"] = explicit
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

func handleInboundAction(ctx context.Context, eng *kernel.Engine, ch sdk.ServeableChannel, ev sdk.Event) {
	meta := sanitizeInboundActionMetadata(ev.Metadata)
	editedReply := ""
	if ev.Metadata != nil {
		editedReply = strings.TrimSpace(ev.Metadata["edited_draft_reply"])
		if editedReply == "" {
			editedReply = strings.TrimSpace(ev.Metadata["context_value"])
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

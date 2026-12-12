package cli

import (
	"context"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultServeDrainTimeout = 20 * time.Second

func (a *app) newServeCmd() *cobra.Command {
	var (
		webFlag bool
		webAddr string
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run XTwin long-lived daemon (ServeableChannels + 0-Token Scheduler + optional embedded Web Console)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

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
				Handler: func(hCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
					handleServeChannelEvent(hCtx, evTimeout, eng, channel, ev)
					return nil
				},
			})
			runner := buildScheduler(deps, eng)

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

			wg.Wait()
			drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultServeDrainTimeout)
			if drainErr := dispatcher.Drain(drainCtx); drainErr != nil {
				logger.Warn(ctx, "ingress dispatcher drain timed out", zap.Error(drainErr))
			}
			drainCancel()
			logger.Info(ctx, "xtwin daemon stopped gracefully")
			return nil
		},
	}
	cmd.Flags().BoolVar(&webFlag, "web", false, "Enable the embedded single-binary Web Console (default 127.0.0.1:8080)")
	cmd.Flags().StringVar(&webAddr, "web-addr", "", "Listen address for the embedded Web Console (implies --web, e.g. 127.0.0.1:8080)")
	return cmd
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

func handleServeChannelEvent(evCtx context.Context, eventTimeout time.Duration, eng *kernel.Engine, channel sdk.ServeableChannel, ev sdk.Event) {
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
		progressMu sync.Mutex
		progressCh sdk.ProgressChannel
		cardRef    string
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
				progressMu.Unlock()
				return ref
			})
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
		if finishErr := progressCh.FinishProgress(hCtx, ev, startedCardRef, agentName, disp, handleErr); finishErr == nil {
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

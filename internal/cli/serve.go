package cli

import (
	"context"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run XTwin long-lived daemon (ServeableChannels + Interactive callbacks + 0-Token Scheduler)",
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
			if len(serveables) == 0 && !deps.cfg.Scheduler.Enabled {
				return errcode.ErrConfigInvalid.
					WithMsg("neither serveable channels nor scheduler are enabled in workspace config").
					WithHint("enable channels.feishu, channels.telegram, channels.dingtalk, or scheduler.enabled in config.yaml, or use 'xtwin chat'")
			}

			eng := kernel.NewEngine(deps.cfg, deps.store, deps.host)
			logger.Info(ctx, "starting xtwin daemon",
				zap.String("workspace", deps.cfg.Workspace.Name),
				zap.Int("channels", len(serveables)),
				zap.Bool("scheduler_enabled", deps.cfg.Scheduler.Enabled),
				zap.String("executor", deps.cfg.Executor.Type),
			)

			var wg sync.WaitGroup
			if deps.cfg.Scheduler.Enabled {
				runner := buildScheduler(deps, eng)
				wg.Add(1)
				go func() {
					defer wg.Done()
					logger.Info(ctx, "starting 0-token background scheduler", zap.Int("jobs", len(runner.List())))
					runner.Start(ctx)
				}()
			}

			for _, sc := range serveables {
				wg.Add(1)
				go func(channel sdk.ServeableChannel) {
					defer wg.Done()
					logger.Info(ctx, "channel listener starting", zap.String("channel", channel.Name()))
					listenErr := channel.Listen(ctx, func(evCtx context.Context, ev sdk.Event) {
						go func() {
							defer func() {
								if r := recover(); r != nil {
									logger.Error(evCtx, "panic recovered in channel event handler",
										zap.String("channel", channel.Name()),
										zap.Any("panic", r),
									)
								}
							}()
							hCtx, cancel := context.WithTimeout(evCtx, 90*time.Second)
							defer cancel()
							if ev.Kind == "action" && ev.Metadata["approval_id"] != "" {
								handleInboundAction(hCtx, eng, channel, ev)
								return
							}
							res, handleErr := eng.HandleEvent(hCtx, ev)
							if handleErr != nil {
								logger.Warn(hCtx, "event handling failed",
									zap.String("channel", channel.Name()),
									zap.Error(handleErr),
								)
								if res.Reply != "" {
									_ = channel.Send(hCtx, ev.ThreadID, res.Reply, replyMeta(ev))
								}
								return
							}
							if res.Reply != "" {
								if sendErr := channel.Send(hCtx, ev.ThreadID, res.Reply, replyMeta(ev)); sendErr != nil {
									logger.Warn(hCtx, "failed sending channel reply",
										zap.String("channel", channel.Name()),
										zap.Error(sendErr),
									)
								}
							}
						}()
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
			logger.Info(ctx, "xtwin daemon stopped gracefully")
			return nil
		},
	}
}

func replyMeta(ev sdk.Event) map[string]string {
	m := make(map[string]string, 5)
	if ev.Metadata == nil {
		return m
	}
	if v := ev.Metadata["message_id"]; v != "" {
		m["reply_to"] = v
	}
	for _, key := range []string{"sender_open_dingtalk_id", "conversation_id", "event_type", "chat_type"} {
		if v := ev.Metadata[key]; v != "" {
			m[key] = v
		}
	}
	return m
}

func handleInboundAction(ctx context.Context, eng *kernel.Engine, ch sdk.ServeableChannel, ev sdk.Event) {
	act := sdk.ActionEvent{
		ApprovalID:    ev.Metadata["approval_id"],
		Action:        ev.Metadata["action"],
		ActorID:       ev.ActorID,
		CallbackToken: ev.Metadata["callback_token"],
		Channel:       ch.Name(),
		ThreadID:      ev.ThreadID,
		Metadata:      ev.Metadata,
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

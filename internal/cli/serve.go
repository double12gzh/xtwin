package cli

import (
	"context"
	"os/signal"
	"sync"
	"syscall"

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
		Short: "Run XTwin long-lived daemon listening on all enabled ServeableChannels",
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
			if len(serveables) == 0 {
				return errcode.ErrConfigInvalid.
					WithMsg("no serveable inbound channels enabled in workspace config").
					WithHint("enable a channel such as channels.feishu.enabled: true in config.yaml, or use 'xtwin chat' for CLI mode")
			}

			eng := kernel.NewEngine(deps.cfg, deps.store, deps.host)
			logger.Info(ctx, "starting xtwin daemon",
				zap.String("workspace", deps.cfg.Workspace.Name),
				zap.Int("channels", len(serveables)),
				zap.String("executor", deps.cfg.Executor.Type),
			)

			var wg sync.WaitGroup
			for _, sc := range serveables {
				wg.Add(1)
				go func(channel sdk.ServeableChannel) {
					defer wg.Done()
					logger.Info(ctx, "channel listener starting", zap.String("channel", channel.Name()))
					listenErr := channel.Listen(ctx, func(evCtx context.Context, ev sdk.Event) {
						res, handleErr := eng.HandleEvent(evCtx, ev)
						if handleErr != nil {
							logger.Warn(evCtx, "event handling failed",
								zap.String("channel", channel.Name()),
								zap.Error(handleErr),
							)
							if res.Reply != "" {
								_ = channel.Send(evCtx, ev.ThreadID, res.Reply, map[string]string{"reply_to": ev.Metadata["message_id"]})
							}
							return
						}
						if res.Reply != "" {
							if sendErr := channel.Send(evCtx, ev.ThreadID, res.Reply, map[string]string{"reply_to": ev.Metadata["message_id"]}); sendErr != nil {
								logger.Warn(evCtx, "failed sending channel reply",
									zap.String("channel", channel.Name()),
									zap.Error(sendErr),
								)
							}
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
			logger.Info(ctx, "xtwin daemon stopped gracefully")
			return nil
		},
	}
}

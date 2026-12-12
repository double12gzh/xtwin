package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/runtime"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultServeDrainTimeout = runtime.DefaultServeDrainTimeout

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

			reloadSigCh := make(chan os.Signal, 1)
			notifyReloadSignal(reloadSigCh)
			defer stopReloadSignal(reloadSigCh)

			deps, err := a.loadRuntimeForDaemon(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			return deps.Serve(ctx, runtime.ServeOptions{
				Web:              webFlag,
				WebAddr:          webAddr,
				DrainTimeout:     drainTimeoutFlag,
				MaintenanceSigCh: maintSigCh,
				ReloadSigCh:      reloadSigCh,
			})
		},
	}
	cmd.Flags().BoolVar(&webFlag, "web", false, "Enable the embedded single-binary Web Console (default 127.0.0.1:8080)")
	cmd.Flags().StringVar(&webAddr, "web-addr", "", "Listen address for the embedded Web Console (implies --web, e.g. 127.0.0.1:8080)")
	cmd.Flags().DurationVar(&drainTimeoutFlag, "drain-timeout", 0, "Graceful maintenance/shutdown drain timeout (overrides serve.drain_timeout, default 20s)")
	return cmd
}

func resolveServeDrainTimeout(cfg *config.Config, flagOverride time.Duration) time.Duration {
	return runtime.ResolveServeDrainTimeout(cfg, flagOverride)
}

func sendServeMaintenanceNotice(ctx context.Context, replyPrefix string, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
	runtime.SendServeMaintenanceNotice(ctx, replyPrefix, channel, ev, deferred, msg)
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
	return runtime.WaitForServeShutdownOrMaintenance(ctx, stop, dispatcher, maintSigCh, webDrainCh, defaultTimeout, progressInterval, pollInterval, onProgress)
}

func drainDispatcherWithProgress(
	ctx context.Context,
	dispatcher *execrt.IngressDispatcher,
	timeout time.Duration,
	progressInterval time.Duration,
	onProgress func(event string, status execrt.DrainStatus),
) error {
	return runtime.DrainDispatcherWithProgress(ctx, dispatcher, timeout, progressInterval, onProgress)
}

func handleServeChannelEvent(evCtx context.Context, eventTimeout time.Duration, eng *kernel.Engine, channel sdk.ServeableChannel, ev sdk.Event) {
	runtime.HandleServeChannelEvent(evCtx, eventTimeout, eng, channel, ev)
}

func handleServeChannelEventWithProgressInterval(
	evCtx context.Context,
	eventTimeout time.Duration,
	eng *kernel.Engine,
	channel sdk.ServeableChannel,
	ev sdk.Event,
	progressInterval time.Duration,
) {
	runtime.HandleServeChannelEventWithProgressInterval(evCtx, eventTimeout, eng, channel, ev, progressInterval)
}

func handleInboundAction(ctx context.Context, eng *kernel.Engine, ch sdk.ServeableChannel, ev sdk.Event) {
	runtime.HandleInboundAction(ctx, eng, ch, ev)
}

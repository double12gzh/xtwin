package runtime

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultHAStandbyPollInterval = 2 * time.Second
	defaultHALeaseVerifyInterval = 5 * time.Second
	defaultHARetryInterval       = 1 * time.Second
)

// HAOptions configures distributed ServeableChannel consumer leader election and failover polling.
type HAOptions struct {
	StandbyPollInterval time.Duration
	LeaseVerifyInterval time.Duration
	RetryInterval       time.Duration
}

func (o HAOptions) withDefaults() HAOptions {
	if o.StandbyPollInterval <= 0 {
		o.StandbyPollInterval = defaultHAStandbyPollInterval
	}
	if o.LeaseVerifyInterval <= 0 {
		o.LeaseVerifyInterval = defaultHALeaseVerifyInterval
	}
	if o.RetryInterval <= 0 {
		o.RetryInterval = defaultHARetryInterval
	}
	return o
}

func runServeableChannelWithHA(
	ctx context.Context,
	locker store.DistributedChannelLocker,
	channel sdk.ServeableChannel,
	onEvent func(context.Context, sdk.Event),
	haOpts HAOptions,
) {
	if channel == nil {
		return
	}
	chName := safeServeChannelName(channel, sdk.Event{})
	if store.IsNil(locker) {
		logger.Info(ctx, "channel listener starting", zap.String("channel", chName))
		if listenErr := channel.Listen(ctx, onEvent); listenErr != nil && ctx.Err() == nil {
			logger.Error(ctx, "channel listener exited with error",
				zap.String("channel", chName),
				zap.Error(listenErr),
			)
		}
		return
	}

	opts := haOpts.withDefaults()
	verifier, hasVerifier := locker.(store.DistributedChannelLockVerifier)
	standbyLogged := false

	for {
		if ctx.Err() != nil {
			return
		}
		release, acquired, lockErr := locker.TryAcquireChannelLock(ctx, chName)
		if ctx.Err() != nil {
			return
		}
		if lockErr != nil {
			logger.Warn(ctx, "failed acquiring distributed channel leader lock",
				zap.String("channel", chName),
				zap.String("error", logger.RedactSecrets(lockErr.Error())),
			)
			if !waitHASleep(ctx, opts.RetryInterval) {
				return
			}
			continue
		}
		if !acquired {
			if !standbyLogged {
				logger.Info(ctx, "channel listener standing by; leader lease held by another replica",
					zap.String("channel", chName),
				)
				standbyLogged = true
			}
			if !waitHASleep(ctx, opts.StandbyPollInterval) {
				return
			}
			continue
		}

		standbyLogged = false
		logger.Info(ctx, "acquired distributed channel leader lease; starting listener",
			zap.String("channel", chName),
		)

		listenCtx, cancelListen := context.WithCancel(ctx)
		verifyDone := make(chan struct{})
		if hasVerifier {
			go monitorChannelLease(listenCtx, cancelListen, verifier, chName, opts.LeaseVerifyInterval, verifyDone)
		} else {
			close(verifyDone)
		}

		listenErr := channel.Listen(listenCtx, onEvent)
		cancelListen()
		<-verifyDone

		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		if relErr := release(relCtx); relErr != nil {
			logger.Warn(context.WithoutCancel(ctx), "failed releasing distributed channel leader lease",
				zap.String("channel", chName),
				zap.String("error", logger.RedactSecrets(relErr.Error())),
			)
		} else {
			logger.Info(context.WithoutCancel(ctx), "released distributed channel leader lease",
				zap.String("channel", chName),
			)
		}
		relCancel()

		if ctx.Err() != nil {
			return
		}
		if listenErr != nil {
			logger.Error(ctx, "channel listener exited with error; stepping down before retry",
				zap.String("channel", chName),
				zap.String("error", logger.RedactSecrets(listenErr.Error())),
			)
		} else {
			logger.Warn(ctx, "channel listener exited unexpectedly; stepping down before retry",
				zap.String("channel", chName),
			)
		}
		if !waitHASleep(ctx, opts.RetryInterval) {
			return
		}
	}
}

func monitorChannelLease(
	listenCtx context.Context,
	cancelListen context.CancelFunc,
	verifier store.DistributedChannelLockVerifier,
	chName string,
	interval time.Duration,
	done chan<- struct{},
) {
	defer close(done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-listenCtx.Done():
			return
		case <-ticker.C:
			if err := verifier.VerifyChannelLock(listenCtx, chName); err != nil {
				if listenCtx.Err() == nil {
					logger.Error(listenCtx, "distributed channel leader lease lost; stepping down",
						zap.String("channel", chName),
						zap.String("error", logger.RedactSecrets(err.Error())),
					)
					cancelListen()
				}
				return
			}
		}
	}
}

func waitHASleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

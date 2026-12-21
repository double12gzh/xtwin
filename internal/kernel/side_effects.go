package kernel

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultSideEffectConcurrency = 4
	trackerSilentCloseTimeout    = 30 * time.Second
	externalCardUpdateTimeout    = 20 * time.Second
)

type sideEffectRunner struct {
	enabled atomic.Bool
	mu      sync.Mutex
	sem     chan struct{}
	wg      sync.WaitGroup
}

func (r *sideEffectRunner) ensureSem() chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sem == nil {
		r.sem = make(chan struct{}, defaultSideEffectConcurrency)
	}
	return r.sem
}

// EnableAsyncSideEffects switches non-critical post-action side effects (silent tracker close
// and external approval card updates) to bounded background execution drained via DrainSideEffects.
// One-shot CLI commands and tests leave this disabled to retain synchronous execution.
func (e *Engine) EnableAsyncSideEffects() {
	if e == nil {
		return
	}
	_ = e.sideEffects.ensureSem()
	e.sideEffects.enabled.Store(true)
}

// DrainSideEffects waits until all in-flight async side effects finish or ctx expires.
func (e *Engine) DrainSideEffects(ctx context.Context) error {
	if e == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		e.sideEffects.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) runSideEffect(callCtx context.Context, name string, timeout time.Duration, fn func(context.Context)) {
	if fn == nil {
		return
	}
	if e == nil || !e.sideEffects.enabled.Load() {
		fn(callCtx)
		return
	}
	sem := e.sideEffects.ensureSem()
	baseCtx := sdk.WithInteractiveExecution(context.WithoutCancel(callCtx), false)
	e.sideEffects.wg.Add(1)
	go func() {
		defer e.sideEffects.wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()

		bgCtx := baseCtx
		cancel := func() {}
		if timeout > 0 {
			bgCtx, cancel = context.WithTimeout(baseCtx, timeout)
		}
		defer cancel()

		defer func() {
			if rec := recover(); rec != nil {
				logger.Warn(bgCtx, "async side-effect panicked",
					zap.String("op", name),
					zap.String("panic", logger.RedactSecrets(fmt.Sprint(rec))),
				)
			}
		}()

		fn(bgCtx)
	}()
}

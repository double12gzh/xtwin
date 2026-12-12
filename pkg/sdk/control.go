package sdk

import (
	"context"
	"errors"
)

// ErrNoActiveRun indicates that no live in-flight execution exists for the target session key,
// allowing callers to fall back cleanly to dispatching a fresh turn.
var ErrNoActiveRun = errors.New("no active run for session")

// SteerableExecutor is an optional Executor extension for interactive backends
// (such as Pi/OMP in `--mode rpc`) that support injecting mid-run steering
// follow-ups and aborting active runs by session key.
type SteerableExecutor interface {
	Steer(ctx context.Context, sessionKey, text string) error
	Abort(ctx context.Context, sessionKey string) error
}

// SessionKeyResolver is an optional Executor extension that derives the executor's
// canonical session key for a DispatchRequest so the kernel can track active runs
// without hardcoding executor-specific key formats.
type SessionKeyResolver interface {
	ResolveSessionKey(req DispatchRequest) string
}

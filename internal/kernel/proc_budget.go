package kernel

import (
	"context"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// DefaultSubprocessTotal is the default process-wide cap on concurrent child subprocesses.
	DefaultSubprocessTotal = 6
	// DefaultSubprocessReservedInteractive is the default number of subprocess slots reserved for interactive callers.
	DefaultSubprocessReservedInteractive = 2

	eventKindAction = "action"
)

// WithInteractiveExecution marks ctx as an interactive or background execution path for SubprocessBudget scheduling.
func WithInteractiveExecution(ctx context.Context, interactive bool) context.Context {
	return sdk.WithInteractiveExecution(ctx, interactive)
}

// IsInteractiveExecution reports whether ctx is marked as an interactive execution path.
func IsInteractiveExecution(ctx context.Context) bool {
	return sdk.IsInteractiveExecution(ctx)
}

// IsInteractiveEvent reports whether ev represents an interactive user/card/DM/control path
// eligible for reserved interactive SubprocessBudget slots.
func IsInteractiveEvent(ev sdk.Event) bool {
	if ev.Kind == eventKindAction {
		return true
	}
	if ev.Metadata != nil {
		if strings.TrimSpace(ev.Metadata["menu_intent_id"]) != "" || strings.TrimSpace(ev.Metadata["intent_id"]) != "" {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) {
			return true
		}
	}
	if strings.HasPrefix(strings.TrimSpace(ev.ThreadID), "dm:") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(ev.Channel)) {
	case controlChannelCLI, controlChannelWeb:
		return true
	default:
		return false
	}
}

var (
	defaultSubprocessBudgetOnce sync.Once
	defaultSubprocessBudgetInst *SubprocessBudget
)

// DefaultSubprocessBudget returns the process-wide shared SubprocessBudget singleton (Total=6, ReservedInteractive=2).
func DefaultSubprocessBudget() *SubprocessBudget {
	defaultSubprocessBudgetOnce.Do(func() {
		defaultSubprocessBudgetInst = NewSubprocessBudget(DefaultSubprocessTotal, DefaultSubprocessReservedInteractive)
	})
	return defaultSubprocessBudgetInst
}

// SubprocessBudget bounds concurrent OS child processes while reserving capacity for interactive requests.
type SubprocessBudget struct {
	mu                  sync.Mutex
	total               int
	reservedInteractive int
	maxBackground       int
	inUseTotal          int
	inUseBackground     int
	waitingInteractive  int
	notify              chan struct{}
}

// NewSubprocessBudget creates a bounded subprocess semaphore.
// Non-positive total falls back to DefaultSubprocessTotal (6); when both arguments are <= 0,
// reservedInteractive falls back to DefaultSubprocessReservedInteractive (2).
func NewSubprocessBudget(total, reservedInteractive int) *SubprocessBudget {
	if total <= 0 {
		if reservedInteractive <= 0 {
			reservedInteractive = DefaultSubprocessReservedInteractive
		}
		total = DefaultSubprocessTotal
	}
	if reservedInteractive < 0 {
		reservedInteractive = 0
	}
	if reservedInteractive >= total {
		if total > 1 {
			reservedInteractive = total - 1
		} else {
			reservedInteractive = 0
		}
	}
	return &SubprocessBudget{
		total:               total,
		reservedInteractive: reservedInteractive,
		maxBackground:       total - reservedInteractive,
		notify:              make(chan struct{}),
	}
}

// Acquire claims one subprocess slot, respecting ctx cancellation.
// Non-interactive callers can hold at most Total - ReservedInteractive slots simultaneously.
func (b *SubprocessBudget) Acquire(ctx context.Context, interactive bool) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b.mu.Lock()
	for !b.canAcquireLocked(interactive) {
		waitCh := b.notify
		if interactive {
			b.waitingInteractive++
		}
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			if interactive {
				b.mu.Lock()
				b.waitingInteractive--
				b.broadcastLocked()
				b.mu.Unlock()
			}
			return nil, ctx.Err()
		case <-waitCh:
			b.mu.Lock()
			if interactive {
				b.waitingInteractive--
			}
		}
	}

	b.inUseTotal++
	if !interactive {
		b.inUseBackground++
	}
	b.mu.Unlock()

	return sync.OnceFunc(func() {
		b.release(interactive)
	}), nil
}

// Stats returns a point-in-time snapshot of in-use and configured slot counts.
func (b *SubprocessBudget) Stats() (inUseTotal, inUseBackground, total, reservedInteractive int) {
	if b == nil {
		return 0, 0, 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUseTotal, b.inUseBackground, b.total, b.reservedInteractive
}

func (b *SubprocessBudget) canAcquireLocked(interactive bool) bool {
	if interactive {
		return b.inUseTotal < b.total
	}
	return b.inUseBackground < b.maxBackground && b.inUseTotal+b.waitingInteractive < b.total
}

func (b *SubprocessBudget) release(interactive bool) {
	b.mu.Lock()
	if b.inUseTotal > 0 {
		b.inUseTotal--
	}
	if !interactive && b.inUseBackground > 0 {
		b.inUseBackground--
	}
	b.broadcastLocked()
	b.mu.Unlock()
}

func (b *SubprocessBudget) broadcastLocked() {
	close(b.notify)
	b.notify = make(chan struct{})
}

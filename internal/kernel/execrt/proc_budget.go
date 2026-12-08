package execrt

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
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
	case guard.ControlChannelCLI, guard.ControlChannelWeb:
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

// SubprocessBudget bounds concurrent short-lived OS child processes (<30s leaf CLI calls)
// while reserving capacity for interactive requests and capping background polling concurrency.
type SubprocessBudget struct {
	mu                  sync.Mutex
	total               int
	reservedInteractive int
	maxBackground       int
	maxBackgroundPoll   int
	inUseTotal          int
	inUseBackground     int
	inUseBackgroundPoll int
	waitingInteractive  int
	lockDir             string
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
	maxBg := total - reservedInteractive
	maxBgPoll := maxBg - 1
	if maxBgPoll < 1 {
		maxBgPoll = 1
	}
	return &SubprocessBudget{
		total:               total,
		reservedInteractive: reservedInteractive,
		maxBackground:       maxBg,
		maxBackgroundPoll:   maxBgPoll,
		notify:              make(chan struct{}),
	}
}

// SetCrossProcessLockDir configures an optional directory for cross-process advisory file locks
// shared between the XTwin daemon and standalone CLI invocations.
func (b *SubprocessBudget) SetCrossProcessLockDir(dir string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lockDir = strings.TrimSpace(dir)
	b.mu.Unlock()
}

// BackgroundPollLimit returns the concurrency ceiling for background polling loops,
// capped at max(1, maxBackground-1) so at least one shared slot stays uncontended when maxBackground >= 2.
func (b *SubprocessBudget) BackgroundPollLimit() int {
	if b == nil {
		return 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxBackgroundPoll < 1 {
		return 1
	}
	return b.maxBackgroundPoll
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
	lockDir := b.lockDir
	total := b.total
	b.mu.Unlock()

	procRel, lockErr := acquireBudgetCrossProcessLock(ctx, lockDir, total)
	if lockErr != nil {
		b.release(interactive, false)
		return nil, lockErr
	}

	return sync.OnceFunc(func() {
		procRel()
		b.release(interactive, false)
	}), nil
}

// AcquireBackgroundPoll claims a background polling slot capped at max(1, maxBackground-1)
// so interactive callers and priority background polls always retain headroom.
func (b *SubprocessBudget) AcquireBackgroundPoll(ctx context.Context) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b.mu.Lock()
	for !(b.inUseBackgroundPoll < b.maxBackgroundPoll && b.canAcquireLocked(false)) {
		waitCh := b.notify
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-waitCh:
			b.mu.Lock()
		}
	}

	b.inUseTotal++
	b.inUseBackground++
	b.inUseBackgroundPoll++
	lockDir := b.lockDir
	total := b.total
	b.mu.Unlock()

	procRel, lockErr := acquireBudgetCrossProcessLock(ctx, lockDir, total)
	if lockErr != nil {
		b.release(false, true)
		return nil, lockErr
	}

	return sync.OnceFunc(func() {
		procRel()
		b.release(false, true)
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

// BackgroundPollStats returns the current in-use and limit counts for background polling slots.
func (b *SubprocessBudget) BackgroundPollStats() (inUse, limit int) {
	if b == nil {
		return 0, 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUseBackgroundPoll, b.maxBackgroundPoll
}

func (b *SubprocessBudget) canAcquireLocked(interactive bool) bool {
	if interactive {
		return b.inUseTotal < b.total
	}
	return b.inUseBackground < b.maxBackground && b.inUseTotal+b.waitingInteractive < b.total
}

func (b *SubprocessBudget) release(interactive, bgPoll bool) {
	b.mu.Lock()
	if b.inUseTotal > 0 {
		b.inUseTotal--
	}
	if !interactive && b.inUseBackground > 0 {
		b.inUseBackground--
	}
	if bgPoll && b.inUseBackgroundPoll > 0 {
		b.inUseBackgroundPoll--
	}
	b.broadcastLocked()
	b.mu.Unlock()
}

func (b *SubprocessBudget) broadcastLocked() {
	close(b.notify)
	b.notify = make(chan struct{})
}

func acquireBudgetCrossProcessLock(ctx context.Context, lockDir string, total int) (func(), error) {
	if strings.TrimSpace(lockDir) == "" {
		return func() {}, nil
	}
	return AcquireCrossProcessSlot(ctx, lockDir, "subprocess", total)
}

const crossProcessLockPollInterval = 15 * time.Millisecond

// AcquireCrossProcessLock acquires an exclusive cross-process advisory file lock on lockPath,
// polling until acquired or ctx is canceled, and returns an idempotent release function.
func AcquireCrossProcessLock(ctx context.Context, lockPath string) (func(), error) {
	trimmed := strings.TrimSpace(lockPath)
	if trimmed == "" {
		return nil, errcode.ErrParamMissing.WithMsg("cross-process lock path must not be empty")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	for {
		rel, acquired, err := tryAcquireCrossProcessFileLock(trimmed)
		if err != nil {
			return nil, err
		}
		if acquired {
			return rel, nil
		}
		if err := waitCrossProcessLockTick(ctx); err != nil {
			return nil, err
		}
	}
}

// AcquireCrossProcessSlot acquires one slot out of a bounded cross-process advisory file-lock pool
// stored under lockDir (for example, to prevent CLI invocations and the daemon from thrashing subprocess budgets).
func AcquireCrossProcessSlot(ctx context.Context, lockDir, prefix string, slots int) (func(), error) {
	cleanDir := strings.TrimSpace(lockDir)
	if cleanDir == "" {
		return func() {}, nil
	}
	if slots <= 0 {
		slots = 1
	}
	safePrefix := sanitizeLockPrefix(prefix)
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	for {
		for i := 0; i < slots; i++ {
			slotPath := filepath.Join(cleanDir, fmt.Sprintf(".xtwin-%s-slot-%d.lock", safePrefix, i))
			rel, acquired, err := tryAcquireCrossProcessFileLock(slotPath)
			if err != nil {
				return nil, err
			}
			if acquired {
				return rel, nil
			}
		}
		if err := waitCrossProcessLockTick(ctx); err != nil {
			return nil, err
		}
	}
}

func waitCrossProcessLockTick(ctx context.Context) error {
	var doneCh <-chan struct{}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		doneCh = ctx.Done()
	}
	timer := time.NewTimer(crossProcessLockPollInterval)
	select {
	case <-doneCh:
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sanitizeLockPrefix(prefix string) string {
	s := strings.ToLower(strings.TrimSpace(prefix))
	if s == "" {
		return "budget"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "budget"
	}
	return out
}

type agentConcurrencyBucket struct {
	mu     sync.Mutex
	limit  int
	inUse  int
	notify chan struct{}
}

// AgentConcurrencyLimiter bounds concurrent long-running agent sessions (such as pi or omp)
// independently of short-lived leaf SubprocessBudget slots, honoring per-agent max_concurrent limits.
type AgentConcurrencyLimiter struct {
	mu           sync.Mutex
	defaultLimit int
	perAgent     map[string]int
	buckets      map[string]*agentConcurrencyBucket
}

// NewAgentConcurrencyLimiter creates a per-agent concurrency limiter with defaultMax fallback
// (defaulting to config.DefaultAgentMaxConcurrent when <= 0).
func NewAgentConcurrencyLimiter(defaultMax int, perAgent map[string]int) *AgentConcurrencyLimiter {
	if defaultMax <= 0 {
		defaultMax = config.DefaultAgentMaxConcurrent
	}
	limits := make(map[string]int, len(perAgent))
	for k, v := range perAgent {
		norm := normalizeAgentKey(k)
		if v > 0 {
			limits[norm] = v
		}
	}
	return &AgentConcurrencyLimiter{
		defaultLimit: defaultMax,
		perAgent:     limits,
		buckets:      make(map[string]*agentConcurrencyBucket),
	}
}

// NewAgentConcurrencyLimiterFromConfig constructs an AgentConcurrencyLimiter using
// agents.<name>.max_concurrent from cfg and config.DefaultAgentMaxConcurrent as fallback.
func NewAgentConcurrencyLimiterFromConfig(cfg *config.Config) *AgentConcurrencyLimiter {
	var perAgent map[string]int
	if cfg != nil && len(cfg.Agents) > 0 {
		perAgent = make(map[string]int, len(cfg.Agents))
		for name, ag := range cfg.Agents {
			if ag.MaxConcurrent > 0 {
				perAgent[name] = ag.MaxConcurrent
			}
		}
	}
	return NewAgentConcurrencyLimiter(config.DefaultAgentMaxConcurrent, perAgent)
}

// LimitFor returns the effective concurrency cap for agentName.
func (l *AgentConcurrencyLimiter) LimitFor(agentName string) int {
	if l == nil {
		return config.DefaultAgentMaxConcurrent
	}
	key := normalizeAgentKey(agentName)
	l.mu.Lock()
	defer l.mu.Unlock()
	if lim, ok := l.perAgent[key]; ok && lim > 0 {
		return lim
	}
	return l.defaultLimit
}

// Acquire claims one concurrency slot for agentName, respecting ctx cancellation.
func (l *AgentConcurrencyLimiter) Acquire(ctx context.Context, agentName string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	var doneCh <-chan struct{}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		doneCh = ctx.Done()
	}
	bucket := l.bucketFor(agentName)
	bucket.mu.Lock()
	for bucket.inUse >= bucket.limit {
		waitCh := bucket.notify
		bucket.mu.Unlock()
		select {
		case <-doneCh:
			return nil, ctx.Err()
		case <-waitCh:
			bucket.mu.Lock()
		}
	}
	bucket.inUse++
	bucket.mu.Unlock()

	return sync.OnceFunc(func() {
		bucket.mu.Lock()
		if bucket.inUse > 0 {
			bucket.inUse--
		}
		close(bucket.notify)
		bucket.notify = make(chan struct{})
		bucket.mu.Unlock()
	}), nil
}

// Stats returns a point-in-time snapshot of active and maximum concurrent sessions for agentName.
func (l *AgentConcurrencyLimiter) Stats(agentName string) (inUse, limit int) {
	if l == nil {
		return 0, config.DefaultAgentMaxConcurrent
	}
	bucket := l.bucketFor(agentName)
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return bucket.inUse, bucket.limit
}

func (l *AgentConcurrencyLimiter) bucketFor(agentName string) *agentConcurrencyBucket {
	key := normalizeAgentKey(agentName)
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[key]; ok {
		return b
	}
	lim := l.defaultLimit
	if custom, ok := l.perAgent[key]; ok && custom > 0 {
		lim = custom
	}
	b := &agentConcurrencyBucket{
		limit:  lim,
		notify: make(chan struct{}),
	}
	l.buckets[key] = b
	return b
}

func normalizeAgentKey(agentName string) string {
	s := strings.ToLower(strings.TrimSpace(agentName))
	if s == "" {
		return "_default_agent"
	}
	return s
}

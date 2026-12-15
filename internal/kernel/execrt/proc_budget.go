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
	// DefaultAgentExpressSlots is the default +1 human-priority express slot above regular agent concurrency caps.
	DefaultAgentExpressSlots = config.DefaultHumanExpressSlots

	eventKindAction       = "action"
	eventKindTrigger      = "trigger"
	eventKindTrackerRow   = "tracker_row"
	metaKeyHumanPriority  = "human_priority"
	metaKeyFollowupTaskID = "followup_task_id"
	metaKeyFollowupExtID  = "followup_external_id"
	metaKeyBackground     = "background"
	metaKeyWebhookSource  = "webhook_source"
	metaKeySchedActionID  = "scheduled_action_id"
	actorTrackerWatcher   = "tracker_watcher"
	channelWebhook        = "webhook"
	actorPrefixWebhook    = "webhook:"
)

// WithInteractiveExecution marks ctx as an interactive or background execution path for SubprocessBudget scheduling.
func WithInteractiveExecution(ctx context.Context, interactive bool) context.Context {
	return sdk.WithInteractiveExecution(ctx, interactive)
}

// IsInteractiveExecution reports whether ctx is marked as an interactive execution path.
func IsInteractiveExecution(ctx context.Context) bool {
	return sdk.IsInteractiveExecution(ctx)
}

// WithHumanPriority marks ctx as carrying human-interactive priority (or explicitly background
// when priority is false) for +1 express slot scheduling.
func WithHumanPriority(ctx context.Context, priority bool) context.Context {
	return config.WithHumanPriority(ctx, priority)
}

// IsHumanPriorityContext reports whether ctx is eligible for human-priority express slots
// (always false for deferred background replays).
func IsHumanPriorityContext(ctx context.Context) bool {
	if ctx == nil || guard.IsDeferredReplayContext(ctx) {
		return false
	}
	return config.IsHumanPriority(ctx)
}

// IsAutomatedBackgroundEvent reports whether ev originates from an automated background trigger
// (such as CI webhooks, tracker polling, or scheduled actions) rather than an interactive human.
func IsAutomatedBackgroundEvent(ev sdk.Event) bool {
	switch strings.ToLower(strings.TrimSpace(ev.Kind)) {
	case eventKindTrigger, eventKindTrackerRow, sdk.EventKindTrackerReport, sdk.EventKindTrackerStatus:
		return true
	}
	if strings.EqualFold(strings.TrimSpace(ev.Channel), channelWebhook) {
		return true
	}
	actor := strings.ToLower(strings.TrimSpace(ev.ActorID))
	if actor == actorTrackerWatcher || strings.HasPrefix(actor, actorPrefixWebhook) {
		return true
	}
	if ev.Metadata != nil {
		if strings.TrimSpace(ev.Metadata[metaKeyWebhookSource]) != "" ||
			strings.TrimSpace(ev.Metadata[metaKeySchedActionID]) != "" ||
			strings.EqualFold(strings.TrimSpace(ev.Metadata[metaKeyBackground]), guard.MetaFlagTrue) {
			return true
		}
	}
	return false
}

// IsHumanPriorityEvent reports whether ev represents an interactive user request or a
// human-originated follow-up wakeup (card action, DM, CLI/Web control, or thread/task followup).
func IsHumanPriorityEvent(ev sdk.Event) bool {
	if IsAutomatedBackgroundEvent(ev) {
		return false
	}
	if IsInteractiveEvent(ev) {
		return true
	}
	if ev.Metadata != nil {
		if strings.EqualFold(strings.TrimSpace(ev.Metadata[guard.MetaKeyForceNewTask]), guard.MetaFlagTrue) {
			return false
		}
		if strings.TrimSpace(ev.Metadata[metaKeyFollowupTaskID]) != "" ||
			strings.TrimSpace(ev.Metadata[metaKeyFollowupExtID]) != "" ||
			strings.TrimSpace(ev.Metadata[sdk.MetaKeyReplyTo]) != "" ||
			strings.TrimSpace(ev.Metadata[sdk.MetaKeyRootMessageID]) != "" ||
			strings.TrimSpace(ev.Metadata[sdk.MetaKeyQuotedText]) != "" {
			return true
		}
	}
	return false
}

// IsInteractiveEvent reports whether ev represents an interactive user/card/DM/control path
// eligible for reserved interactive SubprocessBudget slots.
func IsInteractiveEvent(ev sdk.Event) bool {
	if ev.Kind == eventKindAction {
		return true
	}
	if ev.Metadata != nil {
		if strings.TrimSpace(ev.Metadata[sdk.MetaKeyMenuIntentID]) != "" || strings.TrimSpace(ev.Metadata[sdk.MetaKeyIntentID]) != "" {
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

// BudgetSlotKind classifies the priority tier of a subprocess budget lease.
type BudgetSlotKind string

const (
	BudgetSlotInteractive    BudgetSlotKind = "interactive"
	BudgetSlotBackground     BudgetSlotKind = "background"
	BudgetSlotBackgroundPoll BudgetSlotKind = "background_poll"
)

// BudgetStats captures point-in-time slot occupancy and limits from a BudgetCoordinator.
type BudgetStats struct {
	InUseTotal          int
	InUseBackground     int
	InUseBackgroundPoll int
	Total               int
	ReservedInteractive int
	MaxBackground       int
	MaxBackgroundPoll   int
}

// BudgetCoordinator abstracts slot acquisition, release, and occupancy reporting
// for SubprocessBudget across single-node in-memory and multi-replica distributed backends.
type BudgetCoordinator interface {
	Acquire(ctx context.Context, kind BudgetSlotKind) (func(), error)
	Stats() BudgetStats
}

func normalizeBudgetLimits(total, reservedInteractive int) (normTotal, normReserved, maxBg, maxBgPoll int) {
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
	maxBg = total - reservedInteractive
	maxBgPoll = maxBg - 1
	if maxBgPoll < 1 {
		maxBgPoll = 1
	}
	return total, reservedInteractive, maxBg, maxBgPoll
}

type inMemoryBudgetCoordinator struct {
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

func newInMemoryBudgetCoordinator(total, reservedInteractive int) *inMemoryBudgetCoordinator {
	t, r, bg, bgPoll := normalizeBudgetLimits(total, reservedInteractive)
	return &inMemoryBudgetCoordinator{
		total:               t,
		reservedInteractive: r,
		maxBackground:       bg,
		maxBackgroundPoll:   bgPoll,
		notify:              make(chan struct{}),
	}
}

func (c *inMemoryBudgetCoordinator) SetCrossProcessLockDir(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.lockDir = strings.TrimSpace(dir)
	c.mu.Unlock()
}

func (c *inMemoryBudgetCoordinator) Acquire(ctx context.Context, kind BudgetSlotKind) (func(), error) {
	if c == nil {
		return func() {}, nil
	}
	var doneCh <-chan struct{}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		doneCh = ctx.Done()
	}
	interactive := kind == BudgetSlotInteractive
	bgPoll := kind == BudgetSlotBackgroundPoll

	c.mu.Lock()
	for !c.canAcquireKindLocked(interactive, bgPoll) {
		waitCh := c.notify
		if interactive {
			c.waitingInteractive++
		}
		c.mu.Unlock()

		select {
		case <-doneCh:
			if interactive {
				c.mu.Lock()
				c.waitingInteractive--
				c.broadcastLocked()
				c.mu.Unlock()
			}
			return nil, ctx.Err()
		case <-waitCh:
			c.mu.Lock()
			if interactive {
				c.waitingInteractive--
			}
		}
	}

	c.inUseTotal++
	if !interactive {
		c.inUseBackground++
	}
	if bgPoll {
		c.inUseBackgroundPoll++
	}
	lockDir := c.lockDir
	total := c.total
	c.mu.Unlock()

	procRel, lockErr := acquireBudgetCrossProcessLock(ctx, lockDir, total)
	if lockErr != nil {
		c.release(interactive, bgPoll)
		return nil, lockErr
	}

	return sync.OnceFunc(func() {
		procRel()
		c.release(interactive, bgPoll)
	}), nil
}

func (c *inMemoryBudgetCoordinator) Stats() BudgetStats {
	if c == nil {
		return BudgetStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return BudgetStats{
		InUseTotal:          c.inUseTotal,
		InUseBackground:     c.inUseBackground,
		InUseBackgroundPoll: c.inUseBackgroundPoll,
		Total:               c.total,
		ReservedInteractive: c.reservedInteractive,
		MaxBackground:       c.maxBackground,
		MaxBackgroundPoll:   c.maxBackgroundPoll,
	}
}

func (c *inMemoryBudgetCoordinator) canAcquireKindLocked(interactive, bgPoll bool) bool {
	if bgPoll {
		return c.inUseBackgroundPoll < c.maxBackgroundPoll && c.canAcquireLocked(false)
	}
	return c.canAcquireLocked(interactive)
}

func (c *inMemoryBudgetCoordinator) canAcquireLocked(interactive bool) bool {
	if interactive {
		return c.inUseTotal < c.total
	}
	return c.inUseBackground < c.maxBackground && c.inUseTotal+c.waitingInteractive < c.total
}

func (c *inMemoryBudgetCoordinator) release(interactive, bgPoll bool) {
	c.mu.Lock()
	if c.inUseTotal > 0 {
		c.inUseTotal--
	}
	if !interactive && c.inUseBackground > 0 {
		c.inUseBackground--
	}
	if bgPoll && c.inUseBackgroundPoll > 0 {
		c.inUseBackgroundPoll--
	}
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *inMemoryBudgetCoordinator) broadcastLocked() {
	close(c.notify)
	c.notify = make(chan struct{})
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
	mu    sync.RWMutex
	coord BudgetCoordinator
}

// NewSubprocessBudget creates a bounded subprocess semaphore backed by the default
// zero-overhead in-memory coordinator.
// Non-positive total falls back to DefaultSubprocessTotal (6); when both arguments are <= 0,
// reservedInteractive falls back to DefaultSubprocessReservedInteractive (2).
func NewSubprocessBudget(total, reservedInteractive int) *SubprocessBudget {
	return &SubprocessBudget{
		coord: newInMemoryBudgetCoordinator(total, reservedInteractive),
	}
}

// NewSubprocessBudgetWithCoordinator creates a SubprocessBudget backed by coord
// (falling back to the default in-memory coordinator when coord is nil).
func NewSubprocessBudgetWithCoordinator(coord BudgetCoordinator) *SubprocessBudget {
	if coord == nil {
		coord = newInMemoryBudgetCoordinator(DefaultSubprocessTotal, DefaultSubprocessReservedInteractive)
	}
	return &SubprocessBudget{coord: coord}
}

// SetCoordinator replaces the active BudgetCoordinator backend on SubprocessBudget.
func (b *SubprocessBudget) SetCoordinator(coord BudgetCoordinator) {
	if b == nil {
		return
	}
	if coord == nil {
		coord = newInMemoryBudgetCoordinator(DefaultSubprocessTotal, DefaultSubprocessReservedInteractive)
	}
	b.mu.Lock()
	b.coord = coord
	b.mu.Unlock()
}

// Coordinator returns the active BudgetCoordinator backend.
func (b *SubprocessBudget) Coordinator() BudgetCoordinator {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	coord := b.coord
	b.mu.RUnlock()
	if coord == nil {
		return newInMemoryBudgetCoordinator(DefaultSubprocessTotal, DefaultSubprocessReservedInteractive)
	}
	return coord
}

// SetCrossProcessLockDir configures an optional directory for cross-process advisory file locks
// shared between the XTwin daemon and standalone CLI invocations when using the local coordinator.
func (b *SubprocessBudget) SetCrossProcessLockDir(dir string) {
	if b == nil {
		return
	}
	type lockDirSetter interface {
		SetCrossProcessLockDir(string)
	}
	if s, ok := b.Coordinator().(lockDirSetter); ok {
		s.SetCrossProcessLockDir(dir)
	}
}

// BackgroundPollLimit returns the concurrency ceiling for background polling loops,
// capped at max(1, maxBackground-1) so at least one shared slot stays uncontended when maxBackground >= 2.
func (b *SubprocessBudget) BackgroundPollLimit() int {
	if b == nil {
		return 1
	}
	st := b.Coordinator().Stats()
	if st.MaxBackgroundPoll < 1 {
		return 1
	}
	return st.MaxBackgroundPoll
}

// Acquire claims one subprocess slot, respecting ctx cancellation.
// Non-interactive callers can hold at most Total - ReservedInteractive slots simultaneously.
// Callers marked with human priority (via WithHumanPriority or interactive execution) are promoted
// to reserved interactive capacity unless running under deferred background replay.
func (b *SubprocessBudget) Acquire(ctx context.Context, interactive bool) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !interactive && IsHumanPriorityContext(ctx) {
		interactive = true
	}
	kind := BudgetSlotBackground
	if interactive {
		kind = BudgetSlotInteractive
	}
	return b.Coordinator().Acquire(ctx, kind)
}

// AcquireBackgroundPoll claims a background polling slot capped at max(1, maxBackground-1)
// so interactive callers and priority background polls always retain headroom.
func (b *SubprocessBudget) AcquireBackgroundPoll(ctx context.Context) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.Coordinator().Acquire(ctx, BudgetSlotBackgroundPoll)
}

// Stats returns a point-in-time snapshot of in-use and configured slot counts.
func (b *SubprocessBudget) Stats() (inUseTotal, inUseBackground, total, reservedInteractive int) {
	if b == nil {
		return 0, 0, 0, 0
	}
	st := b.Coordinator().Stats()
	return st.InUseTotal, st.InUseBackground, st.Total, st.ReservedInteractive
}

// BackgroundPollStats returns the current in-use and limit counts for background polling slots.
func (b *SubprocessBudget) BackgroundPollStats() (inUse, limit int) {
	if b == nil {
		return 0, 1
	}
	st := b.Coordinator().Stats()
	lim := st.MaxBackgroundPoll
	if lim < 1 {
		lim = 1
	}
	return st.InUseBackgroundPoll, lim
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
	mu             sync.Mutex
	limit          int
	expressLimit   int
	inUse          int
	waitingExpress int
	notify         chan struct{}
}

func (b *agentConcurrencyBucket) canAcquireLocked(humanPriority bool) bool {
	if humanPriority {
		return b.inUse < b.limit+b.expressLimit
	}
	return b.inUse < b.limit && b.waitingExpress == 0
}

// AgentConcurrencyLimiter bounds concurrent long-running agent sessions (such as pi or omp)
// independently of short-lived leaf SubprocessBudget slots, honoring per-agent max_concurrent limits
// while reserving a +1 human-priority express slot above regular background limits when enabled.
type AgentConcurrencyLimiter struct {
	mu              sync.Mutex
	defaultLimit    int
	defaultExpress  int
	perAgent        map[string]int
	perAgentExpress map[string]int
	buckets         map[string]*agentConcurrencyBucket
}

// NewAgentConcurrencyLimiter creates a per-agent concurrency limiter with defaultMax fallback
// (defaulting to config.DefaultAgentMaxConcurrent when <= 0) and the default +1 human express slot.
func NewAgentConcurrencyLimiter(defaultMax int, perAgent map[string]int) *AgentConcurrencyLimiter {
	return NewAgentConcurrencyLimiterWithExpress(defaultMax, DefaultAgentExpressSlots, perAgent)
}

// NewAgentConcurrencyLimiterWithExpress creates a per-agent concurrency limiter with explicit
// regular concurrency fallback (defaultMax) and reserved human express slot count (expressSlots >= 0).
func NewAgentConcurrencyLimiterWithExpress(defaultMax, expressSlots int, perAgent map[string]int) *AgentConcurrencyLimiter {
	if defaultMax <= 0 {
		defaultMax = config.DefaultAgentMaxConcurrent
	}
	if expressSlots < 0 {
		expressSlots = 0
	}
	limits := make(map[string]int, len(perAgent))
	for k, v := range perAgent {
		norm := normalizeAgentKey(k)
		if v > 0 {
			limits[norm] = v
		}
	}
	return &AgentConcurrencyLimiter{
		defaultLimit:    defaultMax,
		defaultExpress:  expressSlots,
		perAgent:        limits,
		perAgentExpress: make(map[string]int),
		buckets:         make(map[string]*agentConcurrencyBucket),
	}
}

// NewAgentConcurrencyLimiterFromConfig constructs an AgentConcurrencyLimiter using
// agents.<name>.max_concurrent and human_express_slot overrides from cfg.
func NewAgentConcurrencyLimiterFromConfig(cfg *config.Config) *AgentConcurrencyLimiter {
	defaultExpress := DefaultAgentExpressSlots
	var (
		perAgent        map[string]int
		perAgentExpress map[string]int
	)
	if cfg != nil {
		globalExpress := cfg.Admission.HumanExpressSlotEnabled()
		defaultExpress = cfg.Admission.HumanExpressSlotsValue()
		if len(cfg.Agents) > 0 {
			perAgent = make(map[string]int, len(cfg.Agents))
			perAgentExpress = make(map[string]int, len(cfg.Agents))
			for name, ag := range cfg.Agents {
				norm := normalizeAgentKey(name)
				if ag.MaxConcurrent > 0 {
					perAgent[norm] = ag.MaxConcurrent
				}
				perAgentExpress[norm] = ag.EffectiveHumanExpressSlots(globalExpress)
			}
		}
	}
	lim := NewAgentConcurrencyLimiterWithExpress(config.DefaultAgentMaxConcurrent, defaultExpress, perAgent)
	if len(perAgentExpress) > 0 {
		lim.perAgentExpress = perAgentExpress
	}
	return lim
}

// LimitFor returns the regular concurrency cap for agentName.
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

// ExpressSlotsFor returns the reserved human-priority express slot count for agentName.
func (l *AgentConcurrencyLimiter) ExpressSlotsFor(agentName string) int {
	if l == nil {
		return DefaultAgentExpressSlots
	}
	key := normalizeAgentKey(agentName)
	l.mu.Lock()
	defer l.mu.Unlock()
	if exp, ok := l.perAgentExpress[key]; ok {
		return exp
	}
	return l.defaultExpress
}

// TotalLimitFor returns the strict upper bound (regular + express slots) for agentName.
func (l *AgentConcurrencyLimiter) TotalLimitFor(agentName string) int {
	return l.LimitFor(agentName) + l.ExpressSlotsFor(agentName)
}

// Acquire claims one concurrency slot for agentName, respecting ctx cancellation.
// Human-priority contexts (WithHumanPriority or interactive execution) can claim the +1 express slot
// when regular slots are saturated and take priority over waiting background callers.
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
	humanPriority := IsHumanPriorityContext(ctx)
	bucket := l.bucketFor(agentName)
	bucket.mu.Lock()
	for !bucket.canAcquireLocked(humanPriority) {
		waitCh := bucket.notify
		if humanPriority {
			bucket.waitingExpress++
		}
		bucket.mu.Unlock()
		select {
		case <-doneCh:
			if humanPriority {
				bucket.mu.Lock()
				if bucket.waitingExpress > 0 {
					bucket.waitingExpress--
				}
				close(bucket.notify)
				bucket.notify = make(chan struct{})
				bucket.mu.Unlock()
			}
			return nil, ctx.Err()
		case <-waitCh:
			bucket.mu.Lock()
			if humanPriority && bucket.waitingExpress > 0 {
				bucket.waitingExpress--
			}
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

// Stats returns a point-in-time snapshot of active and regular maximum concurrent sessions for agentName.
func (l *AgentConcurrencyLimiter) Stats(agentName string) (inUse, limit int) {
	if l == nil {
		return 0, config.DefaultAgentMaxConcurrent
	}
	bucket := l.bucketFor(agentName)
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return bucket.inUse, bucket.limit
}

// ExpressStats returns active, regular limit, express limit, and waiting express caller counts for agentName.
func (l *AgentConcurrencyLimiter) ExpressStats(agentName string) (inUse, regularLimit, expressLimit, waitingExpress int) {
	if l == nil {
		return 0, config.DefaultAgentMaxConcurrent, DefaultAgentExpressSlots, 0
	}
	bucket := l.bucketFor(agentName)
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	return bucket.inUse, bucket.limit, bucket.expressLimit, bucket.waitingExpress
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
	exp := l.defaultExpress
	if customExp, ok := l.perAgentExpress[key]; ok {
		exp = customExp
	}
	b := &agentConcurrencyBucket{
		limit:        lim,
		expressLimit: exp,
		notify:       make(chan struct{}),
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

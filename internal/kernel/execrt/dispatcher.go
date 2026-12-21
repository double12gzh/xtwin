package execrt

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// IngressLane identifies the priority/isolation lane for an inbound channel event.
type IngressLane string

const (
	// LaneControlRO executes read-only slash commands (/status, /help) without blocking behind agent work.
	LaneControlRO IngressLane = "control_ro"
	// LaneInteractive executes card action callbacks and state-mutating control commands (/pause, /resume, /gate, /engine, /executor, /radar).
	LaneInteractive IngressLane = "interactive"
	// LaneWork executes normal agent/chat dispatch events.
	LaneWork IngressLane = "work"
)

const (
	// DefaultControlWorkers is the default worker count for the control_ro lane.
	DefaultControlWorkers = 2
	// DefaultControlQueueSize is the default bounded queue capacity for the control_ro lane.
	DefaultControlQueueSize = 32
	// DefaultInteractiveWorkers is the default worker count for the interactive lane.
	DefaultInteractiveWorkers = 2
	// DefaultInteractiveQueue is the default bounded queue capacity for the interactive lane.
	DefaultInteractiveQueue = 64
	// DefaultWorkWorkers is the default worker count for the regular work lane.
	DefaultWorkWorkers = config.DefaultWorkWorkers
	// DefaultWorkExpressSlots is the default +1 human-priority express slot for the work lane.
	DefaultWorkExpressSlots = config.DefaultHumanExpressSlots
	// DefaultWorkQueueSize is the default bounded queue capacity for the work lane.
	DefaultWorkQueueSize = 64
	// DefaultDispatcherSubmitTimeout is the fallback enqueue wait budget when no DeferredEventStore is configured.
	DefaultDispatcherSubmitTimeout = 2 * time.Second
	// DefaultDispatcherEventTimeout is the per-event execution timeout when EventTimeout <= 0.
	DefaultDispatcherEventTimeout = 5 * time.Minute
	// DefaultThreadBatchMaxMessages is the default cap on messages coalesced per thread debounce batch.
	DefaultThreadBatchMaxMessages = 8
)

type preEnrichedContextKey struct{}

func withPreEnriched(ctx context.Context) context.Context {
	return context.WithValue(ctx, preEnrichedContextKey{}, true)
}

// IsEventPreEnriched reports whether IngressDispatcher has already run sdk.EventEnricher for ctx.
func IsEventPreEnriched(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(preEnrichedContextKey{}).(bool)
	return v
}

// SanitizeInboundMetadata returns a shallow copy of raw with untrusted control-plane
// and priority-spoofing markers stripped.
func SanitizeInboundMetadata(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	cp := make(map[string]string, len(raw))
	for k, v := range raw {
		if k == guard.MetaTrustedControlPlane || k == metaKeyHumanPriority {
			continue
		}
		cp[k] = v
	}
	if len(cp) == 0 {
		return nil
	}
	return cp
}

// ClassifyEventLane deterministically assigns an inbound event to control_ro, interactive, or work.
func ClassifyEventLane(router *intake.Router, ev sdk.Event) IngressLane {
	if ev.Metadata != nil && (strings.TrimSpace(ev.Metadata[sdk.MetaKeyMenuIntentID]) != "" || strings.TrimSpace(ev.Metadata[sdk.MetaKeyIntentID]) != "") {
		return LaneInteractive
	}
	if ev.Kind == eventKindAction {
		return LaneInteractive
	}
	r := router
	if r == nil {
		r = intake.NewRouter(&config.Config{})
	}
	route := r.RouteEventReadOnly(ev)
	if route.Mode == intake.RouteModeControl {
		if route.Action == intake.ActionMenu {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(route.Arg)), "mnu_") {
				return LaneInteractive
			}
			return LaneControlRO
		}
		if route.Action == intake.ActionStatus || route.Action == intake.ActionHelp || route.Action == intake.ActionDigest || route.Action == intake.ActionApprovals || route.Action == intake.ActionApprovalShow {
			return LaneControlRO
		}
		return LaneInteractive
	}
	return LaneWork
}

// IngressHandlerFunc processes one sanitized (and optionally enriched) inbound channel event.
type IngressHandlerFunc func(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error

// IngressDispatcherOptions configures a bounded 3-lane IngressDispatcher.
type IngressDispatcherOptions struct {
	Router                 *intake.Router
	VisionEnricher         *intake.VisionEnricher
	SubprocessLimiter      sdk.SubprocessAcquireFunc
	DeferredStore          store.DeferredEventStore
	DeferredTTL            time.Duration
	DeferredMaxItems       int
	ControlWorkers         int
	ControlQueueSize       int
	InteractiveWorkers     int
	InteractiveQueue       int
	WorkWorkers            int
	WorkExpressSlots       *int
	WorkQueueSize          int
	SubmitTimeout          time.Duration
	EventTimeout           time.Duration
	ThreadBatchWindow      time.Duration
	ThreadBatchMaxMessages int
	ProdEnvKeywords        []string
	HasActiveThreadTask    func(ctx context.Context, channel, threadID string) bool
	CanSteerActiveRun      func(ctx context.Context, ev sdk.Event) bool
	MaintenanceMessage     string
	OnDrainReject          func(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, message string)
	Handler                IngressHandlerFunc
}

type ingressTask struct {
	ctx           context.Context
	channel       sdk.ServeableChannel
	ev            sdk.Event
	lane          IngressLane
	threadKey     string
	seq           uint64
	hasSeq        bool
	bypassMailbox bool
	humanPriority bool
	queueSem      chan struct{}
	dropped       bool
	visionDone    bool
}

// IngressDispatcher schedules inbound channel events across bounded control_ro, interactive, and work lanes
// with pre-lock enrichment, per-(channel, threadID) FIFO serialization, +1 human-priority express slots,
// overflow deferral, and graceful shutdown drain.
type IngressDispatcher struct {
	router              *intake.Router
	vision              *intake.VisionEnricher
	subprocessLimiter   sdk.SubprocessAcquireFunc
	deferred            store.DeferredEventStore
	deferredTTL         time.Duration
	deferredMaxItems    int
	submitTimeout       time.Duration
	eventTimeout        time.Duration
	threadBatchWindow   time.Duration
	threadBatchMax      int
	prodEnvKeywords     []string
	hasActiveThreadTask func(ctx context.Context, channel, threadID string) bool
	canSteerActiveRun   func(ctx context.Context, ev sdk.Event) bool
	maintenanceMessage  string
	onDrainReject       func(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, message string)
	handler             IngressHandlerFunc

	controlLane     *ingressLanePool
	interactiveLane *ingressLanePool
	work            *workPool

	submitMu            sync.Mutex
	draining            bool
	queuesClosed        bool
	drainReason         string
	drainStartedAt      time.Time
	drainDeadline       time.Time
	drainNotifyCh       chan struct{}
	queuesClosedCh      chan struct{}
	drainingFlag        atomic.Bool
	queuesClosedFlag    atomic.Bool
	rejectedDuringDrain atomic.Int64
	deferredDuringDrain atomic.Int64

	threadMu sync.Mutex
	threads  map[string]*threadMailbox

	abortCtx    context.Context
	abortCancel context.CancelFunc

	workerWG      sync.WaitGroup
	inFlight      sync.WaitGroup
	inFlightCount atomic.Int64
	fallbackID    atomic.Uint64
}

// NewIngressDispatcher constructs and starts worker pools for all three ingress lanes.
func NewIngressDispatcher(opts IngressDispatcherOptions) *IngressDispatcher {
	ctrlWorkers := positiveOr(opts.ControlWorkers, DefaultControlWorkers)
	ctrlQueue := positiveOr(opts.ControlQueueSize, DefaultControlQueueSize)
	intWorkers := positiveOr(opts.InteractiveWorkers, DefaultInteractiveWorkers)
	intQueue := positiveOr(opts.InteractiveQueue, DefaultInteractiveQueue)
	workWorkers := positiveOr(opts.WorkWorkers, DefaultWorkWorkers)
	workExpressSlots := DefaultWorkExpressSlots
	if opts.WorkExpressSlots != nil {
		if *opts.WorkExpressSlots > 0 {
			workExpressSlots = *opts.WorkExpressSlots
		} else {
			workExpressSlots = 0
		}
	}
	workQueue := positiveOr(opts.WorkQueueSize, DefaultWorkQueueSize)

	submitWait := opts.SubmitTimeout
	if submitWait <= 0 {
		submitWait = DefaultDispatcherSubmitTimeout
	}
	evTimeout := opts.EventTimeout
	if evTimeout <= 0 {
		evTimeout = DefaultDispatcherEventTimeout
	}
	defTTL := opts.DeferredTTL
	if defTTL <= 0 {
		defTTL = defaultDeferredOverflowTTL
	}
	defMax := opts.DeferredMaxItems
	if defMax <= 0 {
		defMax = defaultDeferredOverflowMaxItems
	}
	defStore := opts.DeferredStore
	if store.IsNil(defStore) {
		defStore = nil
	}
	batchWindow := opts.ThreadBatchWindow
	if batchWindow < 0 {
		batchWindow = 0
	}
	batchMax := positiveOr(opts.ThreadBatchMaxMessages, DefaultThreadBatchMaxMessages)

	abortCtx, abortCancel := context.WithCancel(context.Background())

	d := &IngressDispatcher{
		router:              opts.Router,
		vision:              opts.VisionEnricher,
		subprocessLimiter:   opts.SubprocessLimiter,
		deferred:            defStore,
		deferredTTL:         defTTL,
		deferredMaxItems:    defMax,
		submitTimeout:       submitWait,
		eventTimeout:        evTimeout,
		threadBatchWindow:   batchWindow,
		threadBatchMax:      batchMax,
		prodEnvKeywords:     append([]string(nil), opts.ProdEnvKeywords...),
		hasActiveThreadTask: opts.HasActiveThreadTask,
		canSteerActiveRun:   opts.CanSteerActiveRun,
		maintenanceMessage:  strings.TrimSpace(opts.MaintenanceMessage),
		onDrainReject:       opts.OnDrainReject,
		handler:             opts.Handler,
		controlLane:         newIngressLanePool(LaneControlRO, ctrlWorkers, ctrlQueue),
		interactiveLane:     newIngressLanePool(LaneInteractive, intWorkers, intQueue),
		work:                newWorkPool(workWorkers, workExpressSlots, workQueue),
		drainNotifyCh:       make(chan struct{}),
		queuesClosedCh:      make(chan struct{}),
		threads:             make(map[string]*threadMailbox),
		abortCtx:            abortCtx,
		abortCancel:         abortCancel,
	}

	d.startLane(d.controlLane)
	d.startLane(d.interactiveLane)
	d.startWorkWorkers()
	return d
}

// Submit enqueues an inbound event onto its classified lane, deferring to DeferredEventStore on overflow when configured.
func (d *IngressDispatcher) Submit(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
	if d == nil {
		return errcode.ErrInternal.WithMsg("ingress dispatcher is nil")
	}

	ev.Metadata = SanitizeInboundMetadata(ev.Metadata)
	chName := strings.TrimSpace(ev.Channel)
	if chName == "" && channel != nil {
		chName = strings.TrimSpace(channel.Name())
	}
	if chName == "" {
		chName = "default"
	}
	ev.Channel = chName

	laneKind := ClassifyEventLane(d.router, ev)
	bypassMailbox := false
	if laneKind == LaneWork && d.canSteerActiveRun != nil && strings.TrimSpace(ev.ThreadID) != "" && d.canSteerActiveRun(ctx, ev) {
		bypassMailbox = true
		laneKind = LaneInteractive
	}
	if handled, err := d.checkDrainBeforeEnqueue(ctx, channel, ev, laneKind); handled {
		return err
	}
	humanPriority := d.isHumanPrioritySubmission(ctx, laneKind, ev)

	var (
		lp       *ingressLanePool
		queueSem chan struct{}
	)
	if laneKind == LaneWork {
		queueSem = d.work.semFor(humanPriority)
	} else {
		lp = d.selectLane(laneKind)
		queueSem = lp.sem
	}

	select {
	case queueSem <- struct{}{}:
	default:
		if handled, err := d.checkDrainBeforeEnqueue(ctx, channel, ev, laneKind); handled {
			return err
		}
		if d.deferred != nil {
			return d.deferOverflowEvent(ctx, chName, ev)
		}
		if err := d.waitForQueueSlot(ctx, laneKind, queueSem); err != nil {
			if errors.Is(err, errQueueWaitMaintenance) {
				return d.handleDrainingWork(ctx, channel, ev)
			}
			return err
		}
	}

	d.submitMu.Lock()
	if d.queuesClosed {
		<-queueSem
		d.submitMu.Unlock()
		if laneKind == LaneWork {
			d.rejectedDuringDrain.Add(1)
		}
		return errcode.ErrGateBlocked.WithMsg(d.maintenanceRejectMessage())
	}
	if d.draining && laneKind == LaneWork {
		<-queueSem
		d.submitMu.Unlock()
		return d.handleDrainingWork(ctx, channel, ev)
	}

	task := &ingressTask{
		ctx:           ctx,
		channel:       channel,
		ev:            ev,
		lane:          laneKind,
		bypassMailbox: bypassMailbox,
		humanPriority: humanPriority,
		queueSem:      queueSem,
	}
	if !bypassMailbox && (laneKind == LaneInteractive || laneKind == LaneWork) && strings.TrimSpace(ev.ThreadID) != "" {
		tKey := makeEventMailboxKey(laneKind, chName, ev, d.threadBatchWindow > 0)
		task.threadKey = tKey
		task.seq = d.reserveThreadSeq(tKey)
		task.hasSeq = true
	}

	d.addInFlight(1)
	if laneKind == LaneWork {
		d.work.push(task)
	} else {
		lp.queue <- task
	}
	d.submitMu.Unlock()
	return nil
}

func (d *IngressDispatcher) isHumanPrioritySubmission(ctx context.Context, lane IngressLane, ev sdk.Event) bool {
	if guard.IsDeferredReplayContext(ctx) {
		return false
	}
	if lane != LaneWork {
		return true
	}
	if IsAutomatedBackgroundEvent(ev) {
		return false
	}
	if config.HasHumanPriority(ctx) {
		return config.IsHumanPriority(ctx)
	}
	if sdk.HasInteractiveExecution(ctx) {
		return sdk.IsInteractiveExecution(ctx)
	}
	if IsHumanPriorityEvent(ev) {
		return true
	}
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[guard.MetaKeyForceNewTask]), guard.MetaFlagTrue) {
		return false
	}
	if d.hasActiveThreadTask != nil && strings.TrimSpace(ev.ThreadID) != "" {
		chkCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if d.hasActiveThreadTask(chkCtx, ev.Channel, ev.ThreadID) {
			return true
		}
	}
	return false
}

func (d *IngressDispatcher) processTask(lane IngressLane, queueSem chan struct{}, task *ingressTask, releaseSlot func()) {
	// Run sdk.EventEnricher BEFORE acquiring the per-(channel, threadID) write lock.
	d.enrichTask(task)

	if !task.hasSeq && !task.bypassMailbox && (lane == LaneInteractive || lane == LaneWork) && strings.TrimSpace(task.ev.ThreadID) != "" {
		tKey := makeEventMailboxKey(lane, task.ev.Channel, task.ev, d.threadBatchWindow > 0)
		task.threadKey = tKey
		task.seq = d.reserveThreadSeq(tKey)
		task.hasSeq = true
	}

	if !task.hasSeq {
		if queueSem != nil {
			<-queueSem
		}
		if !task.dropped {
			d.invokeHandler(lane, task)
		}
		if releaseSlot != nil {
			releaseSlot()
		}
		d.doneInFlight()
		return
	}

	if lane == LaneWork && d.threadBatchWindow > 0 {
		if releaseSlot != nil {
			releaseSlot()
		}
		d.completeEnrichAndBatchThread(task)
		return
	}

	d.completeEnrichAndDrainThread(lane, task, releaseSlot)
}

func (d *IngressDispatcher) enrichTask(task *ingressTask) {
	task.ev.Metadata = SanitizeInboundMetadata(task.ev.Metadata)
	if task.ev.Kind == eventKindAction && task.ev.Metadata[sdk.MetaKeyApprovalID] != "" {
		return
	}
	var chEnricher sdk.EventEnricher
	if task.channel != nil {
		chEnricher, _ = task.channel.(sdk.EventEnricher)
	}
	needVision := d.vision != nil && d.vision.Enabled() && len(task.ev.Attachments) > 0
	if chEnricher == nil && !needVision {
		return
	}

	hCtx, cleanup := d.newTaskContext(task.ctx, task.lane, task.ev, task.humanPriority)
	defer cleanup()

	if chEnricher != nil {
		if !d.runChannelEnricher(hCtx, chEnricher, task) {
			return
		}
	}
	if !task.dropped && d.vision != nil && d.vision.Enabled() && len(task.ev.Attachments) > 0 {
		d.runVisionEnricher(hCtx, task)
	}
}

func (d *IngressDispatcher) runChannelEnricher(hCtx context.Context, enricher sdk.EventEnricher, task *ingressTask) (keep bool) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error(hCtx, "panic recovered in channel event enricher",
				zap.String("channel", task.ev.Channel),
				zap.Any("panic", r),
			)
			task.dropped = true
			keep = false
		}
	}()

	enriched, ok := enricher.EnrichEvent(hCtx, task.ev)
	if !ok {
		task.dropped = true
		return false
	}
	enriched.Metadata = SanitizeInboundMetadata(enriched.Metadata)
	if strings.TrimSpace(enriched.Channel) == "" {
		enriched.Channel = task.ev.Channel
	}
	if strings.TrimSpace(enriched.ThreadID) == "" {
		enriched.ThreadID = task.ev.ThreadID
	}
	task.ev = enriched
	return true
}

func (d *IngressDispatcher) runVisionEnricher(hCtx context.Context, task *ingressTask) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error(hCtx, "panic recovered in vision enricher; proceeding fail-open",
				zap.String("channel", task.ev.Channel),
				zap.Any("panic", r),
			)
		}
	}()

	enriched := d.vision.EnrichEvent(hCtx, task.channel, task.ev)
	enriched.Metadata = SanitizeInboundMetadata(enriched.Metadata)
	task.ev = enriched
	task.visionDone = true
}

func (d *IngressDispatcher) invokeHandler(lane IngressLane, task *ingressTask) {
	if d.handler == nil {
		return
	}
	hCtx, cleanup := d.newTaskContext(task.ctx, lane, task.ev, task.humanPriority)
	defer cleanup()
	hCtx = withPreEnriched(hCtx)
	if task.visionDone {
		hCtx = intake.WithVisionEnriched(hCtx)
	}

	defer func() {
		if r := recover(); r != nil {
			logger.Error(hCtx, "panic recovered in ingress dispatcher handler",
				zap.String("channel", task.ev.Channel),
				zap.Any("panic", r),
			)
		}
	}()

	task.ev.Metadata = SanitizeInboundMetadata(task.ev.Metadata)
	if err := d.handler(hCtx, task.channel, task.ev); err != nil {
		logger.Warn(hCtx, "ingress dispatcher handler returned error",
			zap.String("channel", task.ev.Channel),
			zap.String("lane", string(lane)),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func (d *IngressDispatcher) newTaskContext(parent context.Context, lane IngressLane, ev sdk.Event, humanPriority bool) (context.Context, func()) {
	if parent == nil {
		parent = d.abortCtx
	}
	base := context.WithoutCancel(parent)
	deferred := guard.IsDeferredReplayContext(parent)
	hp := (humanPriority || lane != LaneWork || IsHumanPriorityEvent(ev)) && !deferred && !IsAutomatedBackgroundEvent(ev)
	interactive := (lane != LaneWork || IsInteractiveEvent(ev) || hp) && !deferred
	base = WithInteractiveExecution(base, interactive)
	base = WithHumanPriority(base, hp)
	if d.subprocessLimiter != nil {
		base = sdk.WithSubprocessLimiter(base, d.subprocessLimiter)
	}
	hCtx, cancel := context.WithTimeout(base, d.eventTimeout)
	stopAbort := context.AfterFunc(d.abortCtx, cancel)
	return hCtx, func() {
		stopAbort()
		cancel()
	}
}

func positiveOr(val, fallback int) int {
	if val > 0 {
		return val
	}
	return fallback
}

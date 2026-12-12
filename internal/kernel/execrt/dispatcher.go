package execrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	defaultDeferredOverflowTTL      = 24 * time.Hour
	defaultDeferredOverflowMaxItems = 200
	deferReasonDispatcherQueueFull  = "dispatcher_queue_full"
	deferReasonMaintenanceDrain     = "maintenance_drain"
	defaultMaintenanceNotifyTimeout = 3 * time.Second
	defaultMaintenanceRejectMessage = "XTwin is currently upgrading/draining for maintenance and cannot accept new work right now; please retry shortly."
	defaultMaintenanceDeferMessage  = "XTwin is currently upgrading/draining for maintenance; your request has been queued and will resume automatically after restart."
)

var errQueueWaitMaintenance = errors.New("ingress queue wait interrupted by maintenance draining")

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
		if route.Action == intake.ActionStatus || route.Action == intake.ActionHelp || route.Action == intake.ActionDigest {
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

// DrainStatus describes the maintenance/draining state and in-flight progress of an IngressDispatcher.
type DrainStatus struct {
	Draining            bool      `json:"draining"`
	QueuesClosed        bool      `json:"queues_closed"`
	Reason              string    `json:"reason,omitempty"`
	StartedAt           time.Time `json:"started_at,omitzero"`
	Deadline            time.Time `json:"deadline,omitzero"`
	InFlight            int       `json:"in_flight"`
	WorkInUse           int       `json:"work_in_use"`
	WorkRegularLimit    int       `json:"work_regular_limit"`
	WorkExpressLimit    int       `json:"work_express_limit"`
	WorkWaitingExpress  int       `json:"work_waiting_express"`
	RejectedDuringDrain int64     `json:"rejected_during_drain"`
	DeferredDuringDrain int64     `json:"deferred_during_drain"`
}

type ingressLanePool struct {
	kind    IngressLane
	workers int
	sem     chan struct{}
	queue   chan *ingressTask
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

type workPool struct {
	regularWorkers int
	expressSlots   int
	regularSem     chan struct{}
	expressSem     chan struct{}

	mu             sync.Mutex
	expressQueue   []*ingressTask
	regularQueue   []*ingressTask
	inUse          int
	waitingExpress int
	draining       bool
	notify         chan struct{}
}

func newWorkPool(regularWorkers, expressSlots, regularQueueSize int) *workPool {
	expressQueueSize := regularQueueSize
	if expressQueueSize < DefaultWorkQueueSize {
		expressQueueSize = DefaultWorkQueueSize
	}
	return &workPool{
		regularWorkers: regularWorkers,
		expressSlots:   expressSlots,
		regularSem:     make(chan struct{}, regularQueueSize),
		expressSem:     make(chan struct{}, expressQueueSize),
		notify:         make(chan struct{}),
	}
}

func (wp *workPool) semFor(humanPriority bool) chan struct{} {
	if humanPriority {
		return wp.expressSem
	}
	return wp.regularSem
}

func (wp *workPool) push(task *ingressTask) {
	wp.mu.Lock()
	if task.humanPriority {
		wp.expressQueue = append(wp.expressQueue, task)
	} else {
		wp.regularQueue = append(wp.regularQueue, task)
	}
	wp.broadcastLocked()
	wp.mu.Unlock()
}

func (wp *workPool) closeDrain() {
	wp.mu.Lock()
	wp.draining = true
	wp.broadcastLocked()
	wp.mu.Unlock()
}

func (wp *workPool) pop(holdSlot bool) (*ingressTask, func()) {
	wp.mu.Lock()
	defer wp.mu.Unlock()

	for {
		if holdSlot {
			if len(wp.expressQueue) > 0 && wp.inUse < wp.regularWorkers+wp.expressSlots {
				t := wp.expressQueue[0]
				wp.expressQueue[0] = nil
				wp.expressQueue = wp.expressQueue[1:]
				wp.inUse++
				return t, sync.OnceFunc(wp.releaseSlot)
			}
			if len(wp.regularQueue) > 0 && len(wp.expressQueue) == 0 && wp.inUse < wp.regularWorkers && wp.waitingExpress == 0 {
				t := wp.regularQueue[0]
				wp.regularQueue[0] = nil
				wp.regularQueue = wp.regularQueue[1:]
				wp.inUse++
				return t, sync.OnceFunc(wp.releaseSlot)
			}
		} else {
			if len(wp.expressQueue) > 0 {
				t := wp.expressQueue[0]
				wp.expressQueue[0] = nil
				wp.expressQueue = wp.expressQueue[1:]
				return t, nil
			}
			if len(wp.regularQueue) > 0 {
				t := wp.regularQueue[0]
				wp.regularQueue[0] = nil
				wp.regularQueue = wp.regularQueue[1:]
				return t, nil
			}
		}

		if wp.draining && len(wp.expressQueue) == 0 && len(wp.regularQueue) == 0 {
			return nil, nil
		}

		waitCh := wp.notify
		wp.mu.Unlock()
		<-waitCh
		wp.mu.Lock()
	}
}

func (wp *workPool) acquireExecSlot(ctx context.Context, humanPriority bool) (func(), error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	wp.mu.Lock()
	for !wp.canAcquireSlotLocked(humanPriority) {
		waitCh := wp.notify
		if humanPriority {
			wp.waitingExpress++
		}
		wp.mu.Unlock()

		var doneCh <-chan struct{}
		if ctx != nil {
			doneCh = ctx.Done()
		}
		select {
		case <-doneCh:
			if humanPriority {
				wp.mu.Lock()
				if wp.waitingExpress > 0 {
					wp.waitingExpress--
				}
				wp.broadcastLocked()
				wp.mu.Unlock()
			}
			return nil, ctx.Err()
		case <-waitCh:
			wp.mu.Lock()
			if humanPriority && wp.waitingExpress > 0 {
				wp.waitingExpress--
			}
		}
	}
	wp.inUse++
	wp.mu.Unlock()
	return sync.OnceFunc(wp.releaseSlot), nil
}

func (wp *workPool) canAcquireSlotLocked(humanPriority bool) bool {
	if humanPriority {
		return wp.inUse < wp.regularWorkers+wp.expressSlots
	}
	return wp.inUse < wp.regularWorkers && wp.waitingExpress == 0
}

func (wp *workPool) releaseSlot() {
	wp.mu.Lock()
	if wp.inUse > 0 {
		wp.inUse--
	}
	wp.broadcastLocked()
	wp.mu.Unlock()
}

func (wp *workPool) stats() (inUse, regularLimit, expressLimit, waitingExpress int) {
	wp.mu.Lock()
	defer wp.mu.Unlock()
	return wp.inUse, wp.regularWorkers, wp.expressSlots, wp.waitingExpress
}

func (wp *workPool) broadcastLocked() {
	close(wp.notify)
	wp.notify = make(chan struct{})
}

type threadMailbox struct {
	key           string
	allocSeq      uint64
	nextSeq       uint64
	active        bool
	pending       int
	ready         map[uint64]*ingressTask
	batch         []*ingressTask
	queuedBatches [][]*ingressTask
	executing     bool
	timer         *time.Timer
	timerGen      uint64
}

func (mb *threadMailbox) stopTimerLocked() {
	if mb.timer != nil {
		mb.timer.Stop()
		mb.timer = nil
	}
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

// WorkSlotStats returns active, regular worker limit, +1 express slot limit, and waiting express task counts.
func (d *IngressDispatcher) WorkSlotStats() (inUse, regularLimit, expressLimit, waitingExpress int) {
	if d == nil || d.work == nil {
		return 0, 0, 0, 0
	}
	return d.work.stats()
}

func newIngressLanePool(kind IngressLane, workers, queueSize int) *ingressLanePool {
	return &ingressLanePool{
		kind:    kind,
		workers: workers,
		sem:     make(chan struct{}, queueSize),
		queue:   make(chan *ingressTask, queueSize),
	}
}

func (d *IngressDispatcher) startLane(lp *ingressLanePool) {
	for i := 0; i < lp.workers; i++ {
		d.workerWG.Add(1)
		go func() {
			defer d.workerWG.Done()
			for task := range lp.queue {
				d.processTask(lp.kind, lp.sem, task, nil)
			}
		}()
	}
}

func (d *IngressDispatcher) startWorkWorkers() {
	totalWorkers := d.work.regularWorkers + d.work.expressSlots
	holdSlot := d.threadBatchWindow == 0
	for i := 0; i < totalWorkers; i++ {
		d.workerWG.Add(1)
		go func() {
			defer d.workerWG.Done()
			for {
				task, releaseSlot := d.work.pop(holdSlot)
				if task == nil {
					return
				}
				d.processTask(LaneWork, task.queueSem, task, releaseSlot)
			}
		}()
	}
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

// SetDraining toggles maintenance draining mode on the dispatcher without closing lane queues.
// While draining is enabled, new LaneWork submissions are deferred or rejected with a maintenance
// notice while already in-flight tasks complete and LaneControlRO/LaneInteractive remain responsive.
// Calling SetDraining(false) has no effect after Drain() has permanently closed the lane queues.
func (d *IngressDispatcher) SetDraining(draining bool) {
	if d == nil {
		return
	}
	var nudge bool
	d.submitMu.Lock()
	if draining {
		d.enterDrainingLocked("maintenance", time.Time{})
		nudge = !d.queuesClosed
	} else if !d.queuesClosed && d.draining {
		d.draining = false
		d.drainingFlag.Store(false)
		d.drainReason = ""
		d.drainStartedAt = time.Time{}
		d.drainDeadline = time.Time{}
		d.drainNotifyCh = make(chan struct{})
	}
	d.submitMu.Unlock()
	if nudge {
		d.nudgeBatchTimers()
	}
}

// EnterMaintenance enables maintenance draining mode with a human/system reason and optional deadline.
func (d *IngressDispatcher) EnterMaintenance(reason string, deadline time.Time) {
	if d == nil {
		return
	}
	d.submitMu.Lock()
	d.enterDrainingLocked(strings.TrimSpace(reason), deadline)
	nudge := !d.queuesClosed
	d.submitMu.Unlock()
	if nudge {
		d.nudgeBatchTimers()
	}
}

func (d *IngressDispatcher) nudgeBatchTimers() {
	d.threadMu.Lock()
	for _, mb := range d.threads {
		if mb.timer != nil {
			mb.timer.Reset(0)
		}
	}
	d.threadMu.Unlock()
}

// SetDrainDeadline updates the advertised drain deadline while draining is active.
func (d *IngressDispatcher) SetDrainDeadline(deadline time.Time) {
	if d == nil || deadline.IsZero() {
		return
	}
	d.submitMu.Lock()
	if d.draining {
		d.drainDeadline = deadline.UTC()
	}
	d.submitMu.Unlock()
}

func (d *IngressDispatcher) enterDrainingLocked(reason string, deadline time.Time) {
	if !d.draining {
		d.draining = true
		d.drainingFlag.Store(true)
		d.drainStartedAt = time.Now().UTC()
		if reason != "" {
			d.drainReason = reason
		}
		if !deadline.IsZero() {
			d.drainDeadline = deadline.UTC()
		}
		close(d.drainNotifyCh)
		return
	}
	if reason != "" && d.drainReason == "" {
		d.drainReason = reason
	}
	if !deadline.IsZero() {
		d.drainDeadline = deadline.UTC()
	}
}

// Drain rejects new submissions, closes lane queues, and waits for all in-flight tasks to finish or ctx.Done().
func (d *IngressDispatcher) Drain(ctx context.Context) error {
	if d == nil {
		return nil
	}

	var (
		deadline time.Time
		doneCh   <-chan struct{}
	)
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			deadline = dl
		}
		doneCh = ctx.Done()
	}

	d.submitMu.Lock()
	d.enterDrainingLocked("shutdown", time.Time{})
	if d.drainDeadline.IsZero() && !deadline.IsZero() {
		d.drainDeadline = deadline.UTC()
	}
	if !d.queuesClosed {
		d.queuesClosed = true
		d.queuesClosedFlag.Store(true)
		close(d.queuesClosedCh)
		close(d.controlLane.queue)
		close(d.interactiveLane.queue)
		d.work.closeDrain()
	}
	d.submitMu.Unlock()

	done := make(chan struct{})
	go d.waitAndFlush(done) //nolint:contextcheck // Flushed inbound tasks run under their own inbound contexts rather than Drain's wait ctx.

	select {
	case <-done:
		d.abortCancel()
		return nil
	case <-doneCh:
		d.abortCancel()
		return ctx.Err()
	}
}

func (d *IngressDispatcher) waitAndFlush(done chan struct{}) {
	d.workerWG.Wait()
	d.flushPendingBatches()
	d.inFlight.Wait()
	close(done)
}

// IsDraining reports whether maintenance draining or terminal Drain has been initiated on the dispatcher.
func (d *IngressDispatcher) IsDraining() bool {
	if d == nil {
		return true
	}
	return d.isDraining()
}

// InFlightCount returns the current number of queued, batching, or actively executing tasks.
func (d *IngressDispatcher) InFlightCount() int {
	if d == nil {
		return 0
	}
	n := d.inFlightCount.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// DrainStatus returns a point-in-time snapshot of maintenance draining state and in-flight work.
func (d *IngressDispatcher) DrainStatus() DrainStatus {
	if d == nil {
		return DrainStatus{Draining: true, QueuesClosed: true}
	}
	d.submitMu.Lock()
	st := DrainStatus{
		Draining:            d.draining,
		QueuesClosed:        d.queuesClosed,
		Reason:              d.drainReason,
		StartedAt:           d.drainStartedAt,
		Deadline:            d.drainDeadline,
		InFlight:            d.InFlightCount(),
		RejectedDuringDrain: d.rejectedDuringDrain.Load(),
		DeferredDuringDrain: d.deferredDuringDrain.Load(),
	}
	d.submitMu.Unlock()
	st.WorkInUse, st.WorkRegularLimit, st.WorkExpressLimit, st.WorkWaitingExpress = d.WorkSlotStats()
	return st
}

// MaintenanceMessage returns the configured or default maintenance notice text.
func (d *IngressDispatcher) MaintenanceMessage() string {
	if d == nil {
		return defaultMaintenanceRejectMessage
	}
	return d.maintenanceRejectMessage()
}

func (d *IngressDispatcher) addInFlight(delta int) {
	d.inFlight.Add(delta)
	d.inFlightCount.Add(int64(delta))
}

func (d *IngressDispatcher) doneInFlight() {
	d.inFlightCount.Add(-1)
	d.inFlight.Done()
}

func (d *IngressDispatcher) isDraining() bool {
	return d.drainingFlag.Load()
}

func (d *IngressDispatcher) isQueuesClosed() bool {
	return d.queuesClosedFlag.Load()
}

func (d *IngressDispatcher) drainWaitCh() <-chan struct{} {
	d.submitMu.Lock()
	ch := d.drainNotifyCh
	d.submitMu.Unlock()
	return ch
}

func (d *IngressDispatcher) maintenanceRejectMessage() string {
	if d != nil && d.maintenanceMessage != "" {
		return d.maintenanceMessage
	}
	return defaultMaintenanceRejectMessage
}

func (d *IngressDispatcher) maintenanceDeferMessage() string {
	if d != nil && d.maintenanceMessage != "" {
		return d.maintenanceMessage
	}
	return defaultMaintenanceDeferMessage
}

func (d *IngressDispatcher) checkDrainBeforeEnqueue(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, laneKind IngressLane) (bool, error) {
	if !d.isDraining() {
		return false, nil
	}
	if d.isQueuesClosed() {
		if laneKind == LaneWork {
			d.rejectedDuringDrain.Add(1)
		}
		return true, errcode.ErrGateBlocked.WithMsg(d.maintenanceRejectMessage())
	}
	if laneKind != LaneWork {
		return false, nil
	}
	return true, d.handleDrainingWork(ctx, channel, ev)
}

func (d *IngressDispatcher) handleDrainingWork(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
	if d.deferred != nil && !guard.IsDeferredReplayContext(ctx) && !d.isQueuesClosed() {
		if defErr := d.deferEventWithReason(ctx, ev.Channel, ev, deferReasonMaintenanceDrain); defErr == nil {
			d.deferredDuringDrain.Add(1)
			msg := d.maintenanceDeferMessage()
			d.notifyDrainReject(ctx, channel, ev, true, msg)
			return nil
		}
	}
	d.rejectedDuringDrain.Add(1)
	msg := d.maintenanceRejectMessage()
	d.notifyDrainReject(ctx, channel, ev, false, msg)
	return errcode.ErrGateBlocked.WithMsg(msg)
}

func (d *IngressDispatcher) notifyDrainReject(ctx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
	if channel == nil || strings.TrimSpace(ev.ThreadID) == "" || ctx == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultMaintenanceNotifyTimeout)
	defer cancel()
	if d.onDrainReject != nil {
		d.onDrainReject(notifyCtx, channel, ev, deferred, msg)
		return
	}
	if sendErr := channel.Send(notifyCtx, ev.ThreadID, msg, nil); sendErr != nil {
		logger.Warn(notifyCtx, "failed sending maintenance notice to channel",
			zap.String("channel", ev.Channel),
			zap.Bool("deferred", deferred),
			zap.Error(sendErr),
		)
	}
}

func (d *IngressDispatcher) selectLane(kind IngressLane) *ingressLanePool {
	switch kind {
	case LaneControlRO:
		return d.controlLane
	default:
		return d.interactiveLane
	}
}

func (d *IngressDispatcher) waitForQueueSlot(ctx context.Context, lane IngressLane, sem chan struct{}) error {
	timer := time.NewTimer(d.submitTimeout)
	defer timer.Stop()

	drainCh := d.drainWaitCh()
	select {
	case sem <- struct{}{}:
		return nil
	case <-drainCh:
		if d.isQueuesClosed() {
			if lane == LaneWork {
				d.rejectedDuringDrain.Add(1)
			}
			return errcode.ErrGateBlocked.WithMsg(d.maintenanceRejectMessage())
		}
		if lane == LaneWork {
			return errQueueWaitMaintenance
		}
		select {
		case sem <- struct{}{}:
			return nil
		case <-d.queuesClosedCh:
			return errcode.ErrGateBlocked.WithMsg(d.maintenanceRejectMessage())
		case <-ctx.Done():
			return errcode.ErrGateBlocked.WithMsg("ingress dispatcher submit canceled").Wrap(ctx.Err())
		case <-timer.C:
			return errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("ingress lane %s queue is full", lane))
		}
	case <-ctx.Done():
		return errcode.ErrGateBlocked.WithMsg("ingress dispatcher submit canceled").Wrap(ctx.Err())
	case <-timer.C:
		return errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("ingress lane %s queue is full", lane))
	}
}

func (d *IngressDispatcher) deferOverflowEvent(ctx context.Context, chName string, ev sdk.Event) error {
	return d.deferEventWithReason(ctx, chName, ev, deferReasonDispatcherQueueFull)
}

func (d *IngressDispatcher) deferEventWithReason(ctx context.Context, chName string, ev sdk.Event, reason string) error {
	storeCtx := ctx
	if storeCtx != nil {
		storeCtx = context.WithoutCancel(storeCtx)
	}
	extID := strings.TrimSpace(ev.ID)
	if extID == "" {
		extID = strings.TrimSpace(ev.RequestID)
	}
	if extID == "" {
		extID = fmt.Sprintf("disp-%d", d.fallbackID.Add(1))
	}
	ev.ID = extID
	ev.Metadata = SanitizeInboundMetadata(ev.Metadata)

	raw, err := json.Marshal(ev)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	_, _, err = d.deferred.EnqueueDeferredEvent(
		storeCtx,
		chName,
		extID,
		string(raw),
		reason,
		d.deferredTTL,
		d.deferredMaxItems,
	)
	if err != nil {
		return err
	}
	logger.Warn(storeCtx, "persisted inbound event to deferred queue",
		zap.String("channel", chName),
		zap.String("event_id", extID),
		zap.String("defer_reason", reason),
	)
	return nil
}

func (d *IngressDispatcher) reserveThreadSeq(tKey string) uint64 {
	d.threadMu.Lock()
	defer d.threadMu.Unlock()
	mb, ok := d.threads[tKey]
	if !ok {
		mb = &threadMailbox{
			key:   tKey,
			ready: make(map[uint64]*ingressTask),
		}
		d.threads[tKey] = mb
	}
	seq := mb.allocSeq
	mb.allocSeq++
	mb.pending++
	return seq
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

func (d *IngressDispatcher) completeEnrichAndDrainThread(lane IngressLane, task *ingressTask, releaseSlot func()) {
	if releaseSlot != nil {
		defer releaseSlot()
	}
	d.threadMu.Lock()
	mb := d.threads[task.threadKey]
	mb.ready[task.seq] = task
	if mb.active {
		d.threadMu.Unlock()
		return
	}
	if _, readyNow := mb.ready[mb.nextSeq]; !readyNow {
		d.threadMu.Unlock()
		return
	}
	mb.active = true
	d.threadMu.Unlock()

	for {
		d.threadMu.Lock()
		next, ok := mb.ready[mb.nextSeq]
		if !ok {
			mb.active = false
			if mb.pending == 0 {
				delete(d.threads, task.threadKey)
			}
			d.threadMu.Unlock()
			return
		}
		delete(mb.ready, mb.nextSeq)
		mb.nextSeq++
		mb.pending--
		d.threadMu.Unlock()

		if next.queueSem != nil {
			<-next.queueSem
		}
		if !next.dropped {
			d.invokeHandler(lane, next)
		}
		d.doneInFlight()
	}
}

func (d *IngressDispatcher) completeEnrichAndBatchThread(task *ingressTask) {
	var startLoop bool

	d.threadMu.Lock()
	mb := d.threads[task.threadKey]
	mb.ready[task.seq] = task

	for {
		next, ok := mb.ready[mb.nextSeq]
		if !ok {
			break
		}
		delete(mb.ready, mb.nextSeq)
		mb.nextSeq++
		mb.pending--

		// Release the queue capacity slot now that the enriched task is buffered
		// inside the thread's debounce/execution queue.
		if next.queueSem != nil {
			<-next.queueSem
		}

		if next.dropped {
			d.doneInFlight()
			continue
		}

		if curActor := batchActorID(mb.batch); curActor != "" {
			if nextActor := strings.TrimSpace(next.ev.ActorID); nextActor != "" && nextActor != curActor {
				mb.stopTimerLocked()
				mb.timerGen++
				mb.queuedBatches = append(mb.queuedBatches, mb.batch)
				mb.batch = nil
			}
		}

		mb.batch = append(mb.batch, next)
		if len(mb.batch) >= d.threadBatchMax {
			mb.stopTimerLocked()
			mb.timerGen++
			mb.queuedBatches = append(mb.queuedBatches, mb.batch)
			mb.batch = nil
		}
	}

	if len(mb.batch) > 0 && !d.isQueuesClosed() {
		mb.stopTimerLocked()
		mb.timerGen++
		gen := mb.timerGen
		mb.timer = time.AfterFunc(d.threadBatchWindow, func() {
			d.onBatchTimer(mb, gen)
		})
	}

	if !mb.executing && len(mb.queuedBatches) > 0 {
		mb.executing = true
		startLoop = true
	} else if !mb.executing && mb.pending == 0 && len(mb.batch) == 0 && len(mb.queuedBatches) == 0 && mb.timer == nil {
		delete(d.threads, mb.key)
	}
	d.threadMu.Unlock()

	if startLoop {
		go d.runThreadBatchLoop(mb)
	}
}

func (d *IngressDispatcher) onBatchTimer(mb *threadMailbox, gen uint64) {
	d.threadMu.Lock()
	if mb.timerGen != gen {
		d.threadMu.Unlock()
		return
	}
	mb.timer = nil
	if len(mb.batch) > 0 {
		mb.queuedBatches = append(mb.queuedBatches, mb.batch)
		mb.batch = nil
	}
	if mb.executing || len(mb.queuedBatches) == 0 {
		if !mb.executing && mb.pending == 0 && len(mb.batch) == 0 && len(mb.queuedBatches) == 0 {
			delete(d.threads, mb.key)
		}
		d.threadMu.Unlock()
		return
	}
	mb.executing = true
	d.threadMu.Unlock()

	d.runThreadBatchLoop(mb)
}

func (d *IngressDispatcher) flushPendingBatches() {
	var toStart []*threadMailbox
	d.threadMu.Lock()
	for _, mb := range d.threads {
		mb.stopTimerLocked()
		mb.timerGen++
		if len(mb.batch) > 0 {
			mb.queuedBatches = append(mb.queuedBatches, mb.batch)
			mb.batch = nil
		}
		if !mb.executing && len(mb.queuedBatches) > 0 {
			mb.executing = true
			toStart = append(toStart, mb)
		}
	}
	d.threadMu.Unlock()

	for _, mb := range toStart {
		go d.runThreadBatchLoop(mb)
	}
}

func (d *IngressDispatcher) runThreadBatchLoop(mb *threadMailbox) {
	for {
		d.threadMu.Lock()
		if len(mb.queuedBatches) == 0 {
			mb.executing = false
			if mb.pending == 0 && len(mb.batch) == 0 && mb.timer == nil {
				delete(d.threads, mb.key)
			}
			d.threadMu.Unlock()
			return
		}
		batch := mb.queuedBatches[0]
		mb.queuedBatches = mb.queuedBatches[1:]
		d.threadMu.Unlock()

		d.executeBatch(batch)
	}
}

func (d *IngressDispatcher) executeBatch(batch []*ingressTask) {
	if len(batch) == 0 {
		return
	}
	defer func() {
		for range batch {
			d.doneInFlight()
		}
	}()

	mergedTask := d.mergeIngressTaskBatch(batch)
	releaseSlot, err := d.work.acquireExecSlot(d.abortCtx, mergedTask.humanPriority)
	if err != nil {
		return
	}
	defer releaseSlot()

	d.invokeHandler(LaneWork, mergedTask)
}

func (d *IngressDispatcher) effectiveProdEnvKeywords() []string {
	if d != nil && len(d.prodEnvKeywords) > 0 {
		return d.prodEnvKeywords
	}
	if d != nil && d.router != nil {
		if cfg := d.router.Config(); cfg != nil {
			return cfg.EffectiveProdEnvKeywords()
		}
	}
	return nil
}

func (d *IngressDispatcher) mergeIngressTaskBatch(batch []*ingressTask) *ingressTask {
	if len(batch) == 1 {
		return batch[0]
	}
	events := make([]sdk.Event, len(batch))
	var (
		ch            sdk.ServeableChannel
		bestIdx       = -1
		visionDone    bool
		humanPriority bool
	)
	for i, t := range batch {
		events[i] = t.ev
		if ch == nil && t.channel != nil {
			ch = t.channel
		}
		if t.ctx != nil && (bestIdx == -1 || (logger.RequestIDFromContext(batch[bestIdx].ctx) == "" && logger.RequestIDFromContext(t.ctx) != "")) {
			bestIdx = i
		}
		if t.visionDone {
			visionDone = true
		}
		if t.humanPriority {
			humanPriority = true
		}
	}
	var baseCtx context.Context
	if bestIdx >= 0 {
		baseCtx = batch[bestIdx].ctx
	}
	mergedEv := intake.MergeThreadBatch(events, intake.ThreadBatchMergeOptions{
		ProdEnvKeywords: d.effectiveProdEnvKeywords(),
	})
	if IsAutomatedBackgroundEvent(mergedEv) {
		humanPriority = false
	}
	return &ingressTask{
		ctx:           baseCtx,
		channel:       ch,
		ev:            mergedEv,
		lane:          LaneWork,
		threadKey:     batch[0].threadKey,
		humanPriority: humanPriority,
		visionDone:    visionDone,
	}
}

func batchActorID(batch []*ingressTask) string {
	for _, t := range batch {
		if actor := strings.TrimSpace(t.ev.ActorID); actor != "" {
			return actor
		}
	}
	return ""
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

func makeEventMailboxKey(lane IngressLane, channel string, ev sdk.Event, groupActorBatching bool) string {
	base := string(lane) + "\x00" + strings.TrimSpace(channel) + "\x00" + strings.TrimSpace(ev.ThreadID)
	if lane == LaneWork && ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		for _, cand := range []string{
			ev.Metadata[sdk.MetaKeyRootMessageID],
			ev.Metadata[sdk.MetaKeyReplyTo],
		} {
			if topicRoot := strings.TrimSpace(cand); topicRoot != "" {
				return base + "\x00topic\x00" + topicRoot
			}
		}
		if groupActorBatching {
			if actor := strings.TrimSpace(ev.ActorID); actor != "" {
				return base + "\x00actor\x00" + actor
			}
		}
		for _, cand := range []string{
			ev.Metadata[sdk.MetaKeyMessageID],
			ev.ID,
			ev.RequestID,
		} {
			if topicRoot := strings.TrimSpace(cand); topicRoot != "" {
				return base + "\x00topic\x00" + topicRoot
			}
		}
	}
	return base
}

func positiveOr(val, fallback int) int {
	if val > 0 {
		return val
	}
	return fallback
}

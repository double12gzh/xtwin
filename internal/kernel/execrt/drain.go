package execrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultDeferredOverflowTTL      = 24 * time.Hour
	defaultDeferredOverflowMaxItems = 200
	deferReasonDispatcherQueueFull  = "dispatcher_queue_full"
	deferReasonMaintenanceDrain     = "maintenance_drain"
	defaultMaintenanceNotifyTimeout = 3 * time.Second
	defaultMaintenanceRejectMessage = "XTwin is currently upgrading/draining for maintenance and cannot accept new work right now; please retry shortly."
	defaultMaintenanceDeferMessage  = "XTwin is currently upgrading/draining for maintenance; your request has been queued and will resume automatically after restart."
)

var errQueueWaitMaintenance = errors.New("ingress queue wait interrupted by maintenance draining")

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

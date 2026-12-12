package execrt

import (
	"context"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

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

func (d *IngressDispatcher) nudgeBatchTimers() {
	d.threadMu.Lock()
	for _, mb := range d.threads {
		if mb.timer != nil {
			mb.timer.Reset(0)
		}
	}
	d.threadMu.Unlock()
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

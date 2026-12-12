package execrt

import (
	"context"
	"sync"
)

type ingressLanePool struct {
	kind    IngressLane
	workers int
	sem     chan struct{}
	queue   chan *ingressTask
}

func newIngressLanePool(kind IngressLane, workers, queueSize int) *ingressLanePool {
	return &ingressLanePool{
		kind:    kind,
		workers: workers,
		sem:     make(chan struct{}, queueSize),
		queue:   make(chan *ingressTask, queueSize),
	}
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

// WorkSlotStats returns active, regular worker limit, +1 express slot limit, and waiting express task counts.
func (d *IngressDispatcher) WorkSlotStats() (inUse, regularLimit, expressLimit, waitingExpress int) {
	if d == nil || d.work == nil {
		return 0, 0, 0, 0
	}
	return d.work.stats()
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

func (d *IngressDispatcher) selectLane(kind IngressLane) *ingressLanePool {
	switch kind {
	case LaneControlRO:
		return d.controlLane
	default:
		return d.interactiveLane
	}
}

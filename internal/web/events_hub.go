package web

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

// ChatProgressEvent represents a live execution progress update emitted during /api/chat.
type ChatProgressEvent struct {
	RequestID string `json:"request_id"`
	Actor     string `json:"actor,omitempty"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
}

// changeHub multiplexes a single store.ChangeNotifier LISTEN connection across all
// active SSE browser clients on this node so opening N tabs consumes at most 1 DB connection,
// and fans out live /api/chat progress events over the same SSE stream.
type changeHub struct {
	notifier store.ChangeNotifier

	mu           sync.Mutex
	subs         map[chan store.ChangeNotification]struct{}
	progressSubs map[chan ChatProgressEvent]struct{}
	cancel       context.CancelFunc
	gen          uint64
}

func newChangeHub(notifier store.ChangeNotifier) *changeHub {
	if notifier == nil {
		return nil
	}
	return &changeHub{
		notifier:     notifier,
		subs:         make(map[chan store.ChangeNotification]struct{}),
		progressSubs: make(map[chan ChatProgressEvent]struct{}),
	}
}

func (h *changeHub) subscribe(parentCtx context.Context) (<-chan store.ChangeNotification, func()) {
	ch := make(chan store.ChangeNotification, 32)

	h.mu.Lock()
	h.subs[ch] = struct{}{}
	if h.cancel == nil {
		// #nosec G118 -- lifecycle is bounded by h.cancel called when the last SSE subscriber disconnects.
		listenCtx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))
		h.cancel = cancel
		h.gen++
		myGen := h.gen
		go h.runListener(listenCtx, myGen)
	}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			if len(h.subs) == 0 && h.cancel != nil {
				cancel := h.cancel
				h.cancel = nil
				h.gen++
				cancel()
			}
			h.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

func (h *changeHub) runListener(ctx context.Context, myGen uint64) {
	_ = h.notifier.ListenChanges(ctx, func(n store.ChangeNotification) {
		h.broadcast(n)
	})

	h.mu.Lock()
	if h.gen == myGen {
		h.cancel = nil
		for ch := range h.subs {
			delete(h.subs, ch)
			close(ch)
		}
	}
	h.mu.Unlock()
}

func (h *changeHub) broadcast(n store.ChangeNotification) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- n:
		default:
			// Drop oldest-style backpressure protection: slow client does not block hub.
		}
	}
}

func (h *changeHub) subscribeProgress(_ context.Context) (<-chan ChatProgressEvent, func()) {
	ch := make(chan ChatProgressEvent, 32)
	h.mu.Lock()
	if h.progressSubs == nil {
		h.progressSubs = make(map[chan ChatProgressEvent]struct{})
	}
	h.progressSubs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.progressSubs[ch]; ok {
				delete(h.progressSubs, ch)
				close(ch)
			}
			h.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

func (h *changeHub) broadcastProgress(requestID, actor, status string) {
	if h == nil {
		return
	}
	trimmed := strings.TrimSpace(status)
	if trimmed == "" {
		return
	}
	ev := ChatProgressEvent{
		RequestID: requestID,
		Actor:     actor,
		Status:    trimmed,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.progressSubs {
		select {
		case ch <- ev:
		default:
			// Backpressure guard: slow SSE reader does not stall executor progress callbacks.
		}
	}
}

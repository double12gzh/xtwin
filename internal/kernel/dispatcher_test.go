package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeServeChannel struct {
	name     string
	enrichFn func(ctx context.Context, ev sdk.Event) (sdk.Event, bool)
}

func (f *fakeServeChannel) Name() string { return f.name }
func (f *fakeServeChannel) Send(context.Context, string, string, map[string]string) error {
	return nil
}
func (f *fakeServeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (f *fakeServeChannel) Listen(context.Context, func(context.Context, sdk.Event)) error {
	return nil
}
func (f *fakeServeChannel) EnrichEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	if f.enrichFn != nil {
		return f.enrichFn(ctx, ev)
	}
	return ev, true
}

func newTestDispatcherRouter() *Router {
	return NewRouter(&config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
		},
	})
}

func TestIngressDispatcherControlLaneBypassesSaturatedWorkLane(t *testing.T) {
	blockWork := make(chan struct{})
	workStarted := make(chan struct{}, 2)
	controlDone := make(chan string, 4)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:             newTestDispatcherRouter(),
		ControlWorkers:     2,
		ControlQueueSize:   8,
		InteractiveWorkers: 2,
		InteractiveQueue:   8,
		WorkWorkers:        1,
		WorkQueueSize:      2,
		SubmitTimeout:      200 * time.Millisecond,
		EventTimeout:       5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.Text == "/status" || ev.Text == "/help" {
				controlDone <- ev.Text
				return nil
			}
			select {
			case workStarted <- struct{}{}:
			default:
			}
			<-blockWork
			return nil
		},
	})
	defer func() {
		close(blockWork)
		_ = disp.Drain(context.Background())
	}()

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	// Saturate the single work worker and fill both work queue slots (1 running + 2 queued).
	for i := 0; i < 3; i++ {
		if err := disp.Submit(ctx, ch, sdk.Event{
			ID:       "work-" + string(rune('a'+i)),
			Channel:  "feishu",
			ThreadID: "chat-same",
			Kind:     "message",
			Text:     "run slow analysis",
		}); err != nil {
			t.Fatalf("submit work %d failed: %v", i, err)
		}
		if i == 0 {
			<-workStarted
		}
	}

	// Read-only slash commands on the SAME thread must execute immediately via control_ro.
	for _, cmd := range []string{"/status", "/help"} {
		if err := disp.Submit(ctx, ch, sdk.Event{
			ID:       "ctrl-" + cmd,
			Channel:  "feishu",
			ThreadID: "chat-same",
			Kind:     "message",
			Text:     cmd,
		}); err != nil {
			t.Fatalf("submit %s failed: %v", cmd, err)
		}
	}

	for i := 0; i < 2; i++ {
		select {
		case <-controlDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("timed out waiting for control_ro command %d while work lane is saturated", i)
		}
	}
}

func TestIngressDispatcherPerThreadFIFOAndCrossThreadParallelism(t *testing.T) {
	var (
		mu             sync.Mutex
		threadOrder    = make(map[string][]string)
		activeByThread = make(map[string]int)
		overlapFault   atomic.Bool
		inFlightWork   atomic.Int32
		maxParallel    atomic.Int32
	)
	bothThreadsEntered := make(chan struct{})
	var bothOnce sync.Once
	interactiveDone := make(chan string, 4)
	releaseThreadAFirst := make(chan struct{})
	threadAFirstRunning := make(chan struct{})

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:             newTestDispatcherRouter(),
		ControlWorkers:     2,
		ControlQueueSize:   16,
		InteractiveWorkers: 2,
		InteractiveQueue:   16,
		WorkWorkers:        4,
		WorkQueueSize:      32,
		EventTimeout:       5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			key := ev.Metadata["lane_probe"] + ":" + ev.Channel + ":" + ev.ThreadID
			mu.Lock()
			activeByThread[key]++
			if activeByThread[key] > 1 {
				overlapFault.Store(true)
			}
			threadOrder[key] = append(threadOrder[key], ev.ID)
			mu.Unlock()

			defer func() {
				mu.Lock()
				activeByThread[key]--
				mu.Unlock()
			}()

			if ev.Metadata["lane_probe"] == "interactive" {
				time.Sleep(10 * time.Millisecond)
				interactiveDone <- ev.ID
				return nil
			}

			cur := inFlightWork.Add(1)
			for {
				prev := maxParallel.Load()
				if cur <= prev || maxParallel.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				bothOnce.Do(func() { close(bothThreadsEntered) })
			}
			defer inFlightWork.Add(-1)

			if ev.ID == "A-1" {
				close(threadAFirstRunning)
				<-releaseThreadAFirst
				return nil
			}
			if ev.ID == "B-1" {
				select {
				case <-bothThreadsEntered:
				case <-time.After(time.Second):
				}
			}
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	})

	ch := &fakeServeChannel{name: "telegram"}
	ctx := context.Background()

	for _, ev := range []sdk.Event{
		{ID: "A-1", Channel: "telegram", ThreadID: "thread-A", Kind: "message", Text: "msg 1", Metadata: map[string]string{"lane_probe": "work"}},
		{ID: "A-2", Channel: "telegram", ThreadID: "thread-A", Kind: "message", Text: "msg 2", Metadata: map[string]string{"lane_probe": "work"}},
		{ID: "A-3", Channel: "telegram", ThreadID: "thread-A", Kind: "message", Text: "msg 3", Metadata: map[string]string{"lane_probe": "work"}},
		{ID: "B-1", Channel: "telegram", ThreadID: "thread-B", Kind: "message", Text: "msg 1", Metadata: map[string]string{"lane_probe": "work"}},
		{ID: "B-2", Channel: "telegram", ThreadID: "thread-B", Kind: "message", Text: "msg 2", Metadata: map[string]string{"lane_probe": "work"}},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit %s failed: %v", ev.ID, err)
		}
	}

	<-threadAFirstRunning

	// Interactive events on thread-A (/pause, /executor, action callback) must serialize FIFO within interactive
	// WITHOUT blocking behind the wedged work event A-1 on thread-A!
	for _, ev := range []sdk.Event{
		{ID: "I-1", Channel: "telegram", ThreadID: "thread-A", Kind: "message", Text: "/pause", Metadata: map[string]string{"lane_probe": "interactive"}},
		{ID: "I-2", Channel: "telegram", ThreadID: "thread-A", Kind: "message", Text: "/executor echo", Metadata: map[string]string{"lane_probe": "interactive"}},
		{ID: "I-3", Channel: "telegram", ThreadID: "thread-A", Kind: "action", Text: "approve", Metadata: map[string]string{"lane_probe": "interactive", "approval_id": "APR-1"}},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit interactive %s failed: %v", ev.ID, err)
		}
	}

	for i, want := range []string{"I-1", "I-2", "I-3"} {
		select {
		case got := <-interactiveDone:
			if got != want {
				t.Fatalf("interactive order[%d] = %s, want %s", i, got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("interactive event %s blocked behind work lane", want)
		}
	}

	close(releaseThreadAFirst)
	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	if overlapFault.Load() {
		t.Fatal("detected concurrent execution on the same (lane, channel, threadID)")
	}
	if maxParallel.Load() < 2 {
		t.Fatalf("expected cross-thread work parallelism >= 2, got %d", maxParallel.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	gotA := threadOrder["work:telegram:thread-A"]
	if len(gotA) != 3 || gotA[0] != "A-1" || gotA[1] != "A-2" || gotA[2] != "A-3" {
		t.Fatalf("unexpected thread-A order: %v", gotA)
	}
	gotB := threadOrder["work:telegram:thread-B"]
	if len(gotB) != 2 || gotB[0] != "B-1" || gotB[1] != "B-2" {
		t.Fatalf("unexpected thread-B order: %v", gotB)
	}
}

func TestIngressDispatcherPreLockEnrichmentAndMetadataSanitization(t *testing.T) {
	ev1InHandler := make(chan struct{})
	releaseEv1 := make(chan struct{})
	ev2EnrichedWhileEv1Locked := make(chan struct{})

	var (
		mu              sync.Mutex
		handlerOrder    []string
		sawTrustedInEnr atomic.Bool
		sawTrustedInHdl atomic.Bool
	)

	ch := &fakeServeChannel{
		name: "feishu",
		enrichFn: func(_ context.Context, ev sdk.Event) (sdk.Event, bool) {
			if ev.Metadata[MetaTrustedControlPlane] != "" {
				sawTrustedInEnr.Store(true)
			}
			switch ev.ID {
			case "ev-2":
				close(ev2EnrichedWhileEv1Locked)
				// Sleep longer than ev-3 so ev-3 finishes EnrichEvent FIRST, verifying FIFO still holds!
				time.Sleep(40 * time.Millisecond)
			case "ev-drop":
				return ev, false
			}
			if ev.Metadata == nil {
				ev.Metadata = make(map[string]string)
			}
			// Malicious/buggy enricher tries to inject MetaTrustedControlPlane.
			ev.Metadata[MetaTrustedControlPlane] = "true"
			ev.Metadata["enriched"] = "yes"
			return ev, true
		},
	}

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:        newTestDispatcherRouter(),
		WorkWorkers:   4,
		WorkQueueSize: 16,
		EventTimeout:  5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.Metadata[MetaTrustedControlPlane] != "" {
				sawTrustedInHdl.Store(true)
			}
			if ev.Metadata["enriched"] != "yes" {
				t.Errorf("expected enriched=yes on %s, got %#v", ev.ID, ev.Metadata)
			}
			if ev.ID == "ev-1" {
				close(ev1InHandler)
				<-releaseEv1
			}
			mu.Lock()
			handlerOrder = append(handlerOrder, ev.ID)
			mu.Unlock()
			return nil
		},
	})

	ctx := context.Background()
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "ev-1",
		Channel:  "feishu",
		ThreadID: "doc-thread-1",
		Kind:     "message",
		Text:     "first",
		Metadata: map[string]string{MetaTrustedControlPlane: "true"},
	}); err != nil {
		t.Fatal(err)
	}
	<-ev1InHandler

	// Submit ev-2, ev-drop, and ev-3 while ev-1 STILL holds doc-thread-1's write lock!
	for _, id := range []string{"ev-2", "ev-drop", "ev-3"} {
		if err := disp.Submit(ctx, ch, sdk.Event{
			ID:       id,
			Channel:  "feishu",
			ThreadID: "doc-thread-1",
			Kind:     "message",
			Text:     "follow-up " + id,
			Metadata: map[string]string{MetaTrustedControlPlane: "true"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Verify ev-2 runs EnrichEvent BEFORE ev-1 releases the per-(channel, threadID) write lock!
	select {
	case <-ev2EnrichedWhileEv1Locked:
	case <-time.After(time.Second):
		t.Fatal("expected EnrichEvent(ev-2) to run before ev-1 released thread write lock")
	}

	close(releaseEv1)
	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	if sawTrustedInEnr.Load() {
		t.Fatalf("expected %q stripped BEFORE EnrichEvent", MetaTrustedControlPlane)
	}
	if sawTrustedInHdl.Load() {
		t.Fatalf("expected %q stripped AFTER EnrichEvent", MetaTrustedControlPlane)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(handlerOrder) != 3 || handlerOrder[0] != "ev-1" || handlerOrder[1] != "ev-2" || handlerOrder[2] != "ev-3" {
		t.Fatalf("expected strict FIFO [ev-1 ev-2 ev-3] despite out-of-order enrichment and dropped middle event, got %v", handlerOrder)
	}
}

func TestIngressDispatcherOverflowDefersOrTimesOut(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "XT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	block := make(chan struct{})
	running := make(chan struct{})
	dispWithDeferred := NewIngressDispatcher(IngressDispatcherOptions{
		Router:           newTestDispatcherRouter(),
		DeferredStore:    st,
		DeferredTTL:      time.Hour,
		DeferredMaxItems: 50,
		WorkWorkers:      1,
		WorkQueueSize:    2,
		SubmitTimeout:    50 * time.Millisecond,
		EventTimeout:     5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.ID == "w-1" {
				close(running)
			}
			<-block
			return nil
		},
	})

	ch := &fakeServeChannel{name: "telegram"}
	if err := dispWithDeferred.Submit(ctx, ch, sdk.Event{ID: "w-1", Channel: "telegram", ThreadID: "t1", Text: "one"}); err != nil {
		t.Fatal(err)
	}
	<-running
	// Fill queue (size 2) on same/different threads.
	if err := dispWithDeferred.Submit(ctx, ch, sdk.Event{ID: "w-2", Channel: "telegram", ThreadID: "t2", Text: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := dispWithDeferred.Submit(ctx, ch, sdk.Event{ID: "w-3", Channel: "telegram", ThreadID: "t3", Text: "three"}); err != nil {
		t.Fatal(err)
	}
	// Overflow item must be persisted to DeferredEventStore with reason "dispatcher_queue_full" and trusted_control_plane stripped.
	if err := dispWithDeferred.Submit(ctx, ch, sdk.Event{
		ID:       "w-overflow",
		Channel:  "telegram",
		ThreadID: "t4",
		Text:     "overflow payload",
		Metadata: map[string]string{MetaTrustedControlPlane: "true", "note": "keep"},
	}); err != nil {
		t.Fatalf("expected overflow Submit with DeferredStore to return nil, got %v", err)
	}

	pending, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 pending deferred event, got %v err=%v", pending, err)
	}
	if pending[0].DeferReason != "dispatcher_queue_full" || pending[0].ExternalEventID != "w-overflow" {
		t.Fatalf("unexpected deferred event: %+v", pending[0])
	}
	var savedEv sdk.Event
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &savedEv); err != nil {
		t.Fatal(err)
	}
	if savedEv.Metadata[MetaTrustedControlPlane] != "" || savedEv.Metadata["note"] != "keep" {
		t.Fatalf("expected sanitized metadata in deferred event, got %#v", savedEv.Metadata)
	}

	close(block)
	_ = dispWithDeferred.Drain(ctx)

	// Without DeferredStore: overflow must block up to SubmitTimeout and return errcode.ErrGateBlocked.
	block2 := make(chan struct{})
	running2 := make(chan struct{})
	dispNoDeferred := NewIngressDispatcher(IngressDispatcherOptions{
		Router:        newTestDispatcherRouter(),
		WorkWorkers:   1,
		WorkQueueSize: 1,
		SubmitTimeout: 40 * time.Millisecond,
		EventTimeout:  5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.ID == "n-1" {
				close(running2)
			}
			<-block2
			return nil
		},
	})
	defer func() {
		close(block2)
		_ = dispNoDeferred.Drain(context.Background())
	}()

	_ = dispNoDeferred.Submit(ctx, ch, sdk.Event{ID: "n-1", Channel: "telegram", Text: "1"})
	<-running2
	_ = dispNoDeferred.Submit(ctx, ch, sdk.Event{ID: "n-2", Channel: "telegram", Text: "2"})

	start := time.Now()
	err = dispNoDeferred.Submit(ctx, ch, sdk.Event{ID: "n-3", Channel: "telegram", Text: "3"})
	elapsed := time.Since(start)
	if !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when queue full without DeferredStore, got %v", err)
	}
	if elapsed < 30*time.Millisecond {
		t.Fatalf("expected Submit to wait ~SubmitTimeout before failing, elapsed=%s", elapsed)
	}
}

func TestIngressDispatcherGracefulDrainFinishesOutboxAfterSignalCancel(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "drain.db"), "XT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	runner := NewEffectRunner(st)
	inHandler := make(chan struct{})
	allowFinish := make(chan struct{})
	var sawReqID string

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:        newTestDispatcherRouter(),
		WorkWorkers:   2,
		WorkQueueSize: 8,
		EventTimeout:  5 * time.Second,
		Handler: func(hCtx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			sawReqID = logger.RequestIDFromContext(hCtx)
			dup, _, claimErr := st.ClaimInboundDedup(hCtx, ev.Channel, ev.ID, "in_flight", time.Hour)
			if claimErr != nil || dup {
				t.Errorf("ClaimInboundDedup failed: dup=%v err=%v", dup, claimErr)
			}
			close(inHandler)
			<-allowFinish

			// Even though caller's signal ctx was canceled, hCtx must still allow Outbox Phase-3 FinalizeEffect + PromoteInboundDedup!
			_, effErr := runner.Run(hCtx, "channel.send", "drain-eff-1", `{"msg":"ok"}`, func(_ context.Context) (string, error) {
				return `{"delivered":true}`, nil
			})
			if effErr != nil {
				t.Errorf("Outbox Run during drain failed: %v", effErr)
				return effErr
			}
			if promErr := st.PromoteInboundDedup(hCtx, ev.Channel, ev.ID, "ok", time.Hour); promErr != nil {
				t.Errorf("PromoteInboundDedup during drain failed: %v", promErr)
				return promErr
			}
			return nil
		},
	})

	sigCtx, sigCancel := context.WithCancel(context.Background())
	evCtx := logger.WithRequestID(sigCtx, "req-drain-99")
	ch := &fakeServeChannel{name: "dingtalk"}

	if err := disp.Submit(evCtx, ch, sdk.Event{
		ID:        "dt-drain-1",
		RequestID: "req-drain-99",
		Channel:   "dingtalk",
		ThreadID:  "conv-1",
		Text:      "complete before close",
	}); err != nil {
		t.Fatal(err)
	}

	<-inHandler
	// Simulate SIGTERM canceling the daemon listener context while handler is mid-flight!
	sigCancel()

	drainDone := make(chan error, 1)
	go func() {
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(sigCtx), 5*time.Second)
		defer cancel()
		drainDone <- disp.Drain(drainCtx)
	}()

	// Wait until Drain has entered draining mode, then verify new Submits fail with ErrGateBlocked.
	deadline := time.Now().Add(time.Second)
	for !disp.IsDraining() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if subErr := disp.Submit(context.Background(), ch, sdk.Event{ID: "after-drain-2", Text: "nope"}); !errors.Is(subErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked once draining starts, got %v", subErr)
	}

	close(allowFinish)
	if err := <-drainDone; err != nil {
		t.Fatalf("Drain returned error: %v", err)
	}

	if sawReqID != "req-drain-99" {
		t.Fatalf("expected RequestID preserved across context.WithoutCancel, got %q", sawReqID)
	}
	effs, err := st.ListEffects(context.Background(), store.EffectStatusSucceeded, 10)
	if err != nil || len(effs) != 1 {
		t.Fatalf("expected 1 finalized succeeded effect after drain, got %v err=%v", effs, err)
	}
	hasDedup, err := st.HasInboundDedup(context.Background(), "dingtalk", "dt-drain-1")
	if err != nil || !hasDedup {
		t.Fatalf("expected inbound dedup promoted after drain, has=%v err=%v", hasDedup, err)
	}
}

func TestSubprocessBudgetReservesInteractiveSlotsUnderRace(t *testing.T) {
	def := DefaultSubprocessBudget()
	if _, _, tot, res := def.Stats(); tot != DefaultSubprocessTotal || res != DefaultSubprocessReservedInteractive {
		t.Fatalf("unexpected default subprocess budget stats: tot=%d res=%d", tot, res)
	}

	b := NewSubprocessBudget(6, 2)
	ctx := context.Background()

	var (
		bgReleases []func()
		mu         sync.Mutex
	)
	// Acquire 4 background slots (Total 6 - ReservedInteractive 2 = 4).
	for i := 0; i < 4; i++ {
		rel, err := b.Acquire(ctx, false)
		if err != nil {
			t.Fatalf("background acquire %d failed: %v", i, err)
		}
		bgReleases = append(bgReleases, rel)
	}

	// 5th background caller must block (cannot encroach on the 2 reserved interactive slots).
	bg5Acquired := make(chan func(), 1)
	bg5Ready := make(chan struct{})
	go func() {
		close(bg5Ready)
		rel, err := b.Acquire(ctx, false)
		if err == nil {
			bg5Acquired <- rel
		}
	}()
	<-bg5Ready
	select {
	case <-bg5Acquired:
		t.Fatal("5th background caller acquired a reserved interactive slot")
	case <-time.After(30 * time.Millisecond):
	}

	// Both reserved interactive slots must STILL be immediately acquirable!
	intCtx, intCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer intCancel()
	relInt1, err := b.Acquire(intCtx, true)
	if err != nil {
		t.Fatalf("interactive acquire 1 failed while 4 bg held: %v", err)
	}
	relInt2, err := b.Acquire(intCtx, true)
	if err != nil {
		t.Fatalf("interactive acquire 2 failed while 4 bg held: %v", err)
	}

	// Now all 6 total slots are held; a 3rd interactive caller with short timeout must respect ctx cancellation.
	shortCtx, shortCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer shortCancel()
	if _, err := b.Acquire(shortCtx, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded when all 6 total slots full, got %v", err)
	}

	// Double-calling release() must be safe and idempotent!
	relInt1()
	relInt1()
	relInt2()

	// Release one background slot so the 5th background caller wakes up and acquires!
	mu.Lock()
	firstRel := bgReleases[0]
	bgReleases = bgReleases[1:]
	mu.Unlock()
	firstRel()

	select {
	case rel5 := <-bg5Acquired:
		rel5()
	case <-time.After(time.Second):
		t.Fatal("waiting 5th background caller did not wake up after background slot release")
	}
	for _, r := range bgReleases {
		r()
	}

	// Hammer concurrently under -race to prove invariants never break.
	var (
		wg          sync.WaitGroup
		activeBg    atomic.Int32
		activeTotal atomic.Int32
		violatedBg  atomic.Bool
		violatedTot atomic.Bool
	)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		interactive := i%3 == 0
		go func(isInt bool) {
			defer wg.Done()
			rel, err := b.Acquire(ctx, isInt)
			if err != nil {
				t.Errorf("concurrent Acquire failed: %v", err)
				return
			}
			tot := activeTotal.Add(1)
			if tot > 6 {
				violatedTot.Store(true)
			}
			if !isInt {
				bg := activeBg.Add(1)
				if bg > 4 {
					violatedBg.Store(true)
				}
			}
			time.Sleep(2 * time.Millisecond)
			if !isInt {
				activeBg.Add(-1)
			}
			activeTotal.Add(-1)
			rel()
		}(interactive)
	}
	wg.Wait()

	if violatedTot.Load() || violatedBg.Load() {
		t.Fatalf("semaphore invariant violated: total=%v bg=%v", violatedTot.Load(), violatedBg.Load())
	}
	inTot, inBg, _, _ := b.Stats()
	if inTot != 0 || inBg != 0 {
		t.Fatalf("expected zero in-use slots after all released, got total=%d bg=%d", inTot, inBg)
	}
}

type testSubprocessAwareExecutor struct {
	name string
	isOS bool
}

func (e *testSubprocessAwareExecutor) Name() string { return e.name }
func (e *testSubprocessAwareExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (e *testSubprocessAwareExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if e.isOS {
		rel, err := sdk.AcquireSubprocess(ctx)
		if err != nil {
			return sdk.DispatchResult{}, err
		}
		defer rel()
	}
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok:" + e.name}, nil
}

type multiExecHost struct {
	execs map[string]sdk.Executor
}

func (m *multiExecHost) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := m.execs[name]
	return ex, ok
}
func (m *multiExecHost) EvaluateHooks(context.Context, sdk.HookStage, sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (m *multiExecHost) SystemPromptAddendum(string) string { return "" }

func TestEngineSubprocessBudgetSkipsNonSubprocessExecutorsAndPrioritizesDM(t *testing.T) {
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "proc-test", TaskIDPrefix: "P"},
		Gate:      config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:     config.RolesConfig{Default: "http-bot"},
		Agents: map[string]config.AgentConfig{
			"http-bot": {RoutePrefix: "/http", Executor: "custom-http"},
			"cli-bot":  {RoutePrefix: "/cli", Executor: "cli"},
		},
		Executor: config.ExecutorConfig{Type: "custom-http"},
	}
	host := &multiExecHost{
		execs: map[string]sdk.Executor{
			"custom-http": &testSubprocessAwareExecutor{name: "custom-http", isOS: false},
			"cli":         &testSubprocessAwareExecutor{name: "cli", isOS: true},
		},
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"), "P", config.GateAuto, "custom-http")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.SetRadarMode(context.Background(), store.RadarModeOff, "owner-1")
	eng := NewEngine(cfg, st, host)
	b := NewSubprocessBudget(3, 1) // maxBackground = 2, reservedInteractive = 1
	eng.SetSubprocessBudget(b)

	ctx := context.Background()
	relBg1, _ := b.Acquire(ctx, false)
	relBg2, _ := b.Acquire(ctx, false)
	relInt1, _ := b.Acquire(ctx, true)
	defer relBg1()
	defer relBg2()

	// 1. Even with ALL 3/3 subprocess slots held, non-subprocess executor ("custom-http") MUST NOT block!
	httpCtx, httpCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer httpCancel()
	httpRes, err := eng.HandleEvent(httpCtx, sdk.Event{
		ID:       "ev-http-1",
		Channel:  "dingtalk",
		ThreadID: "cid_grp",
		ActorID:  "u-1",
		Text:     "/http ping",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || httpRes.Status != "ok" {
		relInt1()
		t.Fatalf("expected non-subprocess executor not to block on SubprocessBudget, got res=%+v err=%v", httpRes, err)
	}

	// Release the 1 reserved interactive slot while keeping all 2/2 background slots held.
	relInt1()

	// 2. Group message (/cli) is background -> must fail to acquire a background slot within 60ms.
	grpCtx, grpCancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer grpCancel()
	if _, grpErr := eng.HandleEvent(grpCtx, sdk.Event{
		ID:       "ev-cli-grp",
		Channel:  "dingtalk",
		ThreadID: "cid_grp",
		ActorID:  "u-1",
		Text:     "/cli run",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	}); grpErr == nil {
		t.Fatal("expected group CLI execution to block when all background SubprocessBudget slots are held")
	}

	// 3. Direct 1:1 DM message (/cli) is interactive -> MUST immediately acquire the reserved interactive slot!
	dmCtx, dmCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer dmCancel()
	dmRes, dmErr := eng.HandleEvent(dmCtx, sdk.Event{
		ID:       "ev-cli-dm",
		Channel:  "dingtalk",
		ThreadID: "dm:owner-1",
		ActorID:  "owner-1",
		Text:     "/cli run fast",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if dmErr != nil || dmRes.Status != "ok" {
		t.Fatalf("expected direct DM CLI execution to use reserved interactive slot without starving, got res=%+v err=%v", dmRes, dmErr)
	}
}

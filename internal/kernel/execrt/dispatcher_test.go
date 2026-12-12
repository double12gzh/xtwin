package execrt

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
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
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

func newTestDispatcherRouter() *intake.Router {
	return intake.NewRouter(&config.Config{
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
			if ev.Metadata[guard.MetaTrustedControlPlane] != "" {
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
			ev.Metadata[guard.MetaTrustedControlPlane] = "true"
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
			if ev.Metadata[guard.MetaTrustedControlPlane] != "" {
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
		Metadata: map[string]string{guard.MetaTrustedControlPlane: "true"},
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
			Metadata: map[string]string{guard.MetaTrustedControlPlane: "true"},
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
		t.Fatalf("expected %q stripped BEFORE EnrichEvent", guard.MetaTrustedControlPlane)
	}
	if sawTrustedInHdl.Load() {
		t.Fatalf("expected %q stripped AFTER EnrichEvent", guard.MetaTrustedControlPlane)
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
		Metadata: map[string]string{guard.MetaTrustedControlPlane: "true", "note": "keep"},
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
	if savedEv.Metadata[guard.MetaTrustedControlPlane] != "" || savedEv.Metadata["note"] != "keep" {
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

func TestIngressDispatcherThreadBatchMergesRapidTextAndAttachments(t *testing.T) {
	var (
		mu         sync.Mutex
		dispatched []sdk.Event
	)
	doneCh := make(chan struct{}, 2)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		WorkWorkers:            1, // single worker must not deadlock while debouncing
		WorkQueueSize:          8,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      60 * time.Millisecond,
		ThreadBatchMaxMessages: 8,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			mu.Lock()
			dispatched = append(dispatched, ev)
			mu.Unlock()
			doneCh <- struct{}{}
			return nil
		},
	})
	defer func() { _ = disp.Drain(context.Background()) }()

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	// 3 rapid text + attachment messages in the same thread within the window must merge into 1 dispatch,
	// retaining the strongest authorization/metadata (bot_addressed=true, mentioned_names) across the batch.
	burst := []sdk.Event{
		{
			ID:       "b-1",
			Channel:  "feishu",
			ActorID:  "ou_alice",
			ThreadID: "chat-burst-1",
			Kind:     "message",
			Text:     "Checkout service is throwing 502",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:       sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed:   guard.MetaFlagTrue,
				sdk.MetaKeyMentionedNames: "@XTwin",
				sdk.MetaKeyMessageID:      "om_b1",
			},
		},
		{
			ID:       "b-2",
			Channel:  "feishu",
			ActorID:  "ou_alice",
			ThreadID: "chat-burst-1",
			Kind:     "message",
			Text:     sdk.PlaceholderImageAttachment,
			Attachments: []sdk.AttachmentRef{
				{Kind: sdk.AttachmentKindImage, FileID: "img-stacktrace-1", MimeType: "image/png"},
			},
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: guard.MetaFlagFalse,
				sdk.MetaKeyMessageID:    "om_b2",
			},
		},
		{
			ID:       "b-3",
			Channel:  "feishu",
			ActorID:  "ou_alice",
			ThreadID: "chat-burst-1",
			Kind:     "message",
			Text:     "started right after deploy",
			Attachments: []sdk.AttachmentRef{
				{Kind: sdk.AttachmentKindFile, FileID: "log-1", Name: "err.log"},
			},
			Metadata: map[string]string{
				sdk.MetaKeyChatType:       sdk.ChatTypeGroup,
				sdk.MetaKeyMentionedNames: "@sre",
				sdk.MetaKeyMessageID:      "om_b3",
			},
		},
	}

	for _, ev := range burst {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit %s failed: %v", ev.ID, err)
		}
	}

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for merged batch dispatch")
	}

	// Ensure no extra split dispatch arrives.
	select {
	case <-doneCh:
		t.Fatal("expected 3 rapid same-thread messages to merge into 1 dispatch, got >1")
	case <-time.After(120 * time.Millisecond):
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 merged dispatch, got %d", len(dispatched))
	}
	got := dispatched[0]
	if got.Text != "Checkout service is throwing 502\nstarted right after deploy" {
		t.Fatalf("unexpected merged text: %q", got.Text)
	}
	if len(got.Attachments) != 2 || got.Attachments[0].FileID != "img-stacktrace-1" || got.Attachments[1].FileID != "log-1" {
		t.Fatalf("unexpected merged attachments: %+v", got.Attachments)
	}
	if got.Metadata[sdk.MetaKeyBotAddressed] != guard.MetaFlagTrue {
		t.Fatalf("expected strongest bot_addressed=true retained, got %q", got.Metadata[sdk.MetaKeyBotAddressed])
	}
	if got.Metadata[sdk.MetaKeyMentionedNames] != "@XTwin @sre" {
		t.Fatalf("expected merged mentioned_names '@XTwin @sre', got %q", got.Metadata[sdk.MetaKeyMentionedNames])
	}
	if got.Metadata[intake.MetaKeyBatchCount] != "3" {
		t.Fatalf("expected batch_count=3, got %q", got.Metadata[intake.MetaKeyBatchCount])
	}
}

func TestIngressDispatcherThreadBatchCrossThreadParallelAndControlBypass(t *testing.T) {
	var (
		mu             sync.Mutex
		workDispatched = make(map[string]sdk.Event)
		controlAt      = make(map[string]time.Time)
	)
	bothThreadsEntered := make(chan struct{})
	releaseThreadA := make(chan struct{})
	threadARunning := make(chan struct{})
	var inFlight atomic.Int32
	var maxParallel atomic.Int32
	var bothOnce sync.Once
	controlCh := make(chan string, 4)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		ControlWorkers:         2,
		ControlQueueSize:       8,
		InteractiveWorkers:     2,
		InteractiveQueue:       8,
		WorkWorkers:            4,
		WorkQueueSize:          16,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      250 * time.Millisecond,
		ThreadBatchMaxMessages: 8,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.Text == "/status" || ev.Text == "/help" || ev.Kind == "action" {
				mu.Lock()
				controlAt[ev.ID] = time.Now()
				mu.Unlock()
				controlCh <- ev.ID
				return nil
			}
			cur := inFlight.Add(1)
			for {
				prev := maxParallel.Load()
				if cur <= prev || maxParallel.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				bothOnce.Do(func() { close(bothThreadsEntered) })
			}
			defer inFlight.Add(-1)

			if ev.ThreadID == "thread-A" {
				close(threadARunning)
				<-releaseThreadA
			} else {
				select {
				case <-bothThreadsEntered:
				case <-time.After(2 * time.Second):
				}
			}
			mu.Lock()
			workDispatched[ev.ThreadID] = ev
			mu.Unlock()
			return nil
		},
	})

	ch := &fakeServeChannel{name: "telegram"}
	ctx := context.Background()
	start := time.Now()

	// Submit burst on thread-A and thread-B concurrently.
	for _, ev := range []sdk.Event{
		{ID: "a1", Channel: "telegram", ActorID: "u1", ThreadID: "thread-A", Kind: "message", Text: "A part 1"},
		{ID: "a2", Channel: "telegram", ActorID: "u1", ThreadID: "thread-A", Kind: "message", Text: "A part 2"},
		{ID: "b1", Channel: "telegram", ActorID: "u2", ThreadID: "thread-B", Kind: "message", Text: "B part 1"},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit %s: %v", ev.ID, err)
		}
	}

	// Control RO (/status, /help) and Interactive card action on thread-A MUST bypass the 250ms debounce window immediately!
	for _, ev := range []sdk.Event{
		{ID: "ctrl-status", Channel: "telegram", ActorID: "u1", ThreadID: "thread-A", Kind: "message", Text: "/status"},
		{ID: "ctrl-help", Channel: "telegram", ActorID: "u1", ThreadID: "thread-A", Kind: "message", Text: "/help"},
		{ID: "act-apr", Channel: "telegram", ActorID: "u1", ThreadID: "thread-A", Kind: "action", Text: "approve", Metadata: map[string]string{sdk.MetaKeyApprovalID: "APR-9"}},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit control/action %s: %v", ev.ID, err)
		}
	}

	for i := 0; i < 3; i++ {
		select {
		case id := <-controlCh:
			mu.Lock()
			elapsed := controlAt[id].Sub(start)
			mu.Unlock()
			if elapsed >= 150*time.Millisecond {
				t.Fatalf("control/interactive event %s delayed by debounce window (%s)", id, elapsed)
			}
		case <-time.After(150 * time.Millisecond):
			t.Fatalf("timed out waiting for immediate control/interactive bypass #%d", i)
		}
	}

	select {
	case <-threadARunning:
	case <-time.After(2 * time.Second):
		t.Fatal("thread-A batch never started")
	}
	select {
	case <-bothThreadsEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("thread-B did not execute in parallel with thread-A")
	}
	close(releaseThreadA)

	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	if maxParallel.Load() < 2 {
		t.Fatalf("expected different threads to execute in parallel (>=2), got %d", maxParallel.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if workDispatched["thread-A"].Text != "A part 1\nA part 2" {
		t.Fatalf("unexpected thread-A merged text: %q", workDispatched["thread-A"].Text)
	}
	if workDispatched["thread-B"].Text != "B part 1" {
		t.Fatalf("unexpected thread-B text: %q", workDispatched["thread-B"].Text)
	}
}

func TestIngressDispatcherThreadBatchDrainFlushesPendingWithoutDropping(t *testing.T) {
	var (
		mu         sync.Mutex
		dispatched []sdk.Event
	)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		WorkWorkers:            2,
		WorkQueueSize:          8,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      5 * time.Second, // deliberately long window; Drain() must flush immediately
		ThreadBatchMaxMessages: 8,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			mu.Lock()
			dispatched = append(dispatched, ev)
			mu.Unlock()
			return nil
		},
	})

	ch := &fakeServeChannel{name: "dingtalk"}
	ctx := context.Background()
	for i, txt := range []string{"line one", "line two", "line three"} {
		if err := disp.Submit(ctx, ch, sdk.Event{
			ID:       "dr-" + string(rune('1'+i)),
			Channel:  "dingtalk",
			ActorID:  "u_drain",
			ThreadID: "conv-drain-1",
			Kind:     "message",
			Text:     txt,
		}); err != nil {
			t.Fatalf("submit %d failed: %v", i, err)
		}
	}

	drainCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	start := time.Now()
	if err := disp.Drain(drainCtx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
		t.Fatalf("Drain waited too long for debounce window (%s)", elapsed)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 flushed batch on Drain, got %d", len(dispatched))
	}
	if dispatched[0].Text != "line one\nline two\nline three" {
		t.Fatalf("expected all 3 pending messages flushed together, got %q", dispatched[0].Text)
	}
	if dispatched[0].Metadata[intake.MetaKeyBatchCount] != "3" {
		t.Fatalf("expected batch_count=3, got %+v", dispatched[0].Metadata)
	}
}

func TestIngressDispatcherThreadBatchMaxMessagesAndPerActorIsolation(t *testing.T) {
	var (
		mu         sync.Mutex
		dispatched []sdk.Event
	)
	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		WorkWorkers:            2,
		WorkQueueSize:          16,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      5 * time.Second,
		ThreadBatchMaxMessages: 2,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			mu.Lock()
			dispatched = append(dispatched, ev)
			mu.Unlock()
			return nil
		},
	})

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	// 2 messages from alice hit ThreadBatchMaxMessages=2 -> flush batch 1 immediately,
	// 3rd from alice + 4th from bob split by actor boundary -> batch 2 (alice) & batch 3 (bob).
	for _, ev := range []sdk.Event{
		{ID: "m1", Channel: "feishu", ActorID: "u_alice", ThreadID: "th-cap", Kind: "message", Text: "a1"},
		{ID: "m2", Channel: "feishu", ActorID: "u_alice", ThreadID: "th-cap", Kind: "message", Text: "a2"},
		{ID: "m3", Channel: "feishu", ActorID: "u_alice", ThreadID: "th-cap", Kind: "message", Text: "a3"},
		{ID: "m4", Channel: "feishu", ActorID: "u_bob", ThreadID: "th-cap", Kind: "message", Text: "b1"},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit %s: %v", ev.ID, err)
		}
	}

	drainCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := disp.Drain(drainCtx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) != 3 {
		t.Fatalf("expected 3 FIFO batches ([a1+a2], [a3], [b1]), got %d: %+v", len(dispatched), dispatched)
	}
	if dispatched[0].Text != "a1\na2" || dispatched[0].ActorID != "u_alice" {
		t.Fatalf("unexpected batch 0: %+v", dispatched[0])
	}
	if dispatched[1].Text != "a3" || dispatched[1].ActorID != "u_alice" {
		t.Fatalf("unexpected batch 1: %+v", dispatched[1])
	}
	if dispatched[2].Text != "b1" || dispatched[2].ActorID != "u_bob" {
		t.Fatalf("unexpected batch 2: %+v", dispatched[2])
	}
}

func TestIngressDispatcherHumanExpressSlotBypassesSaturatedBackgroundWorkers(t *testing.T) {
	var (
		mu          sync.Mutex
		started     = make([]string, 0, 8)
		order       = make([]string, 0, 8)
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		priorityErr atomic.Bool
	)
	bg1Entered := make(chan struct{})
	bg2Entered := make(chan struct{})
	h1Entered := make(chan struct{})
	h2Entered := make(chan struct{})
	bg3Entered := make(chan struct{})
	releaseBG1 := make(chan struct{})
	releaseAll := make(chan struct{})

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:        newTestDispatcherRouter(),
		WorkWorkers:   2,
		WorkQueueSize: 2,
		SubmitTimeout: 200 * time.Millisecond,
		EventTimeout:  5 * time.Second,
		Handler: func(ctx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			isHuman := ev.ID == "human-1" || ev.ID == "human-2"
			if IsHumanPriorityContext(ctx) != isHuman || IsInteractiveExecution(ctx) != isHuman {
				priorityErr.Store(true)
			}

			mu.Lock()
			started = append(started, ev.ID)
			mu.Unlock()

			switch ev.ID {
			case "bg-1":
				close(bg1Entered)
				<-releaseBG1
			case "bg-2":
				close(bg2Entered)
				<-releaseAll
			case "human-1":
				close(h1Entered)
				<-releaseAll
			case "human-2":
				close(h2Entered)
				<-releaseAll
			case "bg-3":
				close(bg3Entered)
				<-releaseAll
			default:
				<-releaseAll
			}

			mu.Lock()
			order = append(order, ev.ID)
			mu.Unlock()
			return nil
		},
	})

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	// 1. Saturate both regular work slots with CI webhook and Tracker tasks.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "bg-1",
		Channel:  "webhook",
		ActorID:  "webhook:github",
		ThreadID: "webhook:ci-1",
		Kind:     "trigger",
		Text:     "CI build failed",
	}); err != nil {
		t.Fatal(err)
	}
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "bg-2",
		Channel:  "feishu_base",
		ActorID:  "tracker_watcher",
		ThreadID: "tracker:row-2",
		Kind:     "tracker_row",
		Text:     "New tracker ticket",
	}); err != nil {
		t.Fatal(err)
	}
	<-bg1Entered
	<-bg2Entered

	// 2. Fill the regular queue (WorkQueueSize=2) with queued background/new-ticket tasks.
	for _, ev := range []sdk.Event{
		{ID: "bg-3", Channel: "webhook", ActorID: "webhook:gitlab", ThreadID: "webhook:ci-3", Kind: "trigger", Text: "CI 3"},
		{ID: "bg-4", Channel: "feishu", ActorID: "u_new", ThreadID: "oc_new_ticket", Kind: "message", Text: "new group ticket", Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup}},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("submit %s: %v", ev.ID, err)
		}
	}

	select {
	case <-bg3Entered:
		t.Fatal("bg-3 should wait while regular work slots (2/2) are saturated")
	case <-time.After(40 * time.Millisecond):
	}

	// 3. Submit a human follow-up wakeup: must bypass the saturated regular queue and acquire the +1 express slot immediately!
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "human-1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_task_42",
		Kind:     "message",
		Text:     "check staging logs instead",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"followup_task_id":  "T-42",
		},
	}); err != nil {
		t.Fatalf("submit human-1: %v", err)
	}

	select {
	case <-h1Entered:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("human-1 failed to acquire +1 express slot while regular workers saturated")
	}

	// 4. Submit a 2nd concurrent human wakeup while 3/3 (2 regular + 1 express) slots are busy:
	// strict boundedness must hold (max 3), and human-2 must preempt queued bg-3/bg-4 when bg-1 exits!
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "human-2",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "status update?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); err != nil {
		t.Fatalf("submit human-2: %v", err)
	}

	select {
	case <-h2Entered:
		t.Fatal("human-2 exceeded strict maxWorkers+1 bound while 3/3 slots held")
	case <-time.After(40 * time.Millisecond):
	}

	// Release bg-1: human-2 must preempt bg-3 and enter immediately, while bg-3 still waits!
	close(releaseBG1)
	select {
	case <-h2Entered:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("human-2 did not preempt queued background tasks after bg-1 released")
	}
	select {
	case <-bg3Entered:
		t.Fatal("bg-3 should not start while human-2 holds the freed slot")
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseAll)
	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if priorityErr.Load() {
		t.Fatal("context priority/interactive classification mismatch inside handler")
	}
	if got := maxInFlight.Load(); got != 3 {
		t.Fatalf("expected strict peak concurrency of 3 (2 regular + 1 express), got %d", got)
	}
	if inUse, regLim, expLim, waitExp := disp.WorkSlotStats(); inUse != 0 || regLim != 2 || expLim != 1 || waitExp != 0 {
		t.Fatalf("unexpected post-drain WorkSlotStats: inUse=%d reg=%d exp=%d wait=%d", inUse, regLim, expLim, waitExp)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(started) != 6 || len(order) != 6 {
		t.Fatalf("expected all 6 tasks processed, started=%v finished=%v", started, order)
	}
}

func TestIngressDispatcherHumanExpressSlotWithThreadBatchingAndActiveTaskLookup(t *testing.T) {
	bg1Started := make(chan struct{})
	releaseBG1 := make(chan struct{})
	activeHumanStarted := make(chan struct{})
	newTicketStarted := make(chan struct{})
	releaseRest := make(chan struct{})
	var spoofSawPriority atomic.Bool

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		WorkWorkers:            1,
		WorkQueueSize:          8,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      20 * time.Millisecond,
		ThreadBatchMaxMessages: 4,
		HasActiveThreadTask: func(_ context.Context, _ string, threadID string) bool {
			return threadID == "oc_active_task"
		},
		Handler: func(ctx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			switch ev.ID {
			case "ci-1":
				close(bg1Started)
				<-releaseBG1
			case "human-active":
				close(activeHumanStarted)
				<-releaseRest
			case "new-ticket-spoof":
				if IsHumanPriorityContext(ctx) || ev.Metadata["human_priority"] != "" {
					spoofSawPriority.Store(true)
				}
				close(newTicketStarted)
				<-releaseRest
			default:
				<-releaseRest
			}
			return nil
		},
	})

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	// Saturate the single regular batch slot.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "ci-1",
		Channel:  "webhook",
		ActorID:  "webhook:github",
		ThreadID: "wh-ci-1",
		Kind:     "trigger",
		Text:     "CI run",
	}); err != nil {
		t.Fatal(err)
	}
	<-bg1Started

	// New ticket with spoofed metadata must NOT gain human priority or express slot.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "new-ticket-spoof",
		Channel:  "feishu",
		ActorID:  "u_new",
		ThreadID: "oc_new_ticket",
		Kind:     "message",
		Text:     "new ticket",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"human_priority":    "true",
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-newTicketStarted:
		t.Fatal("new-ticket-spoof must wait behind saturated regular worker")
	case <-time.After(60 * time.Millisecond):
	}

	// Plain human message on thread with active task (via HasActiveThreadTask) acquires +1 express slot after 20ms debounce.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "human-active",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_active_task",
		Kind:     "message",
		Text:     "please also check redis",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-activeHumanStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("human message on active-task thread did not acquire +1 express slot in batched mode")
	}

	close(releaseBG1)
	close(releaseRest)
	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if spoofSawPriority.Load() {
		t.Fatal("spoofed human_priority metadata must be stripped and never grant human priority")
	}
}

func TestIngressDispatcherExpressSlotDisabledRespectsStrictRegularCap(t *testing.T) {
	zeroExpress := 0
	var (
		mu          sync.Mutex
		startOrder  []string
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)
	bg1Running := make(chan struct{})
	releaseBG1 := make(chan struct{})

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:           newTestDispatcherRouter(),
		WorkWorkers:      1,
		WorkExpressSlots: &zeroExpress,
		WorkQueueSize:    4,
		EventTimeout:     5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			mu.Lock()
			startOrder = append(startOrder, ev.ID)
			mu.Unlock()

			if ev.ID == "bg-1" {
				close(bg1Running)
				<-releaseBG1
			}
			return nil
		},
	})

	ch := &fakeServeChannel{name: "feishu"}
	ctx := context.Background()

	if err := disp.Submit(ctx, ch, sdk.Event{ID: "bg-1", Channel: "webhook", ActorID: "webhook:ci", ThreadID: "t1", Kind: "trigger", Text: "ci 1"}); err != nil {
		t.Fatal(err)
	}
	<-bg1Running
	if err := disp.Submit(ctx, ch, sdk.Event{ID: "bg-2", Channel: "webhook", ActorID: "webhook:ci", ThreadID: "t2", Kind: "trigger", Text: "ci 2"}); err != nil {
		t.Fatal(err)
	}
	if err := disp.Submit(ctx, ch, sdk.Event{ID: "human-1", Channel: "feishu", ActorID: "ou_1", ThreadID: "dm:ou_1", Kind: "message", Text: "hi", Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(35 * time.Millisecond)
	close(releaseBG1)

	if err := disp.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("expected strict concurrency=1 when express slots disabled, got %d", maxInFlight.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(startOrder) != 3 || startOrder[0] != "bg-1" || startOrder[1] != "human-1" || startOrder[2] != "bg-2" {
		t.Fatalf("expected human-1 to preempt bg-2 once bg-1 freed, got %v", startOrder)
	}
}

type recordingServeChannel struct {
	name string
	mu   sync.Mutex
	sent []string
}

func (r *recordingServeChannel) Name() string { return r.name }
func (r *recordingServeChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	r.mu.Lock()
	r.sent = append(r.sent, threadID+":"+text)
	r.mu.Unlock()
	return nil
}
func (r *recordingServeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: r.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (r *recordingServeChannel) Listen(context.Context, func(context.Context, sdk.Event)) error {
	return nil
}
func (r *recordingServeChannel) Sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.sent))
	copy(out, r.sent)
	return out
}

func TestIngressDispatcherMaintenanceDrainRejectsAndPreservesControlWhileInFlightCompletes(t *testing.T) {
	workStarted := make(chan struct{}, 2)
	releaseWork := make(chan struct{})
	completed := make(chan string, 4)
	controlDone := make(chan string, 4)
	interactiveDone := make(chan string, 4)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:             newTestDispatcherRouter(),
		ControlWorkers:     2,
		ControlQueueSize:   8,
		InteractiveWorkers: 2,
		InteractiveQueue:   8,
		WorkWorkers:        2,
		WorkQueueSize:      8,
		EventTimeout:       5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			switch {
			case ev.Text == "/status":
				controlDone <- ev.ID
			case ev.Kind == "action":
				interactiveDone <- ev.ID
			default:
				workStarted <- struct{}{}
				<-releaseWork
				completed <- ev.ID
			}
			return nil
		},
	})

	ch := &recordingServeChannel{name: "feishu"}
	ctx := context.Background()

	for _, id := range []string{"w-1", "w-2"} {
		if err := disp.Submit(ctx, ch, sdk.Event{
			ID:       id,
			Channel:  "feishu",
			ThreadID: "th-" + id,
			Kind:     "message",
			Text:     "long running job",
		}); err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
		<-workStarted
	}

	if got := disp.InFlightCount(); got != 2 {
		t.Fatalf("expected InFlightCount=2, got %d", got)
	}

	deadline := time.Now().UTC().Add(5 * time.Second)
	disp.EnterMaintenance("rolling upgrade", deadline)
	if !disp.IsDraining() {
		t.Fatal("expected IsDraining=true after EnterMaintenance")
	}
	st := disp.DrainStatus()
	if !st.Draining || st.QueuesClosed || st.Reason != "rolling upgrade" || st.InFlight != 2 {
		t.Fatalf("unexpected DrainStatus: %+v", st)
	}

	// New LaneWork must be rejected with a clear maintenance notice and notify the channel.
	err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "w-rejected",
		Channel:  "feishu",
		ThreadID: "th-new",
		Kind:     "message",
		Text:     "new request during maintenance",
	})
	if !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for new LaneWork during maintenance, got %v", err)
	}
	if len(ch.Sent()) != 1 {
		t.Fatalf("expected maintenance notice sent to channel, got %v", ch.Sent())
	}

	// LaneControlRO (/status) and LaneInteractive (approval card callback) remain responsive.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "ctrl-status",
		Channel:  "feishu",
		ThreadID: "th-ctrl",
		Kind:     "message",
		Text:     "/status",
	}); err != nil {
		t.Fatalf("expected /status to remain allowed during maintenance, got %v", err)
	}
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "act-approve",
		Channel:  "feishu",
		ThreadID: "th-w-1",
		Kind:     "action",
		Metadata: map[string]string{sdk.MetaKeyApprovalID: "APR-1", "action": "approve"},
	}); err != nil {
		t.Fatalf("expected LaneInteractive action to remain allowed during maintenance, got %v", err)
	}

	for _, chDone := range []struct {
		name string
		ch   chan string
	}{
		{"control_ro", controlDone},
		{"interactive", interactiveDone},
	} {
		select {
		case <-chDone.ch:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %s during maintenance", chDone.name)
		}
	}

	// Reversible before Drain() closes queues.
	disp.SetDraining(false)
	if disp.IsDraining() {
		t.Fatal("expected IsDraining=false after SetDraining(false)")
	}
	disp.SetDraining(true)

	drainDone := make(chan error, 1)
	go func() {
		drainDone <- disp.Drain(context.Background())
	}()

	// Give Drain a moment to enter terminal queue-closed state; in-flight tasks must still be running.
	time.Sleep(25 * time.Millisecond)
	close(releaseWork)

	if err := <-drainDone; err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	if len(completed) != 2 {
		t.Fatalf("expected both in-flight tasks to finish before Drain returned, got %d", len(completed))
	}
	if got := disp.InFlightCount(); got != 0 {
		t.Fatalf("expected InFlightCount=0 after Drain, got %d", got)
	}
	// Terminal Drain cannot be undone by SetDraining(false).
	disp.SetDraining(false)
	if !disp.IsDraining() || !disp.DrainStatus().QueuesClosed {
		t.Fatalf("expected terminal Drain state to remain immutable, got %+v", disp.DrainStatus())
	}
	if got := disp.DrainStatus().RejectedDuringDrain; got < 1 {
		t.Fatalf("expected RejectedDuringDrain >= 1, got %d", got)
	}
}

func TestIngressDispatcherMaintenanceDrainDefersWithoutSilentDrops(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "maint.db"), "XT", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	workStarted := make(chan struct{})
	releaseWork := make(chan struct{})
	var (
		mu       sync.Mutex
		executed []string
	)

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:                 newTestDispatcherRouter(),
		DeferredStore:          st,
		DeferredTTL:            time.Hour,
		DeferredMaxItems:       20,
		WorkWorkers:            1,
		WorkQueueSize:          4,
		ThreadBatchWindow:      50 * time.Millisecond,
		ThreadBatchMaxMessages: 4,
		EventTimeout:           5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.ID == "in-flight-1" {
				close(workStarted)
				<-releaseWork
			}
			mu.Lock()
			executed = append(executed, ev.ID)
			mu.Unlock()
			return nil
		},
	})

	ch := &recordingServeChannel{name: "dingtalk"}
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "in-flight-1",
		Channel:  "dingtalk",
		ActorID:  "u1",
		ThreadID: "conv-1",
		Kind:     "message",
		Text:     "in flight batched task",
	}); err != nil {
		t.Fatal(err)
	}
	// Trigger maintenance before the 2s debounce timer expires; buffered batch must flush immediately!
	disp.SetDraining(true)
	<-workStarted

	// New work submitted during maintenance must be persisted to DeferredStore + notified on channel (no silent drop).
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "during-maint-1",
		Channel:  "dingtalk",
		ActorID:  "u2",
		ThreadID: "conv-2",
		Kind:     "message",
		Text:     "please run after upgrade",
	}); err != nil {
		t.Fatalf("expected Submit with DeferredStore during maintenance to defer cleanly (nil err), got %v", err)
	}

	pending, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 deferred event, got %+v err=%v", pending, err)
	}
	if pending[0].DeferReason != deferReasonMaintenanceDrain || pending[0].ExternalEventID != "during-maint-1" {
		t.Fatalf("unexpected deferred event: %+v", pending[0])
	}
	if len(ch.Sent()) != 1 {
		t.Fatalf("expected maintenance defer notice sent to channel, got %v", ch.Sent())
	}
	if got := disp.DrainStatus().DeferredDuringDrain; got != 1 {
		t.Fatalf("expected DeferredDuringDrain=1, got %d", got)
	}

	close(releaseWork)
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(executed) != 1 || executed[0] != "in-flight-1" {
		t.Fatalf("expected only in-flight-1 executed before exit, got %v", executed)
	}
}

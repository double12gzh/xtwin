package execrt

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
)

func TestAgentConcurrencyLimiterPerAgentMaxConcurrent(t *testing.T) {
	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"coder":    {MaxConcurrent: 2},
			"reviewer": {}, // falls back to DefaultAgentMaxConcurrent (4)
		},
	}
	lim := NewAgentConcurrencyLimiterFromConfig(cfg)
	if got := lim.LimitFor("coder"); got != 2 {
		t.Fatalf("expected coder limit 2, got %d", got)
	}
	if got := lim.LimitFor("reviewer"); got != config.DefaultAgentMaxConcurrent {
		t.Fatalf("expected reviewer default limit %d, got %d", config.DefaultAgentMaxConcurrent, got)
	}

	ctx := context.Background()
	r1, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	defer r2()

	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := lim.Acquire(shortCtx, "coder"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 3rd coder acquire to block and hit deadline, got %v", err)
	}

	// Unrelated agent "reviewer" must NOT be blocked by "coder" saturation.
	revCtx, revCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer revCancel()
	revRel, err := lim.Acquire(revCtx, "reviewer")
	if err != nil {
		t.Fatalf("expected reviewer acquire to succeed independently, got %v", err)
	}
	revRel()

	// Releasing one coder slot allows the next coder acquire to succeed.
	r1()
	r3, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("expected coder acquire after release to succeed, got %v", err)
	}
	r3()
}

func TestAgentConcurrencyLimiterHumanExpressSlotAndStrictBound(t *testing.T) {
	disableExpress := false
	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"coder": {MaxConcurrent: 2},
			"batch": {MaxConcurrent: 2, HumanExpressSlot: &disableExpress},
		},
	}
	lim := NewAgentConcurrencyLimiterFromConfig(cfg)
	if got := lim.ExpressSlotsFor("coder"); got != 1 {
		t.Fatalf("expected coder express slots=1, got %d", got)
	}
	if got := lim.TotalLimitFor("coder"); got != 3 {
		t.Fatalf("expected coder total limit=3 (2+1), got %d", got)
	}
	if got := lim.ExpressSlotsFor("batch"); got != 0 {
		t.Fatalf("expected batch express slots=0, got %d", got)
	}

	ctx := context.Background()
	bg1, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("bg1 Acquire failed: %v", err)
	}
	bg2, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("bg2 Acquire failed: %v", err)
	}

	// Regular background caller must block at maxWorkers=2.
	bgWaitAcquired := make(chan func(), 1)
	bgWaitStarted := make(chan struct{})
	go func() {
		close(bgWaitStarted)
		rel, acqErr := lim.Acquire(ctx, "coder")
		if acqErr == nil {
			bgWaitAcquired <- rel
		}
	}()
	<-bgWaitStarted
	select {
	case <-bgWaitAcquired:
		t.Fatal("background caller encroached on +1 human express slot")
	case <-time.After(35 * time.Millisecond):
	}

	// Human-priority wakeup acquires the +1 express slot immediately while regular slots are saturated.
	humanCtx := WithHumanPriority(ctx, true)
	h1Ctx, h1Cancel := context.WithTimeout(humanCtx, 200*time.Millisecond)
	defer h1Cancel()
	h1Rel, err := lim.Acquire(h1Ctx, "coder")
	if err != nil {
		t.Fatalf("expected human wakeup to acquire +1 express slot immediately, got %v", err)
	}
	inUse, regLim, expLim, _ := lim.ExpressStats("coder")
	if inUse != 3 || regLim != 2 || expLim != 1 {
		t.Fatalf("unexpected ExpressStats: inUse=%d reg=%d exp=%d", inUse, regLim, expLim)
	}

	// A 2nd human-priority caller must block at strict upper bound (maxWorkers + 1 = 3).
	h2ShortCtx, h2ShortCancel := context.WithTimeout(humanCtx, 35*time.Millisecond)
	defer h2ShortCancel()
	if _, err := lim.Acquire(h2ShortCtx, "coder"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 2nd human wakeup to block at strict bound 3, got %v", err)
	}

	// Queue a waiting human-priority caller, then release one regular slot:
	// waiting human-priority caller must preempt the already-waiting background caller!
	hWaitAcquired := make(chan func(), 1)
	hWaitStarted := make(chan struct{})
	go func() {
		close(hWaitStarted)
		rel, acqErr := lim.Acquire(humanCtx, "coder")
		if acqErr == nil {
			hWaitAcquired <- rel
		}
	}()
	<-hWaitStarted
	time.Sleep(25 * time.Millisecond)

	bg1()
	select {
	case rel := <-hWaitAcquired:
		rel()
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected waiting human wakeup to acquire freed slot ahead of background waiter")
	}
	select {
	case <-bgWaitAcquired:
		t.Fatal("background waiter must stay blocked while inUse == maxWorkers (2)")
	case <-time.After(35 * time.Millisecond):
	}

	h1Rel()
	select {
	case rel := <-bgWaitAcquired:
		rel()
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected waiting background caller to wake after human express slot released")
	}
	bg2()

	// Opt-out agent ("batch") must block human-priority at regular cap 2.
	b1, err := lim.Acquire(ctx, "batch")
	if err != nil {
		t.Fatal(err)
	}
	b2, err := lim.Acquire(ctx, "batch")
	if err != nil {
		t.Fatal(err)
	}
	defer b1()
	defer b2()
	bShort, bCancel := context.WithTimeout(humanCtx, 30*time.Millisecond)
	defer bCancel()
	if _, err := lim.Acquire(bShort, "batch"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected opt-out agent to block at cap 2, got %v", err)
	}

	// Concurrent -race stress proving strict maxWorkers+1 bound.
	var (
		wg          sync.WaitGroup
		activeTotal atomic.Int32
		violated    atomic.Bool
	)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		isHuman := i%4 == 0
		go func(hp bool) {
			defer wg.Done()
			c := ctx
			if hp {
				c = humanCtx
			}
			rel, acqErr := lim.Acquire(c, "coder")
			if acqErr != nil {
				t.Errorf("concurrent Acquire failed: %v", acqErr)
				return
			}
			if cur := activeTotal.Add(1); cur > 3 {
				violated.Store(true)
			}
			time.Sleep(2 * time.Millisecond)
			activeTotal.Add(-1)
			rel()
		}(isHuman)
	}
	wg.Wait()
	if violated.Load() {
		t.Fatal("AgentConcurrencyLimiter exceeded strict maxWorkers+1 bound")
	}
	if curUse, _, _, _ := lim.ExpressStats("coder"); curUse != 0 {
		t.Fatalf("expected zero in-use slots after stress, got %d", curUse)
	}
}

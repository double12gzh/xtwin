package execrt

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSubprocessBudgetBackgroundPollCapAndCrossProcessFlock(t *testing.T) {
	// Total=6, ReservedInteractive=2 => maxBackground=4 => BackgroundPollLimit = max(1, 4-1) = 3.
	b := NewSubprocessBudget(6, 2)
	if got := b.BackgroundPollLimit(); got != 3 {
		t.Fatalf("expected BackgroundPollLimit=3, got %d", got)
	}
	// Total=2, ReservedInteractive=1 => maxBackground=1 => BackgroundPollLimit = max(1, 1-1) = 1.
	bMin := NewSubprocessBudget(2, 1)
	if got := bMin.BackgroundPollLimit(); got != 1 {
		t.Fatalf("expected BackgroundPollLimit=1 when maxBackground=1, got %d", got)
	}

	ctx := context.Background()
	var pollReleases []func()
	for i := 0; i < 3; i++ {
		rel, err := b.AcquireBackgroundPoll(ctx)
		if err != nil {
			t.Fatalf("AcquireBackgroundPoll %d failed: %v", i, err)
		}
		pollReleases = append(pollReleases, rel)
	}

	// 4th background poller must block even though 1 general background slot + 2 interactive slots remain free!
	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := b.AcquireBackgroundPoll(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 4th background poll to block at cap 3, got %v", err)
	}

	// General background caller (e.g. priority background poll-owner-dm) and interactive callers still get slots!
	availCtx, availCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer availCancel()
	relBg, err := b.Acquire(availCtx, false)
	if err != nil {
		t.Fatalf("expected 1 reserved shared background slot for non-polling caller, got %v", err)
	}
	relInt, err := b.Acquire(availCtx, true)
	if err != nil {
		t.Fatalf("expected interactive slot while background polling saturated, got %v", err)
	}
	relInt()
	relBg()
	for _, r := range pollReleases {
		r()
	}

	// Cross-process flock helper test using a real child process!
	lockPath := filepath.Join(t.TempDir(), "xtwin-budget.lock")
	relLock, err := AcquireCrossProcessLock(ctx, lockPath)
	if err != nil {
		t.Fatalf("AcquireCrossProcessLock: %v", err)
	}

	// Child process must fail to acquire within short timeout while parent holds flock.
	childCmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessLockHelperProcess$")
	childCmd.Env = append(os.Environ(),
		"GO_WANT_XTWIN_LOCK_HELPER=1",
		"XTWIN_TEST_LOCK_PATH="+lockPath,
	)
	if childErr := childCmd.Run(); childErr == nil {
		relLock()
		t.Fatal("expected child process to fail acquiring cross-process lock while parent holds it")
	}

	// Release parent lock; now child process acquires it cleanly!
	relLock()
	childCmd2 := exec.Command(os.Args[0], "-test.run=^TestCrossProcessLockHelperProcess$")
	childCmd2.Env = append(os.Environ(),
		"GO_WANT_XTWIN_LOCK_HELPER=1",
		"XTWIN_TEST_LOCK_PATH="+lockPath,
	)
	if childErr := childCmd2.Run(); childErr != nil {
		t.Fatalf("expected child process to acquire lock after parent release, got %v", childErr)
	}

	// Also verify CrossProcessSlot pool under concurrency.
	slotDir := filepath.Join(t.TempDir(), "slots")
	var (
		wg      sync.WaitGroup
		inSlots atomic.Int32
		maxSeen atomic.Int32
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, slotErr := AcquireCrossProcessSlot(ctx, slotDir, "cli", 2)
			if slotErr != nil {
				t.Errorf("AcquireCrossProcessSlot: %v", slotErr)
				return
			}
			cur := inSlots.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inSlots.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if maxSeen.Load() > 2 {
		t.Fatalf("expected at most 2 concurrent cross-process slots, saw %d", maxSeen.Load())
	}
}

func TestCrossProcessLockHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_XTWIN_LOCK_HELPER") != "1" {
		return
	}
	lockPath := os.Getenv("XTWIN_TEST_LOCK_PATH")
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	rel, err := AcquireCrossProcessLock(ctx, lockPath)
	if err != nil {
		os.Exit(2)
	}
	rel()
	os.Exit(0)
}

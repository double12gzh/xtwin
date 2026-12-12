package sdk

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestSubprocessContextAndAcquire(t *testing.T) {
	// 1. Nil and unmarked context defaults.
	var nilCtx context.Context
	if IsInteractiveExecution(nilCtx) {
		t.Fatal("expected IsInteractiveExecution(nil) == false")
	}
	if HasInteractiveExecution(nilCtx) {
		t.Fatal("expected HasInteractiveExecution(nil) == false")
	}
	rel, err := AcquireSubprocess(nilCtx)
	if err != nil || rel == nil {
		t.Fatalf("expected noop release on nil ctx, got nil=%v err=%v", rel == nil, err)
	}
	rel()

	base := context.Background()
	if HasInteractiveExecution(base) || IsInteractiveExecution(base) {
		t.Fatal("expected unmarked background context to report false")
	}
	relBase, err := AcquireSubprocess(base)
	if err != nil || relBase == nil {
		t.Fatalf("expected noop release when no limiter attached, got nil=%v err=%v", relBase == nil, err)
	}
	relBase()

	// 2. Explicit interactive flag (both true and false are distinguishable via HasInteractiveExecution).
	bgCtx := WithInteractiveExecution(base, false)
	if !HasInteractiveExecution(bgCtx) || IsInteractiveExecution(bgCtx) {
		t.Fatal("expected HasInteractiveExecution=true and IsInteractiveExecution=false")
	}
	intCtx := WithInteractiveExecution(base, true)
	if !HasInteractiveExecution(intCtx) || !IsInteractiveExecution(intCtx) {
		t.Fatal("expected HasInteractiveExecution=true and IsInteractiveExecution=true")
	}

	// 3. Limiter receives IsInteractiveExecution(ctx) and release is idempotent.
	var (
		acquiredInteractive atomic.Bool
		acquireCount        atomic.Int32
		releaseCount        atomic.Int32
	)
	limCtx := WithSubprocessLimiter(intCtx, func(_ context.Context, interactive bool) (func(), error) {
		acquireCount.Add(1)
		acquiredInteractive.Store(interactive)
		return func() {
			releaseCount.Add(1)
		}, nil
	})
	gotRel, err := AcquireSubprocess(limCtx)
	if err != nil || gotRel == nil {
		t.Fatalf("AcquireSubprocess failed: %v", err)
	}
	if acquireCount.Load() != 1 || !acquiredInteractive.Load() {
		t.Fatalf("expected 1 interactive acquire, got count=%d interactive=%v", acquireCount.Load(), acquiredInteractive.Load())
	}
	gotRel()
	gotRel()
	if releaseCount.Load() != 1 {
		t.Fatalf("expected release function to be idempotent (1 call), got %d", releaseCount.Load())
	}

	// 4. Error propagation from limiter.
	wantErr := errors.New("budget exhausted")
	errCtx := WithSubprocessLimiter(bgCtx, func(_ context.Context, interactive bool) (func(), error) {
		if interactive {
			t.Error("expected interactive=false on bgCtx")
		}
		return nil, wantErr
	})
	if _, err := AcquireSubprocess(errCtx); !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}
}

func TestInstructionsHashNormalizationAndContext(t *testing.T) {
	var nilCtx context.Context
	if got := InstructionsHashFromContext(nilCtx); got != "" {
		t.Fatalf("expected empty hash from nil ctx, got %q", got)
	}
	h1 := ComputeInstructionsHash("You are agent X.\r\nBe concise.\n")
	h2 := ComputeInstructionsHash("  You are agent X.\nBe concise.  \n")
	if h1 == "" || len(h1) != 64 {
		t.Fatalf("expected 64-char sha256 hex digest, got %q", h1)
	}
	if h1 != h2 {
		t.Fatalf("expected normalized instructions to yield identical hashes: %q != %q", h1, h2)
	}
	h3 := ComputeInstructionsHash("You are agent Y.\nBe concise.")
	if h3 == h1 {
		t.Fatalf("expected distinct instructions to yield distinct hashes")
	}

	ctx := WithInstructionsHash(context.Background(), " "+h1+" ")
	if got := InstructionsHashFromContext(ctx); got != h1 {
		t.Fatalf("expected %q from context, got %q", h1, got)
	}
}

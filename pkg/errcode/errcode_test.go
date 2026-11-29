package errcode

import (
	"errors"
	"testing"
)

func TestErrCodeMatchingAndWrapping(t *testing.T) {
	base := errors.New("connection refused")
	wrapped := ErrExecutorFailed.WithMsg("upstream timeout").WithHint("check base_url").Wrap(base)

	if !errors.Is(wrapped, ErrExecutorFailed) {
		t.Fatal("expected wrapped ErrCode to match sentinel ErrExecutorFailed")
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("expected wrapped ErrCode to unwrap underlying cause")
	}
	if wrapped.EffectiveExitCode() != 1 {
		t.Fatalf("expected exit code 1, got %d", wrapped.EffectiveExitCode())
	}
	if wrapped.ActionHint != "check base_url" {
		t.Fatalf("unexpected hint: %q", wrapped.ActionHint)
	}
	if OK.EffectiveExitCode() != 0 {
		t.Fatalf("expected OK exit code 0, got %d", OK.EffectiveExitCode())
	}
	if ErrSlotLocked.EffectiveExitCode() != 2 {
		t.Fatalf("expected slot locked exit code 2, got %d", ErrSlotLocked.EffectiveExitCode())
	}
}

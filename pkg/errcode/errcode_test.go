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

func TestRFC004ErrorCodes(t *testing.T) {
	cases := []struct {
		name     string
		sentinel *ErrCode
		wantCode int
		wantCat  string
		wantExit int
	}{
		{
			name:     "effect_rejected",
			sentinel: ErrEffectRejected,
			wantCode: 4004,
			wantCat:  "effect_rejected",
			wantExit: 1,
		},
		{
			name:     "effect_uncertain",
			sentinel: ErrEffectUncertain,
			wantCode: 4005,
			wantCat:  "effect_uncertain",
			wantExit: 2,
		},
		{
			name:     "fingerprint_mismatch",
			sentinel: ErrFingerprintMismatch,
			wantCode: 4006,
			wantCat:  "fingerprint_mismatch",
			wantExit: 2,
		},
	}

	cause := errors.New("http 422 unprocessable")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sentinel.Code != tc.wantCode {
				t.Fatalf("expected code %d, got %d", tc.wantCode, tc.sentinel.Code)
			}
			if tc.sentinel.Category != tc.wantCat {
				t.Fatalf("expected category %q, got %q", tc.wantCat, tc.sentinel.Category)
			}
			if tc.sentinel.EffectiveExitCode() != tc.wantExit {
				t.Fatalf("expected exit code %d, got %d", tc.wantExit, tc.sentinel.EffectiveExitCode())
			}

			wrapped := tc.sentinel.WithMsg("custom detail").Wrap(cause)
			if !errors.Is(wrapped, tc.sentinel) {
				t.Fatalf("expected errors.Is(wrapped, %s) to be true", tc.name)
			}
			if !errors.Is(wrapped, cause) {
				t.Fatalf("expected errors.Is(wrapped, cause) to be true")
			}
		})
	}
}

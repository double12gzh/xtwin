package logfilter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIsNonErrorLevelAndFilterEntries(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		nonError bool
	}{
		{"json_info", `2026-12-01 10:00:00 {"level":"info","msg":"ERROR keyword inside info log"}`, true},
		{"json_debug_double_ts", `2026-12-01 10:00:00 2026-12-01T10:00:00Z {"severity":"DEBUG","msg":"ok"}`, true},
		{"json_truncated_info", `{"level":"trace","msg":"unterminated`, true},
		{"json_error", `{"level":"error","msg":"db timeout"}`, false},
		{"plain_bracket_info", `[INFO] handled request with ERROR_CODE=0`, true},
		{"plain_kv_debug", `2026-12-01 10:00:00 level=debug something`, true},
		{"plain_segmented_info", `2026-12-01 10:00:00 worker.py - req_id=123 - INFO - completed`, true},
		{"plain_segmented_error_word_in_header", `error_handler - INFO - actual error`, false},
		{"plain_panic", `panic: runtime error: nil pointer dereference`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNonErrorLevel(tc.line); got != tc.nonError {
				t.Fatalf("IsNonErrorLevel(%q) = %v, want %v", tc.line, got, tc.nonError)
			}
		})
	}

	wlPath := filepath.Join(t.TempDir(), "whitelist.yaml")
	wlYAML := `log_noise_patterns:
  - "websocket: close 1006"
  - "context canceled"
log_noise_regexes:
  - "transient_retry_\\d+"
waiting_fatal_reasons:
  - "CrashLoopBackOff"
`
	if err := os.WriteFile(wlPath, []byte(wlYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	pol, err := LoadPolicy(wlPath)
	if err != nil {
		t.Fatalf("LoadPolicy failed: %v", err)
	}
	f, err := New(pol)
	if err != nil {
		t.Fatalf("New filter failed: %v", err)
	}
	if f.PatternCount() != 3 {
		t.Fatalf("expected 3 patterns, got %d", f.PatternCount())
	}
	if !f.IsFatalWaitingReason("CrashLoopBackOff") || f.IsFatalWaitingReason("ContainerCreating") {
		t.Fatalf("unexpected fatal waiting reason matching")
	}

	entries := []Entry{
		{Message: "2026-12-01 10:00:00 websocket: close 1006"},
		{Message: "2026-12-01 10:00:01 [INFO] ignored info line"},
		{Message: "2026-12-01 10:00:02 transient_retry_42 recovered"},
		{Pod: "api-1", Message: "2026-12-01 10:00:03 panic: nil deref at req 1001"},
		{Pod: "api-2", Message: "2026-12-01 10:00:04 panic: nil deref at req 999999"},
		{Pod: "api-3", Message: "2026-12-01 10:00:05 ERROR: failed connecting to postgres"},
	}
	filtered := f.FilterEntries(entries, 5)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 deduplicated non-noise entries, got %+v", filtered)
	}
	if filtered[0].Time != "2026-12-01 10:00:03" || filtered[0].Pod != "api-1" {
		t.Fatalf("unexpected first filtered entry: %+v", filtered[0])
	}
}

func TestRunPostCheckTransientNotReadyPolling(t *testing.T) {
	f, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}

	attempt := 0
	var sleeps []time.Duration
	rep, err := RunPostCheck(context.Background(), PostCheckSpec{
		Service:          "sample-service",
		Env:              "test",
		WindowMinutes:    10,
		RestartThreshold: 1,
		ErrorThreshold:   1,
		WaitReady:        30 * time.Second,
		PollInterval:     10 * time.Second,
		Filter:           f,
		ProbeFunc: func(_ context.Context) (ProbeObservation, error) {
			attempt++
			if attempt < 3 {
				return ProbeObservation{
					DeployedVersions: map[string][]string{"sample-service": {"v1.2.3"}},
					ExpectedTargets:  []string{"sample-service"},
					NotReadyPods:     []PodStatus{{Pod: "sample-service-abc", Namespace: "sample-test"}},
					RawLogs:          []Entry{{Message: "context canceled"}},
				}, nil
			}
			return ProbeObservation{
				DeployedVersions: map[string][]string{"sample-service": {"v1.2.3"}},
				ExpectedTargets:  []string{"sample-service"},
				RawLogs:          []Entry{{Message: "[INFO] ready"}},
			}, nil
		},
		SleepFunc: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunPostCheck failed: %v", err)
	}
	if !rep.Healthy || rep.Status != PostCheckStatusHealthy {
		t.Fatalf("expected healthy report after transient poll, got %+v", rep)
	}
	if rep.ReadinessPolls != 3 || rep.WaitedReadySeconds != 20 || len(sleeps) != 2 {
		t.Fatalf("unexpected poll stats: polls=%d waited=%d sleeps=%v", rep.ReadinessPolls, rep.WaitedReadySeconds, sleeps)
	}
}

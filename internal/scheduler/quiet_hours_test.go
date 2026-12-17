package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func boolPtrTest(v bool) *bool { return &v }

func TestQuietHoursEvaluatorSameDayWindow(t *testing.T) {
	eval, err := NewQuietHoursEvaluator(config.QuietHoursConfig{
		Enabled:  true,
		Start:    "13:00",
		End:      "14:00",
		Timezone: "UTC",
	})
	if err != nil {
		t.Fatalf("NewQuietHoursEvaluator failed: %v", err)
	}

	wantRelease := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		now         time.Time
		risk        string
		wantDefer   bool
		wantRelease time.Time
	}{
		{
			name:      "before start",
			now:       time.Date(2026, 12, 17, 12, 59, 59, 0, time.UTC),
			risk:      "normal",
			wantDefer: false,
		},
		{
			name:        "at exact start",
			now:         time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC),
			risk:        "low",
			wantDefer:   true,
			wantRelease: wantRelease,
		},
		{
			name:        "mid window warning",
			now:         time.Date(2026, 12, 17, 13, 45, 30, 0, time.UTC),
			risk:        "warning",
			wantDefer:   true,
			wantRelease: wantRelease,
		},
		{
			name:      "at exact end exclusive",
			now:       time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC),
			risk:      "low",
			wantDefer: false,
		},
		{
			name:      "high risk bypasses by default",
			now:       time.Date(2026, 12, 17, 13, 15, 0, 0, time.UTC),
			risk:      "high",
			wantDefer: false,
		},
		{
			name:      "critical risk bypasses by default",
			now:       time.Date(2026, 12, 17, 13, 15, 0, 0, time.UTC),
			risk:      "critical",
			wantDefer: false,
		},
		{
			name:      "danger health state bypasses by default",
			now:       time.Date(2026, 12, 17, 13, 15, 0, 0, time.UTC),
			risk:      string(sdk.HealthDanger),
			wantDefer: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDefer, gotRelease := eval.ShouldDefer(tc.now, tc.risk)
			if gotDefer != tc.wantDefer {
				t.Fatalf("ShouldDefer(%v, %q) defer=%v, want %v", tc.now, tc.risk, gotDefer, tc.wantDefer)
			}
			if tc.wantDefer && !gotRelease.Equal(tc.wantRelease) {
				t.Fatalf("ShouldDefer(%v, %q) release=%v, want %v", tc.now, tc.risk, gotRelease, tc.wantRelease)
			}
			if !tc.wantDefer && !gotRelease.IsZero() {
				t.Fatalf("expected zero release time when not deferred, got %v", gotRelease)
			}
		})
	}
}

func TestQuietHoursEvaluatorCrossMidnightAndIANA(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation failed: %v", err)
	}
	eval, err := NewQuietHoursEvaluator(config.QuietHoursConfig{
		Enabled:        true,
		Start:          "23:00",
		End:            "08:00",
		Timezone:       "Asia/Shanghai",
		BypassHighRisk: boolPtrTest(false),
	})
	if err != nil {
		t.Fatalf("NewQuietHoursEvaluator failed: %v", err)
	}

	// 15:30 UTC == 23:30 Asia/Shanghai -> inside quiet hours, releases next day 08:00 CST.
	lateUTC := time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC)
	gotDefer, gotRelease := eval.ShouldDefer(lateUTC, "critical")
	if !gotDefer {
		t.Fatal("expected critical alert to be deferred when BypassHighRisk is false")
	}
	wantNextMorning := time.Date(2026, 12, 18, 8, 0, 0, 0, shanghai)
	if !gotRelease.Equal(wantNextMorning) {
		t.Fatalf("expected release %v, got %v", wantNextMorning, gotRelease)
	}

	// 16:05 UTC == 00:05 next day Asia/Shanghai -> still inside quiet hours, releases same day 08:00 CST.
	afterMidnightUTC := time.Date(2026, 12, 17, 16, 5, 0, 0, time.UTC)
	gotDefer, gotRelease = eval.ShouldDefer(afterMidnightUTC, "normal")
	if !gotDefer {
		t.Fatal("expected 00:05 local time to be deferred")
	}
	if !gotRelease.Equal(wantNextMorning) {
		t.Fatalf("expected release %v, got %v", wantNextMorning, gotRelease)
	}

	// 00:00 UTC == 08:00 Asia/Shanghai -> exact end, no longer quiet.
	atEndUTC := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	gotDefer, _ = eval.ShouldDefer(atEndUTC, "normal")
	if gotDefer {
		t.Fatal("expected 08:00 local time to exit quiet window")
	}

	// 14:59 UTC == 22:59 Asia/Shanghai -> before quiet window.
	beforeStartUTC := time.Date(2026, 12, 17, 14, 59, 0, 0, time.UTC)
	if eval.IsQuiet(beforeStartUTC) {
		t.Fatal("expected 22:59 local time not to be quiet")
	}
}

func TestQuietHoursEvaluatorDisabledAndErrors(t *testing.T) {
	disabled, err := NewQuietHoursEvaluator(config.QuietHoursConfig{Enabled: false})
	if err != nil {
		t.Fatalf("unexpected error for disabled config: %v", err)
	}
	if disabled.Enabled() {
		t.Fatal("expected Enabled()=false")
	}
	if d, _ := disabled.ShouldDefer(time.Now(), "low"); d {
		t.Fatal("disabled evaluator must never defer")
	}

	if _, err := NewQuietHoursEvaluator(config.QuietHoursConfig{Enabled: true, Start: "bad", End: "08:00"}); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for bad start, got %v", err)
	}
	if _, err := NewQuietHoursEvaluator(config.QuietHoursConfig{Enabled: true, Start: "23:00", End: "23:00"}); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for equal start/end, got %v", err)
	}
	if _, err := NewQuietHoursEvaluator(config.QuietHoursConfig{Enabled: true, Start: "23:00", End: "08:00", Timezone: "Nowhere/Zone"}); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for bad timezone, got %v", err)
	}
}

func TestQuietBatchQueueDedupFlushRetryAndConcurrency(t *testing.T) {
	q := NewQuietBatchQueue(3)
	t0 := time.Date(2026, 12, 17, 23, 10, 0, 0, time.UTC)
	releaseEarly := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	releaseLate := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	q.Enqueue(DeferredNotification{
		Key:       "k1",
		Channel:   "telegram",
		Target:    "chat-1",
		Title:     "Build warning",
		Body:      "token sk-1234567890abcdef1234567890 failed health check",
		QueuedAt:  t0,
		ReleaseAt: releaseEarly,
	})
	// Duplicate key merges and increments Occurrences.
	q.Enqueue(DeferredNotification{
		Key:       "k1",
		Channel:   "telegram",
		Target:    "chat-1",
		Title:     "Build warning",
		Body:      "retry check still warning",
		QueuedAt:  t0.Add(5 * time.Minute),
		ReleaseAt: releaseEarly,
	})
	q.Enqueue(DeferredNotification{
		Key:       "k2",
		Channel:   "telegram",
		Target:    "chat-1",
		Title:     "Sync lag",
		Body:      "cursor behind by 5m",
		QueuedAt:  t0.Add(10 * time.Minute),
		ReleaseAt: releaseEarly,
	})
	q.Enqueue(DeferredNotification{
		Key:       "k3",
		Channel:   "feishu",
		Target:    "oc_2",
		Title:     "Later item",
		Body:      "scheduled for 09:00",
		QueuedAt:  t0.Add(15 * time.Minute),
		ReleaseAt: releaseLate,
	})
	if q.Len() != 3 {
		t.Fatalf("expected 3 items in queue, got %d", q.Len())
	}

	// Flushing before releaseEarly drains nothing.
	flushed, err := q.FlushDue(context.Background(), releaseEarly.Add(-time.Minute), func(context.Context, string, string, string, []DeferredNotification) error {
		t.Fatal("should not send before release time")
		return nil
	})
	if err != nil || flushed != 0 || q.Len() != 3 {
		t.Fatalf("unexpected pre-release flush: flushed=%d len=%d err=%v", flushed, q.Len(), err)
	}

	// Simulated delivery failure re-enqueues due items so nothing is lost.
	flushed, err = q.FlushDue(context.Background(), releaseEarly, func(context.Context, string, string, string, []DeferredNotification) error {
		return errors.New("temporary outage")
	})
	if err == nil || flushed != 0 || q.Len() != 3 {
		t.Fatalf("expected re-enqueue on failure, got flushed=%d len=%d err=%v", flushed, q.Len(), err)
	}

	// Successful flush at releaseEarly delivers only the 2 due telegram items, keeping k3 for releaseLate.
	var delivered []string
	flushed, err = q.FlushDue(context.Background(), releaseEarly, func(_ context.Context, ch, target, digest string, items []DeferredNotification) error {
		if ch != "telegram" || target != "chat-1" || len(items) != 2 {
			t.Fatalf("unexpected batch payload: ch=%q target=%q items=%d", ch, target, len(items))
		}
		delivered = append(delivered, digest)
		return nil
	})
	if err != nil || flushed != 2 || q.Len() != 1 {
		t.Fatalf("unexpected flush result: flushed=%d len=%d err=%v", flushed, q.Len(), err)
	}
	if len(delivered) != 1 || !strings.Contains(delivered[0], "2 deferred notifications") || !strings.Contains(delivered[0], "(x2)") {
		t.Fatalf("unexpected digest text: %q", delivered)
	}

	// Secret redaction check.
	redactedDigest := FormatBatchDigest([]DeferredNotification{{
		Title:    "Alert",
		Body:     "leaked bearer ghp_1234567890abcdefghijklmnopqrstuvwxyz",
		QueuedAt: t0,
	}})
	if strings.Contains(redactedDigest, "ghp_1234567890") {
		t.Fatalf("expected secret to be redacted from digest, got %q", redactedDigest)
	}

	// Capacity bound check.
	bounded := NewQuietBatchQueue(2)
	bounded.Enqueue(DeferredNotification{Key: "a", Body: "1", ReleaseAt: releaseEarly})
	bounded.Enqueue(DeferredNotification{Key: "b", Body: "2", ReleaseAt: releaseEarly})
	bounded.Enqueue(DeferredNotification{Key: "c", Body: "3", ReleaseAt: releaseEarly})
	if bounded.Len() != 2 || bounded.Dropped() != 1 {
		t.Fatalf("expected len=2 dropped=1, got len=%d dropped=%d", bounded.Len(), bounded.Dropped())
	}

	// Concurrent race safety check.
	raceQ := NewQuietBatchQueue(64)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				raceQ.Enqueue(DeferredNotification{
					Key:       "worker",
					Channel:   "cli",
					Target:    "owner",
					Body:      "msg",
					QueuedAt:  t0,
					ReleaseAt: releaseEarly,
				})
				_ = raceQ.Len()
				_ = raceQ.Pending()
			}
		}(i)
	}
	wg.Wait()
	_, _ = raceQ.FlushDue(context.Background(), releaseEarly, func(context.Context, string, string, string, []DeferredNotification) error {
		return nil
	})
}

type quietTestChannel struct {
	mu   sync.Mutex
	sent []string
}

func (c *quietTestChannel) Name() string { return "test-ch" }
func (c *quietTestChannel) Send(_ context.Context, _ string, text string, _ map[string]string) error {
	c.mu.Lock()
	c.sent = append(c.sent, text)
	c.mu.Unlock()
	return nil
}
func (c *quietTestChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "test-ch", State: sdk.HealthHealthy}
}
func (c *quietTestChannel) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.sent))
	copy(out, c.sent)
	return out
}

type staticAlertJob struct {
	name   string
	alerts []sdk.AlertNotice
}

func (j *staticAlertJob) Name() string            { return j.name }
func (j *staticAlertJob) Interval() time.Duration { return time.Minute }
func (j *staticAlertJob) Run(_ context.Context, _ bool) (sdk.JobResult, error) {
	return sdk.JobResult{Checked: 1, Changed: len(j.alerts), Alerts: j.alerts, Summary: "emitted alerts"}, nil
}

func TestRunnerQuietHoursIntegration(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer st.Close()

	ch := &quietTestChannel{}
	runner := NewRunner(st, []sdk.Channel{ch}, []string{"owner-1"}, time.Hour)

	eval, err := NewQuietHoursEvaluator(config.QuietHoursConfig{
		Enabled:  true,
		Start:    "23:00",
		End:      "08:00",
		Timezone: "UTC",
	})
	if err != nil {
		t.Fatalf("NewQuietHoursEvaluator failed: %v", err)
	}
	queue := NewQuietBatchQueue(50)
	runner.SetQuietHours(eval, queue)

	currentNow := time.Date(2026, 12, 17, 23, 30, 0, 0, time.UTC)
	runner.nowFunc = func() time.Time { return currentNow }

	runner.Register(&staticAlertJob{
		name: "alert_emitter",
		alerts: []sdk.AlertNotice{
			{Key: "low-alert", Severity: sdk.HealthWarning, Title: "Disk 82%", Body: "Slow growth"},
			{Key: "crit-alert", Severity: sdk.HealthDanger, Title: "Outage", Body: "Primary down"},
		},
	})

	if _, err := runner.RunOnce(ctx, "alert_emitter", false); err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}

	// Only danger alert should have bypassed quiet hours; warning alert is queued.
	msgs := ch.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "Outage") {
		t.Fatalf("expected only critical alert immediately, got %#v", msgs)
	}
	if queue.Len() != 1 {
		t.Fatalf("expected 1 deferred warning alert in queue, got %d", queue.Len())
	}

	// Advance clock to 08:00 UTC when quiet hours end and flush.
	currentNow = time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	flushed, err := runner.FlushQuietAlerts(ctx)
	if err != nil || flushed != 1 {
		t.Fatalf("FlushQuietAlerts failed: flushed=%d err=%v", flushed, err)
	}
	msgs = ch.messages()
	if len(msgs) != 2 || !strings.Contains(msgs[1], "Quiet Hours Digest") || !strings.Contains(msgs[1], "Disk 82%") {
		t.Fatalf("expected flushed quiet digest containing Disk 82%%, got %#v", msgs)
	}
}

package scheduler

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func intPtrTest(v int) *int { return &v }

func TestFormatValueDigestOneParagraph(t *testing.T) {
	got := FormatValueDigest("XTwin", ValueDigestMetrics{
		PeriodLabel:      "Weekly",
		TasksTotal:       42,
		TasksCompleted:   42,
		ApprovalsDecided: 1,
		ApprovalsBlocked: 1,
		TotalCostUSD:     1.24,
		CacheSavingsUSD:  0.41,
	})
	want := "XTwin Weekly Digest: handled 42 tasks, blocked 1 high-risk action, spent $1.24 (cache saved $0.41)."
	if got != want {
		t.Fatalf("FormatValueDigest mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	gotMixed := FormatValueDigest("AcmeTwin", ValueDigestMetrics{
		PeriodLabel:      "Daily",
		TasksTotal:       10,
		TasksCompleted:   7,
		ApprovalsDecided: 4,
		ApprovalsBlocked: 2,
		TotalCostUSD:     0.50,
		CacheSavingsUSD:  0,
	})
	wantMixed := "AcmeTwin Daily Digest: handled 10 tasks (7 completed), decided 4 approvals (blocked 2 high-risk actions), spent $0.50."
	if gotMixed != wantMixed {
		t.Fatalf("FormatValueDigest mixed mismatch:\ngot:  %q\nwant: %q", gotMixed, wantMixed)
	}
}

func TestValueDigestJobWeeklyAggregationAndAntiDoubleFire(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin"},
		Budget: config.BudgetConfig{
			Pricing: map[string]config.ModelPricing{
				"model-fast": {
					InputPer1M:     2.0,
					OutputPer1M:    8.0,
					CacheReadPer1M: 0.2,
				},
			},
		},
		Notifications: config.NotificationsConfig{
			ValueDigest: config.ValueDigestConfig{
				Enabled:  true,
				Schedule: config.ValueDigestScheduleWeekly,
				Hour:     intPtrTest(9),
				Weekday:  "monday",
				Timezone: "UTC",
				Channel:  "telegram",
				Target:   "owner-chat",
			},
		},
	}

	// Seed 2 tasks: 1 completed, 1 still open.
	t1, err := st.CreateTask(ctx, "Fix billing retry", "dev", store.TaskStatusOpen, "telegram", "", "req-1")
	if err != nil {
		t.Fatalf("CreateTask t1 failed: %v", err)
	}
	if err := st.UpdateTaskStatus(ctx, t1.ID, store.TaskStatusClosed, "sample-repo", 0, "", ""); err != nil {
		t.Fatalf("UpdateTaskStatus failed: %v", err)
	}
	if _, err := st.CreateTask(ctx, "Investigate cache spike", "ops", store.TaskStatusInProgress, "telegram", "", "req-2"); err != nil {
		t.Fatalf("CreateTask t2 failed: %v", err)
	}

	// Seed approvals: 1 high-risk tool_approval rejected, 1 draft_reply rejected (low-risk), 1 task_dispatch approved.
	aprHigh, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindToolApproval,
		TargetAgent: "ops",
		Subject:     "Run destructive migration",
		PayloadJSON: `{"metadata":{"risk_level":"high"}}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval aprHigh failed: %v", err)
	}
	if _, _, err := st.TransitionApproval(ctx, aprHigh.ID, store.ApprovalRejected, "owner-1"); err != nil {
		t.Fatalf("TransitionApproval aprHigh failed: %v", err)
	}

	aprLowPayload, _ := json.Marshal(store.ApprovalPayload{
		Metadata: map[string]string{"risk_level": "low"},
	})
	aprLow, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindDraftReply,
		TargetAgent: "assistant",
		Subject:     "Draft reply",
		PayloadJSON: string(aprLowPayload),
	})
	if err != nil {
		t.Fatalf("CreateApproval aprLow failed: %v", err)
	}
	if _, _, err := st.TransitionApproval(ctx, aprLow.ID, store.ApprovalRejected, "owner-1"); err != nil {
		t.Fatalf("TransitionApproval aprLow failed: %v", err)
	}

	aprApproved, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "dev",
		Subject:     "Deploy staging",
		PayloadJSON: `{}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval aprApproved failed: %v", err)
	}
	if _, _, err := st.TransitionApproval(ctx, aprApproved.ID, store.ApprovalApproved, "owner-1"); err != nil {
		t.Fatalf("TransitionApproval aprApproved failed: %v", err)
	}

	// Because CreateTask/TransitionApproval stamp CreatedAt/DecidedAt with wall-clock time.Now().UTC(),
	// align our test clock to the upcoming Monday >= 10:00 UTC so seeded records fall inside [testMonday-7d, testMonday].
	nowUTC := time.Now().UTC()
	daysUntilMonday := (int(time.Monday) - int(nowUTC.Weekday()) + 7) % 7
	testMonday := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day()+daysUntilMonday, 10, 0, 0, 0, time.UTC)
	if testMonday.Before(nowUTC) {
		testMonday = testMonday.AddDate(0, 0, 7)
	}

	// Seed usage_logs: one inside the 7d window (200k cache read tokens -> saves 0.2 * (2.0-0.2) = $0.36),
	// and one outside the 7d window (10 days prior) which must be excluded.
	if err := st.RecordUsage(ctx, store.UsageEntry{
		RequestID:        "req-u1",
		Actor:            "owner-1",
		AgentName:        "dev",
		Executor:         "openai",
		Model:            "model-fast",
		PromptTokens:     300_000,
		CompletionTokens: 50_000,
		CacheReadTokens:  200_000,
		TotalTokens:      350_000,
		CostUSD:          1.24,
		CreatedAt:        testMonday.Add(-1 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("RecordUsage inside window failed: %v", err)
	}
	if err := st.RecordUsage(ctx, store.UsageEntry{
		RequestID:        "req-u-old",
		Actor:            "owner-1",
		AgentName:        "dev",
		Executor:         "openai",
		Model:            "model-fast",
		PromptTokens:     500_000,
		CompletionTokens: 100_000,
		CacheReadTokens:  400_000,
		TotalTokens:      600_000,
		CostUSD:          9.99,
		CreatedAt:        testMonday.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("RecordUsage outside window failed: %v", err)
	}

	var (
		mu       sync.Mutex
		sentBody []string
		sentCh   string
		sentTgt  string
	)
	sender := func(_ context.Context, ch, target, body string) error {
		mu.Lock()
		sentCh = ch
		sentTgt = target
		sentBody = append(sentBody, body)
		mu.Unlock()
		return nil
	}

	job := NewValueDigestJob(cfg, st, nil, sender)
	if job.Name() != JobValueDigest {
		t.Fatalf("expected job name %q, got %q", JobValueDigest, job.Name())
	}

	// 1. Before scheduled hour (Monday 08:59 UTC): must NOT fire.
	job.SetNowFunc(func() time.Time { return testMonday.Add(-1*time.Hour - time.Minute) })
	resNotDue, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("Run before due failed: %v", err)
	}
	if resNotDue.Changed != 0 || len(sentBody) != 0 || !strings.Contains(resNotDue.Summary, "not due yet") {
		t.Fatalf("expected not-due skip, got res=%+v sent=%d", resNotDue, len(sentBody))
	}

	// 2. Dry-run at due time: computes exact metrics without sending or advancing cursors.
	job.SetNowFunc(func() time.Time { return testMonday })
	resDry, err := job.Run(ctx, true)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if resDry.Changed != 0 || len(sentBody) != 0 || !strings.HasPrefix(resDry.Summary, "dry-run: XTwin Weekly Digest:") {
		t.Fatalf("unexpected dry-run result: %+v", resDry)
	}

	// Verify metrics directly.
	metrics, err := job.CollectMetrics(ctx, testMonday)
	if err != nil {
		t.Fatalf("CollectMetrics failed: %v", err)
	}
	if metrics.TasksTotal != 2 || metrics.TasksCompleted != 1 {
		t.Fatalf("unexpected task metrics: %+v", metrics)
	}
	if metrics.ApprovalsDecided != 3 || metrics.ApprovalsBlocked != 1 {
		t.Fatalf("unexpected approval metrics: %+v", metrics)
	}
	if math.Abs(metrics.TotalCostUSD-1.24) > 1e-6 || math.Abs(metrics.CacheSavingsUSD-0.36) > 1e-6 {
		t.Fatalf("unexpected usage metrics: cost=%.4f savings=%.4f", metrics.TotalCostUSD, metrics.CacheSavingsUSD)
	}

	// 3. Real run at Monday 10:00 UTC: fires once and sends formatted digest.
	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("Run at due time failed: %v", err)
	}
	if res.Changed != 1 || len(sentBody) != 1 {
		t.Fatalf("expected 1 sent digest, got res=%+v sent=%d", res, len(sentBody))
	}
	if sentCh != "telegram" || sentTgt != "owner-chat" {
		t.Fatalf("unexpected sender target: ch=%q tgt=%q", sentCh, sentTgt)
	}
	wantDigest := "XTwin Weekly Digest: handled 2 tasks (1 completed), decided 3 approvals (blocked 1 high-risk action), spent $1.24 (cache saved $0.36)."
	if sentBody[0] != wantDigest {
		t.Fatalf("digest mismatch:\ngot:  %q\nwant: %q", sentBody[0], wantDigest)
	}

	// 4. Second run in same window (e.g. 15m later) must NOT double-fire.
	job.SetNowFunc(func() time.Time { return testMonday.Add(15 * time.Minute) })
	resDup, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if resDup.Changed != 0 || len(sentBody) != 1 || !strings.Contains(resDup.Summary, "already sent") {
		t.Fatalf("expected double-fire skip, got res=%+v sent=%d", resDup, len(sentBody))
	}

	// 5. Fresh job instance after restart in same window must STILL not double-fire (cursor + cooldown persisted).
	restartedJob := NewValueDigestJob(cfg, st, nil, sender)
	restartedJob.SetNowFunc(func() time.Time { return testMonday.Add(30 * time.Minute) })
	resRestart, err := restartedJob.Run(ctx, false)
	if err != nil {
		t.Fatalf("restarted Run failed: %v", err)
	}
	if resRestart.Changed != 0 || len(sentBody) != 1 {
		t.Fatalf("restarted job must not double-fire: res=%+v sent=%d", resRestart, len(sentBody))
	}

	// 6. Next Monday fires cleanly for the new weekly slot.
	restartedJob.SetNowFunc(func() time.Time { return testMonday.AddDate(0, 0, 7) })
	resNextWeek, err := restartedJob.Run(ctx, false)
	if err != nil {
		t.Fatalf("next week Run failed: %v", err)
	}
	if resNextWeek.Changed != 1 || len(sentBody) != 2 {
		t.Fatalf("expected next week digest to fire, got res=%+v sent=%d", resNextWeek, len(sentBody))
	}
}

type digestOwnerDMChannel struct {
	name   string
	mu     sync.Mutex
	target string
	body   string
}

func (c *digestOwnerDMChannel) Name() string { return c.name }
func (c *digestOwnerDMChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.target = threadID
	c.body = text
	c.mu.Unlock()
	return nil
}
func (c *digestOwnerDMChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, State: sdk.HealthHealthy}
}
func (c *digestOwnerDMChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	return "dm:" + ownerID, true
}
func (c *digestOwnerDMChannel) DefaultThreadID() string { return "default-chat" }

func TestValueDigestJobDailyChannelOwnerDMFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer st.Close()

	ch := &digestOwnerDMChannel{name: "feishu"}
	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin"},
		Gate:     config.GateConfig{OwnerIDs: []string{"owner-42"}},
		Notifications: config.NotificationsConfig{
			ValueDigest: config.ValueDigestConfig{
				Enabled:  true,
				Schedule: config.ValueDigestScheduleDaily,
				Hour:     intPtrTest(8),
				Timezone: "UTC",
			},
		},
	}

	job := NewValueDigestJob(cfg, st, []sdk.Channel{ch}, nil)
	day1 := time.Date(2026, 12, 17, 8, 5, 0, 0, time.UTC)
	job.SetNowFunc(func() time.Time { return day1 })

	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("daily Run failed: %v", err)
	}
	if res.Changed != 1 {
		t.Fatalf("expected Changed=1, got %+v", res)
	}
	if ch.target != "dm:owner-42" {
		t.Fatalf("expected OwnerDMChannel target dm:owner-42, got %q", ch.target)
	}
	if !strings.HasPrefix(ch.body, "XTwin Daily Digest:") {
		t.Fatalf("expected Daily Digest prefix, got %q", ch.body)
	}

	// Next day at 08:05 UTC fires again.
	job.SetNowFunc(func() time.Time { return day1.AddDate(0, 0, 1) })
	res2, err := job.Run(ctx, false)
	if err != nil || res2.Changed != 1 {
		t.Fatalf("expected next day digest to fire, got res=%+v err=%v", res2, err)
	}
}

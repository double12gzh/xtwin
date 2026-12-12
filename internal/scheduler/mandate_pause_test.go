package scheduler

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestSchedulerExemptsExpiryChecksWhilePausedAndShiftsOnResume(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "SE", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Gate:    config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Outbox:  config.OutboxConfig{RetentionDays: 30},
	}

	base := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := base

	// 1. Seed task, approval, and scheduled_action all expiring at T+3m.
	task, err := st.CreateTask(ctx, "Deadline task", "coder", store.TaskStatusInProgress, "feishu", "", "req-se-1")
	if err != nil {
		t.Fatal(err)
	}
	dl := store.FormatTimestampFlexible(base.Add(3 * time.Minute))
	if _, err := st.UpdateTask(ctx, task.ID, store.TaskPatch{DeadlineAt: &dl}); err != nil {
		t.Fatal(err)
	}

	apr, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "coder",
		Subject:     "Pending approval with deadline",
		PayloadJSON: `{"task_id":"` + task.ID + `","prompt":"run"}`,
		ExpiresAt:   dl,
	})
	if err != nil {
		t.Fatal(err)
	}

	sch, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		TargetAgent: "coder",
		Prompt:      "follow up",
		RunAt:       base.Add(2 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   base.Add(3 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}

	var dispatchedCount atomic.Int32
	deadlineJob := NewDeadlineExpiryJob(cfg, st)
	deadlineJob.SetNowFunc(func() time.Time { return now })

	schedJob := NewScheduledActionsJob(cfg, st, nil, func(_ context.Context, _ sdk.Event) error {
		dispatchedCount.Add(1)
		return nil
	})
	schedJob.nowFunc = func() time.Time { return now }

	prunerJob := NewDataRetentionPrunerJob(cfg, st)

	runner := NewRunner(st, nil, cfg.Gate.OwnerIDs, time.Hour)
	runner.Register(deadlineJob)
	runner.Register(schedJob)
	runner.Register(prunerJob)

	// 2. Pause workspace at T+1m.
	if _, err := st.SetPausedAt(ctx, true, "owner-1", base.Add(1*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 3. Advance clock to T+6m (past original T+3m expiry!) while paused -> all expiry jobs must skip!
	now = base.Add(6 * time.Minute)
	for _, jobName := range []string{JobDeadlineExpiry, "scheduled_actions", JobDataRetentionPruner} {
		res, runErr := runner.RunOnce(ctx, jobName, false)
		if runErr != nil {
			t.Fatalf("RunOnce(%s) while paused failed: %v", jobName, runErr)
		}
		if res.Changed != 0 || !strings.Contains(strings.ToLower(res.Summary), "paused") {
			t.Fatalf("expected %s skipped while paused with 0 changes, got %+v", jobName, res)
		}
	}
	// Also test direct job.Run calls bypass Runner safely.
	if directRes, directErr := deadlineJob.Run(ctx, false); directErr != nil || directRes.Changed != 0 {
		t.Fatalf("expected direct deadlineJob.Run skipped while paused, got %+v err=%v", directRes, directErr)
	}
	if directSch, directSchErr := schedJob.Run(ctx, false); directSchErr != nil || directSch.Changed != 0 {
		t.Fatalf("expected direct schedJob.Run skipped while paused, got %+v err=%v", directSch, directSchErr)
	}

	gotTask, _ := st.GetTask(ctx, task.ID)
	gotApr, _ := st.GetApproval(ctx, apr.ID)
	gotSch, _ := st.GetScheduledAction(ctx, sch.ID)
	if gotTask.Status != store.TaskStatusInProgress || gotApr.Status != store.ApprovalPending || gotSch.Status != store.ScheduledActionStatusPending {
		t.Fatalf("expected zero expiries while paused, got task=%s apr=%s sch=%s", gotTask.Status, gotApr.Status, gotSch.Status)
	}

	// 4. Resume at T+6m (5-minute pause shifts T+3m deadlines forward to T+8m).
	if _, err := st.SetPausedAt(ctx, false, "owner-1", base.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 5. At T+6m30s (past original T+3m, before shifted T+8m): zero spurious expiries, scheduled action executes cleanly!
	now = base.Add(6*time.Minute + 30*time.Second)
	resDL, err := runner.RunOnce(ctx, JobDeadlineExpiry, false)
	if err != nil || resDL.Changed != 0 {
		t.Fatalf("expected 0 spurious deadline expiries immediately after resume, got %+v err=%v", resDL, err)
	}
	resSch, err := runner.RunOnce(ctx, "scheduled_actions", false)
	if err != nil || dispatchedCount.Load() != 1 {
		t.Fatalf("expected scheduled action dispatched without false expiry after resume, got res=%+v dispatched=%d err=%v", resSch, dispatchedCount.Load(), err)
	}
	gotTask, _ = st.GetTask(ctx, task.ID)
	gotApr, _ = st.GetApproval(ctx, apr.ID)
	if gotTask.Status != store.TaskStatusInProgress || gotApr.Status != store.ApprovalPending {
		t.Fatalf("expected task and approval active at T+6m30s after 5m shift, got task=%s apr=%s", gotTask.Status, gotApr.Status)
	}

	// 6. At T+9m (past shifted T+8m): deadlines expire cleanly.
	now = base.Add(9 * time.Minute)
	resDLExp, err := runner.RunOnce(ctx, JobDeadlineExpiry, false)
	if err != nil || resDLExp.Changed != 2 {
		t.Fatalf("expected 2 overdue items expired at T+9m, got %+v err=%v", resDLExp, err)
	}
	gotTask, _ = st.GetTask(ctx, task.ID)
	gotApr, _ = st.GetApproval(ctx, apr.ID)
	if gotTask.Status != store.TaskStatusExpired || gotApr.Status != store.ApprovalExpired {
		t.Fatalf("expected task and approval expired at T+9m, got task=%s apr=%s", gotTask.Status, gotApr.Status)
	}
}

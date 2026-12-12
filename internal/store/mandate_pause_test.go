package store

import (
	"context"
	"testing"
	"time"
)

func TestMandateSnapshotImmutabilityAndPauseDeadlineShift(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := Open(ctx, dataDir, "MP", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// 1. Create active task with immutable mandate snapshot and deadline T+10m.
	t1, err := st.CreateTask(ctx, "Long running investigation", "coder", TaskStatusInProgress, "feishu", "ext-1", "req-mp-1")
	if err != nil {
		t.Fatalf("CreateTask t1 failed: %v", err)
	}
	dl1 := FormatTimestampFlexible(base.Add(10 * time.Minute))
	t1, err = st.UpdateTask(ctx, t1.ID, TaskPatch{
		PolicyVersion:    "pol-initial1234",
		MandateBasisJSON: `{"policy_version":"pol-initial1234","actor_id":"alice"}`,
		DeadlineAt:       &dl1,
	})
	if err != nil {
		t.Fatalf("UpdateTask snapshot failed: %v", err)
	}
	if t1.PolicyVersion != "pol-initial1234" || t1.DeadlineAt != dl1 {
		t.Fatalf("unexpected task snapshot: %+v", t1)
	}

	// Attempting to overwrite PolicyVersion / MandateBasisJSON via UpdateTask must keep original snapshot.
	t1After, err := st.UpdateTask(ctx, t1.ID, TaskPatch{
		PolicyVersion:    "pol-tampered999",
		MandateBasisJSON: `{"policy_version":"pol-tampered999"}`,
	})
	if err != nil {
		t.Fatalf("UpdateTask tamper check failed: %v", err)
	}
	if t1After.PolicyVersion != "pol-initial1234" || t1After.MandateBasisJSON != `{"policy_version":"pol-initial1234","actor_id":"alice"}` {
		t.Fatalf("expected immutable mandate snapshot preserved, got %+v", t1After)
	}

	// 2. Create already-overdue task before pause (T-1m) and pending approval with T+10m expiry.
	tOverdue, err := st.CreateTask(ctx, "Already overdue before pause", "coder", TaskStatusOpen, "cli", "", "req-mp-2")
	if err != nil {
		t.Fatalf("CreateTask overdue failed: %v", err)
	}
	dlOverdue := FormatTimestampFlexible(base.Add(-1 * time.Minute))
	if _, err := st.UpdateTask(ctx, tOverdue.ID, TaskPatch{DeadlineAt: &dlOverdue}); err != nil {
		t.Fatalf("UpdateTask overdue deadline failed: %v", err)
	}

	apr, err := st.CreateApproval(ctx, Approval{
		Kind:             ApprovalKindTaskDispatch,
		TargetAgent:      "coder",
		Subject:          "Approve deployment",
		PayloadJSON:      `{"task_id":"` + t1.ID + `","prompt":"deploy"}`,
		PolicyVersion:    "pol-initial1234",
		MandateBasisJSON: `{"policy_version":"pol-initial1234","actor_id":"alice"}`,
		ExpiresAt:        FormatTimestampFlexible(base.Add(10 * time.Minute)),
	})
	if err != nil {
		t.Fatalf("CreateApproval failed: %v", err)
	}

	sch, err := st.CreateScheduledAction(ctx, ScheduledAction{
		TargetAgent: "coder",
		Prompt:      "check status",
		RunAt:       base.Add(1 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   base.Add(5 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction failed: %v", err)
	}

	// 3. Pause at T+2m for 5 minutes (until T+7m).
	gsPaused, err := st.SetPausedAt(ctx, true, "owner-1", base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("SetPausedAt(true) failed: %v", err)
	}
	if !gsPaused.Paused || gsPaused.PausedAt == "" {
		t.Fatalf("expected paused gate_state with paused_at, got %+v", gsPaused)
	}

	// Expiry scans while paused must expire 0 records.
	expTasksPaused, err := st.ExpireOverdueTasks(ctx, base.Add(20*time.Minute))
	if err != nil || expTasksPaused != 0 {
		t.Fatalf("expected 0 expired tasks while paused, got %d err=%v", expTasksPaused, err)
	}
	expAprsPaused, err := st.ExpireOverdueApprovals(ctx, base.Add(20*time.Minute))
	if err != nil || expAprsPaused != 0 {
		t.Fatalf("expected 0 expired approvals while paused, got %d err=%v", expAprsPaused, err)
	}

	// 4. Resume at T+7m -> 5m pause shifts unexpired deadlines forward by 5m.
	gsResumed, err := st.SetPausedAt(ctx, false, "owner-1", base.Add(7*time.Minute))
	if err != nil {
		t.Fatalf("SetPausedAt(false) failed: %v", err)
	}
	if gsResumed.Paused || gsResumed.PausedAt != "" {
		t.Fatalf("expected unpaused gate_state with empty paused_at, got %+v", gsResumed)
	}

	gotT1, err := st.GetTask(ctx, t1.ID)
	if err != nil {
		t.Fatalf("GetTask t1 failed: %v", err)
	}
	wantShifted15m := FormatTimestampFlexible(base.Add(15 * time.Minute))
	if gotT1.PausedAt != "" || gotT1.PauseAccumulatedMS != int64((5*time.Minute)/time.Millisecond) || gotT1.DeadlineAt != wantShifted15m {
		t.Fatalf("unexpected resumed task state: got=%+v want_deadline=%s", gotT1, wantShifted15m)
	}

	gotApr, err := st.GetApproval(ctx, apr.ID)
	if err != nil {
		t.Fatalf("GetApproval failed: %v", err)
	}
	if gotApr.PausedAt != "" || gotApr.PauseAccumulatedMS != int64((5*time.Minute)/time.Millisecond) || gotApr.ExpiresAt != wantShifted15m {
		t.Fatalf("unexpected resumed approval state: got=%+v want_expires=%s", gotApr, wantShifted15m)
	}

	gotSch, err := st.GetScheduledAction(ctx, sch.ID)
	if err != nil {
		t.Fatalf("GetScheduledAction failed: %v", err)
	}
	wantSchExp := base.Add(10 * time.Minute).Format(time.RFC3339)
	if gotSch.ExpiresAt != wantSchExp {
		t.Fatalf("expected scheduled action expires_at shifted to %s, got %s", wantSchExp, gotSch.ExpiresAt)
	}

	// 5. At T+12m (past original T+10m, before shifted T+15m): tOverdue expires, t1 & apr do NOT.
	expTasks12m, err := st.ExpireOverdueTasks(ctx, base.Add(12*time.Minute))
	if err != nil || expTasks12m != 1 {
		t.Fatalf("expected only tOverdue expired at T+12m (1), got %d err=%v", expTasks12m, err)
	}
	expAprs12m, err := st.ExpireOverdueApprovals(ctx, base.Add(12*time.Minute))
	if err != nil || expAprs12m != 0 {
		t.Fatalf("expected 0 approvals expired at T+12m, got %d err=%v", expAprs12m, err)
	}

	// 6. At T+16m (past shifted T+15m): t1 and apr expire deterministically.
	expTasks16m, err := st.ExpireOverdueTasks(ctx, base.Add(16*time.Minute))
	if err != nil || expTasks16m != 1 {
		t.Fatalf("expected t1 expired at T+16m (1), got %d err=%v", expTasks16m, err)
	}
	expAprs16m, err := st.ExpireOverdueApprovals(ctx, base.Add(16*time.Minute))
	if err != nil || expAprs16m != 1 {
		t.Fatalf("expected apr expired at T+16m (1), got %d err=%v", expAprs16m, err)
	}
}

func TestStatusHelpers(t *testing.T) {
	for _, s := range []string{"cancelled", "canceled", " CANCELLED ", "Canceled"} {
		if !IsCancelledStatus(s) {
			t.Fatalf("expected IsCancelledStatus(%q)=true", s)
		}
		if !IsTerminalTaskStatus(s) {
			t.Fatalf("expected IsTerminalTaskStatus(%q)=true", s)
		}
	}
	for _, s := range []string{"", "open", "in_progress", "cancel"} {
		if IsCancelledStatus(s) {
			t.Fatalf("expected IsCancelledStatus(%q)=false", s)
		}
	}
	for _, s := range []string{
		TaskStatusClosed, TaskStatusMerged, TaskStatusExpired,
		ScheduledActionStatusCancelled, "canceled", "done", ScheduledActionStatusFailed,
		" CLOSED ", "Done", "FAILED",
	} {
		if !IsTerminalTaskStatus(s) {
			t.Fatalf("expected IsTerminalTaskStatus(%q)=true", s)
		}
		if !isTerminalPauseTaskStatus(s) {
			t.Fatalf("expected isTerminalPauseTaskStatus(%q)=true", s)
		}
	}
	for _, s := range []string{"", TaskStatusOpen, TaskStatusPending, TaskStatusInProgress, TaskStatusPROpen} {
		if IsTerminalTaskStatus(s) {
			t.Fatalf("expected IsTerminalTaskStatus(%q)=false", s)
		}
	}
}

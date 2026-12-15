package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestParseScheduleTimeFormats(t *testing.T) {
	base := time.Date(2026, 5, 10, 14, 30, 0, 0, time.UTC)

	t1, err := ParseScheduleTime("+15m", base)
	if err != nil || !t1.Equal(base.Add(15*time.Minute)) {
		t.Fatalf("expected +15m -> %s, got %s err=%v", base.Add(15*time.Minute), t1, err)
	}

	t2, err := ParseScheduleTime("+2h", base)
	if err != nil || !t2.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("expected +2h -> %s, got %s err=%v", base.Add(2*time.Hour), t2, err)
	}

	// HH:MM later today stays on same day; HH:MM earlier than base rolls to tomorrow.
	t3, err := ParseScheduleTime("16:45", base)
	if err != nil || !t3.Equal(time.Date(2026, 5, 10, 16, 45, 0, 0, time.UTC)) {
		t.Fatalf("expected 16:45 same day, got %s err=%v", t3, err)
	}
	t4, err := ParseScheduleTime("09:15", base)
	if err != nil || !t4.Equal(time.Date(2026, 5, 11, 9, 15, 0, 0, time.UTC)) {
		t.Fatalf("expected 09:15 next day, got %s err=%v", t4, err)
	}

	t5, err := ParseScheduleTime("2026-05-12T08:00:00Z", base)
	if err != nil || !t5.Equal(time.Date(2026, 5, 12, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected RFC3339 parse, got %s err=%v", t5, err)
	}

	if _, err := ParseScheduleTime("not-a-time", base); err == nil {
		t.Fatal("expected invalid schedule time to fail")
	}
}

func TestScheduledActionsAtomicClaimCancelAndTaskHandoff(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 5, 10, 10, 0, 0, 0, time.UTC)
	act1, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Channel:           "feishu",
		ThreadID:          "oc_ops",
		Prompt:            "Check order-api canary metrics",
		RunAt:             now.Add(10 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 300,
		CardRef:           "card-ops-1",
		CreatedBy:         "ops-lead",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction failed: %v", err)
	}
	if act1.Status != ScheduledActionStatusPending || act1.PostCheckStatus != PostCheckStatusPending {
		t.Fatalf("unexpected initial scheduled action state: %+v", act1)
	}

	actCancel, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Cancel me before execution",
		RunAt:       now.Add(20 * time.Minute).Format(time.RFC3339),
		CreatedBy:   "ops-lead",
	})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := st.CancelScheduledAction(ctx, actCancel.ID, "ops-lead")
	if err != nil || cancelled.Status != ScheduledActionStatusCancelled {
		t.Fatalf("expected cancelled status, got %+v err=%v", cancelled, err)
	}

	// Before run_at, ClaimDueScheduledActions claims nothing.
	early, err := st.ClaimDueScheduledActions(ctx, now.Add(5*time.Minute), 10)
	if err != nil || len(early) != 0 {
		t.Fatalf("expected 0 due actions before run_at, got %+v err=%v", early, err)
	}

	// Concurrent workers racing at run_at must claim act1 AT MOST ONCE!
	claimAt := now.Add(11 * time.Minute)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed []ScheduledAction
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, cErr := st.ClaimDueScheduledActions(ctx, claimAt, 10)
			if cErr != nil {
				t.Errorf("ClaimDueScheduledActions error: %v", cErr)
				return
			}
			if len(got) > 0 {
				mu.Lock()
				claimed = append(claimed, got...)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(claimed) != 1 || claimed[0].ID != act1.ID || claimed[0].Status != ScheduledActionStatusConsumed {
		t.Fatalf("expected exactly 1 atomic claim for %s, got %+v", act1.ID, claimed)
	}

	// Cancelling an already-consumed action must fail cleanly.
	if _, err := st.CancelScheduledAction(ctx, act1.ID, "ops-lead"); err == nil {
		t.Fatal("expected CancelScheduledAction on consumed action to fail")
	}

	// Delayed post_check is not due before +300s, then claimed once at +301s!
	if duePC, err := st.ClaimDuePostChecks(ctx, claimAt.Add(120*time.Second), 10); err != nil || len(duePC) != 0 {
		t.Fatalf("expected 0 due post-checks before delay, got %+v err=%v", duePC, err)
	}
	duePC, err := st.ClaimDuePostChecks(ctx, claimAt.Add(301*time.Second), 10)
	if err != nil || len(duePC) != 1 || duePC[0].ID != act1.ID {
		t.Fatalf("expected 1 due post-check after delay, got %+v err=%v", duePC, err)
	}
	donePC, err := st.CompleteScheduledActionPostCheck(ctx, act1.ID, PostCheckStatusPassed)
	if err != nil || donePC.PostCheckStatus != PostCheckStatusPassed {
		t.Fatalf("expected passed post-check status, got %+v err=%v", donePC, err)
	}

	// Task handoff columns & atomic hop_count / distinct-reviewer invariants.
	task, err := st.CreateTask(ctx, "Fix payment-worker retry jitter", "coder-bot", TaskStatusOpen, "cli", "", "req-ho-1")
	if err != nil {
		t.Fatal(err)
	}
	t1, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "coder-bot",
		ToAgent:    "reviewer-bot",
		Role:       "implement",
		CommitSHA:  "abc1111",
		MaxHops:    3,
	})
	if err != nil || t1.HopCount != 1 || t1.CoderAgent != "coder-bot" || t1.AgentName != "reviewer-bot" {
		t.Fatalf("unexpected task after implement handoff: %+v err=%v", t1, err)
	}

	// Self-review by coder-bot must NOT record reviewed_by / review_sha!
	t2, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "coder-bot",
		ToAgent:    "reviewer-bot",
		Role:       "review",
		CommitSHA:  "abc1111",
		MaxHops:    3,
	})
	if err != nil || t2.HopCount != 2 || t2.ReviewedBy != "" || t2.ReviewSHA != "" {
		t.Fatalf("expected self-review NOT to populate reviewed_by/review_sha, got %+v err=%v", t2, err)
	}

	// Distinct reviewer-bot records reviewed_by + review_sha + review_verdict!
	t3, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "reviewer-bot",
		ToAgent:    "release-bot",
		Role:       "review",
		CommitSHA:  "abc1111",
		Verdict:    ReviewVerdictApprove,
		Summary:    "all checks passed",
		MaxHops:    3,
	})
	if err != nil || t3.HopCount != 3 || t3.ReviewedBy != "reviewer-bot" || t3.ReviewSHA != "abc1111" || t3.ReviewVerdict != ReviewVerdictApprove {
		t.Fatalf("expected distinct reviewer recorded, got %+v err=%v", t3, err)
	}

	// Exceeding maxHops (3) rejects with ErrGateBlocked!
	if _, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "release-bot",
		ToAgent:    "coder-bot",
		Role:       "implement",
		CommitSHA:  "abc2222",
		MaxHops:    3,
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when hop_count >= maxHops, got %v", err)
	}

	// Three-state verdicts (REQUEST_CHANGES / BLOCKED) persist to tasks + task_reviews and reset on new commit.
	taskV, err := st.CreateTask(ctx, "Three-state verdict task", "coder-bot", TaskStatusOpen, "cli", "", "req-ho-verdict")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     taskV.ID,
		ActorAgent: "coder-bot",
		ToAgent:    "reviewer-bot",
		Role:       "implement",
		CommitSHA:  "sha-100",
		MaxHops:    8,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     taskV.ID,
		ActorAgent: "reviewer-bot",
		ToAgent:    "coder-bot",
		Role:       "review",
		CommitSHA:  "sha-100",
		Verdict:    "LGTM",
		MaxHops:    8,
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on invalid review verdict, got %v", err)
	}
	tReqChg, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     taskV.ID,
		ActorAgent: "reviewer-bot",
		ToAgent:    "coder-bot",
		Role:       "review",
		CommitSHA:  "sha-100",
		Verdict:    ReviewVerdictRequestChanges,
		Summary:    "missing unit test",
		MaxHops:    8,
	})
	if err != nil || tReqChg.ReviewVerdict != ReviewVerdictRequestChanges {
		t.Fatalf("expected REQUEST_CHANGES verdict persisted, got %+v err=%v", tReqChg, err)
	}
	tBlk, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     taskV.ID,
		ActorAgent: "reviewer-bot",
		ToAgent:    "coder-bot",
		Role:       "review",
		CommitSHA:  "sha-100",
		Verdict:    ReviewVerdictBlocked,
		Summary:    "security violation",
		MaxHops:    8,
	})
	if err != nil || tBlk.ReviewVerdict != ReviewVerdictBlocked {
		t.Fatalf("expected BLOCKED verdict persisted, got %+v err=%v", tBlk, err)
	}
	reviews, err := st.ListTaskReviews(ctx, taskV.ID, 10)
	if err != nil || len(reviews) != 2 || reviews[0].Verdict != ReviewVerdictBlocked || reviews[1].Verdict != ReviewVerdictRequestChanges {
		t.Fatalf("expected 2 persisted task_reviews records, got %+v err=%v", reviews, err)
	}
	tNewImpl, err := st.HandoffTask(ctx, TaskHandoffRequest{
		TaskID:     taskV.ID,
		ActorAgent: "coder-bot",
		ToAgent:    "reviewer-bot",
		Role:       "implement",
		CommitSHA:  "sha-200",
		MaxHops:    8,
	})
	if err != nil || tNewImpl.ReviewVerdict != "" || tNewImpl.ReviewedBy != "" || tNewImpl.ReviewSHA != "" {
		t.Fatalf("expected new implement commit to clear prior review metadata/verdict, got %+v err=%v", tNewImpl, err)
	}
}

func TestScheduledActionsExpiryGuardAndValidation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// expires_at <= run_at must be rejected.
	if _, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Invalid expiry ordering",
		RunAt:       base.Add(10 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   base.Add(5 * time.Minute).Format(time.RFC3339),
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid when expires_at <= run_at, got %v", err)
	}

	// Overdue action with expires_at <= now transitions deterministically to expired with zero claims.
	overdue, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Prompt:            "Should expire without execution",
		RunAt:             base.Add(-10 * time.Minute).Format(time.RFC3339),
		ExpiresAt:         base.Add(-1 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 120,
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}

	unexpired, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Still valid to run",
		RunAt:       base.Add(-2 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   base.Add(30 * time.Minute).Format(time.RFC3339),
		CreatedBy:   "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := st.ClaimDueScheduledActions(ctx, base, 10)
	if err != nil {
		t.Fatalf("ClaimDueScheduledActions failed: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != unexpired.ID {
		t.Fatalf("expected only unexpired %s to be claimed, got %+v", unexpired.ID, claimed)
	}

	gotOverdue, err := st.GetScheduledAction(ctx, overdue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotOverdue.Status != ScheduledActionStatusExpired || gotOverdue.PostCheckStatus != PostCheckStatusNone {
		t.Fatalf("expected overdue action status=expired post_check_status=none, got %+v", gotOverdue)
	}

	// Cancelling an expired action must fail cleanly.
	if _, err := st.CancelScheduledAction(ctx, overdue.ID, "ops-user"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid cancelling expired action, got %v", err)
	}
}

func TestScheduledActionFrozenExecutionAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	base := time.Now().UTC().Truncate(time.Second)
	act1, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:           "release_dispatch",
		TargetAgent:    "ops-bot",
		Prompt:         "Deploy acme-api",
		PayloadJSON:    `{"service":"acme-api","env":"dev","version":"v1.2.3"}`,
		IdempotencyKey: "rel-acme-dev-v123",
		RunAt:          base.Add(30 * time.Minute).Format(time.RFC3339),
		ExpiresAt:      base.Add(90 * time.Minute).Format(time.RFC3339),
		CreatedBy:      "ops-user",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction failed: %v", err)
	}
	if len(act1.PayloadSHA256) != 64 || act1.IdempotencyKey != "rel-acme-dev-v123" {
		t.Fatalf("unexpected frozen metadata on act1: %+v", act1)
	}

	// Idempotent re-creation with identical payload returns original action.
	act1Dup, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:           "release_dispatch",
		TargetAgent:    "ops-bot",
		Prompt:         "Deploy acme-api",
		PayloadJSON:    `{"service":"acme-api","env":"dev","version":"v1.2.3"}`,
		IdempotencyKey: "rel-acme-dev-v123",
		RunAt:          base.Add(30 * time.Minute).Format(time.RFC3339),
	})
	if err != nil || act1Dup.ID != act1.ID {
		t.Fatalf("expected idempotent reuse of %s, got %+v err=%v", act1.ID, act1Dup, err)
	}

	// Conflicting payload under same idempotency_key must fail with ErrFingerprintMismatch.
	if _, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:           "release_dispatch",
		TargetAgent:    "ops-bot",
		Prompt:         "Deploy acme-api",
		PayloadJSON:    `{"service":"acme-api","env":"dev","version":"v9.9.9"}`,
		IdempotencyKey: "rel-acme-dev-v123",
		RunAt:          base.Add(30 * time.Minute).Format(time.RFC3339),
	}); !errors.Is(err, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch for conflicting payload, got %v", err)
	}

	// Atomic claim by ID succeeds once and blocks second attempt at-most-once.
	claimed, err := st.ClaimScheduledActionByID(ctx, act1.ID, base.Add(1*time.Minute))
	if err != nil || claimed.Status != ScheduledActionStatusConsumed || claimed.ExecutedAt == "" {
		t.Fatalf("ClaimScheduledActionByID failed: err=%v claimed=%+v", err, claimed)
	}
	if _, err := st.ClaimScheduledActionByID(ctx, act1.ID, base.Add(2*time.Minute)); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked on double claim, got %v", err)
	}

	// Recording JSON receipt persists result_json cleanly.
	recorded, err := st.RecordScheduledActionResult(ctx, act1.ID, "ok", `{"tasks":[{"project":"acme-api","id":42}]}`)
	if err != nil || recorded.Status != ScheduledActionStatusConsumed || !strings.Contains(recorded.ResultJSON, `"id":42`) {
		t.Fatalf("RecordScheduledActionResult failed: err=%v rec=%+v", err, recorded)
	}

	// Timer-woken consumed action (via ClaimDueScheduledActions) can be claimed once with allowTimerClaimed=true, never twice.
	actTimer, err := st.CreateScheduledAction(ctx, ScheduledAction{
		Kind:        "release_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Wakeup deploy",
		PayloadJSON: `{"service":"acme-api","env":"test"}`,
		RunAt:       base.Add(-1 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   base.Add(30 * time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	dueClaimed, err := st.ClaimDueScheduledActions(ctx, base, 10)
	if err != nil || len(dueClaimed) != 1 || dueClaimed[0].ID != actTimer.ID {
		t.Fatalf("ClaimDueScheduledActions failed: err=%v claimed=%+v", err, dueClaimed)
	}
	if _, err := st.ClaimScheduledActionForExecution(ctx, actTimer.ID, base, false); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked without allowTimerClaimed, got %v", err)
	}
	execClaimed, err := st.ClaimScheduledActionForExecution(ctx, actTimer.ID, base, true)
	if err != nil || execClaimed.ResultJSON != claimedExecutionStageJSON {
		t.Fatalf("expected allowTimerClaimed CAS to succeed, got err=%v act=%+v", err, execClaimed)
	}
	if _, err := st.ClaimScheduledActionForExecution(ctx, actTimer.ID, base, true); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked on replay after timer claim, got %v", err)
	}
}

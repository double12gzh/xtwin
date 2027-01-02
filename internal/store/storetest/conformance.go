// Package storetest provides a shared behavioral conformance test suite for any store.Repository implementation
// (SQLite, PostgreSQL, or future storage engines).
package storetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// RunRepositoryConformance executes end-to-end behavioral and concurrency assertions
// covering every subdomain of store.Repository plus optional multi-node capabilities.
func RunRepositoryConformance(t *testing.T, repo store.Repository) {
	t.Helper()
	ctx := context.Background()

	t.Run("backend_descriptor", func(t *testing.T) {
		if strings.TrimSpace(repo.BackendName()) == "" {
			t.Fatal("BackendName must be non-empty")
		}
		if strings.TrimSpace(repo.BackendInfo()) == "" {
			t.Fatal("BackendInfo must be non-empty")
		}
	})

	t.Run("gate_tasks_slots_audit_cursors", func(t *testing.T) {
		testGateTasksSlotsAuditCursors(ctx, t, repo)
	})
	t.Run("approvals_and_cooldowns", func(t *testing.T) {
		testApprovalsAndCooldowns(ctx, t, repo)
	})
	t.Run("usage_and_sessions", func(t *testing.T) {
		testUsageAndSessions(ctx, t, repo)
	})
	t.Run("inbound_dedup_concurrent_claim", func(t *testing.T) {
		testInboundDedupConcurrentClaim(ctx, t, repo)
	})
	t.Run("outbox_effects_lifecycle", func(t *testing.T) {
		testOutboxEffectsLifecycle(ctx, t, repo)
	})
	t.Run("deferred_events_and_distributed_lease", func(t *testing.T) {
		testDeferredEventsAndLease(ctx, t, repo)
	})
	t.Run("web_tickets_and_metrics", func(t *testing.T) {
		testWebTicketsAndMetrics(ctx, t, repo)
	})
	t.Run("knowledge_fts_tags_before_limit_and_drafts", func(t *testing.T) {
		testKnowledgeConformance(ctx, t, repo)
	})
	t.Run("query_audits_and_why_causal_trace", func(t *testing.T) {
		testQueryAuditsAndWhyTrace(ctx, t, repo)
	})
	t.Run("awaiting_clues_short_window_and_atomic_claim", func(t *testing.T) {
		testAwaitingCluesConformance(ctx, t, repo)
	})
	t.Run("thread_subscriptions_lifecycle_and_stop", func(t *testing.T) {
		testThreadSubscriptionsConformance(ctx, t, repo)
	})
	t.Run("mandate_snapshot_and_pause_deadline_shift", func(t *testing.T) {
		testMandateSnapshotAndPauseConformance(ctx, t, repo)
	})
	if ftsRepo, ok := repo.(store.TaskAuditSearchStore); ok {
		t.Run("tasks_and_audit_fts_search", func(t *testing.T) {
			testTasksAndAuditFTSConformance(ctx, t, repo, ftsRepo)
		})
	}
	if notifier, ok := repo.(store.ChangeNotifier); ok {
		t.Run("realtime_listen_notify", func(t *testing.T) {
			testRealtimeListenNotify(ctx, t, repo, notifier)
		})
	}
	if locker, ok := repo.(store.DistributedJobLocker); ok {
		t.Run("distributed_job_lock", func(t *testing.T) {
			testDistributedJobLock(ctx, t, locker)
		})
	}
	if ruleStore, ok := repo.(store.ApprovalAllowRuleStore); ok {
		t.Run("approval_allow_rules", func(t *testing.T) {
			testApprovalAllowRulesConformance(ctx, t, ruleStore)
		})
	}
}

func testGateTasksSlotsAuditCursors(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	gs, err := repo.SetGateMode(ctx, "ALL_MANUAL", "tester")
	if err != nil || gs.Mode != "ALL_MANUAL" {
		t.Fatalf("SetGateMode failed: %+v err=%v", gs, err)
	}
	gs, err = repo.SetPaused(ctx, true, "tester")
	if err != nil || !gs.Paused {
		t.Fatalf("SetPaused(true) failed: %+v err=%v", gs, err)
	}
	gs, err = repo.SetPaused(ctx, false, "tester")
	if err != nil || gs.Paused {
		t.Fatalf("SetPaused(false) failed: %+v err=%v", gs, err)
	}
	gs, err = repo.SetExecutorType(ctx, "openai", "tester")
	if err != nil || gs.ExecutorType != "openai" {
		t.Fatalf("SetExecutorType failed: %+v err=%v", gs, err)
	}
	gs, err = repo.SetRadarMode(ctx, store.RadarModeOff, "tester")
	if err != nil || gs.RadarMode != store.RadarModeOff {
		t.Fatalf("SetRadarMode failed: %+v err=%v", gs, err)
	}

	t1, err := repo.CreateTask(ctx, "Task One", "dev", "", "feishu", "ext-1", "req-1")
	if err != nil {
		t.Fatalf("CreateTask 1 failed: %v", err)
	}
	t2, err := repo.CreateTask(ctx, "Task Two", "dev", store.TaskStatusInProgress, "feishu", "ext-2", "req-2")
	if err != nil || t2.ID == t1.ID {
		t.Fatalf("CreateTask 2 failed: t1=%+v t2=%+v err=%v", t1, t2, err)
	}
	if err := repo.UpdateTaskStatus(ctx, t1.ID, store.TaskStatusPROpen, "org/repo", 17, "https://example.com/pr/17", "/tmp/wt1"); err != nil {
		t.Fatalf("UpdateTaskStatus failed: %v", err)
	}
	if err := repo.UpdateTaskStatus(ctx, "NO-SUCH-TASK", store.TaskStatusClosed, "", 0, "", ""); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing task, got %v", err)
	}
	gotTask, err := repo.GetTask(ctx, t1.ID)
	if err != nil || gotTask.ID != t1.ID || gotTask.PRNumber != 17 || gotTask.Worktree != "/tmp/wt1" {
		t.Fatalf("unexpected GetTask: %+v err=%v", gotTask, err)
	}
	if _, err := repo.GetTask(ctx, "NO-SUCH-TASK"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound from GetTask, got %v", err)
	}
	patchedTask, err := repo.UpdateTask(ctx, t1.ID, store.TaskPatch{
		SourceRef:  "rec_12345",
		ExternalID: "ext-updated-1",
	})
	if err != nil || patchedTask.Status != store.TaskStatusPROpen || patchedTask.PRNumber != 17 || patchedTask.SourceRef != "rec_12345" || patchedTask.ExternalID != "ext-updated-1" {
		t.Fatalf("unexpected UpdateTask result: %+v err=%v", patchedTask, err)
	}
	if _, err := repo.UpdateTask(ctx, "NO-SUCH-TASK", store.TaskPatch{Status: store.TaskStatusClosed}); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound from UpdateTask, got %v", err)
	}
	prTasks, err := repo.ListTasksByStatus(ctx, store.TaskStatusPROpen, 10)
	if err != nil || len(prTasks) != 1 || prTasks[0].ID != t1.ID || prTasks[0].PRNumber != 17 {
		t.Fatalf("unexpected ListTasksByStatus: %+v err=%v", prTasks, err)
	}
	allTasks, err := repo.ListTasks(ctx, 10)
	if err != nil || len(allTasks) < 2 {
		t.Fatalf("unexpected ListTasks: %+v err=%v", allTasks, err)
	}

	if err := repo.AcquireSlot(ctx, "repo-a", "holder-1", "dev", "impl"); err != nil {
		t.Fatalf("AcquireSlot failed: %v", err)
	}
	if err := repo.AcquireSlot(ctx, "repo-a", "holder-1", "dev", "qa"); err != nil {
		t.Fatalf("AcquireSlot renew failed: %v", err)
	}
	if err := repo.AcquireSlot(ctx, "repo-a", "holder-2", "dev", "impl"); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked, got %v", err)
	}
	if err := repo.ReleaseSlot(ctx, "repo-a", "holder-2"); !errors.Is(err, errcode.ErrSlotMismatch) {
		t.Fatalf("expected ErrSlotMismatch, got %v", err)
	}
	if err := repo.ReleaseSlot(ctx, "repo-a", "holder-1"); err != nil {
		t.Fatalf("ReleaseSlot failed: %v", err)
	}

	if err := repo.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-audit-1",
		Actor:     "tester",
		Action:    "test.action",
		Target:    "repo-a",
		Status:    "ok",
		Summary:   "token=ghp_1234567890abcdef1234567890abcdef1234",
	}); err != nil {
		t.Fatalf("RecordAudit failed: %v", err)
	}
	audits, err := repo.ListAudits(ctx, 10)
	if err != nil || len(audits) == 0 || strings.Contains(audits[0].Summary, "ghp_1234567890") {
		t.Fatalf("expected redacted audit entry, got %+v err=%v", audits, err)
	}

	adv, err := repo.AdvanceCursor(ctx, "watcher:demo", "2026-11-30T00:00:00Z", "id-1")
	if err != nil || !adv {
		t.Fatalf("first AdvanceCursor failed: adv=%v err=%v", adv, err)
	}
	adv, err = repo.AdvanceCursor(ctx, "watcher:demo", "2026-11-30T00:00:00Z", "id-1")
	if err != nil || adv {
		t.Fatalf("duplicate AdvanceCursor should not advance: adv=%v err=%v", adv, err)
	}
	adv, err = repo.AdvanceCursor(ctx, "watcher:demo", "2026-11-30T00:00:01Z", "id-2")
	if err != nil || !adv {
		t.Fatalf("forward AdvanceCursor failed: adv=%v err=%v", adv, err)
	}
	cursors, err := repo.ListCursors(ctx)
	if err != nil || len(cursors) == 0 {
		t.Fatalf("ListCursors failed: %+v err=%v", cursors, err)
	}
}

func testApprovalsAndCooldowns(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	apr, err := repo.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "dev",
		Subject:     "Ship feature",
		PayloadJSON: `{"task_id":"T-001","prompt":"ship it"}`,
	})
	if err != nil || apr.ID == "" || len(apr.TargetFingerprint) != 32 {
		t.Fatalf("CreateApproval failed: %+v err=%v", apr, err)
	}
	if err := repo.SetApprovalExternalRef(ctx, apr.ID, "card-123"); err != nil {
		t.Fatalf("SetApprovalExternalRef failed: %v", err)
	}

	// Concurrent approval transitions: exactly 1 caller must win transitioned=true.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, ok, trErr := repo.TransitionApproval(ctx, apr.ID, store.ApprovalApproved, fmt.Sprintf("owner-%d", idx))
			if trErr == nil && ok {
				winners.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 TransitionApproval winner, got %d", winners.Load())
	}

	if err := repo.ReopenApproval(ctx, apr.ID); err != nil {
		t.Fatalf("ReopenApproval failed: %v", err)
	}
	reopened, err := repo.GetApproval(ctx, apr.ID)
	if err != nil || reopened.Status != store.ApprovalPending {
		t.Fatalf("expected pending after ReopenApproval, got %+v err=%v", reopened, err)
	}

	// ReopenApproval must guard status='approved' and leave rejected records unchanged.
	rejApr, err := repo.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "dev",
		Subject:     "Reject guard check",
		PayloadJSON: `{"task_id":"T-002","prompt":"noop"}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval rejected guard failed: %v", err)
	}
	if _, ok, trErr := repo.TransitionApproval(ctx, rejApr.ID, store.ApprovalRejected, "owner-1"); trErr != nil || !ok {
		t.Fatalf("TransitionApproval rejected failed: ok=%v err=%v", ok, trErr)
	}
	if err := repo.ReopenApproval(ctx, rejApr.ID); err != nil {
		t.Fatalf("ReopenApproval on rejected failed: %v", err)
	}
	stillRejected, err := repo.GetApproval(ctx, rejApr.ID)
	if err != nil || stillRejected.Status != store.ApprovalRejected {
		t.Fatalf("expected rejected approval to remain rejected after ReopenApproval, got %+v err=%v", stillRejected, err)
	}
	listed, err := repo.ListApprovals(ctx, store.ApprovalPending, 10)
	if err != nil || len(listed) == 0 {
		t.Fatalf("ListApprovals failed: %+v err=%v", listed, err)
	}

	draftApr, err := repo.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindDraftReply,
		TargetAgent: "assistant",
		Subject:     "Draft group reply",
		PayloadJSON: `{"source_kind":"im_group","source_chat_id":"oc_support","draft_reply":"checking logs"}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval draft_reply failed: %v", err)
	}
	resolvedApr, resolvedOK, err := repo.TransitionApproval(ctx, draftApr.ID, store.ApprovalResolvedByOwner, "owner-1")
	if err != nil || !resolvedOK || resolvedApr.Status != store.ApprovalResolvedByOwner || resolvedApr.DecidedBy != "owner-1" {
		t.Fatalf("TransitionApproval to resolved_by_owner failed: apr=%+v ok=%v err=%v", resolvedApr, resolvedOK, err)
	}
	resolvedList, err := repo.ListApprovals(ctx, store.ApprovalResolvedByOwner, 10)
	if err != nil || len(resolvedList) != 1 || resolvedList[0].ID != draftApr.ID {
		t.Fatalf("ListApprovals(resolved_by_owner) failed: %+v err=%v", resolvedList, err)
	}

	should, err := repo.ShouldSendAlert(ctx, "alert:disk", time.Hour)
	if err != nil || !should {
		t.Fatalf("expected first ShouldSendAlert=true, got %v err=%v", should, err)
	}
	if err := repo.MarkAlertSent(ctx, "alert:disk", "disk warn"); err != nil {
		t.Fatalf("MarkAlertSent failed: %v", err)
	}
	should, err = repo.ShouldSendAlert(ctx, "alert:disk", time.Hour)
	if err != nil || should {
		t.Fatalf("expected second ShouldSendAlert=false within cooldown, got %v err=%v", should, err)
	}
}

func testUsageAndSessions(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	if err := repo.RecordUsage(ctx, store.UsageEntry{
		Actor:            "tester",
		AgentName:        "dev",
		Executor:         "openai",
		Model:            "gpt-5",
		PromptTokens:     1000,
		CompletionTokens: 500,
		CostUSD:          1.25,
		CreatedAt:        "2026-11-15T10:00:00Z",
	}); err != nil {
		t.Fatalf("RecordUsage failed: %v", err)
	}
	sum, err := repo.MonthlyUsageSummary(ctx, "2026-11", 10.0, 80)
	if err != nil || sum.Calls != 1 || sum.TotalTokens != 1500 || sum.TotalCostUSD != 1.25 {
		t.Fatalf("unexpected MonthlyUsageSummary: %+v err=%v", sum, err)
	}

	if err := repo.UpsertSession(ctx, store.AgentSession{
		SessionKey:       "feishu:thread-1:dev",
		Executor:         "pi",
		AgentName:        "dev",
		SessionID:        "sess-1",
		CWD:              "/tmp",
		InstructionsHash: "hash-v1",
	}); err != nil {
		t.Fatalf("UpsertSession 1 failed: %v", err)
	}
	if err := repo.UpsertSession(ctx, store.AgentSession{
		SessionKey:       "feishu:thread-1:dev",
		Executor:         "pi",
		AgentName:        "dev",
		SessionID:        "sess-2",
		CWD:              "/tmp",
		InstructionsHash: "hash-v2",
	}); err != nil {
		t.Fatalf("UpsertSession 2 failed: %v", err)
	}
	sess, found, err := repo.GetSession(ctx, "feishu:thread-1:dev")
	if err != nil || !found || sess.TurnCount != 2 || sess.SessionID != "sess-2" || sess.InstructionsHash != "hash-v2" {
		t.Fatalf("unexpected session: %+v found=%v err=%v", sess, found, err)
	}
	if list, err := repo.ListSessions(ctx, 10); err != nil || len(list) == 0 || list[0].InstructionsHash != "hash-v2" {
		t.Fatalf("ListSessions failed: %+v err=%v", list, err)
	}
	deleted, err := repo.DeleteSessionsByThread(ctx, "feishu", "thread-1")
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteSessionsByThread failed: deleted=%d err=%v", deleted, err)
	}

	// Verify pi:<channel>:<threadID>:<agent> and pi:<channel>:<threadID>:topic:<root>:<agent> sessions are also deleted by DeleteSessionsByThread.
	for _, k := range []string{
		"pi:feishu:thread-2:dev",
		"pi:feishu:thread-2:topic:om_root_1:dev",
		"pi:feishu:thread-2:topic:om_root_2:dev",
		"pi:feishu:thread-3:dev",
	} {
		if err := repo.UpsertSession(ctx, store.AgentSession{
			SessionKey: k,
			Executor:   "pi",
			AgentName:  "dev",
			SessionID:  "sess-" + k,
			CWD:        "/tmp",
		}); err != nil {
			t.Fatalf("UpsertSession(%s) failed: %v", k, err)
		}
	}
	deletedPi, err := repo.DeleteSessionsByThread(ctx, "feishu", "thread-2")
	if err != nil || deletedPi != 3 {
		t.Fatalf("DeleteSessionsByThread for pi topic keys failed: deleted=%d err=%v", deletedPi, err)
	}
	if _, keepFound, keepErr := repo.GetSession(ctx, "pi:feishu:thread-3:dev"); keepErr != nil || !keepFound {
		t.Fatalf("expected pi:feishu:thread-3:dev preserved, found=%v err=%v", keepFound, keepErr)
	}

	// Wildcard (`_`, `%`) and case-sensitive (`cidAbC` vs `cidabc`) thread IDs MUST NOT cross-delete.
	for _, k := range []string{
		"pi:feishu:oc_1:dev",
		"pi:feishu:ocX1:dev",
		"pi:dingtalk:cidAbC:dev",
		"pi:dingtalk:cidabc:dev",
	} {
		if err := repo.UpsertSession(ctx, store.AgentSession{
			SessionKey: k,
			Executor:   "pi",
			AgentName:  "dev",
			SessionID:  "s-" + k,
			CWD:        "/tmp/ws",
		}); err != nil {
			t.Fatalf("UpsertSession(%s) failed: %v", k, err)
		}
	}
	delWildcard, err := repo.DeleteSessionsByThread(ctx, "feishu", "oc_1")
	if err != nil || delWildcard != 1 {
		t.Fatalf("expected DeleteSessionsByThread(oc_1) to delete 1 row, got deleted=%d err=%v", delWildcard, err)
	}
	if _, foundSibling, _ := repo.GetSession(ctx, "pi:feishu:ocX1:dev"); !foundSibling {
		t.Fatal("DeleteSessionsByThread(oc_1) wrongly deleted ocX1 via SQL LIKE '_' wildcard")
	}
	delCase, err := repo.DeleteSessionsByThread(ctx, "dingtalk", "cidAbC")
	if err != nil || delCase != 1 {
		t.Fatalf("expected DeleteSessionsByThread(cidAbC) to delete 1 row, got deleted=%d err=%v", delCase, err)
	}
	if _, foundLower, _ := repo.GetSession(ctx, "pi:dingtalk:cidabc:dev"); !foundLower {
		t.Fatal("DeleteSessionsByThread(cidAbC) wrongly deleted case-distinct cidabc session")
	}

	// Verify bounded multi-turn session message history, rolling compaction summary, and openai: prefix reset.
	openAIKey := "openai:feishu:th-mem-1:assistant"
	if err := repo.UpsertSession(ctx, store.AgentSession{
		SessionKey:       openAIKey,
		Executor:         "openai",
		AgentName:        "assistant",
		SessionID:        "cmpl-1",
		InstructionsHash: "hash-a",
	}); err != nil {
		t.Fatalf("UpsertSession(openai) failed: %v", err)
	}
	if err := repo.AppendSessionMessages(ctx, openAIKey, []store.SessionMessage{
		{Role: "user", Content: "m1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "m2"},
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "m3"},
		{Role: "assistant", Content: "a3"},
	}, 4); err != nil {
		t.Fatalf("AppendSessionMessages failed: %v", err)
	}
	mem, err := repo.GetSessionMemory(ctx, openAIKey, 10)
	if err != nil {
		t.Fatalf("GetSessionMemory failed: %v", err)
	}
	if len(mem.Messages) != 4 || mem.Messages[0].Content != "m2" || mem.Messages[3].Content != "a3" {
		t.Fatalf("expected maxMessages=4 to retain [m2 a2 m3 a3], got %+v", mem.Messages)
	}
	keepFromID := mem.Messages[2].ID // Keep [m3, a3]
	if err := repo.CompactSessionMemory(ctx, openAIKey, "Earlier user asked m2 -> a2", keepFromID, 2); err != nil {
		t.Fatalf("CompactSessionMemory failed: %v", err)
	}
	compacted, err := repo.GetSessionMemory(ctx, openAIKey, 10)
	if err != nil {
		t.Fatalf("GetSessionMemory after compact failed: %v", err)
	}
	if compacted.Summary != "Earlier user asked m2 -> a2" || compacted.CompactedTurns != 2 {
		t.Fatalf("unexpected compacted summary state: %+v", compacted)
	}
	if len(compacted.Messages) != 2 || compacted.Messages[0].Content != "m3" || compacted.Messages[1].Content != "a3" {
		t.Fatalf("expected [m3 a3] after compaction, got %+v", compacted.Messages)
	}
	delOpenAI, err := repo.DeleteSessionsByThread(ctx, "feishu", "th-mem-1")
	if err != nil || delOpenAI != 1 {
		t.Fatalf("DeleteSessionsByThread(feishu, th-mem-1) failed: deleted=%d err=%v", delOpenAI, err)
	}
	clearedMem, err := repo.GetSessionMemory(ctx, openAIKey, 10)
	if err != nil {
		t.Fatalf("GetSessionMemory after delete failed: %v", err)
	}
	if clearedMem.Summary != "" || len(clearedMem.Messages) != 0 {
		t.Fatalf("expected summary and messages cleared after DeleteSessionsByThread, got %+v", clearedMem)
	}
}

func testInboundDedupConcurrentClaim(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	// 8 goroutines racing to claim the exact same fresh inbound event: ONLY 1 may win.
	var winners atomic.Int32
	var dups atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dup, _, err := repo.ClaimInboundDedup(ctx, "feishu", "ev-race-1", store.InboundDedupInFlight, time.Hour)
			if err != nil {
				t.Errorf("ClaimInboundDedup error: %v", err)
				return
			}
			if dup {
				dups.Add(1)
			} else {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 || dups.Load() != 7 {
		t.Fatalf("expected 1 winner and 7 duplicates in concurrent ClaimInboundDedup, got winners=%d dups=%d", winners.Load(), dups.Load())
	}

	if err := repo.PromoteInboundDedup(ctx, "feishu", "ev-race-1", store.InboundDedupAccepted, time.Hour); err != nil {
		t.Fatalf("PromoteInboundDedup failed: %v", err)
	}
	dup, dec, err := repo.ClaimInboundDedup(ctx, "feishu", "ev-race-1", store.InboundDedupInFlight, time.Hour)
	if err != nil || !dup || dec != store.InboundDedupAccepted {
		t.Fatalf("expected promoted duplicate decision=accepted, got dup=%v dec=%q err=%v", dup, dec, err)
	}
	has, err := repo.HasInboundDedup(ctx, "feishu", "ev-race-1")
	if err != nil || !has {
		t.Fatalf("expected HasInboundDedup=true, got %v err=%v", has, err)
	}
	if err := repo.DeleteInboundDedup(ctx, "feishu", "ev-race-1"); err != nil {
		t.Fatalf("DeleteInboundDedup failed: %v", err)
	}
}

func testOutboxEffectsLifecycle(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	eff, cached, err := repo.ReserveEffect(ctx, "notify", "k-ok", `{"msg":"hi"}`, 2, true)
	if err != nil || cached || eff.Status != store.EffectStatusRunning || !strings.HasPrefix(eff.ID, "EFF-") {
		t.Fatalf("ReserveEffect failed: eff=%+v cached=%v err=%v", eff, cached, err)
	}
	if _, _, err := repo.ReserveEffect(ctx, "notify", "k-ok", `{"msg":"hi"}`, 2, true); !errors.Is(err, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain while running, got %v", err)
	}
	fin, err := repo.FinalizeEffect(ctx, eff.ID, store.EffectStatusSucceeded, `{"id":"m1"}`)
	if err != nil || fin.Status != store.EffectStatusSucceeded {
		t.Fatalf("FinalizeEffect succeeded failed: %+v err=%v", fin, err)
	}
	eff2, cached2, err := repo.ReserveEffect(ctx, "notify", "k-ok", `{"msg":"hi"}`, 2, true)
	if err != nil || !cached2 || eff2.ResultJSON != `{"id":"m1"}` {
		t.Fatalf("expected cached replay, got eff=%+v cached=%v err=%v", eff2, cached2, err)
	}

	// Unknown -> Reconcile to dropped -> Retry allowed once with prior_dropped_audit.
	unk, _, err := repo.ReserveEffect(ctx, "notify", "k-unk", `{}`, 2, true)
	if err != nil {
		t.Fatalf("ReserveEffect k-unk failed: %v", err)
	}
	if _, err := repo.FinalizeEffect(ctx, unk.ID, store.EffectStatusUnknown, "timeout"); err != nil {
		t.Fatalf("FinalizeEffect unknown failed: %v", err)
	}
	uncertain, err := repo.ListEffects(ctx, store.EffectFilterUncertain, 20)
	if err != nil || len(uncertain) == 0 {
		t.Fatalf("ListEffects uncertain failed: %+v err=%v", uncertain, err)
	}
	rec, err := repo.ReconcileEffect(ctx, unk.ID, store.EffectStatusDropped, "verified not sent", "operator")
	if err != nil || rec.Status != store.EffectStatusDropped {
		t.Fatalf("ReconcileEffect failed: %+v err=%v", rec, err)
	}
	retried, cachedRetry, err := repo.ReserveEffect(ctx, "notify", "k-unk", `{}`, 2, true)
	if err != nil || cachedRetry || retried.AttemptCount != 2 || !strings.Contains(retried.PriorDroppedAudit, "timeout") {
		t.Fatalf("expected dropped retry with prior_dropped_audit, got %+v cached=%v err=%v", retried, cachedRetry, err)
	}
	if _, err := repo.FinalizeEffect(ctx, retried.ID, store.EffectStatusSucceeded, `{"ok":true}`); err != nil {
		t.Fatalf("FinalizeEffect retried failed: %v", err)
	}

	// Linked uncertain approval + single-TX ReconcileEffect (both succeeded -> approved + task in_progress, and dropped -> pending).
	linkedTask, err := repo.CreateTask(ctx, "Uncertain dispatch task", "dev", store.TaskStatusPending, "feishu", "", "req-unc-task")
	if err != nil {
		t.Fatalf("CreateTask linkedTask failed: %v", err)
	}
	aprSucc, err := repo.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "dev",
		Subject:     "Uncertain dispatch 1",
		PayloadJSON: fmt.Sprintf(`{"task_id":%q,"prompt":"deploy example-service"}`, linkedTask.ID),
	})
	if err != nil {
		t.Fatalf("CreateApproval aprSucc failed: %v", err)
	}
	effSucc, _, err := repo.ReserveEffect(
		ctx,
		"approval.task_dispatch",
		"approval:"+aprSucc.ID+":"+aprSucc.TargetFingerprint,
		fmt.Sprintf(`{"approval_id":%q}`, aprSucc.ID),
		3,
		true,
	)
	if err != nil {
		t.Fatalf("ReserveEffect effSucc failed: %v", err)
	}
	if _, err := repo.FinalizeEffect(ctx, effSucc.ID, store.EffectStatusUnknown, `{"error":"i/o timeout"}`); err != nil {
		t.Fatalf("FinalizeEffect effSucc unknown failed: %v", err)
	}
	markedUnc, err := repo.MarkApprovalUncertain(ctx, aprSucc.ID, "", effSucc.ID)
	if err != nil || markedUnc.Status != store.ApprovalUncertain || markedUnc.ExternalRef != effSucc.ID {
		t.Fatalf("MarkApprovalUncertain failed: %+v err=%v", markedUnc, err)
	}
	uncList, err := repo.ListApprovals(ctx, store.ApprovalUncertain, 10)
	if err != nil || len(uncList) != 1 || uncList[0].ID != aprSucc.ID {
		t.Fatalf("ListApprovals(uncertain) failed: %+v err=%v", uncList, err)
	}
	if err := repo.ReopenApproval(ctx, aprSucc.ID); err != nil {
		t.Fatalf("ReopenApproval on uncertain failed: %v", err)
	}
	stillUnc, err := repo.GetApproval(ctx, aprSucc.ID)
	if err != nil || stillUnc.Status != store.ApprovalUncertain {
		t.Fatalf("expected ReopenApproval to leave uncertain approval unchanged, got %+v err=%v", stillUnc, err)
	}
	if _, err := repo.ReconcileEffect(ctx, effSucc.ID, store.EffectStatusSucceeded, "verified task created", "reconciler-1"); err != nil {
		t.Fatalf("ReconcileEffect effSucc -> succeeded failed: %v", err)
	}
	afterSucc, err := repo.GetApproval(ctx, aprSucc.ID)
	if err != nil || afterSucc.Status != store.ApprovalApproved || afterSucc.DecidedBy != "reconciler-1" {
		t.Fatalf("expected ReconcileEffect(succeeded) to transition uncertain approval to approved by reconciler-1, got %+v err=%v", afterSucc, err)
	}
	afterTask, err := repo.GetTask(ctx, linkedTask.ID)
	if err != nil || afterTask.Status != store.TaskStatusInProgress {
		t.Fatalf("expected ReconcileEffect(succeeded) to advance linked pending_approval task to in_progress, got %+v err=%v", afterTask, err)
	}

	aprDrop, err := repo.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "dev",
		Subject:     "Uncertain dispatch 2",
		PayloadJSON: `{"task_id":"T-UNC-2","prompt":"deploy order-api"}`,
	})
	if err != nil {
		t.Fatalf("CreateApproval aprDrop failed: %v", err)
	}
	effDrop, _, err := repo.ReserveEffect(
		ctx,
		"approval.task_dispatch",
		"approval:"+aprDrop.ID+":"+aprDrop.TargetFingerprint,
		`{}`,
		3,
		true,
	)
	if err != nil {
		t.Fatalf("ReserveEffect effDrop failed: %v", err)
	}
	if _, err := repo.FinalizeEffect(ctx, effDrop.ID, store.EffectStatusUnknown, `{"error":"connection reset"}`); err != nil {
		t.Fatalf("FinalizeEffect effDrop unknown failed: %v", err)
	}
	if _, err := repo.MarkApprovalUncertain(ctx, aprDrop.ID, "owner-1", effDrop.ID); err != nil {
		t.Fatalf("MarkApprovalUncertain aprDrop failed: %v", err)
	}
	if _, err := repo.ReconcileEffect(ctx, effDrop.ID, store.EffectStatusDropped, "verified nothing executed", "reconciler-2"); err != nil {
		t.Fatalf("ReconcileEffect effDrop -> dropped failed: %v", err)
	}
	afterDrop, err := repo.GetApproval(ctx, aprDrop.ID)
	if err != nil || afterDrop.Status != store.ApprovalPending {
		t.Fatalf("expected ReconcileEffect(dropped) to reopen uncertain approval to pending for safe AllowRetryDropped retry, got %+v err=%v", afterDrop, err)
	}
}

func testDeferredEventsAndLease(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	for i := 1; i <= 3; i++ {
		ev, inserted, err := repo.EnqueueDeferredEvent(ctx, "feishu", fmt.Sprintf("def-ev-%d", i), fmt.Sprintf(`{"n":%d}`, i), "timeout", time.Hour, 3)
		if err != nil || !inserted || !strings.HasPrefix(ev.ID, "DEF-") {
			t.Fatalf("EnqueueDeferredEvent %d failed: ev=%+v inserted=%v err=%v", i, ev, inserted, err)
		}
	}
	// Queue capacity cap (maxItems=3) must reject a 4th distinct event with ErrGateBlocked.
	if _, _, err := repo.EnqueueDeferredEvent(ctx, "feishu", "def-ev-4", `{"n":4}`, "timeout", time.Hour, 3); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when deferred queue full, got %v", err)
	}

	// If backend implements DistributedDeferredClaimer (PostgreSQL), verify lease isolation across workers!
	if claimer, ok := repo.(store.DistributedDeferredClaimer); ok {
		batchA, err := claimer.ClaimPendingDeferredEvents(ctx, 2)
		if err != nil || len(batchA) != 2 {
			t.Fatalf("worker A expected 2 claimed events, got %+v err=%v", batchA, err)
		}
		batchB, err := claimer.ClaimPendingDeferredEvents(ctx, 2)
		if err != nil || len(batchB) != 1 {
			t.Fatalf("worker B expected 1 remaining non-leased event, got %+v err=%v", batchB, err)
		}
		if batchB[0].ID == batchA[0].ID || batchB[0].ID == batchA[1].ID {
			t.Fatalf("worker B claimed overlapping event %s already leased by worker A (%v)", batchB[0].ID, batchA)
		}
		batchC, err := claimer.ClaimPendingDeferredEvents(ctx, 2)
		if err != nil || len(batchC) != 0 {
			t.Fatalf("worker C expected 0 events while all 3 are leased, got %+v err=%v", batchC, err)
		}
		// IncrementDeferredAttempt must release lease so it can be retried.
		if err := repo.IncrementDeferredAttempt(ctx, batchB[0].ID, "still down"); err != nil {
			t.Fatalf("IncrementDeferredAttempt failed: %v", err)
		}
		batchD, err := claimer.ClaimPendingDeferredEvents(ctx, 2)
		if err != nil || len(batchD) != 1 || batchD[0].ID != batchB[0].ID || batchD[0].Attempts != 1 {
			t.Fatalf("expected released event %s to be re-claimable with attempts=1, got %+v err=%v", batchB[0].ID, batchD, err)
		}
		for _, id := range []string{batchA[0].ID, batchA[1].ID, batchB[0].ID} {
			if err := repo.MarkDeferredReplayed(ctx, id); err != nil {
				t.Fatalf("MarkDeferredReplayed %s failed: %v", id, err)
			}
		}
	} else {
		pending, err := repo.ListPendingDeferredEvents(ctx, 10)
		if err != nil || len(pending) != 3 {
			t.Fatalf("expected 3 pending deferred events, got %+v err=%v", pending, err)
		}
		if err := repo.IncrementDeferredAttempt(ctx, pending[0].ID, "retry"); err != nil {
			t.Fatalf("IncrementDeferredAttempt failed: %v", err)
		}
		for _, p := range pending {
			if err := repo.MarkDeferredReplayed(ctx, p.ID); err != nil {
				t.Fatalf("MarkDeferredReplayed failed: %v", err)
			}
		}
	}

	remaining, err := repo.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 pending deferred events after replay, got %+v err=%v", remaining, err)
	}

	// Poison-pill deferred event must transition to dead_letter after max_attempts (default 12)
	// and stop appearing in ListPendingDeferredEvents / ClaimPendingDeferredEvents!
	poison, inserted, err := repo.EnqueueDeferredEvent(ctx, "telegram", "poison-ev-1", `{"text":"poison"}`, "bad payload", time.Hour, 10)
	if err != nil || !inserted || poison.Status != store.DeferredStatusPending || poison.MaxAttempts != store.DefaultDeferredMaxAttempts {
		t.Fatalf("expected fresh pending deferred event with max_attempts=12, got %+v inserted=%v err=%v", poison, inserted, err)
	}
	for attempt := 1; attempt <= store.DefaultDeferredMaxAttempts; attempt++ {
		if err := repo.IncrementDeferredAttempt(ctx, poison.ID, fmt.Sprintf("attempt %d failed", attempt)); err != nil {
			t.Fatalf("IncrementDeferredAttempt #%d failed: %v", attempt, err)
		}
	}
	pendingAfterCap, err := repo.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pendingAfterCap) != 0 {
		t.Fatalf("expected dead-lettered event excluded from ListPendingDeferredEvents, got %+v err=%v", pendingAfterCap, err)
	}
	if claimer, ok := repo.(store.DistributedDeferredClaimer); ok {
		claimedAfterCap, claimErr := claimer.ClaimPendingDeferredEvents(ctx, 10)
		if claimErr != nil || len(claimedAfterCap) != 0 {
			t.Fatalf("expected dead-lettered event excluded from ClaimPendingDeferredEvents, got %+v err=%v", claimedAfterCap, claimErr)
		}
	}
	deadLetters, err := repo.ListDeadLetterDeferredEvents(ctx, 10)
	if err != nil || len(deadLetters) != 1 || deadLetters[0].ID != poison.ID || deadLetters[0].Status != store.DeferredStatusDeadLetter || deadLetters[0].Attempts != store.DefaultDeferredMaxAttempts {
		t.Fatalf("expected 1 dead_letter deferred event with attempts=12, got %+v err=%v", deadLetters, err)
	}

	// Verify DeferredBackoffStore (not_before_at) excludes future-backed-off events until window elapses.
	if backoffStore, ok := repo.(store.DeferredBackoffStore); ok {
		rlEv, rlCreated, rlErr := repo.EnqueueDeferredEvent(ctx, "openai", "rl-conf-1", `{"text":"rate limited"}`, "HTTP 429", time.Hour, 10)
		if rlErr != nil || !rlCreated {
			t.Fatalf("EnqueueDeferredEvent(rl-conf-1) failed: %+v created=%v err=%v", rlEv, rlCreated, rlErr)
		}
		if err := backoffStore.ScheduleDeferredRetry(ctx, rlEv.ID, "HTTP 429 Retry-After=3600", time.Now().UTC().Add(time.Hour)); err != nil {
			t.Fatalf("ScheduleDeferredRetry future failed: %v", err)
		}
		if pending, pErr := repo.ListPendingDeferredEvents(ctx, 10); pErr != nil || len(pending) != 0 {
			t.Fatalf("expected future not_before_at excluded from ListPendingDeferredEvents, got %+v err=%v", pending, pErr)
		}
		if claimer, isClaimer := repo.(store.DistributedDeferredClaimer); isClaimer {
			if claimed, cErr := claimer.ClaimPendingDeferredEvents(ctx, 10); cErr != nil || len(claimed) != 0 {
				t.Fatalf("expected future not_before_at excluded from ClaimPendingDeferredEvents, got %+v err=%v", claimed, cErr)
			}
		}
		if err := backoffStore.SetDeferredNotBefore(ctx, rlEv.ID, time.Now().UTC().Add(-time.Second)); err != nil {
			t.Fatalf("SetDeferredNotBefore past failed: %v", err)
		}
		if pending, pErr := repo.ListPendingDeferredEvents(ctx, 10); pErr != nil || len(pending) != 1 || pending[0].ID != rlEv.ID {
			t.Fatalf("expected elapsed not_before_at returned by ListPendingDeferredEvents, got %+v err=%v", pending, pErr)
		}
		if err := repo.MarkDeferredReplayed(ctx, rlEv.ID); err != nil {
			t.Fatalf("MarkDeferredReplayed(rl-conf-1) failed: %v", err)
		}
	}
}

func testWebTicketsAndMetrics(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	rawTicket, _, err := repo.CreateWebLoginTicket(ctx, time.Minute)
	if err != nil || rawTicket == "" {
		t.Fatalf("CreateWebLoginTicket failed: %v", err)
	}
	var consumed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, cErr := repo.ConsumeWebLoginTicket(ctx, rawTicket)
			if cErr == nil && ok {
				consumed.Add(1)
			}
		}()
	}
	wg.Wait()
	if consumed.Load() != 1 {
		t.Fatalf("expected single-use ticket to be consumed exactly once, got %d", consumed.Load())
	}

	if _, err := repo.ReadWebMetrics(ctx); err != nil {
		t.Fatalf("ReadWebMetrics failed: %v", err)
	}
}

func testKnowledgeConformance(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	// Insert 3 high-relevance notes WITHOUT tag "target-tag", and 1 note WITH tag "target-tag"
	// so Limit=1 proves tag filtering happens BEFORE LIMIT in SQL!
	for i := 1; i <= 3; i++ {
		_, err := repo.UpsertKBNote(ctx, store.KBNote{
			VaultID:       "v1",
			RelPath:       fmt.Sprintf("notes/untagged-%d.md", i),
			ContentSHA256: fmt.Sprintf("sha-u-%d", i),
			Title:         "Postgres Lock Tuning",
			Status:        store.KBStatusPublished,
			CurationTier:  store.KBTierPublished,
			TagsJSON:      `["other"]`,
			Summary:       "postgres lock tuning postgres lock tuning",
		}, store.KBNoteFTSTokens{
			TitleTok:   "postgres lock tuning",
			TagsTok:    "other",
			SummaryTok: "postgres lock tuning postgres lock tuning",
			BodyTok:    "postgres lock tuning",
		})
		if err != nil {
			t.Fatalf("UpsertKBNote untagged %d failed: %v", i, err)
		}
	}
	tagged, err := repo.UpsertKBNote(ctx, store.KBNote{
		VaultID:       "v1",
		RelPath:       "notes/tagged.md",
		ContentSHA256: "sha-tagged",
		Title:         "SQLite Migration Guide",
		Status:        store.KBStatusPublished,
		CurationTier:  store.KBTierPublished,
		TagsJSON:      `[" Target-Tag ", "ops"]`,
		Summary:       "postgres and sqlite migration guide",
	}, store.KBNoteFTSTokens{
		TitleTok:   "sqlite migration guide",
		TagsTok:    "target-tag ops",
		SummaryTok: "postgres sqlite migration guide",
		BodyTok:    "skip locked",
	})
	if err != nil {
		t.Fatalf("UpsertKBNote tagged failed: %v", err)
	}

	// Multi-term FTS5 OR query ("postgres" OR "sqlite") with Tags filter + Limit=1 must return tagged note!
	matches, err := repo.SearchKBNotesFTS(ctx, `"postgres" OR "nonexistentterm"`, store.KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"target-tag"},
		Limit:   1,
	})
	if err != nil || len(matches) != 1 || matches[0].Note.ID != tagged.ID {
		t.Fatalf("expected FTS OR query + tag filter before LIMIT to return %s, got %+v err=%v", tagged.ID, matches, err)
	}

	eligible, err := repo.ListEligibleKBNotes(ctx, store.KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"target-tag"},
		Limit:   1,
	})
	if err != nil || len(eligible) != 1 || eligible[0].ID != tagged.ID {
		t.Fatalf("expected ListEligibleKBNotes tag filter before LIMIT to return %s, got %+v err=%v", tagged.ID, eligible, err)
	}

	if err := repo.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        tagged.ID,
		Model:         "text-embed-3",
		ContentSHA256: "sha-tagged",
		Dim:           2,
		VectorBlob:    []byte{1, 2, 3, 4, 5, 6, 7, 8},
	}); err != nil {
		t.Fatalf("SaveKBEmbedding failed: %v", err)
	}
	if emb, found, err := repo.GetKBEmbeddingByHash(ctx, "sha-tagged", "text-embed-3"); err != nil || !found || emb.Dim != 2 {
		t.Fatalf("GetKBEmbeddingByHash failed: %+v found=%v err=%v", emb, found, err)
	}

	if err := repo.RecordKBTelemetry(ctx,
		store.KBTelemetryEntry{
			RequestID: "req-kb-1",
			VaultID:   "v1",
			RelPath:   "notes/tagged.md",
			Score:     0.95,
			Source:    store.KBTelemetrySourceSearch,
		},
		store.KBTelemetryEntry{
			RequestID: "req-kb-1",
			VaultID:   "v1",
			RelPath:   "notes/tagged.md",
			Score:     0.90,
			Source:    store.KBTelemetrySourceTool,
		},
		store.KBTelemetryEntry{
			RequestID: "req-kb-2",
			VaultID:   "v1",
			RelPath:   "notes/tagged.md",
			Score:     0.92,
			Source:    store.KBTelemetrySourceInject,
		},
		store.KBTelemetryEntry{
			RequestID: "   ",
			VaultID:   "v1",
			RelPath:   "notes/tagged.md",
			Score:     0.80,
			Source:    store.KBTelemetrySourceSearch,
		},
	); err != nil {
		t.Fatalf("RecordKBTelemetry failed: %v", err)
	}
	counts, err := repo.ListKBTelemetryCounts(ctx, "v1", time.Now().UTC().Add(-time.Hour))
	if err != nil || counts["notes/tagged.md"] != 4 {
		t.Fatalf("ListKBTelemetryCounts failed: %+v err=%v", counts, err)
	}
	distinctHits, err := repo.ListKBNoteDistinctRequestHits(ctx, "v1")
	if err != nil || distinctHits[tagged.ID] != 2 {
		t.Fatalf("ListKBNoteDistinctRequestHits expected 2 distinct non-empty request_id hits for %s, got %+v err=%v", tagged.ID, distinctHits, err)
	}
	distinctAllVaults, err := repo.ListKBNoteDistinctRequestHits(ctx, "")
	if err != nil || distinctAllVaults[tagged.ID] != 2 {
		t.Fatalf("ListKBNoteDistinctRequestHits(all vaults) expected 2 for %s, got %+v err=%v", tagged.ID, distinctAllVaults, err)
	}

	draft, err := repo.InsertKBDraft(ctx, store.KBDraft{
		VaultID:      "v1",
		DraftRelPath: "_drafts/d1.md",
		CreatedBy:    "agent",
	})
	if err != nil {
		t.Fatalf("InsertKBDraft failed: %v", err)
	}
	updDraft, err := repo.UpdateKBDraft(ctx, draft.ID, store.KBDraftStatusPromoted, "notes/d1.md", "APR-001", "owner")
	if err != nil || updDraft.Status != store.KBDraftStatusPromoted || updDraft.TargetRelPath != "notes/d1.md" {
		t.Fatalf("UpdateKBDraft failed: %+v err=%v", updDraft, err)
	}
	if deleted, err := repo.DeleteMissingKBNotes(ctx, "v1", []string{"notes/tagged.md"}); err != nil || deleted != 3 {
		t.Fatalf("DeleteMissingKBNotes expected 3 deleted, got %d err=%v", deleted, err)
	}
}

func testRealtimeListenNotify(ctx context.Context, t *testing.T, repo store.Repository, notifier store.ChangeNotifier) {
	t.Helper()
	listenCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan store.ChangeNotification, 8)
	go func() {
		_ = notifier.ListenChanges(listenCtx, func(n store.ChangeNotification) {
			select {
			case ch <- n:
			default:
			}
		})
	}()
	time.Sleep(200 * time.Millisecond)

	if _, err := repo.SetGateMode(ctx, "AUTO", "notify-tester"); err != nil {
		t.Fatalf("SetGateMode failed: %v", err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case got := <-ch:
			if got.Event == store.ChangeEventGateModeChanged && got.Target == "AUTO" {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for gate.mode_changed LISTEN/NOTIFY event")
		}
	}
}

func testDistributedJobLock(ctx context.Context, t *testing.T, locker store.DistributedJobLocker) {
	t.Helper()
	release1, acquired1, err := locker.TryAcquireJobLock(ctx, "health_watchdog")
	if err != nil || !acquired1 || release1 == nil {
		t.Fatalf("first TryAcquireJobLock failed: acquired=%v err=%v", acquired1, err)
	}
	// Second acquisition while first is still held must immediately return acquired=false.
	release2, acquired2, err := locker.TryAcquireJobLock(ctx, "health_watchdog")
	if err != nil || acquired2 || release2 != nil {
		t.Fatalf("expected second TryAcquireJobLock to return acquired=false, got acquired=%v err=%v", acquired2, err)
	}
	if err := release1(ctx); err != nil {
		t.Fatalf("release1 failed: %v", err)
	}
	// After release, another worker can acquire the lock cleanly.
	release3, acquired3, err := locker.TryAcquireJobLock(ctx, "health_watchdog")
	if err != nil || !acquired3 || release3 == nil {
		t.Fatalf("expected TryAcquireJobLock after release to succeed, got acquired=%v err=%v", acquired3, err)
	}
	if err := release3(ctx); err != nil {
		t.Fatalf("release3 failed: %v", err)
	}
}

func testQueryAuditsAndWhyTrace(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	traceCtx := logger.WithRequestID(ctx, "req-why-alpha")
	task, err := repo.CreateTask(traceCtx, "Investigate order-api latency", "ops-bot", store.TaskStatusOpen, "feishu", "ext-why-1", "req-why-alpha")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	apr, err := repo.CreateApproval(traceCtx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "ops-bot",
		Subject:     "Approve order-api trace",
		PayloadJSON: fmt.Sprintf(`{"task_id":%q,"prompt":"check order-api p95"}`, task.ID),
		Channel:     "feishu",
		ThreadID:    "oc_ops",
	})
	if err != nil {
		t.Fatalf("CreateApproval failed: %v", err)
	}

	actCtx := logger.WithRequestID(ctx, "req-why-approve")
	eff, _, err := repo.ReserveEffect(actCtx, "approval.task_dispatch", "approval:"+apr.ID+":"+apr.TargetFingerprint, `{"step":"dispatch"}`, 3, true)
	if err != nil {
		t.Fatalf("ReserveEffect failed: %v", err)
	}
	if _, err := repo.FinalizeEffect(actCtx, eff.ID, store.EffectStatusSucceeded, `{"ok":true}`); err != nil {
		t.Fatalf("FinalizeEffect failed: %v", err)
	}
	if err := repo.RecordAudit(actCtx, store.AuditEntry{
		Actor:   "ops-lead",
		Action:  "approval.approve",
		Target:  apr.ID,
		Status:  "ok",
		Summary: "dispatched order-api investigation",
	}); err != nil {
		t.Fatalf("RecordAudit auto request_id failed: %v", err)
	}
	if err := repo.RecordUsage(actCtx, store.UsageEntry{
		Actor:            "ops-lead",
		AgentName:        "ops-bot",
		Executor:         "openai",
		Model:            "gpt-4o-mini",
		PromptTokens:     400,
		CompletionTokens: 120,
		CostUSD:          0.002,
	}); err != nil {
		t.Fatalf("RecordUsage failed: %v", err)
	}
	if err := repo.RecordKBTelemetry(traceCtx, store.KBTelemetryEntry{
		VaultID: "v1",
		RelPath: "notes/tagged.md",
		Score:   0.88,
		Source:  store.KBTelemetrySourceInject,
	}); err != nil {
		t.Fatalf("RecordKBTelemetry failed: %v", err)
	}
	_, _ = repo.RecordInboundDedup(traceCtx, "feishu", "req-why-alpha", "allow", time.Hour)

	// QueryAudits filters by RequestID, Target, Actor, Action, substring Query, and Limit.
	filtered, err := repo.QueryAudits(ctx, store.AuditFilter{
		RequestID: "req-why-approve",
		Actor:     "ops-lead",
		Action:    "approval.approve",
		Target:    apr.ID,
		Query:     "order-api",
		Limit:     10,
	})
	if err != nil || len(filtered) != 1 || filtered[0].RequestID != "req-why-approve" {
		t.Fatalf("QueryAudits expected 1 matching entry with auto-populated request_id, got %+v err=%v", filtered, err)
	}

	// QueryAudits must escape LIKE wildcards (%, _, \) so trailing backslash never crashes Postgres and _ matches literally.
	if err := repo.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-like-esc",
		Actor:     "ops-lead",
		Action:    "tool.invoke",
		Target:    "task__handoff",
		Status:    "ok",
		Summary:   `invoked task__handoff at path C:\work\100%`,
	}); err != nil {
		t.Fatalf("RecordAudit(like-esc) failed: %v", err)
	}
	if err := repo.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-like-decoy",
		Actor:     "ops-lead",
		Action:    "tool.invoke",
		Target:    "taskXXhandoff",
		Status:    "ok",
		Summary:   "decoy without underscores",
	}); err != nil {
		t.Fatalf("RecordAudit(decoy) failed: %v", err)
	}
	escHits, err := repo.QueryAudits(ctx, store.AuditFilter{Query: "task__handoff", Limit: 10})
	if err != nil || len(escHits) != 1 || escHits[0].RequestID != "req-like-esc" {
		t.Fatalf("expected literal underscore match for task__handoff (excluding taskXXhandoff), got %+v err=%v", escHits, err)
	}
	backslashHits, err := repo.QueryAudits(ctx, store.AuditFilter{Query: `C:\work\`, Limit: 10})
	if err != nil || len(backslashHits) != 1 || backslashHits[0].RequestID != "req-like-esc" {
		t.Fatalf("expected trailing backslash QueryAudits to succeed and match 1 row, got %+v err=%v", backslashHits, err)
	}

	// Status filter, Offset pagination, and AuditCounter total count.
	statusHits, err := repo.QueryAudits(ctx, store.AuditFilter{Actor: "ops-lead", Action: "tool.invoke", Status: "ok", Limit: 1, Offset: 1})
	if err != nil || len(statusHits) != 1 {
		t.Fatalf("expected offset-paginated QueryAudits with Status=ok to return 1 row, got %+v err=%v", statusHits, err)
	}
	allToolHits, err := repo.QueryAudits(ctx, store.AuditFilter{Actor: "ops-lead", Action: "tool.invoke", Status: "ok", Limit: 10})
	if err != nil || len(allToolHits) != 2 || statusHits[0].ID != allToolHits[1].ID {
		t.Fatalf("expected second page entry %+v to match allToolHits[1] %+v (err=%v)", statusHits, allToolHits, err)
	}
	if counter, ok := repo.(store.AuditCounter); ok {
		total, cntErr := counter.CountAudits(ctx, store.AuditFilter{Actor: "ops-lead", Action: "tool.invoke", Status: "ok"})
		if cntErr != nil || total != 2 {
			t.Fatalf("CountAudits expected 2, got %d err=%v", total, cntErr)
		}
	}

	// Deferred event -> replayed task multi-hop TraceWhy correlation by DEF-<id>.
	defEv, _, err := repo.EnqueueDeferredEvent(ctx, "feishu", "req-def-hop-1", `{"text":"deploy order-api"}`, "gate_paused", time.Hour, 10)
	if err != nil {
		t.Fatalf("EnqueueDeferredEvent failed: %v", err)
	}
	defTask, err := repo.CreateTask(ctx, "Deferred replay task", "ops-bot", store.TaskStatusOpen, "feishu", "", "req-def-hop-1")
	if err != nil {
		t.Fatalf("CreateTask(defTask) failed: %v", err)
	}
	defTrace, err := repo.TraceWhy(ctx, defEv.ID)
	if err != nil {
		t.Fatalf("TraceWhy(%q) failed: %v", defEv.ID, err)
	}
	if len(defTrace.DeferredEvents) != 1 || len(defTrace.Tasks) != 1 || defTrace.Tasks[0].ID != defTask.ID {
		t.Fatalf("expected TraceWhy(%q) to correlate deferred event to task %s, got deferred=%d tasks=%+v",
			defEv.ID, defTask.ID, len(defTrace.DeferredEvents), defTrace.Tasks)
	}

	// Record handoff metadata on task before TraceWhy so TraceWhy verifies hop_count/coder_agent/reviewed_by/review_sha preservation.
	if _, err := repo.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "ops-bot",
		ToAgent:    "reviewer-bot",
		Role:       "implement",
		CommitSHA:  "sha-why-1",
		MaxHops:    4,
	}); err != nil {
		t.Fatalf("HandoffTask on why task failed: %v", err)
	}
	if _, err := repo.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "reviewer-bot",
		ToAgent:    "release-bot",
		Role:       "review",
		CommitSHA:  "sha-why-1",
		MaxHops:    4,
	}); err != nil {
		t.Fatalf("HandoffTask(review) on why task failed: %v", err)
	}

	// TraceWhy must resolve identically whether queried by request_id, task_id, approval_id, or effect_id!
	for _, ref := range []string{"req-why-alpha", task.ID, apr.ID, eff.ID} {
		trace, traceErr := repo.TraceWhy(ctx, ref)
		if traceErr != nil {
			t.Fatalf("TraceWhy(%q) failed: %v", ref, traceErr)
		}
		if len(trace.Tasks) == 0 || trace.Tasks[0].ID != task.ID {
			t.Fatalf("TraceWhy(%q) missing task %s: %+v", ref, task.ID, trace.Tasks)
		}
		if trace.Tasks[0].HopCount != 2 || trace.Tasks[0].CoderAgent != "ops-bot" ||
			trace.Tasks[0].ReviewedBy != "reviewer-bot" || trace.Tasks[0].ReviewSHA != "sha-why-1" {
			t.Fatalf("TraceWhy(%q) lost task handoff metadata: %+v", ref, trace.Tasks[0])
		}
		if len(trace.Approvals) == 0 || trace.Approvals[0].ID != apr.ID {
			t.Fatalf("TraceWhy(%q) missing approval %s: %+v", ref, apr.ID, trace.Approvals)
		}
		if len(trace.Effects) == 0 || trace.Effects[0].ID != eff.ID {
			t.Fatalf("TraceWhy(%q) missing effect %s: %+v", ref, eff.ID, trace.Effects)
		}
		if len(trace.Usage) == 0 || len(trace.KBHits) == 0 || len(trace.Audits) == 0 || len(trace.Timeline) < 4 {
			t.Fatalf("TraceWhy(%q) incomplete correlation: usage=%d kb=%d audits=%d timeline=%d",
				ref, len(trace.Usage), len(trace.KBHits), len(trace.Audits), len(trace.Timeline))
		}
	}

	if _, err := repo.TraceWhy(ctx, "REQ-DOES-NOT-EXIST-999"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound on unknown causal ref, got %v", err)
	}

	runScheduledActionsAndTaskHandoffConformance(ctx, t, repo)
}

func runScheduledActionsAndTaskHandoffConformance(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)

	actDue, err := repo.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Channel:           "feishu",
		ThreadID:          "oc_conf_1",
		Prompt:            "Verify order-api replica count",
		RunAt:             now.Add(-1 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 60,
		CardRef:           "card_conf_1",
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction(due) failed: %v", err)
	}
	actFuture, err := repo.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Future check",
		RunAt:       now.Add(2 * time.Hour).Format(time.RFC3339),
		CreatedBy:   "ops-user",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction(future) failed: %v", err)
	}

	pendingList, err := repo.ListScheduledActions(ctx, store.ScheduledActionStatusPending, 20)
	if err != nil || len(pendingList) < 2 {
		t.Fatalf("expected >= 2 pending scheduled actions, got %+v err=%v", pendingList, err)
	}

	cancelled, err := repo.CancelScheduledAction(ctx, actFuture.ID, "ops-user")
	if err != nil || cancelled.Status != store.ScheduledActionStatusCancelled {
		t.Fatalf("CancelScheduledAction failed: %+v err=%v", cancelled, err)
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed []store.ScheduledAction
	)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, cErr := repo.ClaimDueScheduledActions(ctx, now, 10)
			if cErr != nil {
				t.Errorf("ClaimDueScheduledActions failed: %v", cErr)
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
	if len(claimed) != 1 || claimed[0].ID != actDue.ID {
		t.Fatalf("expected atomic single claim of %s, got %+v", actDue.ID, claimed)
	}

	duePC, err := repo.ClaimDuePostChecks(ctx, now.Add(65*time.Second), 10)
	if err != nil || len(duePC) != 1 || duePC[0].ID != actDue.ID {
		t.Fatalf("expected ClaimDuePostChecks to return %s after delay, got %+v err=%v", actDue.ID, duePC, err)
	}
	donePC, err := repo.CompleteScheduledActionPostCheck(ctx, actDue.ID, store.PostCheckStatusPassed)
	if err != nil || donePC.PostCheckStatus != store.PostCheckStatusPassed {
		t.Fatalf("CompleteScheduledActionPostCheck failed: %+v err=%v", donePC, err)
	}

	// Head-of-line post-check starvation guard + BindScheduledActionCardRef timestamp preservation:
	// 3 consumed actions with 7200s delay ahead of 1 consumed action with 30s delay must NOT starve the 30s action when limit=1!
	for i := 0; i < 3; i++ {
		longAct, cErr := repo.CreateScheduledAction(ctx, store.ScheduledAction{
			Kind:              "agent_dispatch",
			TargetAgent:       "ops-bot",
			Prompt:            "Long post-check",
			RunAt:             now.Add(-2 * time.Minute).Format(time.RFC3339),
			PostCheckDelaySec: 7200,
			CreatedBy:         "ops-user",
		})
		if cErr != nil {
			t.Fatalf("CreateScheduledAction(longAct) failed: %v", cErr)
		}
		_ = longAct
	}
	if _, cErr := repo.ClaimDueScheduledActions(ctx, now, 10); cErr != nil {
		t.Fatalf("ClaimDueScheduledActions(longActs) failed: %v", cErr)
	}
	shortAct, err := repo.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Prompt:            "Short post-check",
		RunAt:             now.Add(1 * time.Second).Format(time.RFC3339),
		PostCheckDelaySec: 30,
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction(shortAct) failed: %v", err)
	}
	if _, cErr := repo.ClaimDueScheduledActions(ctx, now.Add(2*time.Second), 10); cErr != nil {
		t.Fatalf("ClaimDueScheduledActions(shortAct) failed: %v", cErr)
	}
	if bErr := repo.BindScheduledActionCardRef(ctx, shortAct.ID, "card-short-bound"); bErr != nil {
		t.Fatalf("BindScheduledActionCardRef failed: %v", bErr)
	}
	dueShort, err := repo.ClaimDuePostChecks(ctx, now.Add(35*time.Second), 1)
	if err != nil || len(dueShort) != 1 || dueShort[0].ID != shortAct.ID || dueShort[0].CardRef != "card-short-bound" {
		t.Fatalf("expected due short post-check %s with limit=1 (not starved by 7200s items), got %+v err=%v", shortAct.ID, dueShort, err)
	}
	_, _ = repo.CompleteScheduledActionPostCheck(ctx, shortAct.ID, store.PostCheckStatusPassed)

	// Expiry guard conformance: overdue pending actions transition to expired with 0 executions.
	expAct, err := repo.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Prompt:            "Overdue expired action",
		RunAt:             now.Add(-10 * time.Minute).Format(time.RFC3339),
		ExpiresAt:         now.Add(-2 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 60,
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatalf("CreateScheduledAction(expired) failed: %v", err)
	}
	expCount, err := repo.ExpireOverdueScheduledActions(ctx, now)
	if err != nil || expCount < 1 {
		t.Fatalf("ExpireOverdueScheduledActions failed: count=%d err=%v", expCount, err)
	}
	gotExp, err := repo.GetScheduledAction(ctx, expAct.ID)
	if err != nil || gotExp.Status != store.ScheduledActionStatusExpired || gotExp.PostCheckStatus != store.PostCheckStatusNone {
		t.Fatalf("expected expired scheduled action, got %+v err=%v", gotExp, err)
	}
	expClaimed, err := repo.ClaimDueScheduledActions(ctx, now, 10)
	if err != nil {
		t.Fatalf("ClaimDueScheduledActions after expiry failed: %v", err)
	}
	for _, c := range expClaimed {
		if c.ID == expAct.ID {
			t.Fatalf("expired action %s must never be claimed", expAct.ID)
		}
	}

	// Task handoff conformance (hop_count, coder_agent, distinct reviewer, maxHops gate).
	ht, err := repo.CreateTask(ctx, "Handoff conformance task", "coder-a", store.TaskStatusOpen, "cli", "", "req-conf-ho")
	if err != nil {
		t.Fatalf("CreateTask(handoff) failed: %v", err)
	}
	ht1, err := repo.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     ht.ID,
		ActorAgent: "coder-a",
		ToAgent:    "reviewer-b",
		Role:       "implement",
		CommitSHA:  "deadbeef01",
		MaxHops:    2,
	})
	if err != nil || ht1.HopCount != 1 || ht1.CoderAgent != "coder-a" || ht1.AgentName != "reviewer-b" {
		t.Fatalf("HandoffTask(implement) mismatch: %+v err=%v", ht1, err)
	}
	ht2, err := repo.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     ht.ID,
		ActorAgent: "reviewer-b",
		ToAgent:    "release-c",
		Role:       "review",
		CommitSHA:  "deadbeef01",
		MaxHops:    2,
	})
	if err != nil || ht2.HopCount != 2 || ht2.ReviewedBy != "reviewer-b" || ht2.ReviewSHA != "deadbeef01" {
		t.Fatalf("HandoffTask(review) mismatch: %+v err=%v", ht2, err)
	}
	if _, err := repo.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     ht.ID,
		ActorAgent: "release-c",
		ToAgent:    "coder-a",
		Role:       "implement",
		CommitSHA:  "deadbeef02",
		MaxHops:    2,
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked at maxHops=2, got %v", err)
	}

	// AgentUsageProfiles conformance (Task 18) including dominant-model selection over lexicographical MAX(model).
	for i := 0; i < 3; i++ {
		if err := repo.RecordUsage(ctx, store.UsageEntry{
			RequestID:           fmt.Sprintf("req-prof-%d", i+1),
			Actor:               "u1",
			AgentName:           "ops-recommender-agent",
			Executor:            "openai",
			Model:               "alpha-flagship",
			PromptTokens:        10000,
			CompletionTokens:    1000,
			CacheReadTokens:     8000,
			CacheCreationTokens: 500,
			TotalTokens:         11000,
			CostUSD:             0.045,
			CreatedAt:           "2026-10-15T12:00:00Z",
		}); err != nil {
			t.Fatalf("RecordUsage(profile) failed: %v", err)
		}
	}
	if err := repo.RecordUsage(ctx, store.UsageEntry{
		RequestID:        "req-prof-mini",
		Actor:            "u1",
		AgentName:        "ops-recommender-agent",
		Executor:         "openai",
		Model:            "zeta-mini",
		PromptTokens:     2000,
		CompletionTokens: 200,
		CacheReadTokens:  1000,
		TotalTokens:      2200,
		CostUSD:          0.001,
		CreatedAt:        "2026-10-16T12:00:00Z",
	}); err != nil {
		t.Fatalf("RecordUsage(profile mini) failed: %v", err)
	}
	profiles, err := repo.AgentUsageProfiles(ctx, "2026-10")
	if err != nil || len(profiles) != 1 {
		t.Fatalf("expected 1 AgentUsageProfile for 2026-10, got %+v err=%v", profiles, err)
	}
	prof := profiles[0]
	if prof.AgentName != "ops-recommender-agent" ||
		prof.PrimaryModel != "alpha-flagship" ||
		prof.Calls != 4 ||
		prof.TotalPromptTokens != 32000 ||
		prof.TotalCompletionTokens != 3200 ||
		prof.TotalCacheReadTokens != 25000 ||
		prof.TotalCacheCreationTokens != 1500 ||
		prof.ActualCostUSD != 0.136 {
		t.Fatalf("unexpected AgentUsageProfile: %+v", prof)
	}
}

func testAwaitingCluesConformance(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	now := time.Now().UTC()
	first, err := repo.UpsertAwaitingClue(ctx, store.AwaitingClue{
		Channel:         "feishu",
		ThreadID:        "oc_clue_conf",
		ActorID:         "u_clue_1",
		AgentName:       "sre",
		OriginalIntent:  "triage",
		OriginalText:    "service seems broken",
		QuestionSummary: "service seems broken",
	})
	if err != nil || first.ID == "" || first.Status != store.AwaitingClueStatusPending {
		t.Fatalf("UpsertAwaitingClue 1 failed: %+v err=%v", first, err)
	}

	// Upsert again for same (channel, thread, actor) supersedes the older record.
	second, err := repo.UpsertAwaitingClue(ctx, store.AwaitingClue{
		Channel:          "feishu",
		ThreadID:         "oc_clue_conf",
		ActorID:          "u_clue_1",
		AgentName:        "sre",
		OriginalIntent:   "triage",
		OriginalText:     "order-api is returning errors",
		QuestionSummary:  "order-api is returning errors",
		MissingCluesJSON: `["stacktrace","request_id"]`,
	})
	if err != nil || second.ID == "" || second.ID == first.ID {
		t.Fatalf("UpsertAwaitingClue 2 failed: second=%+v first=%+v err=%v", second, first, err)
	}

	if _, claimedOld, err := repo.ClaimAwaitingClue(ctx, first.ID, now); err != nil || claimedOld {
		t.Fatalf("expected superseded first clue not claimable, got claimed=%v err=%v", claimedOld, err)
	}
	if _, foundOtherActor, err := repo.GetPendingAwaitingClue(ctx, "feishu", "oc_clue_conf", "u_other", now); err != nil || foundOtherActor {
		t.Fatalf("expected different actor not to match pending clue, got found=%v err=%v", foundOtherActor, err)
	}
	got, found, err := repo.GetPendingAwaitingClue(ctx, "feishu", "oc_clue_conf", "u_clue_1", now)
	if err != nil || !found || got.ID != second.ID {
		t.Fatalf("GetPendingAwaitingClue failed: got=%+v found=%v err=%v", got, found, err)
	}

	// Expired lookup after 10m window must return found=false.
	if _, foundExpired, err := repo.GetPendingAwaitingClue(ctx, "feishu", "oc_clue_conf", "u_clue_1", now.Add(store.DefaultAwaitingClueTTL+time.Second)); err != nil || foundExpired {
		t.Fatalf("expected expired clue not returned after 10m window, got found=%v err=%v", foundExpired, err)
	}

	// Concurrent atomic claim: only 1 caller wins.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, cErr := repo.ClaimAwaitingClue(ctx, second.ID, now); cErr == nil && ok {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 ClaimAwaitingClue winner, got %d", winners.Load())
	}

	// PruneExpiredAwaitingClues marks old pending clues as expired.
	third, err := repo.UpsertAwaitingClue(ctx, store.AwaitingClue{
		Channel:         "dingtalk",
		ThreadID:        "cid_clue_prune",
		ActorID:         "u_prune",
		AgentName:       "assistant",
		OriginalIntent:  "triage",
		OriginalText:    "stuck",
		QuestionSummary: "stuck",
	})
	if err != nil {
		t.Fatalf("UpsertAwaitingClue 3 failed: %v", err)
	}
	pruned, err := repo.PruneExpiredAwaitingClues(ctx, now.Add(store.DefaultAwaitingClueTTL+2*time.Minute))
	if err != nil || pruned < 1 {
		t.Fatalf("expected >=1 pruned awaiting_clue, got pruned=%d err=%v", pruned, err)
	}
	if _, claimedPruned, err := repo.ClaimAwaitingClue(ctx, third.ID, now); err != nil || claimedPruned {
		t.Fatalf("expected pruned clue not claimable, got claimed=%v err=%v", claimedPruned, err)
	}
}

func testTasksAndAuditFTSConformance(ctx context.Context, t *testing.T, repo store.Repository, fts store.TaskAuditSearchStore) {
	t.Helper()
	tHTTP, err := repo.CreateTask(ctx, "Fix HTTP-502 upstream gateway timeout", "sre-bot", store.TaskStatusOpen, "feishu", "ext-fts-1", "req-fts-1")
	if err != nil {
		t.Fatalf("CreateTask HTTP-502 failed: %v", err)
	}
	tCJK, err := repo.CreateTask(ctx, "排查数据库连接池耗尽告警", "dba-bot", store.TaskStatusOpen, "dingtalk", "ext-fts-2", "req-fts-2")
	if err != nil {
		t.Fatalf("CreateTask CJK failed: %v", err)
	}
	if err := repo.UpdateTaskStatus(ctx, tHTTP.ID, store.TaskStatusPROpen, "edge-proxy", 88, "https://forge.example/pr/88", ""); err != nil {
		t.Fatalf("UpdateTaskStatus failed: %v", err)
	}
	if _, err := repo.UpdateTask(ctx, tCJK.ID, store.TaskPatch{Repo: "billing-db", Status: store.TaskStatusMerged}); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}

	// Hyphenated error token + FTS operator injection safety.
	taskHits, err := fts.SearchTasksFTS(ctx, `AND OR NOT NEAR (HTTP-502) title:gateway*`, store.TaskSearchFilter{Limit: 10})
	if err != nil || len(taskHits) == 0 || taskHits[0].Task.ID != tHTTP.ID || taskHits[0].Score <= 0 {
		t.Fatalf("expected SearchTasksFTS to match %s with positive score, got %+v err=%v", tHTTP.ID, taskHits, err)
	}
	// Updated repo metadata must be reflected in tasks_fts.
	repoHits, err := fts.SearchTasksFTS(ctx, "edge-proxy", store.TaskSearchFilter{Status: store.TaskStatusPROpen, Repo: "edge-proxy", Limit: 5})
	if err != nil || len(repoHits) != 1 || repoHits[0].Task.ID != tHTTP.ID {
		t.Fatalf("expected repo filter match for %s after UpdateTaskStatus, got %+v err=%v", tHTTP.ID, repoHits, err)
	}
	// CJK phrase search.
	cjkHits, err := fts.SearchTasksFTS(ctx, "数据库连接池", store.TaskSearchFilter{Limit: 5})
	if err != nil || len(cjkHits) == 0 || cjkHits[0].Task.ID != tCJK.ID {
		t.Fatalf("expected CJK task search match %s, got %+v err=%v", tCJK.ID, cjkHits, err)
	}
	// Punctuation-only query must return empty slice without error.
	punctHits, err := fts.SearchTasksFTS(ctx, "--- : * () ???", store.TaskSearchFilter{Limit: 5})
	if err != nil || len(punctHits) != 0 {
		t.Fatalf("expected empty result on punctuation-only task search, got %+v err=%v", punctHits, err)
	}

	// Audit FTS search with error signature & filter.
	if err := repo.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-fts-audit-1",
		Actor:     "sre-bot",
		Action:    "executor.run",
		Target:    tHTTP.ID,
		Status:    "error",
		Summary:   "upstream ERR_CONNECTION_RESET on HTTP-502 retry_budget exhausted",
	}); err != nil {
		t.Fatalf("RecordAudit failed: %v", err)
	}
	auditHits, err := fts.SearchAuditsFTS(ctx, "ERR_CONNECTION_RESET HTTP-502", store.AuditSearchFilter{Action: "executor.run", Limit: 10})
	if err != nil || len(auditHits) == 0 || auditHits[0].Audit.Target != tHTTP.ID || auditHits[0].Score <= 0 {
		t.Fatalf("expected SearchAuditsFTS match for %s, got %+v err=%v", tHTTP.ID, auditHits, err)
	}
	punctAudits, err := fts.SearchAuditsFTS(ctx, "/// *** ---", store.AuditSearchFilter{Limit: 5})
	if err != nil || len(punctAudits) != 0 {
		t.Fatalf("expected empty result on punctuation-only audit search, got %+v err=%v", punctAudits, err)
	}
}

func testThreadSubscriptionsConformance(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()

	// Invalid role must fail with ErrParamInvalid.
	if _, err := repo.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:  "feishu",
		ThreadID: "oc_sub_1",
		TaskID:   "T-SUB-1",
		Role:     "admin",
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid role, got %v", err)
	}

	// Empty role defaults to owner; upsert is idempotent.
	ownerSub, err := repo.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_sub_1",
		TaskID:    "T-SUB-1",
		AgentName: "triage",
	})
	if err != nil || ownerSub.Role != store.ThreadSubscriptionRoleOwner || ownerSub.StoppedByHuman {
		t.Fatalf("unexpected UpsertThreadSubscription owner result: %+v err=%v", ownerSub, err)
	}

	ctxSub, err := repo.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   "feishu",
		ThreadID:  "oc_sub_ctx",
		TaskID:    "T-SUB-1",
		Role:      store.ThreadSubscriptionRoleContextOnly,
		AgentName: "triage",
	})
	if err != nil || ctxSub.Role != store.ThreadSubscriptionRoleContextOnly {
		t.Fatalf("unexpected UpsertThreadSubscription context_only result: %+v err=%v", ctxSub, err)
	}

	got, found, err := repo.GetThreadSubscription(ctx, "feishu", "oc_sub_1", "T-SUB-1")
	if err != nil || !found || got.AgentName != "triage" {
		t.Fatalf("GetThreadSubscription failed: got=%+v found=%v err=%v", got, found, err)
	}

	byTask, err := repo.ListThreadSubscriptionsByTask(ctx, "T-SUB-1")
	if err != nil || len(byTask) != 2 {
		t.Fatalf("expected 2 subscriptions for T-SUB-1, got %+v err=%v", byTask, err)
	}

	// Permanent /stop revocation sets stopped_by_human=true and survives subsequent upserts and deletes.
	stoppedCount, err := repo.StopThreadSubscriptions(ctx, "feishu", "oc_sub_1", "")
	if err != nil || stoppedCount != 1 {
		t.Fatalf("StopThreadSubscriptions failed: count=%d err=%v", stoppedCount, err)
	}
	reupserted, err := repo.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:        "feishu",
		ThreadID:       "oc_sub_1",
		TaskID:         "T-SUB-1",
		Role:           store.ThreadSubscriptionRoleOwner,
		AgentName:      "triage",
		StoppedByHuman: false,
	})
	if err != nil || !reupserted.StoppedByHuman {
		t.Fatalf("expected stopped_by_human=true to remain permanent across upserts, got %+v err=%v", reupserted, err)
	}

	// DeleteThreadSubscription must preserve stopped_by_human=true rows while deleting active ones.
	delStopped, err := repo.DeleteThreadSubscription(ctx, "feishu", "oc_sub_1", "T-SUB-1")
	if err != nil || delStopped != 0 {
		t.Fatalf("expected DeleteThreadSubscription not to erase stopped row, got del=%d err=%v", delStopped, err)
	}
	delCtx, err := repo.DeleteThreadSubscription(ctx, "feishu", "oc_sub_ctx", "")
	if err != nil || delCtx != 1 {
		t.Fatalf("expected DeleteThreadSubscription to remove active context_only row, got del=%d err=%v", delCtx, err)
	}
	remainingCtx, err := repo.ListThreadSubscriptions(ctx, "feishu", "oc_sub_ctx")
	if err != nil || len(remainingCtx) != 0 {
		t.Fatalf("expected 0 remaining subs in oc_sub_ctx, got %+v err=%v", remainingCtx, err)
	}

	// Concurrent upserts & reads under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tid := fmt.Sprintf("T-RACE-%d", idx%2)
			_, _ = repo.UpsertThreadSubscription(ctx, store.ThreadSubscription{
				Channel:   "dingtalk",
				ThreadID:  "cid_sub_race",
				TaskID:    tid,
				Role:      store.ThreadSubscriptionRoleOwner,
				AgentName: "ops",
			})
			_, _ = repo.ListThreadSubscriptions(ctx, "dingtalk", "cid_sub_race")
		}(i)
	}
	wg.Wait()
}

func testMandateSnapshotAndPauseConformance(ctx context.Context, t *testing.T, repo store.Repository) {
	t.Helper()
	pauseRepo, ok := repo.(store.PauseLifecycleStore)
	if !ok {
		return
	}
	expRepo, hasExp := repo.(store.DeadlineExpiryStore)

	const polConf1 = "pol-conf1"
	base := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	task, err := repo.CreateTask(ctx, "Conformance mandate task", "coder", store.TaskStatusInProgress, "feishu", "ext-conf-1", "req-conf-mp")
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	dl := store.FormatTimestampFlexible(base.Add(10 * time.Minute))
	task, err = repo.UpdateTask(ctx, task.ID, store.TaskPatch{
		PolicyVersion:    polConf1,
		MandateBasisJSON: `{"policy_version":"` + polConf1 + `","actor_id":"alice"}`,
		DeadlineAt:       &dl,
	})
	if err != nil || task.PolicyVersion != polConf1 || task.DeadlineAt != dl {
		t.Fatalf("UpdateTask mandate snapshot failed: %+v err=%v", task, err)
	}
	// Immutable snapshot cannot be overwritten.
	task2, err := repo.UpdateTask(ctx, task.ID, store.TaskPatch{
		PolicyVersion:    "pol-conf2",
		MandateBasisJSON: `{"policy_version":"pol-conf2"}`,
	})
	if err != nil || task2.PolicyVersion != polConf1 {
		t.Fatalf("expected immutable policy_version preserved, got %+v err=%v", task2, err)
	}

	apr, err := repo.CreateApproval(ctx, store.Approval{
		Kind:             store.ApprovalKindTaskDispatch,
		TargetAgent:      "coder",
		Subject:          "Conformance approval",
		PayloadJSON:      `{"task_id":"` + task.ID + `","prompt":"check"}`,
		PolicyVersion:    polConf1,
		MandateBasisJSON: `{"policy_version":"` + polConf1 + `"}`,
		ExpiresAt:        dl,
	})
	if err != nil || apr.PolicyVersion != polConf1 || apr.ExpiresAt != dl {
		t.Fatalf("CreateApproval mandate snapshot failed: %+v err=%v", apr, err)
	}

	if _, err := pauseRepo.SetPausedAt(ctx, true, "tester", base.Add(2*time.Minute)); err != nil {
		t.Fatalf("SetPausedAt(true) failed: %v", err)
	}
	if hasExp {
		if n, err := expRepo.ExpireOverdueTasks(ctx, base.Add(20*time.Minute)); err != nil || n != 0 {
			t.Fatalf("expected 0 expired tasks while paused, got %d err=%v", n, err)
		}
		if n, err := expRepo.ExpireOverdueApprovals(ctx, base.Add(20*time.Minute)); err != nil || n != 0 {
			t.Fatalf("expected 0 expired approvals while paused, got %d err=%v", n, err)
		}
	}
	if _, err := pauseRepo.SetPausedAt(ctx, false, "tester", base.Add(7*time.Minute)); err != nil {
		t.Fatalf("SetPausedAt(false) failed: %v", err)
	}

	wantShifted := store.FormatTimestampFlexible(base.Add(15 * time.Minute))
	gotTask, err := repo.GetTask(ctx, task.ID)
	if err != nil || gotTask.DeadlineAt != wantShifted || gotTask.PauseAccumulatedMS != 300000 {
		t.Fatalf("unexpected task after resume shift: %+v err=%v", gotTask, err)
	}
	gotApr, err := repo.GetApproval(ctx, apr.ID)
	if err != nil || gotApr.ExpiresAt != wantShifted || gotApr.PauseAccumulatedMS != 300000 {
		t.Fatalf("unexpected approval after resume shift: %+v err=%v", gotApr, err)
	}
}

func testApprovalAllowRulesConformance(ctx context.Context, t *testing.T, ruleStore store.ApprovalAllowRuleStore) {
	t.Helper()
	if _, err := ruleStore.CreateApprovalAllowRule(ctx, store.ApprovalAllowRule{
		Agent:      "ops",
		ActionKind: sdk.ApprovalKindTaskDispatch,
		MaxRisk:    sdk.ApprovalRiskHigh,
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for high-risk allow rule, got %v", err)
	}
	now := time.Now().UTC()
	created, err := ruleStore.CreateApprovalAllowRule(ctx, store.ApprovalAllowRule{
		Agent:            "ops",
		ActionKind:       sdk.ApprovalKindToolApproval,
		ToolPattern:      "node__git_fetch",
		MaxRisk:          sdk.ApprovalRiskLow,
		CreatedBy:        "tester",
		SourceApprovalID: "APR-CONF-1",
		ExpiresAt:        now.Add(1 * time.Hour).Format(time.RFC3339),
	})
	if err != nil || created.ID == "" {
		t.Fatalf("CreateApprovalAllowRule failed: %+v err=%v", created, err)
	}
	if got, ok, err := ruleStore.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskLow, now); err != nil || !ok || got.ID != created.ID {
		t.Fatalf("expected match for %s, got %+v ok=%v err=%v", created.ID, got, ok, err)
	}
	if _, err := ruleStore.RevokeApprovalAllowRule(ctx, created.ID, "tester"); err != nil {
		t.Fatalf("RevokeApprovalAllowRule failed: %v", err)
	}
	if _, ok, err := ruleStore.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskLow, now); err != nil || ok {
		t.Fatalf("expected no match after revoke, ok=%v err=%v", ok, err)
	}
}

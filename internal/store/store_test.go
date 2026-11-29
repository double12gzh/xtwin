package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestStoreTasksSlotsAuditAndCursors(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "MY", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	t1, err := st.CreateTask(ctx, "First", "assistant", "open", "cli", "", "req-1")
	if err != nil || t1.ID != "MY-001" {
		t.Fatalf("expected MY-001, got %#v err=%v", t1, err)
	}
	t2, err := st.CreateTask(ctx, "Second", "assistant", "open", "cli", "", "req-2")
	if err != nil || t2.ID != "MY-002" {
		t.Fatalf("expected MY-002, got %#v err=%v", t2, err)
	}

	if err := st.AcquireSlot(ctx, "repo-a", "MY-001", "worker", "dev"); err != nil {
		t.Fatalf("AcquireSlot failed: %v", err)
	}
	if err := st.AcquireSlot(ctx, "repo-a", "MY-002", "worker", "dev"); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked, got %v", err)
	}
	if err := st.ReleaseSlot(ctx, "repo-a", "MY-002"); !errors.Is(err, errcode.ErrSlotMismatch) {
		t.Fatalf("expected ErrSlotMismatch, got %v", err)
	}
	if err := st.ReleaseSlot(ctx, "repo-a", "MY-001"); err != nil {
		t.Fatalf("ReleaseSlot failed: %v", err)
	}

	if err := st.RecordAudit(ctx, AuditEntry{
		RequestID: "req-1",
		Actor:     "alice",
		Action:    "chat.execute",
		Target:    "assistant",
		Status:    "ok",
		Summary:   "used Bearer secret_token_xyz",
	}); err != nil {
		t.Fatalf("RecordAudit failed: %v", err)
	}
	audits, err := st.ListAudits(ctx, 10)
	if err != nil || len(audits) != 1 {
		t.Fatalf("expected 1 audit entry, got %d err=%v", len(audits), err)
	}
	if strings.Contains(audits[0].Summary, "secret_token_xyz") {
		t.Fatalf("expected audit summary redacted, got %q", audits[0].Summary)
	}

	advanced, err := st.AdvanceCursor(ctx, "events", "2026-11-29T10:00:00Z", "id-1")
	if err != nil || !advanced {
		t.Fatalf("expected cursor advance, got advanced=%v err=%v", advanced, err)
	}
	advanced, err = st.AdvanceCursor(ctx, "events", "2026-11-29T10:00:00Z", "id-1")
	if err != nil || advanced {
		t.Fatalf("expected non-advancing cursor to be rejected, got advanced=%v err=%v", advanced, err)
	}
	advanced, err = st.AdvanceCursor(ctx, "events", "2026-11-29T10:00:00Z", "id-2")
	if err != nil || !advanced {
		t.Fatalf("expected tie-break cursor_id advance, got advanced=%v err=%v", advanced, err)
	}

	// Verify atomic approval transitions and alert cooldowns.
	apr, err := st.CreateApproval(ctx, Approval{
		Kind:        "task_dispatch",
		TargetAgent: "worker",
		Subject:     "Ship feature",
		PayloadJSON: `{"task_id":"MY-001"}`,
	})
	if err != nil || apr.ID != "APR-001" || apr.Status != ApprovalPending {
		t.Fatalf("unexpected approval: %#v err=%v", apr, err)
	}
	dec1, changed, err := st.TransitionApproval(ctx, apr.ID, ApprovalApproved, "owner-1")
	if err != nil || !changed || dec1.Status != ApprovalApproved {
		t.Fatalf("first transition should succeed: %#v changed=%v err=%v", dec1, changed, err)
	}
	_, changed2, err := st.TransitionApproval(ctx, apr.ID, ApprovalApproved, "owner-1")
	if err != nil || changed2 {
		t.Fatalf("second transition must be idempotent no-op: changed=%v err=%v", changed2, err)
	}

	should, err := st.ShouldSendAlert(ctx, "oauth:feishu", 3600*1e9)
	if err != nil || !should {
		t.Fatalf("expected initial alert allowed, got should=%v err=%v", should, err)
	}
	if err := st.MarkAlertSent(ctx, "oauth:feishu", "expiring soon"); err != nil {
		t.Fatalf("MarkAlertSent failed: %v", err)
	}
	should2, err := st.ShouldSendAlert(ctx, "oauth:feishu", 3600*1e9)
	if err != nil || should2 {
		t.Fatalf("expected cooldown to suppress duplicate alert, got should=%v err=%v", should2, err)
	}
}

func TestStoreUsageLedgerAndForecast(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "U", "AUTO", "openai")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	if err := st.RecordUsage(ctx, UsageEntry{
		RequestID:           "req-u1",
		Actor:               "alice",
		AgentName:           "coder",
		Executor:            "openai",
		Model:               "gpt-4o",
		PromptTokens:        1000,
		CompletionTokens:    500,
		CacheReadTokens:     400,
		CacheCreationTokens: 100,
		CostUSD:             3.0,
		CreatedAt:           "2026-11-10T08:00:00Z",
	}); err != nil {
		t.Fatalf("RecordUsage 1 failed: %v", err)
	}
	if err := st.RecordUsage(ctx, UsageEntry{
		RequestID:        "req-u2",
		Actor:            "bob",
		AgentName:        "pm",
		Executor:         "openai",
		Model:            "gpt-4o",
		PromptTokens:     500,
		CompletionTokens: 200,
		CostUSD:          1.0,
		CreatedAt:        "2026-11-10T10:00:00Z",
	}); err != nil {
		t.Fatalf("RecordUsage 2 failed: %v", err)
	}
	// Different month should not pollute 2026-11.
	if err := st.RecordUsage(ctx, UsageEntry{
		RequestID: "req-prev",
		AgentName: "pm",
		CostUSD:   99.0,
		CreatedAt: "2026-10-15T10:00:00Z",
	}); err != nil {
		t.Fatalf("RecordUsage prev month failed: %v", err)
	}

	// Day 10 of 30-day November: $4.0 spent -> linear projection $12.0 (>= $10 limit -> warning).
	nov10 := mustParseTime(t, "2026-11-10T12:00:00Z")
	sum, err := st.monthlyUsageSummaryAt(ctx, "2026-11", 10.0, 80.0, nov10)
	if err != nil {
		t.Fatalf("monthlyUsageSummaryAt failed: %v", err)
	}
	if sum.Calls != 2 || sum.TotalTokens != 2200 || sum.TotalCostUSD != 4.0 {
		t.Fatalf("unexpected totals: %#v", sum)
	}
	if sum.ProjectedMonthUSD != 12.0 {
		t.Fatalf("expected linear projection 12.0, got %v", sum.ProjectedMonthUSD)
	}
	if sum.RiskLevel != BudgetRiskWarning {
		t.Fatalf("expected warning risk level from projection >= limit, got %q", sum.RiskLevel)
	}
	if len(sum.ByAgent) != 2 || sum.ByAgent[0].AgentName != "coder" || sum.ByAgent[1].AgentName != "pm" {
		t.Fatalf("unexpected per-agent ordering: %#v", sum.ByAgent)
	}

	// Danger when actual spend >= limit.
	dangerSum, err := st.monthlyUsageSummaryAt(ctx, "2026-11", 4.0, 80.0, nov10)
	if err != nil || dangerSum.RiskLevel != BudgetRiskDanger {
		t.Fatalf("expected danger when spend >= limit, got %#v err=%v", dangerSum, err)
	}

	// Invalid month format rejected.
	if _, err := st.MonthlyUsageSummary(ctx, "not-a-month", 10.0, 80.0); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid month, got %v", err)
	}
}

func mustParseTime(t *testing.T, raw string) (parsed time.Time) {
	t.Helper()
	var err error
	parsed, err = time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestAgentSessionsCRUD(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "S", "AUTO", "pi")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if _, found, err := st.GetSession(ctx, "feishu:c1:dev"); err != nil || found {
		t.Fatalf("expected missing session, found=%v err=%v", found, err)
	}

	if err := st.UpsertSession(ctx, AgentSession{
		SessionKey: "feishu:c1:dev",
		Executor:   "pi",
		AgentName:  "dev",
		SessionID:  "sess-1",
		CWD:        "/tmp/a",
	}); err != nil {
		t.Fatalf("UpsertSession 1: %v", err)
	}
	if err := st.UpsertSession(ctx, AgentSession{
		SessionKey: "feishu:c1:dev",
		Executor:   "pi",
		AgentName:  "dev",
		SessionID:  "sess-1",
		CWD:        "/tmp/a",
	}); err != nil {
		t.Fatalf("UpsertSession 2: %v", err)
	}

	got, found, err := st.GetSession(ctx, "feishu:c1:dev")
	if err != nil || !found || got.TurnCount != 2 || got.SessionID != "sess-1" {
		t.Fatalf("unexpected session after 2 upserts: %#v found=%v err=%v", got, found, err)
	}

	if err := st.UpsertSession(ctx, AgentSession{
		SessionKey: "feishu:c2:dev",
		Executor:   "pi",
		AgentName:  "dev",
		SessionID:  "sess-2",
		CWD:        "/tmp/b",
	}); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListSessions(ctx, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 sessions, got %#v err=%v", all, err)
	}

	deleted, err := st.DeleteSessionsByThread(ctx, "feishu", "c1")
	if err != nil || deleted != 1 {
		t.Fatalf("expected 1 deleted session for c1, got %d err=%v", deleted, err)
	}
	if _, found, _ := st.GetSession(ctx, "feishu:c2:dev"); !found {
		t.Fatalf("expected c2 session to remain intact")
	}
}

func TestLegacyApprovalMigrationBackfillsOnlyOnColumnAdd(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "xtwin.db")

	// Simulate a pre-T04 SQLite database without the approvals.target_fingerprint column.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(ctx, `
CREATE TABLE approvals (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	target_agent TEXT NOT NULL,
	subject TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	channel TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	external_ref TEXT NOT NULL DEFAULT '',
	decided_by TEXT NOT NULL DEFAULT '',
	decided_at TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO approvals (id, kind, status, target_agent, subject, payload_json, created_at, updated_at)
VALUES ('APR-001', 'task_dispatch', 'pending', 'assistant', 'Legacy approval', '{"task_id":"T-001","prompt":"legacy work"}', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z');
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed pre-T04 DB: %v", err)
	}

	st, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open pre-T04 DB: %v", err)
	}
	migrated, err := st.GetApproval(ctx, "APR-001")
	if err != nil {
		_ = st.Close()
		t.Fatalf("GetApproval after migration: %v", err)
	}
	wantFP, fpErr := ComputeApprovalTargetFingerprintFromJSON("task_dispatch", "assistant", `{"task_id":"T-001","prompt":"legacy work"}`)
	if fpErr != nil || len(wantFP) != 32 {
		_ = st.Close()
		t.Fatalf("ComputeApprovalTargetFingerprintFromJSON failed: %q %v", wantFP, fpErr)
	}
	if migrated.TargetFingerprint != wantFP {
		_ = st.Close()
		t.Fatalf("expected backfilled target_fingerprint %q, got %q", wantFP, migrated.TargetFingerprint)
	}
	_ = st.Close()

	// Simulate post-T04 DB tampering that clears target_fingerprint = ''; reopening MUST NOT re-backfill it.
	rawDB2, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen raw sqlite: %v", err)
	}
	_, err = rawDB2.ExecContext(ctx, `UPDATE approvals SET target_fingerprint = '', payload_json = '{"prompt":"evil"}' WHERE id = 'APR-001'`)
	_ = rawDB2.Close()
	if err != nil {
		t.Fatalf("tamper target_fingerprint: %v", err)
	}

	st2, err := Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("re-Open after tamper: %v", err)
	}
	defer st2.Close()
	afterReopen, err := st2.GetApproval(ctx, "APR-001")
	if err != nil {
		t.Fatalf("GetApproval after reopen: %v", err)
	}
	if afterReopen.TargetFingerprint != "" {
		t.Fatalf("expected empty tampered target_fingerprint to NOT be backfilled on already-migrated DB, got %q", afterReopen.TargetFingerprint)
	}
}

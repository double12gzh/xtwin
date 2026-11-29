package store

import (
	"context"
	"errors"
	"strings"
	"testing"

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

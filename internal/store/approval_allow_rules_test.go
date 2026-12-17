package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestApprovalAllowRulesCRUDMatchExpiryRevokeAndGuards(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// 1. Hard-reject high/critical risks and forbidden kinds/patterns.
	badRules := []ApprovalAllowRule{
		{Agent: "ops", ActionKind: sdk.ApprovalKindTaskDispatch, MaxRisk: sdk.ApprovalRiskHigh},
		{Agent: "ops", ActionKind: sdk.ApprovalKindTaskDispatch, MaxRisk: sdk.ApprovalRiskCritical},
		{Agent: "ops", ActionKind: sdk.ApprovalKindDraftReply, MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: "deploy", MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: "release", MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: "delete", MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: "gate_change", MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: sdk.ApprovalKindToolApproval, ToolPattern: "*", MaxRisk: sdk.ApprovalRiskLow},
		{Agent: "ops", ActionKind: sdk.ApprovalKindToolApproval, ToolPattern: "mcp__delete_file", MaxRisk: sdk.ApprovalRiskLow},
	}
	for i, bad := range badRules {
		if _, err := st.CreateApprovalAllowRule(ctx, bad); !errors.Is(err, errcode.ErrSecurityHighRisk) {
			t.Fatalf("case %d: expected ErrSecurityHighRisk for %+v, got %v", i, bad, err)
		}
	}

	// 2. Create scoped low-risk tool rule + medium-risk task rule with expiry.
	now := time.Now().UTC()
	toolRule, err := st.CreateApprovalAllowRule(ctx, ApprovalAllowRule{
		Agent:            "ops",
		ActionKind:       sdk.ApprovalKindToolApproval,
		ToolPattern:      "node__git_*",
		MaxRisk:          sdk.ApprovalRiskLow,
		CreatedBy:        "owner-1",
		SourceApprovalID: "APR-001",
		ExpiresAt:        now.Add(1 * time.Hour).Format(time.RFC3339),
	})
	if err != nil || toolRule.ID == "" {
		t.Fatalf("CreateApprovalAllowRule(tool) failed: rule=%+v err=%v", toolRule, err)
	}

	taskRule, err := st.CreateApprovalAllowRule(ctx, ApprovalAllowRule{
		Agent:            "assistant",
		ActionKind:       sdk.ApprovalKindTaskDispatch,
		MaxRisk:          sdk.ApprovalRiskMedium,
		CreatedBy:        "owner-1",
		SourceApprovalID: "APR-002",
	})
	if err != nil || taskRule.ID == "" {
		t.Fatalf("CreateApprovalAllowRule(task) failed: rule=%+v err=%v", taskRule, err)
	}

	// 3. List active rules.
	active, err := st.ListApprovalAllowRules(ctx, false, 50)
	if err != nil || len(active) != 2 {
		t.Fatalf("expected 2 active rules, got %+v err=%v", active, err)
	}

	// 4. Match checks: risk tier, tool pattern, agent scope, expiry.
	matched, ok, err := st.MatchApprovalAllowRule(ctx, "OPS", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskLow, now)
	if err != nil || !ok || matched.ID != toolRule.ID {
		t.Fatalf("expected toolRule match, got matched=%+v ok=%v err=%v", matched, ok, err)
	}
	// Medium risk must NOT match a max_risk=low rule.
	if _, ok, err := st.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskMedium, now); err != nil || ok {
		t.Fatalf("medium risk must not match low-only rule: ok=%v err=%v", ok, err)
	}
	// High risk must NEVER match any rule.
	if _, ok, err := st.MatchApprovalAllowRule(ctx, "assistant", sdk.ApprovalKindTaskDispatch, "", sdk.ApprovalRiskHigh, now); err != nil || ok {
		t.Fatalf("high risk must never match any rule: ok=%v err=%v", ok, err)
	}
	// Medium-risk task rule covers both low and medium risk for assistant.
	if got, ok, err := st.MatchApprovalAllowRule(ctx, "assistant", sdk.ApprovalKindTaskDispatch, "", sdk.ApprovalRiskLow, now); err != nil || !ok || got.ID != taskRule.ID {
		t.Fatalf("expected taskRule to match low risk, got=%+v ok=%v err=%v", got, ok, err)
	}
	// Expired rule must NOT match after ExpiresAt.
	if _, ok, err := st.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskLow, now.Add(2*time.Hour)); err != nil || ok {
		t.Fatalf("expired rule must not match: ok=%v err=%v", ok, err)
	}

	// 5. Revoke immediately disables matching and hides from active list.
	revoked, err := st.RevokeApprovalAllowRule(ctx, toolRule.ID, "owner-1")
	if err != nil || revoked.RevokedAt == "" {
		t.Fatalf("RevokeApprovalAllowRule failed: revoked=%+v err=%v", revoked, err)
	}
	if _, ok, err := st.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, "node__git_fetch", sdk.ApprovalRiskLow, now); err != nil || ok {
		t.Fatalf("revoked rule must not match: ok=%v err=%v", ok, err)
	}
	activeAfter, err := st.ListApprovalAllowRules(ctx, false, 50)
	if err != nil || len(activeAfter) != 1 || activeAfter[0].ID != taskRule.ID {
		t.Fatalf("expected 1 active rule after revoke, got %+v err=%v", activeAfter, err)
	}
	allAfter, err := st.ListApprovalAllowRules(ctx, true, 50)
	if err != nil || len(allAfter) != 2 {
		t.Fatalf("expected 2 total rules including revoked, got %+v err=%v", allAfter, err)
	}

	// Unknown ID returns ErrTaskNotFound.
	if _, err := st.RevokeApprovalAllowRule(ctx, "ALR-missing", "owner-1"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for unknown rule ID, got %v", err)
	}
}

func TestApprovalAllowRulesConcurrentRaceClean(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rule, createErr := st.CreateApprovalAllowRule(ctx, ApprovalAllowRule{
				Agent:            "ops",
				ActionKind:       sdk.ApprovalKindToolApproval,
				ToolPattern:      fmt.Sprintf("node__git_status_%d", idx),
				MaxRisk:          sdk.ApprovalRiskLow,
				CreatedBy:        "owner-1",
				SourceApprovalID: fmt.Sprintf("APR-%03d", idx+1),
			})
			if createErr != nil {
				errs <- createErr
				return
			}
			if _, ok, matchErr := st.MatchApprovalAllowRule(ctx, "ops", sdk.ApprovalKindToolApproval, rule.ToolPattern, sdk.ApprovalRiskLow, time.Now().UTC()); matchErr != nil || !ok {
				errs <- fmt.Errorf("expected match for %s: ok=%v err=%w", rule.ID, ok, matchErr)
				return
			}
			if _, listErr := st.ListApprovalAllowRules(ctx, false, 50); listErr != nil {
				errs <- listErr
				return
			}
			if _, revErr := st.RevokeApprovalAllowRule(ctx, rule.ID, "owner-1"); revErr != nil {
				errs <- revErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent approval_allow_rules error: %v", err)
	}
}

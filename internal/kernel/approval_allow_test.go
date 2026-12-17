package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestApprovalAllowSimilarTaskDispatchLifecycleAndRevocation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: t.TempDir(),
		Workspace:     config.WorkspaceConfig{Name: "allow-task-test", TaskIDPrefix: "T", DataDir: t.TempDir()},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}, OwnerDMThreadID: "dm:owner-1"},
		Roles:         config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}

	ch := &e2eInteractiveChannel{name: "feishu"}
	reg := sdk.NewRegistry()
	reg.RegisterChannel(ch)
	host, err := pluginhost.Load(cfg, reg, builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)

	// 1. First low-risk request under ALL_MANUAL queues manual approval with AllowSimilarEligible=true.
	res1, err1 := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-allow-1",
		Channel:  "feishu",
		ThreadID: "th-1",
		ActorID:  "member-1",
		Text:     "/ask check service status",
	})
	if !errors.Is(err1, errcode.ErrGateBlocked) || res1.Approval == nil {
		t.Fatalf("expected queued approval for first request, got res=%+v err=%v", res1, err1)
	}
	cards := ch.capturedCards()
	if len(cards) != 1 || !cards[0].AllowSimilarEligible {
		t.Fatalf("expected delivered card with AllowSimilarEligible=true, got %+v", cards)
	}
	view := sdk.BuildApprovalCardView(cards[0])
	if !view.AllowSimilarEligible {
		t.Fatalf("expected BuildApprovalCardView AllowSimilarEligible=true, got %+v", view)
	}

	// 2. Owner chooses approve_similar -> executes approval and persists scoped allow rule.
	out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res1.Approval.ID,
		Action:     sdk.ApprovalActionApproveSimilar,
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if actErr != nil || out.Status != store.ApprovalApproved {
		t.Fatalf("HandleAction(approve_similar) failed: out=%+v err=%v", out, actErr)
	}
	rules, listErr := st.ListApprovalAllowRules(ctx, false, 50)
	if listErr != nil || len(rules) != 1 {
		t.Fatalf("expected 1 persisted allow rule, got %+v err=%v", rules, listErr)
	}
	rule := rules[0]
	if rule.Agent != "assistant" || rule.ActionKind != store.ApprovalKindTaskDispatch || rule.MaxRisk != sdk.ApprovalRiskLow || rule.SourceApprovalID != res1.Approval.ID {
		t.Fatalf("unexpected persisted allow rule: %+v", rule)
	}

	// 3. Second matching low-risk request auto-approves cleanly and records audit citing rule_id.
	res2, err2 := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-allow-2",
		Channel:  "feishu",
		ThreadID: "th-1",
		ActorID:  "member-1",
		Text:     "/ask inspect service health",
	})
	if err2 != nil || res2.Status != "ok" || res2.Approval != nil {
		t.Fatalf("expected second low-risk request to auto-approve, got res=%+v err=%v", res2, err2)
	}
	audits, audErr := st.QueryAudits(ctx, store.AuditFilter{Action: auditActionApprovalAutoAllowed, Limit: 10})
	if audErr != nil || len(audits) != 1 || !strings.Contains(audits[0].Summary, "rule_id="+rule.ID) {
		t.Fatalf("expected auto_allowed audit citing rule_id=%s, got %+v err=%v", rule.ID, audits, audErr)
	}

	// 4. High-risk deploy request on the SAME agent must NEVER auto-approve and NEVER expose AllowSimilarEligible.
	resHigh, errHigh := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-allow-high",
		Channel:  "feishu",
		ThreadID: "th-1",
		ActorID:  "member-1",
		Text:     "/ask deploy production cluster now",
	})
	if !errors.Is(errHigh, errcode.ErrGateBlocked) || resHigh.Approval == nil {
		t.Fatalf("expected high-risk deploy to require manual approval, got res=%+v err=%v", resHigh, errHigh)
	}
	cardsAfterHigh := ch.capturedCards()
	highCard := cardsAfterHigh[len(cardsAfterHigh)-1]
	if highCard.AllowSimilarEligible || sdk.BuildApprovalCardView(highCard).AllowSimilarEligible {
		t.Fatalf("high-risk deploy card must NEVER expose AllowSimilarEligible: %+v", highCard)
	}
	if _, rejErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: resHigh.Approval.ID,
		Action:     sdk.ApprovalActionApproveSimilar,
		ActorID:    "owner-1",
		Channel:    "feishu",
	}); !errors.Is(rejErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk when approve_similar invoked on high-risk approval, got %v", rejErr)
	}
	highPersisted, _ := st.GetApproval(ctx, resHigh.Approval.ID)
	if highPersisted.Status != store.ApprovalPending {
		t.Fatalf("rejected approve_similar must leave high-risk approval pending, got %+v", highPersisted)
	}

	// 5. Revoking the rule writes audit log and re-enables manual approval on the next low-risk request.
	revoked, revErr := eng.RevokeApprovalAllowRule(ctx, rule.ID, "owner-1")
	if revErr != nil || revoked.RevokedAt == "" {
		t.Fatalf("RevokeApprovalAllowRule failed: revoked=%+v err=%v", revoked, revErr)
	}
	revAudits, _ := st.QueryAudits(ctx, store.AuditFilter{Action: auditActionAllowRuleRevoke, Target: rule.ID, Limit: 5})
	if len(revAudits) != 1 {
		t.Fatalf("expected allow_rule_revoke audit entry, got %+v", revAudits)
	}
	res3, err3 := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-allow-3",
		Channel:  "feishu",
		ThreadID: "th-1",
		ActorID:  "member-1",
		Text:     "/ask check service status again",
	})
	if !errors.Is(err3, errcode.ErrGateBlocked) || res3.Approval == nil {
		t.Fatalf("expected manual approval immediately after rule revocation, got res=%+v err=%v", res3, err3)
	}
}

func TestApprovalAllowSimilarToolApprovalEndToEnd(t *testing.T) {
	ctx := context.Background()
	tools := &e2eToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "node", Name: "git_fetch", QualifiedName: "node__git_fetch"},
			{Server: "mcp", Name: "delete_file", QualifiedName: "mcp__delete_file"},
		},
	}

	var llmCalls atomic.Int32
	eng, st, ch := setupToolApprovalTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		round := llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch round {
		case 1, 3, 5:
			// Low-risk tool call: node__git_fetch
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-tool",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "tc-fetch",
							"type": "function",
							"function": map[string]any{
								"name":      "node__git_fetch",
								"arguments": `{"node":"dev-1","repo":"demo"}`,
							},
						}},
					},
				}},
			})
		case 2, 4, 6:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-done",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "Fetched demo repo."}}},
			})
		default:
			// Destructive high-risk tool call: mcp__delete_file
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-del",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "tc-del",
							"type": "function",
							"function": map[string]any{
								"name":      "mcp__delete_file",
								"arguments": `{"path":"data.db"}`,
							},
						}},
					},
				}},
			})
		}
	}, tools, []string{"node__*", "mcp__*"})

	// 1. First node__git_fetch call requires manual approval with AllowSimilarEligible=true.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-t-1",
		Channel:  "feishu",
		ThreadID: "th-t-1",
		ActorID:  "owner-1",
		Text:     "/ops fetch demo",
	})
	if err != nil || res1.Status != metricStatusPendingApproval || res1.Approval == nil {
		t.Fatalf("expected pending tool_approval, got res=%+v err=%v", res1, err)
	}
	cards := ch.capturedCards()
	if len(cards) != 1 || !cards[0].AllowSimilarEligible {
		t.Fatalf("expected tool_approval card AllowSimilarEligible=true, got %+v", cards)
	}

	// 2. Approve with approve_similar -> executes tool + creates scoped rule for node__git_fetch.
	out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res1.Approval.ID,
		Action:     sdk.ApprovalActionApproveSimilar,
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if actErr != nil || out.Status != store.ApprovalApproved {
		t.Fatalf("HandleAction(approve_similar) failed: out=%+v err=%v", out, actErr)
	}
	if tools.callCount() != 1 {
		t.Fatalf("expected 1 tool call after first approval, got %d", tools.callCount())
	}
	rules, _ := st.ListApprovalAllowRules(ctx, false, 20)
	if len(rules) != 1 || rules[0].ToolPattern != "node__git_fetch" || rules[0].MaxRisk != sdk.ApprovalRiskLow {
		t.Fatalf("unexpected tool allow rules: %+v", rules)
	}
	ruleID := rules[0].ID

	// 3. Second node__git_fetch call auto-approves with zero manual approval and cites rule_id in audit_logs!
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-t-2",
		Channel:  "feishu",
		ThreadID: "th-t-2",
		ActorID:  "owner-1",
		Text:     "/ops fetch demo again",
	})
	if err != nil || res2.Status != "ok" || res2.Approval != nil || res2.Reply != "Fetched demo repo." {
		t.Fatalf("expected second node__git_fetch to auto-approve seamlessly, got res=%+v err=%v", res2, err)
	}
	if tools.callCount() != 2 {
		t.Fatalf("expected 2 tool calls after auto-allow, got %d", tools.callCount())
	}
	autoAudits, _ := st.QueryAudits(ctx, store.AuditFilter{Action: auditActionApprovalAutoAllowed, Limit: 10})
	if len(autoAudits) != 1 || !strings.Contains(autoAudits[0].Summary, "rule_id="+ruleID) {
		t.Fatalf("expected auto_allowed audit citing rule_id=%s, got %+v", ruleID, autoAudits)
	}

	// 4. Revoke rule -> third node__git_fetch requires manual approval again!
	if _, revErr := eng.RevokeApprovalAllowRule(ctx, ruleID, "owner-1"); revErr != nil {
		t.Fatalf("RevokeApprovalAllowRule failed: %v", revErr)
	}
	res3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-t-3",
		Channel:  "feishu",
		ThreadID: "th-t-3",
		ActorID:  "owner-1",
		Text:     "/ops fetch demo third time",
	})
	if err != nil || res3.Status != metricStatusPendingApproval || res3.Approval == nil {
		t.Fatalf("expected manual approval after revoking rule, got res=%+v err=%v", res3, err)
	}

	// 5. Destructive tool mcp__delete_file NEVER exposes AllowSimilarEligible and hard-rejects approve_similar.
	llmCalls.Store(6) // next round = 7 -> mcp__delete_file
	resDel, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-t-del",
		Channel:  "feishu",
		ThreadID: "th-t-del",
		ActorID:  "owner-1",
		Text:     "/ops delete data.db",
	})
	if err != nil || resDel.Status != metricStatusPendingApproval || resDel.Approval == nil {
		t.Fatalf("expected pending approval for destructive tool, got res=%+v err=%v", resDel, err)
	}
	allCards := ch.capturedCards()
	delCard := allCards[len(allCards)-1]
	if delCard.AllowSimilarEligible || sdk.BuildApprovalCardView(delCard).AllowSimilarEligible {
		t.Fatalf("destructive tool card must NEVER expose AllowSimilarEligible: %+v", delCard)
	}
	if _, rejErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: resDel.Approval.ID,
		Action:     sdk.ApprovalActionApproveSimilar,
		ActorID:    "owner-1",
		Channel:    "feishu",
	}); !errors.Is(rejErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for approve_similar on destructive tool, got %v", rejErr)
	}
}

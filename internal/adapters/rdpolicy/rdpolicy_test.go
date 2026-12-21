package rdpolicy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type mockApprovalHost struct {
	coordinator        string
	verifyErr          error
	budgetErr          error
	createdTaskID      string
	createdFollowAprID string
	createTaskErr      error
	lastFollowupReq    sdk.FollowupApprovalRequest
	handoffRes         sdk.HandoffResult
	handoffErr         error
	lastHandoffReq     sdk.HandoffRequest
	followupRes        sdk.FollowupResult
	followupErr        error
	lastAppendFollowup sdk.FollowupRequest
	outboxCalls        int
	audits             []string
}

func (m *mockApprovalHost) VerifyExecutionAllowed(context.Context, sdk.ApprovalRecord, string) error {
	return m.verifyErr
}

func (m *mockApprovalHost) CheckBudget(context.Context, string, string) error {
	return m.budgetErr
}

func (m *mockApprovalHost) CoordinatorAgent(fallback string) string {
	if m.coordinator != "" {
		return m.coordinator
	}
	return fallback
}

func (m *mockApprovalHost) RunOutbox(ctx context.Context, _ string, _ string, _ map[string]string, fn func(context.Context) (string, error)) (string, bool, string, error) {
	m.outboxCalls++
	res, err := fn(ctx)
	return res, false, "eff-1", err
}

func (m *mockApprovalHost) CreateTaskAndFollowupApproval(_ context.Context, req sdk.FollowupApprovalRequest) (string, string, error) {
	m.lastFollowupReq = req
	if m.createTaskErr != nil {
		return "", "", m.createTaskErr
	}
	return m.createdTaskID, m.createdFollowAprID, nil
}

func (m *mockApprovalHost) HandoffTask(_ context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	m.lastHandoffReq = req
	return m.handoffRes, m.handoffErr
}

func (m *mockApprovalHost) AppendFollowup(_ context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	m.lastAppendFollowup = req
	return m.followupRes, m.followupErr
}

func (m *mockApprovalHost) RecordAudit(_ context.Context, _ string, action, target, status, _ string, _ int64) {
	m.audits = append(m.audits, action+":"+target+":"+status)
}

func TestDispatchPolicyStagesAndConfigurableVocabularies(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Preset: config.PresetTeam,
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			OwnerIDs:       []string{"ou_owner"},
			AllowedOpsEnvs: []string{"dev", "test", "uat"},
		},
		OpsPolicy: config.OpsPolicyConfig{
			Enabled:         true,
			ProdEnvKeywords: []string{"prod", "production", "prd", "生产", "生产环境", "线上", "线上环境"},
			DecisionOptions: []string{rdpolicy.OptionDecisionDispatch, rdpolicy.OptionDecisionIgnore},
		},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:      "/dev",
				CodeFixAllowlist: []string{"ou_allowed"},
			},
			"ops-bot": {
				RoutePrefix: "/ops",
			},
		},
	}

	pol := rdpolicy.NewPolicy(cfg)
	if pol.Name() != rdpolicy.PolicyName {
		t.Fatalf("unexpected policy name %q", pol.Name())
	}

	// 1. Route stage downgrades unauthorized code_fix and grants draft_mr to allowlisted actor.
	decUnauth, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageRoute,
		Event:     sdk.Event{Channel: "feishu", ActorID: "ou_stranger", Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup}},
		Text:      "/dev 请修改代码并提个 MR 修复超时问题",
		AgentName: "dev-bot",
	})
	if err != nil || !decUnauth.Handled || decUnauth.EffectiveIntent != guard.IntentTriage || decUnauth.PolicyDowngraded == nil || !*decUnauth.PolicyDowngraded {
		t.Fatalf("expected unauthorized code_fix downgraded, got %+v err=%v", decUnauth, err)
	}

	decAllow, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:           sdk.DispatchPolicyStagePostClassify,
		Event:           sdk.Event{Channel: "feishu", ActorID: "ou_allowed", Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup}},
		Text:            "fix bug and open a PR",
		AgentName:       "dev-bot",
		RequestedIntent: guard.IntentCodeFix,
	})
	if err != nil || !decAllow.Handled || decAllow.StopBoundary != guard.StopBoundaryDraftMR {
		t.Fatalf("expected allowlisted code_fix authorized with draft_mr, got %+v err=%v", decAllow, err)
	}

	// 2. Ops guard blocks both ASCII prod and configured localized prod keywords, while allowing dev.
	decProdASCII, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageOpsGuard,
		Event:     sdk.Event{Channel: "dingtalk", ActorID: "ou_owner", Text: "deploy order-api to prod"},
		AgentName: "ops-bot",
	})
	if err != nil || !decProdASCII.Block || decProdASCII.BlockCode != guard.ReasonOpsProdForbidden {
		t.Fatalf("expected ASCII prod blocked, got %+v err=%v", decProdASCII, err)
	}
	decProdCN, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageOpsGuard,
		Event:     sdk.Event{Channel: "dingtalk", ActorID: "ou_owner", Text: "发布 order-api 到生产环境"},
		AgentName: "ops-bot",
	})
	if err != nil || !decProdCN.Block || decProdCN.BlockCode != guard.ReasonOpsProdForbidden {
		t.Fatalf("expected configured localized prod blocked, got %+v err=%v", decProdCN, err)
	}
	decDev, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageOpsGuard,
		Event:     sdk.Event{Channel: "dingtalk", ActorID: "ou_owner", Text: "deploy order-api --env dev"},
		AgentName: "ops-bot",
	})
	if err != nil || decDev.Block {
		t.Fatalf("expected dev ops allowed, got %+v err=%v", decDev, err)
	}

	// 3. Decision gate & draft options & approval dispatch note injection.
	decGate, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{Stage: sdk.DispatchPolicyStageDecisionGate})
	if err != nil || !decGate.Handled || len(decGate.DecisionOptions) != 2 || decGate.DecisionOptions[0] != rdpolicy.OptionDecisionDispatch {
		t.Fatalf("unexpected decision gate decision: %+v err=%v", decGate, err)
	}
	draftOpts, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{Stage: sdk.DispatchPolicyStageDraftOptions, HasExternalRef: true})
	if err != nil || !draftOpts.Handled || len(draftOpts.DraftOptions) != 2 || draftOpts.DraftOptions[0] != sdk.ApprovalOptionSendReply || draftOpts.DraftOptions[1] != sdk.ApprovalOptionHandoffFix {
		t.Fatalf("unexpected draft options decision: %+v err=%v", draftOpts, err)
	}
	noTargetOpts, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:          sdk.DispatchPolicyStageDraftOptions,
		HasExternalRef: true,
		Metadata:       map[string]string{sdk.MetaKeyHasExternalReplyTarget: "false"},
	})
	if err != nil || !noTargetOpts.Handled || len(noTargetOpts.DraftOptions) != 2 || noTargetOpts.DraftOptions[0] != sdk.ApprovalOptionAckClose || noTargetOpts.DraftOptions[1] != sdk.ApprovalOptionHandoffFix {
		t.Fatalf("unexpected sourceless draft options decision: %+v err=%v", noTargetOpts, err)
	}
	dispDec, err := pol.EvaluatePolicy(ctx, sdk.DispatchPolicyRequest{
		Stage:          sdk.DispatchPolicyStageApprovalDispatch,
		Text:           "canary bump",
		Metadata:       map[string]string{"decision_gate": "true", "intent": "decision"},
		ActionMetadata: map[string]string{"owner_decision_note": "approved for canary"},
	})
	if err != nil || !dispDec.Handled || dispDec.MetaSet["intent"] != guard.IntentTriage || !strings.Contains(dispDec.MutatedText, "approved for canary") {
		t.Fatalf("unexpected approval dispatch enrichment: %+v err=%v", dispDec, err)
	}
}

func TestApprovalHandlerPlanAndExecute(t *testing.T) {
	ctx := context.Background()
	handler := rdpolicy.NewApprovalHandler()
	if handler.Name() != rdpolicy.HandlerName {
		t.Fatalf("unexpected handler name %q", handler.Name())
	}

	// 1. PlanAction: ignore option -> rejected; convert_draft_to_task -> approved (skip gate); handoff option -> approved.
	planIgnore, handled, err := handler.PlanAction(ctx, sdk.ApprovalRecord{Kind: sdk.ApprovalKindTaskDispatch}, sdk.ActionEvent{
		Action:         sdk.ApprovalActionApprove,
		SelectedOption: rdpolicy.OptionDecisionIgnore,
	})
	if err != nil || !handled || planIgnore.TargetStatus != "rejected" {
		t.Fatalf("expected decision ignore option planned as rejected, got plan=%+v handled=%v err=%v", planIgnore, handled, err)
	}

	planConvert, handled, err := handler.PlanAction(ctx, sdk.ApprovalRecord{Kind: sdk.ApprovalKindDraftReply}, sdk.ActionEvent{
		Action: rdpolicy.ActionConvertDraftToTask,
	})
	if err != nil || !handled || planConvert.TargetStatus != "approved" || !planConvert.SkipExecutionGate {
		t.Fatalf("expected convert_draft_to_task plan with SkipExecutionGate=true, got plan=%+v handled=%v err=%v", planConvert, handled, err)
	}

	planHandoff, handled, err := handler.PlanAction(ctx, sdk.ApprovalRecord{Kind: sdk.ApprovalKindDraftReply}, sdk.ActionEvent{
		Action:         sdk.ApprovalActionApprove,
		SelectedOption: sdk.ApprovalOptionHandoffFix,
	})
	if err != nil || !handled || planHandoff.TargetStatus != "approved" {
		t.Fatalf("expected handoff option planned as approved, got plan=%+v handled=%v err=%v", planHandoff, handled, err)
	}

	// 2. ExecuteAction: convert_draft_to_task creates task + followup approval via ApprovalExecutionHost.
	host := &mockApprovalHost{
		coordinator:        "pm",
		createdTaskID:      "RD-101",
		createdFollowAprID: "APR-202",
	}
	outConv, handled, err := handler.ExecuteAction(ctx, host, sdk.ApprovalRecord{
		ID:           "APR-100",
		Kind:         sdk.ApprovalKindDraftReply,
		TargetAgent:  "triage",
		Subject:      "Fix health check",
		OriginalText: "Add /healthz",
		DraftReply:   "Recommend task",
		Channel:      "feishu",
		ThreadID:     "oc_1",
	}, sdk.ActionEvent{
		ApprovalID: "APR-100",
		Action:     rdpolicy.ActionConvertDraftToTask,
		ActorID:    "owner-1",
	})
	if err != nil || !handled || outConv.Status != "converted" || host.lastFollowupReq.TargetAgent != "triage" {
		t.Fatalf("unexpected convert_draft_to_task outcome=%+v handled=%v err=%v req=%+v", outConv, handled, err, host.lastFollowupReq)
	}

	// 3. ExecuteAction: handoff option triggers outbox-guarded HandoffTask.
	host.handoffRes = sdk.HandoffResult{ExternalID: "ISS-42", ToAgent: "coder-bot"}
	outHandoff, handled, err := handler.ExecuteAction(ctx, host, sdk.ApprovalRecord{
		ID:                "APR-101",
		Kind:              sdk.ApprovalKindDraftReply,
		TargetAgent:       "triage",
		Subject:           "Timeout",
		TargetFingerprint: "fp-1",
		TaskID:            "RD-101",
		Metadata:          map[string]string{"external_id": "ISS-42", "handoff_target": "coder-bot"},
	}, sdk.ActionEvent{
		ApprovalID:     "APR-101",
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "owner-1",
		SelectedOption: sdk.ApprovalOptionHandoffFix,
	})
	if err != nil || !handled || outHandoff.Status != "handed_off" || host.outboxCalls != 1 || host.lastHandoffReq.ToAgent != "coder-bot" {
		t.Fatalf("unexpected handoff outcome=%+v handled=%v err=%v outboxCalls=%d req=%+v", outHandoff, handled, err, host.outboxCalls, host.lastHandoffReq)
	}

	// 4. Error from HandoffTask propagates cleanly so kernel can reopen approval.
	host.handoffErr = errors.New("orchestrator offline")
	_, handled, err = handler.ExecuteAction(ctx, host, sdk.ApprovalRecord{
		ID:          "APR-102",
		Kind:        sdk.ApprovalKindDraftReply,
		TargetAgent: "triage",
	}, sdk.ActionEvent{
		ApprovalID: "APR-102",
		Action:     rdpolicy.ActionHandoffFix,
		ActorID:    "owner-1",
	})
	if !handled || err == nil {
		t.Fatalf("expected error propagated for kernel reopen, got handled=%v err=%v", handled, err)
	}
}

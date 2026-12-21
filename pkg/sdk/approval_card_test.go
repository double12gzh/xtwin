package sdk

import "testing"

func TestBuildApprovalCardViewDefaults(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{ApprovalID: "APR-1", Subject: "Ship it"})
	if view.Title != "Approval Required | APR-1" || view.Theme != ApprovalCardThemeOrange {
		t.Fatalf("unexpected title/theme: %#v", view)
	}
	if view.IDLabel != "Approval ID" || view.IDValue != "APR-1" || view.IsDraftReply {
		t.Fatalf("unexpected identity fields: %#v", view)
	}
	if len(view.Actions) != 3 {
		t.Fatalf("expected approve/defer/reject, got %#v", view.Actions)
	}
	wantIDs := []string{ApprovalActionApprove, ApprovalActionDefer, ApprovalActionReject}
	wantStyles := []string{ApprovalCardStylePrimary, ApprovalCardStyleDefault, ApprovalCardStyleDanger}
	for i, act := range view.Actions {
		if act.ID != wantIDs[i] || act.Style != wantStyles[i] || act.Label == "" {
			t.Fatalf("unexpected action %d: %#v", i, act)
		}
	}
}

func TestBuildApprovalCardViewDraftExtractsFields(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-2",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Reply to customer",
		Summary:    "Thanks, looking into it.",
		Metadata: map[string]string{
			MetaKeySourceURL:  "https://example.com/doc",
			MetaKeyConfirmURL: "https://example.com/act",
			"original_text":   "customer question",
		},
	})
	if view.Title != "Draft Reply Confirmation | APR-2" || view.Theme != ApprovalCardThemeBlue || view.IDLabel != "Draft ID" {
		t.Fatalf("unexpected draft header: %#v", view)
	}
	if !view.IsDraftReply || view.SourceURL == "" || view.OriginalText != "customer question" || view.ConfirmURL == "" {
		t.Fatalf("expected draft metadata fields, got %#v", view)
	}
	if len(view.Actions) != 3 || view.Actions[0].ID != ApprovalActionSendDraftReply || view.Actions[0].Style != ApprovalCardStylePrimary {
		t.Fatalf("expected send/convert/ignore actions, got %#v", view.Actions)
	}
	if view.Actions[1].ID != ApprovalActionConvertDraftToTask || view.Actions[2].ID != ApprovalActionIgnoreDraft {
		t.Fatalf("unexpected draft actions: %#v", view.Actions)
	}
}

func TestBuildApprovalCardViewOptionsOverrideDefaultActions(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-3",
		Options:    []string{" Ship ", "", "Hold"},
		Question:   "",
		Metadata:   map[string]string{"question": "Which path?"},
	})
	if len(view.Options) != 2 {
		t.Fatalf("expected blank options trimmed, got %#v", view.Options)
	}
	if view.Question != "Which path?" {
		t.Fatalf("expected question metadata fallback, got %q", view.Question)
	}
	if len(view.Actions) != 3 {
		t.Fatalf("expected 2 option buttons + reject, got %#v", view.Actions)
	}
	if view.Actions[0].Label != "Ship" || view.Actions[0].Style != ApprovalCardStylePrimary || view.Actions[0].Metadata[MetaKeySelectedOption] != "Ship" {
		t.Fatalf("unexpected first option action: %#v", view.Actions[0])
	}
	if view.Actions[1].Style != ApprovalCardStyleDefault {
		t.Fatalf("expected second option default style, got %#v", view.Actions[1])
	}
	if view.Actions[2].ID != ApprovalActionReject || view.Actions[2].Style != ApprovalCardStyleDanger {
		t.Fatalf("expected trailing reject, got %#v", view.Actions[2])
	}
}

func TestBuildApprovalCardViewStructuredAttention(t *testing.T) {
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-4",
		Subject:    "Select target environment",
		Attention: &Attention{
			Kind:      AttentionKindConfirm,
			Question:  " Deploy to staging or canary? ",
			Detail:    "CI checks passed on main",
			Options:   []string{" staging ", "", "canary"},
			Default:   "staging",
			Urgency:   "high",
			ActionURL: "https://console.local/act/abc",
		},
	})
	if view.Question != "Deploy to staging or canary?" {
		t.Fatalf("expected question extracted from Attention, got %q", view.Question)
	}
	if view.ConfirmURL != "https://console.local/act/abc" {
		t.Fatalf("expected confirm URL extracted from Attention, got %q", view.ConfirmURL)
	}
	if len(view.Options) != 2 || view.Options[0] != "staging" || view.Options[1] != "canary" {
		t.Fatalf("expected normalized options from Attention, got %#v", view.Options)
	}
	if view.Attention == nil || view.Attention.RefID != "APR-4" || view.Attention.Default != "staging" || view.Attention.Urgency != "high" {
		t.Fatalf("unexpected view.Attention: %#v", view.Attention)
	}
}

func TestBuildApprovalCardViewDecisionGateActions(t *testing.T) {
	viewWithDraft := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-DG-1",
		Kind:       ApprovalKindDecisionGate,
		Subject:    "Needs code vs triage decision",
		AgentName:  "triage",
		Summary:    "Proposed group reply draft",
		Options:    []string{"ignored-option"},
		Metadata: map[string]string{
			MetaKeySourceURL: "https://example.invalid/msg/1",
			"original_text":  "customer sees 502 error",
		},
	})
	if viewWithDraft.IDLabel != "Decision ID" || viewWithDraft.Title != "Decision Gate | APR-DG-1" {
		t.Fatalf("unexpected decision gate header: %+v", viewWithDraft)
	}
	if viewWithDraft.SourceURL != "https://example.invalid/msg/1" || viewWithDraft.OriginalText != "customer sees 502 error" {
		t.Fatalf("expected source/original text populated on decision gate view, got %+v", viewWithDraft)
	}
	if len(viewWithDraft.Actions) != 4 {
		t.Fatalf("expected 4 actions when draft summary present, got %+v", viewWithDraft.Actions)
	}
	wantIDs := []string{ApprovalActionDecisionCode, ApprovalActionDecisionTriage, ApprovalActionSendDraftReply, ApprovalActionDecisionDismiss}
	for i, want := range wantIDs {
		if viewWithDraft.Actions[i].ID != want {
			t.Fatalf("action[%d] = %q, want %q", i, viewWithDraft.Actions[i].ID, want)
		}
	}

	viewWithoutDraft := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-DG-2",
		Kind:       ApprovalKindDecisionGate,
		Subject:    "No draft decision",
	})
	if len(viewWithoutDraft.Actions) != 3 {
		t.Fatalf("expected 3 actions when draft summary is empty, got %+v", viewWithoutDraft.Actions)
	}
	if viewWithoutDraft.Actions[2].ID != ApprovalActionDecisionDismiss {
		t.Fatalf("expected final action to be decision_dismiss, got %+v", viewWithoutDraft.Actions)
	}
}

func TestBuildApprovalCardViewAllowSimilarEligibility(t *testing.T) {
	// 1. Eligible low-risk tool_approval exposes AllowSimilarEligible and approve_similar button.
	lowView := BuildApprovalCardView(ApprovalCard{
		ApprovalID:           "APR-LOW-1",
		Kind:                 ApprovalKindToolApproval,
		Subject:              "Tool approval: node__git_fetch",
		AgentName:            "ops",
		AllowSimilarEligible: true,
		Metadata: map[string]string{
			MetaKeyToolName:  "node__git_fetch",
			MetaKeyRiskLevel: ApprovalRiskLow,
		},
	})
	if !lowView.AllowSimilarEligible {
		t.Fatalf("expected low-risk tool_approval to be AllowSimilarEligible, got %+v", lowView)
	}
	if len(lowView.Actions) != 4 || lowView.Actions[1].ID != ApprovalActionApproveSimilar {
		t.Fatalf("expected approve_similar action at index 1, got %+v", lowView.Actions)
	}

	// 2. High-risk / critical / forbidden kinds NEVER expose AllowSimilarEligible even when requested.
	forbiddenCards := []ApprovalCard{
		{
			ApprovalID:           "APR-HIGH-1",
			Kind:                 ApprovalKindTaskDispatch,
			Subject:              "Check service health",
			AllowSimilarEligible: true,
			Metadata:             map[string]string{MetaKeyRiskLevel: ApprovalRiskHigh},
		},
		{
			ApprovalID:           "APR-CRIT-1",
			Kind:                 ApprovalKindTaskDispatch,
			Subject:              "Check service health",
			AllowSimilarEligible: true,
			Metadata:             map[string]string{MetaKeyRiskLevel: ApprovalRiskCritical},
		},
		{
			ApprovalID:           "APR-DEPLOY-1",
			Kind:                 ApprovalKindTaskDispatch,
			Subject:              "Deploy payment service to prod",
			AllowSimilarEligible: true,
			Metadata:             map[string]string{MetaKeyRiskLevel: ApprovalRiskLow},
		},
		{
			ApprovalID:           "APR-DRAFT-1",
			Kind:                 ApprovalKindDraftReply,
			Subject:              "Broadcast group reply",
			Summary:              "Hello everyone",
			AllowSimilarEligible: true,
			Metadata:             map[string]string{MetaKeyRiskLevel: ApprovalRiskLow},
		},
		{
			ApprovalID:           "APR-DEL-1",
			Kind:                 ApprovalKindToolApproval,
			Subject:              "Tool approval: mcp__delete_file",
			AllowSimilarEligible: true,
			Metadata: map[string]string{
				MetaKeyToolName:  "mcp__delete_file",
				MetaKeyRiskLevel: ApprovalRiskLow,
			},
		},
		{
			ApprovalID:           "APR-GATE-1",
			Kind:                 "gate_change",
			Subject:              "Switch gate to AUTO",
			AllowSimilarEligible: true,
			Metadata:             map[string]string{MetaKeyRiskLevel: ApprovalRiskLow},
		},
	}
	for _, card := range forbiddenCards {
		view := BuildApprovalCardView(card)
		if view.AllowSimilarEligible {
			t.Fatalf("card %s (%s / %s) must NEVER be AllowSimilarEligible", card.ApprovalID, card.Kind, card.Subject)
		}
		for _, act := range view.Actions {
			if act.ID == ApprovalActionApproveSimilar {
				t.Fatalf("card %s must NEVER emit approve_similar action: %+v", card.ApprovalID, view.Actions)
			}
		}
	}
}

func TestValidateApprovalAllowRuleAndPatternMatching(t *testing.T) {
	if err := ValidateApprovalAllowRule("ops", ApprovalKindToolApproval, "node__git_fetch", ApprovalRiskLow); err != nil {
		t.Fatalf("expected valid low-risk tool rule, got %v", err)
	}
	if err := ValidateApprovalAllowRule("ops", ApprovalKindTaskDispatch, "", ApprovalRiskMedium); err != nil {
		t.Fatalf("expected valid medium-risk task_dispatch rule, got %v", err)
	}

	invalidCases := []struct {
		agent, kind, pat, risk string
	}{
		{"ops", ApprovalKindTaskDispatch, "", ApprovalRiskHigh},
		{"ops", ApprovalKindTaskDispatch, "", ApprovalRiskCritical},
		{"ops", ApprovalKindDraftReply, "", ApprovalRiskLow},
		{"ops", "deploy", "", ApprovalRiskLow},
		{"ops", "release", "", ApprovalRiskLow},
		{"ops", "rollback", "", ApprovalRiskLow},
		{"ops", "delete", "", ApprovalRiskLow},
		{"ops", "gate_change", "", ApprovalRiskLow},
		{"ops", ApprovalKindToolApproval, "", ApprovalRiskLow},
		{"ops", ApprovalKindToolApproval, "*", ApprovalRiskLow},
		{"ops", ApprovalKindToolApproval, "mcp__delete_file", ApprovalRiskLow},
		{"ops", ApprovalKindToolApproval, "ops__deploy_service", ApprovalRiskMedium},
		{"", ApprovalKindTaskDispatch, "", ApprovalRiskLow},
	}
	for _, tc := range invalidCases {
		if err := ValidateApprovalAllowRule(tc.agent, tc.kind, tc.pat, tc.risk); err == nil {
			t.Fatalf("expected ValidateApprovalAllowRule(%q,%q,%q,%q) to fail", tc.agent, tc.kind, tc.pat, tc.risk)
		}
	}

	if !MatchAllowToolPattern("node__git_fetch", "node__git_fetch") {
		t.Fatal("expected exact tool match")
	}
	if !MatchAllowToolPattern("node__git_*", "NODE__GIT_STATUS") {
		t.Fatal("expected case-insensitive glob match")
	}
	if MatchAllowToolPattern("*", "node__git_fetch") {
		t.Fatal("bare wildcard * must never match")
	}
	if !AllowRuleRiskCovers(ApprovalRiskMedium, ApprovalRiskLow) || !AllowRuleRiskCovers(ApprovalRiskMedium, ApprovalRiskMedium) {
		t.Fatal("medium max_risk should cover low and medium")
	}
	if AllowRuleRiskCovers(ApprovalRiskLow, ApprovalRiskMedium) || AllowRuleRiskCovers(ApprovalRiskMedium, ApprovalRiskHigh) {
		t.Fatal("risk hierarchy violation")
	}
}

func TestBuildApprovalCardViewDraftReplyTarget(t *testing.T) {
	// External group chat target.
	grpView := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-GRP-1",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Group reply",
		Summary:    "Draft text",
		Metadata: map[string]string{
			MetaKeySourceKind:             SourceKindIMGroup,
			MetaKeySourceChatID:           "cid_grp_1",
			"source_channel":              "dingtalk",
			MetaKeyHasExternalReplyTarget: "true",
		},
	})
	if !grpView.HasReplyTarget || grpView.DeliveryTarget != "dingtalk / cid_grp_1" {
		t.Fatalf("expected group delivery target, got has=%v target=%q", grpView.HasReplyTarget, grpView.DeliveryTarget)
	}
	if len(grpView.Actions) == 0 || grpView.Actions[0].ID != ApprovalActionSendDraftReply {
		t.Fatalf("expected send_draft_reply as primary action, got %#v", grpView.Actions)
	}

	// Doc comment target.
	docView := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-DOC-1",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Doc reply",
		Summary:    "Draft comment",
		Metadata: map[string]string{
			MetaKeySourceKind: SourceKindDocComment,
			MetaKeySourceURL:  "https://example.com/docx/123",
			"file_token":      "dox_123",
			"comment_id":      "cmt_1",
		},
	})
	if !docView.HasReplyTarget || docView.DeliveryTarget != "文档评论 (https://example.com/docx/123)" {
		t.Fatalf("expected doc comment delivery target, got has=%v target=%q", docView.HasReplyTarget, docView.DeliveryTarget)
	}

	// Sourceless tracker report with explicit flag and empty options -> ack_close action.
	noTargetView := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-CRON-1",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Nightly patrol",
		Summary:    "16/16 passed",
		Metadata: map[string]string{
			MetaKeySourceKind:             SourceKindTrackerReport,
			MetaKeyHasExternalReplyTarget: "false",
		},
	})
	if noTargetView.HasReplyTarget || noTargetView.DeliveryTarget != "" {
		t.Fatalf("expected HasReplyTarget=false, got has=%v target=%q", noTargetView.HasReplyTarget, noTargetView.DeliveryTarget)
	}
	if len(noTargetView.Actions) == 0 || noTargetView.Actions[0].ID != ApprovalActionAckClose || noTargetView.Actions[0].Label != ApprovalOptionAckClose {
		t.Fatalf("expected ack_close as primary action, got %#v", noTargetView.Actions)
	}

	// Implicit sourceless tracker_report (without explicit flag) with custom options preserved.
	implicitView := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-CRON-2",
		Kind:       ApprovalKindDraftReply,
		Subject:    "KB curation",
		Summary:    "All clean",
		Options:    []string{ApprovalOptionAckClose, ApprovalOptionHandoffFix},
		Metadata: map[string]string{
			MetaKeySourceKind: SourceKindTrackerReport,
		},
	})
	if implicitView.HasReplyTarget {
		t.Fatalf("expected implicit tracker_report without chat id to have HasReplyTarget=false")
	}
	if len(implicitView.Actions) != 3 || implicitView.Actions[0].Label != ApprovalOptionAckClose || implicitView.Actions[1].Label != ApprovalOptionHandoffFix {
		t.Fatalf("expected ack_close + handoff options preserved, got %#v", implicitView.Actions)
	}
}

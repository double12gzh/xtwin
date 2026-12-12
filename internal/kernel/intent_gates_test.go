package kernel

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestT22MissingKeyClueGatedUnderAllManualAndAutoWakesOnFollowup(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "t22-missing-clue",
			TaskIDPrefix: "M",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"sre": {
				RoutePrefix:    "/sre",
				MentionAliases: []string{"oncall"},
				MatchThreads:   []string{"oc_ops_group"},
			},
		},
		Admission: config.AdmissionConfig{Enabled: true},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Even when RadarMode is AUTO_LOW_RISK, ALL_MANUAL must prevent direct group reply for missing_key_clue.
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	eng.SetApprovalHandlers(rdpolicy.NewApprovalHandler())

	cls := &captureStructuredClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentTriage,
			Confidence:     0.91,
			Reason:         "vague failure report without stacktrace or request_id",
			EvidenceStatus: intake.EvidenceMissingKeyClue,
			MissingClues:   []string{"报错日志或截图", "request_id"},
		},
	}
	eng.SetIntentClassifier(cls)

	// 1. Vague report -> orthogonal EvidenceMissingKeyClue under ALL_MANUAL:
	// - 0 executor calls
	// - no direct reply to group
	// - owner DM draft_reply approval card pushed
	// - awaiting_clue persisted in store
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_missing_1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall 订单服务好像挂了，帮忙看看",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyMessageID:    "om_src_1",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent missing_key_clue returned error: %v", err)
	}
	if capExec.calls != 0 {
		t.Fatalf("expected 0 executor calls on missing_key_clue, got %d", capExec.calls)
	}
	if !res1.SuppressSourceReply || res1.Reply != "" || res1.Status != metricStatusPendingApproval || res1.Approval == nil {
		t.Fatalf("expected missing_key_clue under ALL_MANUAL to suppress group reply and queue DM draft approval, got %+v", res1)
	}
	if res1.Approval.Kind != store.ApprovalKindDraftReply || len(mockCh.sentCards) != 1 || len(mockCh.sentMsgs) != 0 {
		t.Fatalf("expected 1 owner DM draft_reply card and 0 group msgs, got apr=%+v cards=%+v msgs=%+v", res1.Approval, mockCh.sentCards, mockCh.sentMsgs)
	}
	if !strings.Contains(res1.Approval.PayloadJSON, "报错日志或截图") {
		t.Fatalf("expected missing clues in DM draft approval payload, got %s", res1.Approval.PayloadJSON)
	}

	pendingClue, found, err := st.GetPendingAwaitingClue(ctx, "feishu", "oc_ops_group", "ou_alice", time.Now().UTC())
	if err != nil || !found || pendingClue.AgentName != "sre" {
		t.Fatalf("expected persisted awaiting_clue for (feishu, oc_ops_group, ou_alice, sre), got %+v found=%v err=%v", pendingClue, found, err)
	}

	// 2. Non-clue chatter ("收到") from same actor in same thread must NOT consume awaiting_clue.
	_, err = eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_ack_noise",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "收到",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil {
		t.Fatalf("ack noise returned unexpected error: %v", err)
	}
	if _, stillFound, _ := st.GetPendingAwaitingClue(ctx, "feishu", "oc_ops_group", "ou_alice", time.Now().UTC()); !stillFound {
		t.Fatal("expected pure ack not to consume pending awaiting_clue")
	}

	// Switch GateMode to AUTO so follow-up triage wakes Executor.Execute directly.
	if _, err := st.SetGateMode(ctx, config.GateAuto, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	// Make classifier return ignore/missing_clue if mistakenly called again on the follow-up;
	// awaiting_clue resume must wake triage directly without re-gating!
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentTriage,
		Confidence:     0.95,
		EvidenceStatus: intake.EvidenceMissingKeyClue,
	}

	// 3. Different actor posting a screenshot in the same thread must NOT claim Alice's awaiting_clue.
	_, err = eng.HandleEvent(ctx, sdk.Event{
		ID:          "ev_other_actor_img",
		Channel:     "feishu",
		ActorID:     "ou_bob",
		ThreadID:    "oc_ops_group",
		Kind:        "message",
		Text:        "",
		Attachments: []sdk.AttachmentRef{{Kind: sdk.AttachmentKindImage, Name: "unrelated.png"}},
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			guard.MetaVisionOCRText: "some unrelated chart",
		},
	})
	if err != nil {
		t.Fatalf("other actor image failed: %v", err)
	}
	if capExec.calls != 0 {
		t.Fatalf("expected unmatched other-actor screenshot not to wake Alice's awaiting_clue, got exec calls=%d", capExec.calls)
	}

	// 4. Same actor (ou_alice) posts raw screenshot (no @mention!) in same thread within 10m ->
	// merges pending original question with newly supplied screenshot clue and wakes triage dispatch!
	resWake, err := eng.HandleEvent(ctx, sdk.Event{
		ID:          "ev_alice_followup_img",
		Channel:     "feishu",
		ActorID:     "ou_alice",
		ThreadID:    "oc_ops_group",
		Kind:        "message",
		Text:        "",
		Attachments: []sdk.AttachmentRef{{Kind: sdk.AttachmentKindImage, Name: "err.png"}},
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			guard.MetaVisionOCRText: "panic: runtime error in OrderController.Submit",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent follow-up screenshot failed: %v", err)
	}
	if resWake.Status != "ok" || capExec.calls != 1 {
		t.Fatalf("expected follow-up screenshot to wake triage executor once, got res=%+v calls=%d", resWake, capExec.calls)
	}
	if capExec.lastReq.AgentName != "sre" {
		t.Fatalf("expected restored route agent 'sre', got %q", capExec.lastReq.AgentName)
	}
	if !strings.Contains(capExec.lastReq.UntrustedContent, "订单服务好像挂了") ||
		!strings.Contains(capExec.lastReq.UntrustedContent, "panic: runtime error in OrderController.Submit") {
		t.Fatalf("expected merged pending question + OCR clue in UntrustedContent, got %q", capExec.lastReq.UntrustedContent)
	}
	if _, stillPending, _ := st.GetPendingAwaitingClue(ctx, "feishu", "oc_ops_group", "ou_alice", time.Now().UTC()); stillPending {
		t.Fatal("expected awaiting_clue to be consumed after follow-up wake")
	}

	// 5. Also verify raw log text follow-up wakes triage cleanly.
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentTriage,
		Confidence:     0.90,
		EvidenceStatus: intake.EvidenceMissingKeyClue,
		MissingClues:   []string{"error log"},
	}
	resMissing2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_missing_2",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall 支付回调也超时了",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || resMissing2.Status != defaultShortCircuitStatus || capExec.calls != 1 {
		t.Fatalf("expected fast_reply missing_clue under AUTO+AUTO_LOW_RISK with 0 new exec calls, got res=%+v calls=%d err=%v", resMissing2, capExec.calls, err)
	}

	resWakeLog, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_alice_followup_log",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "2026-12-07T10:00:00Z ERROR dial tcp 10.0.0.5:5432: connection refused\nat pay/handler.go:88",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resWakeLog.Status != "ok" || capExec.calls != 2 {
		t.Fatalf("expected follow-up log text to wake triage executor, got res=%+v calls=%d err=%v", resWakeLog, capExec.calls, err)
	}
	if !strings.Contains(capExec.lastReq.UntrustedContent, "支付回调也超时了") ||
		!strings.Contains(capExec.lastReq.UntrustedContent, "pay/handler.go:88") {
		t.Fatalf("expected merged pending question + log clue in UntrustedContent, got %q", capExec.lastReq.UntrustedContent)
	}
}

func TestT23ZeroExecutorShortCircuitsKBQADecisionAndHelp(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "t23-zero-exec",
			TaskIDPrefix: "Z",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"sre": {
				RoutePrefix:      "/sre",
				MentionAliases:   []string{"oncall"},
				MatchThreads:     []string{"oc_ops_group"},
				MatchThreadNames: []string{"Ops Incident Room"},
			},
		},
		Repos: map[string]config.RepoConfig{
			"order-api": {Repo: "example-org/order-api", DefaultBranch: "main"},
		},
		Admission: config.AdmissionConfig{Enabled: true},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: filepath.Join(ws, "vault")}},
		},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	eng.SetApprovalHandlers(rdpolicy.NewApprovalHandler())

	cls := &captureStructuredClassifier{}
	eng.SetIntentClassifier(cls)
	kb := &staticKBRetriever{}
	eng.SetKnowledgeRetriever(kb)

	// 1. `help_or_status` under AUTO + AUTO_LOW_RISK: 0 executor calls, summarizes capabilities, thread bindings, and service status.
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	cls.verdict = intake.IntentClassification{Intent: intake.IntentHelpOrStatus, Confidence: 0.96, EvidenceStatus: intake.EvidenceSufficient}
	helpRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_help",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall 你现在支持哪些能力和仓库？服务状态如何？",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyThreadName:   "Ops Incident Room",
		},
	})
	if err != nil || capExec.calls != 0 {
		t.Fatalf("expected 0 executor calls for help_or_status, got calls=%d err=%v", capExec.calls, err)
	}
	for _, want := range []string{"sre", "oc_ops_group", "order-api@main", "Service Status: gate=AUTO"} {
		if !strings.Contains(helpRes.Reply, want) {
			t.Fatalf("expected help_or_status reply to contain %q, got:\n%s", want, helpRes.Reply)
		}
	}

	// 2. `kb_qa` hit (published note without code_drift): 0 executor calls.
	// (a) Direct reply under AUTO_LOW_RISK
	kb.publishedHit = "[1] Order API 502 Runbook (path: runbooks/order-502.md, status: published)\nRestart upstream ingress proxy and verify health."
	cls.verdict = intake.IntentClassification{Intent: intake.IntentKBQA, Confidence: 0.93, EvidenceStatus: intake.EvidenceSufficient}
	kbDirect, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_kb_direct",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall order-api 502 怎么恢复？",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || kbDirect.Status != "ok" || capExec.calls != 0 || !strings.Contains(kbDirect.Reply, "Restart upstream ingress proxy") {
		t.Fatalf("expected kb_qa direct hit with 0 executor calls, got res=%+v calls=%d err=%v", kbDirect, capExec.calls, err)
	}

	// (b) Mixed hits (one code_drift + one clean published) under DM_DRAFT: drops code_drift hit, pushes DM draft with 0 executor calls.
	if _, err := st.SetRadarMode(ctx, store.RadarModeDMDraft, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	kb.publishedHit = "[⚠️ Referenced code paths changed; verify current source]\n[1] Stale Runbook (path: old.md, status: published)\nOld instructions\n\n[2] Fresh Runbook (path: fresh.md, status: published)\nUse fresh reload command."
	kbDraft, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_kb_dm_draft",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall 如何刷新配置？",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || !kbDraft.SuppressSourceReply || kbDraft.Approval == nil || capExec.calls != 0 {
		t.Fatalf("expected kb_qa under DM_DRAFT to push DM draft with 0 executor calls, got res=%+v calls=%d err=%v", kbDraft, capExec.calls, err)
	}
	if strings.Contains(kbDraft.Approval.PayloadJSON, "Old instructions") || !strings.Contains(kbDraft.Approval.PayloadJSON, "Use fresh reload command.") {
		t.Fatalf("expected code_drift note excluded and clean note retained, got %s", kbDraft.Approval.PayloadJSON)
	}

	// (c) `kb_qa` miss (only code_drift note present) under AUTO_LOW_RISK: automatically escalates to triage dispatch!
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	kb.publishedHit = "[⚠️ Referenced code paths changed; verify current source]\n[1] Drifted Note (path: drifted.md, status: published)\nOutdated steps"
	kbMiss, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_kb_miss_drift",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall why did payment worker fail?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || kbMiss.Status != "ok" || capExec.calls != 1 {
		t.Fatalf("expected kb_qa code_drift-only miss to escalate to triage executor once, got res=%+v calls=%d err=%v", kbMiss, capExec.calls, err)
	}
	if capExec.lastReq.Metadata[guard.MetaKeyIntent] != guard.IntentTriage || capExec.lastReq.Metadata["kb_qa_escalated"] != "true" {
		t.Fatalf("expected escalated triage metadata, got %#v", capExec.lastReq.Metadata)
	}

	// 3. `decision`: 0 executor calls, pushes owner DM A2UI decision card with [放行建单排障] / [忽略] actions.
	mockCh.mu.Lock()
	cardsBefore := len(mockCh.sentCards)
	mockCh.mu.Unlock()
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentDecision,
		Confidence:     0.94,
		Reason:         "canary percentage bump requires owner approval",
		EvidenceStatus: intake.EvidenceSufficient,
	}
	decRes1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_decision_1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall can we bump canary traffic to 50%?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true", sdk.MetaKeyMessageID: "om_dec_1"},
	})
	if err != nil || !decRes1.SuppressSourceReply || decRes1.Reply != "" || decRes1.Approval == nil || capExec.calls != 1 {
		t.Fatalf("expected decision to push DM card with 0 new executor calls, got res=%+v calls=%d err=%v", decRes1, capExec.calls, err)
	}
	mockCh.mu.Lock()
	if len(mockCh.sentCards) != cardsBefore+1 {
		mockCh.mu.Unlock()
		t.Fatalf("expected 1 new DM decision card sent, got %d", len(mockCh.sentCards)-cardsBefore)
	}
	decCard := mockCh.sentCards[len(mockCh.sentCards)-1]
	mockCh.mu.Unlock()
	if decCard.ThreadID != "ou_owner" || len(decCard.Card.Options) != 2 ||
		decCard.Card.Options[0] != "[放行建单排障]" || decCard.Card.Options[1] != "[忽略]" {
		t.Fatalf("unexpected owner DM decision card: %+v", decCard)
	}

	// (a) Clicking `[忽略]` rejects with 0 executor calls.
	ignoreOutcome, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     decRes1.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "ou_owner",
		Channel:        "feishu",
		SelectedOption: "[忽略]",
	})
	if err != nil || ignoreOutcome.Status != store.ApprovalRejected || capExec.calls != 1 {
		t.Fatalf("expected [忽略] to reject with 0 new executor calls, got outcome=%+v calls=%d err=%v", ignoreOutcome, capExec.calls, err)
	}

	// (b) Second decision approved via `[放行建单排障]` with `owner_decision_note` injects note into downstream dispatch!
	decRes2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_t23_decision_2",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall approve emergency rate-limit raise?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || decRes2.Approval == nil || capExec.calls != 1 {
		t.Fatalf("expected second decision queued with 0 new executor calls, got res=%+v calls=%d err=%v", decRes2, capExec.calls, err)
	}

	approveOutcome, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     decRes2.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "ou_owner",
		Channel:        "feishu",
		SelectedOption: "[放行建单排障]",
		Metadata:       map[string]string{"owner_decision_note": "同意，仅限灰度集群放开到 500 QPS"},
	})
	if err != nil || approveOutcome.Status != store.ApprovalApproved || capExec.calls != 2 {
		t.Fatalf("expected [放行建单排障] approval to dispatch downstream once, got outcome=%+v calls=%d err=%v", approveOutcome, capExec.calls, err)
	}
	if capExec.lastReq.Metadata["owner_decision_note"] != "同意，仅限灰度集群放开到 500 QPS" {
		t.Fatalf("expected owner_decision_note in downstream Metadata, got %#v", capExec.lastReq.Metadata)
	}
	if !strings.Contains(capExec.lastReq.UntrustedContent, "同意，仅限灰度集群放开到 500 QPS") {
		t.Fatalf("expected owner_decision_note in downstream UntrustedContent, got %q", capExec.lastReq.UntrustedContent)
	}
}

func TestNonDecisionTaskDispatchIgnoresOwnerDecisionNote(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "non-decision-task-dispatch",
			TaskIDPrefix: "N",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "sre"},
		Agents:   map[string]config.AgentConfig{"sre": {RoutePrefix: "/sre"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	eng.SetApprovalHandlers(rdpolicy.NewApprovalHandler())

	for _, tc := range []struct {
		name  string
		event sdk.ActionEvent
	}{
		{
			name: "edited_draft_reply",
			event: sdk.ActionEvent{
				Action:           sdk.ApprovalActionApprove,
				ActorID:          "ou_owner",
				Channel:          "feishu",
				EditedDraftReply: "INJECTED_VIA_EDITED_DRAFT",
			},
		},
		{
			name: "context_value",
			event: sdk.ActionEvent{
				Action:   sdk.ApprovalActionApprove,
				ActorID:  "ou_owner",
				Channel:  "feishu",
				Metadata: map[string]string{sdk.MetaKeyContextValue: "INJECTED_VIA_CONTEXT_VALUE"},
			},
		},
		{
			name: "owner_decision_note",
			event: sdk.ActionEvent{
				Action:   sdk.ApprovalActionApprove,
				ActorID:  "ou_owner",
				Channel:  "feishu",
				Metadata: map[string]string{"owner_decision_note": "INJECTED_VIA_OWNER_NOTE"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apr, reqErr := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "sre", "Check pod restarts", ApprovalPayload{
				Prompt: "inspect order-api restarts",
			}, "feishu", "oc_ops_group")
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			ev := tc.event
			ev.ApprovalID = apr.ID
			out, actErr := eng.HandleAction(ctx, ev)
			if actErr != nil || out.Status != store.ApprovalApproved {
				t.Fatalf("expected approval to succeed, got out=%+v err=%v", out, actErr)
			}
			if capExec.lastReq.UntrustedContent != "inspect order-api restarts" {
				t.Fatalf("expected unmodified UntrustedContent, got %q", capExec.lastReq.UntrustedContent)
			}
			if _, ok := capExec.lastReq.Metadata["owner_decision_note"]; ok {
				t.Fatalf("unexpected owner_decision_note in metadata: %#v", capExec.lastReq.Metadata)
			}
		})
	}
}

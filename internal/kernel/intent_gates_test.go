package kernel

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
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

	cls := &captureStructuredClassifier{
		verdict: IntentClassification{
			Intent:         IntentTriage,
			Confidence:     0.91,
			Reason:         "vague failure report without stacktrace or request_id",
			EvidenceStatus: EvidenceMissingKeyClue,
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
	cls.verdict = IntentClassification{
		Intent:         IntentTriage,
		Confidence:     0.95,
		EvidenceStatus: EvidenceMissingKeyClue,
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
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			metaVisionOCRText:   "some unrelated chart",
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
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			metaVisionOCRText:   "panic: runtime error in OrderController.Submit",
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
	cls.verdict = IntentClassification{
		Intent:         IntentTriage,
		Confidence:     0.90,
		EvidenceStatus: EvidenceMissingKeyClue,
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

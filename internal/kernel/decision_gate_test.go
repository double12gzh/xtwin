package kernel

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func newDecisionGateTestEngine(t *testing.T) (*Engine, store.Repository, *capturePromptExecutor, *mockRadarInteractiveChannel, *captureStructuredClassifier) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "decision-gate-test",
			TaskIDPrefix: "DG",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAutoLowRisk, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "ou_owner"},
		Roles:    config.RolesConfig{Default: "triage"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"triage": {
				RoutePrefix:          "/triage",
				MentionAliases:       []string{"oncall"},
				MatchThreads:         []string{"oc_ops_group"},
				DecisionCodeTarget:   "coder",
				DecisionTriageTarget: "triage",
			},
			"coder": {
				RoutePrefix:     "/coder",
				IsolateWorktree: false,
			},
		},
		Admission: config.AdmissionConfig{Enabled: true},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	cls := &captureStructuredClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentDecision,
			Confidence:     0.95,
			Reason:         "unclear whether fix requires code change or triage first",
			EvidenceStatus: intake.EvidenceSufficient,
		},
	}
	eng.SetIntentClassifier(cls)
	return eng, st, capExec, mockCh, cls
}

func TestDecisionGateCardActionsAndQuotedReplyDispatch(t *testing.T) {
	ctx := context.Background()
	eng, _, capExec, mockCh, _ := newDecisionGateTestEngine(t)

	// 1. Stage-2 decision intent with decision targets emits ApprovalKindDecisionGate with 0 executor calls.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-dg-1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall checkout returns 500 on empty coupon",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyMessageID:    "om_src_dg_1",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent decision failed: %v", err)
	}
	if !res1.SuppressSourceReply || res1.Approval == nil || capExec.calls != 0 {
		t.Fatalf("expected 0-token decision gate approval, got res=%+v calls=%d", res1, capExec.calls)
	}
	if res1.Approval.Kind != store.ApprovalKindDecisionGate {
		t.Fatalf("expected kind=%q, got %q", store.ApprovalKindDecisionGate, res1.Approval.Kind)
	}

	mockCh.mu.Lock()
	if len(mockCh.sentCards) != 1 {
		mockCh.mu.Unlock()
		t.Fatalf("expected 1 DM decision card, got %d", len(mockCh.sentCards))
	}
	card := mockCh.sentCards[0].Card
	mockCh.mu.Unlock()
	view := sdk.BuildApprovalCardView(card)
	if len(view.Actions) != 3 || view.Actions[0].ID != sdk.ApprovalActionDecisionCode ||
		view.Actions[1].ID != sdk.ApprovalActionDecisionTriage ||
		view.Actions[2].ID != sdk.ApprovalActionDecisionDismiss {
		t.Fatalf("unexpected pre-draft decision gate view actions: %+v", view.Actions)
	}

	// 2. Owner quote-reply via DM matching ExternalRef routes "开发/worktree" -> decision_code -> coder agent.
	dmReplyRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-dg-quote-1",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "让开发开 worktree 修一下，加上单测",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
			sdk.MetaKeyReplyTo:  res1.Approval.ExternalRef,
		},
	})
	if err != nil {
		t.Fatalf("quoted reply decision_code failed: %v", err)
	}
	if dmReplyRes.Status != "control" || capExec.calls != 1 {
		t.Fatalf("expected control dispatch with 1 executor call, got res=%+v calls=%d", dmReplyRes, capExec.calls)
	}
	if capExec.lastReq.AgentName != "coder" ||
		capExec.lastReq.Metadata[guard.MetaKeyIntent] != guard.IntentCodeFix ||
		capExec.lastReq.Metadata["owner_decision_note"] != "让开发开 worktree 修一下，加上单测" {
		t.Fatalf("unexpected coder dispatch request: %+v", capExec.lastReq)
	}

	// 3. Replaying card action on already decided gate returns idempotent already_decided without duplicate dispatch.
	if dupOut, dupErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res1.Approval.ID,
		Action:     sdk.ApprovalActionDecisionCode,
		ActorID:    "ou_owner",
		Channel:    "feishu",
	}); dupErr != nil || dupOut.Status != "already_decided" || capExec.calls != 1 {
		t.Fatalf("expected idempotent already_decided with calls=1, got out=%+v err=%v calls=%d", dupOut, dupErr, capExec.calls)
	}

	// 4. RadarService.InterceptRadarDMDraft with intent=decision also emits decision_gate and supports send_draft_reply & dismiss.
	res2, err := eng.Radar().InterceptRadarDMDraft(ctx, sdk.Event{
		ID:       "ev-dg-radar-1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall service latency spike on region-b",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID: "om_src_dg_2",
		},
	}, intake.RouteResult{AgentName: "triage", Body: "service latency spike on region-b"}, store.GateState{Mode: config.GateAutoLowRisk}, sdk.DispatchResult{}, "Draft group response", map[string]string{
		guard.MetaKeyIntent: guard.IntentDecision,
	}, time.Now())
	if err != nil || res2.Approval == nil || res2.Approval.Kind != store.ApprovalKindDecisionGate {
		t.Fatalf("expected Radar InterceptRadarDMDraft to emit decision_gate, got res=%+v err=%v", res2, err)
	}
	var payload ApprovalPayload
	if uErr := json.Unmarshal([]byte(res2.Approval.PayloadJSON), &payload); uErr != nil {
		t.Fatal(uErr)
	}
	if payload.DecisionCodeAgent != "coder" || payload.DecisionTriageAgent != "triage" {
		t.Fatalf("unexpected decision targets in payload: %+v", payload)
	}

	// Send draft reply action from decision gate delivers reply to source group!
	sentOut, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res2.Approval.ID,
		Action:     sdk.ApprovalActionSendDraftReply,
		ActorID:    "ou_owner",
		Channel:    "feishu",
	})
	if err != nil || sentOut.Status != "sent" {
		t.Fatalf("expected send_draft_reply on decision_gate to succeed, got out=%+v err=%v", sentOut, err)
	}

	// 5. Quoted-text containing "Decision Gate | APR-..." with dismiss keyword dismisses with 0 executor calls,
	// and concurrent quote-reply racing guarantees only 1 winner.
	res3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-dg-3",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall minor warning alert",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || res3.Approval == nil {
		t.Fatalf("expected third decision gate queued, got res=%+v err=%v", res3, err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners int
	var skipped int
	for _, msg := range []string{"忽略，我来处理", "先查日志排障"} {
		wg.Add(1)
		go func(text string) {
			defer wg.Done()
			r, rErr := eng.HandleEvent(ctx, sdk.Event{
				Channel:  "feishu",
				ActorID:  "ou_owner",
				ThreadID: "dm:ou_owner",
				Kind:     "message",
				Text:     text,
				Metadata: map[string]string{
					sdk.MetaKeyChatType:   sdk.ChatTypeDirect,
					sdk.MetaKeyQuotedText: "Decision Gate | " + res3.Approval.ID,
				},
			})
			mu.Lock()
			if rErr == nil && r.Status == "control" {
				if strings.Contains(r.Reply, "already_decided") {
					skipped++
				} else {
					winners++
				}
			}
			mu.Unlock()
		}(msg)
	}
	wg.Wait()
	if winners != 1 || skipped != 1 {
		t.Fatalf("expected 1 concurrent winner and 1 idempotent skip for decision gate quote-reply, got winners=%d skipped=%d", winners, skipped)
	}
}

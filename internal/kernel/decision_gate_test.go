package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type draftSyncRecord struct {
	taskID string
	status string
	fields map[string]any
}

type draftTicketMockExecutor struct {
	mu           sync.Mutex
	draftErr     error
	draftReqs    []sdk.DraftTicketRequest
	executeReqs  []sdk.DispatchRequest
	handoffReqs  []sdk.HandoffRequest
	followupReqs []sdk.FollowupRequest
	syncs        []draftSyncRecord
}

func (m *draftTicketMockExecutor) Name() string { return "mock-orch" }
func (m *draftTicketMockExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{AsyncDispatch: true}
}
func (m *draftTicketMockExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.Name(), State: sdk.HealthHealthy}
}
func (m *draftTicketMockExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executeReqs = append(m.executeReqs, req)
	return sdk.DispatchResult{
		Executor:     m.Name(),
		AgentName:    req.AgentName,
		ExternalID:   fmt.Sprintf("ACME-%d", 100+len(m.executeReqs)),
		AsyncPending: true,
		Output:       "executed new issue",
	}, nil
}
func (m *draftTicketMockExecutor) CreateDraftTicket(_ context.Context, req sdk.DraftTicketRequest) (sdk.DraftTicketResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.draftReqs = append(m.draftReqs, req)
	if m.draftErr != nil {
		return sdk.DraftTicketResult{}, m.draftErr
	}
	extID := fmt.Sprintf("ACME-%d", 41+len(m.draftReqs))
	return sdk.DraftTicketResult{
		Executor:   m.Name(),
		ExternalID: extID,
		URL:        "https://tracker.example.com/issues/" + extID,
		Status:     req.Status,
	}, nil
}
func (m *draftTicketMockExecutor) AppendFollowup(_ context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.followupReqs = append(m.followupReqs, req)
	return sdk.FollowupResult{ExternalID: req.ExternalID, Status: "todo", Woke: req.Wake}, nil
}
func (m *draftTicketMockExecutor) HandoffTask(_ context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handoffReqs = append(m.handoffReqs, req)
	return sdk.HandoffResult{
		ExternalID: req.ExternalID,
		ToAgent:    req.ToAgent,
		Status:     "todo",
		Output:     "handed off " + req.ExternalID + " to " + req.ToAgent,
	}, nil
}
func (m *draftTicketMockExecutor) SyncTask(_ context.Context, taskID, status string, fields map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	m.syncs = append(m.syncs, draftSyncRecord{taskID: taskID, status: status, fields: cp})
	return nil
}

type draftTicketPluginHost struct {
	exec     sdk.Executor
	channels []sdk.Channel
	trackers []sdk.Tracker
}

func (h *draftTicketPluginHost) ResolveExecutor(string) (sdk.Executor, bool) {
	return h.exec, h.exec != nil
}
func (h *draftTicketPluginHost) EvaluateHooks(context.Context, sdk.HookStage, sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (h *draftTicketPluginHost) Channels() []sdk.Channel { return h.channels }
func (h *draftTicketPluginHost) Trackers() []sdk.Tracker { return h.trackers }

func newCodeFixDraftTicketTestEngine(t *testing.T, execImpl sdk.Executor) (*Engine, *store.Store, *mockRadarInteractiveChannel, *captureStructuredClassifier) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "codefix-draft-test",
			TaskIDPrefix: "CF",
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
				OrchestratorTarget:   map[string]string{"project": "Project Demo", "agent": "triage"},
				DecisionCodeTarget:   "coder",
				DecisionTriageTarget: "triage",
			},
			"coder": {
				RoutePrefix:        "/coder",
				OrchestratorTarget: map[string]string{"project": "Project Demo", "agent": "Coder Display"},
				IsolateWorktree:    false,
			},
		},
		Admission: config.AdmissionConfig{Enabled: true},
		Executor:  config.ExecutorConfig{Type: execImpl.Name(), RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mockCh := &mockRadarInteractiveChannel{name: "dingtalk"}
	var trackers []sdk.Tracker
	if tr, ok := execImpl.(sdk.Tracker); ok {
		trackers = append(trackers, tr)
	}
	eng := NewEngine(cfg, st, &draftTicketPluginHost{
		exec:     execImpl,
		channels: []sdk.Channel{mockCh},
		trackers: trackers,
	})
	cls := &captureStructuredClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentCodeFix,
			Confidence:     0.95,
			Reason:         "feature request to add batch export endpoint",
			EvidenceStatus: intake.EvidenceSufficient,
		},
	}
	eng.SetIntentClassifier(cls)
	return eng, st, mockCh, cls
}

func TestCodeFixPreCreatesDraftTicketAndDispatchesOnOwnerConfirm(t *testing.T) {
	ctx := context.Background()
	orch := &draftTicketMockExecutor{}
	eng, st, mockCh, _ := newCodeFixDraftTicketTestEngine(t, orch)

	// 1. Stage-2 IntentCodeFix with DecisionCodeTarget pre-creates backlog ticket + sends Owner DM gate (0 Execute calls).
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-1",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall please add CSV batch export support for orders",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyMessageID:    "om_src_cf_1",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent code_fix failed: %v", err)
	}
	if !res1.SuppressSourceReply || res1.Approval == nil || res1.Approval.Kind != store.ApprovalKindDecisionGate {
		t.Fatalf("expected decision_gate approval suppressing group reply, got %+v", res1)
	}
	if len(orch.draftReqs) != 1 || len(orch.executeReqs) != 0 || len(orch.handoffReqs) != 0 {
		t.Fatalf("expected 1 CreateDraftTicket and 0 Execute/Handoff calls, got draft=%d exec=%d handoff=%d",
			len(orch.draftReqs), len(orch.executeReqs), len(orch.handoffReqs))
	}
	if orch.draftReqs[0].Status != "backlog" || orch.draftReqs[0].Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"project"] != "Project Demo" {
		t.Fatalf("unexpected draft ticket request: %+v", orch.draftReqs[0])
	}

	var payload1 ApprovalPayload
	if jErr := json.Unmarshal([]byte(res1.Approval.PayloadJSON), &payload1); jErr != nil {
		t.Fatal(jErr)
	}
	if payload1.TaskID == "" || payload1.Metadata[sdk.MetaKeyExternalID] != "ACME-42" ||
		payload1.Metadata[metaKeyDecisionDefaultAction] != sdk.ApprovalActionDecisionCode {
		t.Fatalf("expected pre-created task & ACME-42 in approval payload, got %+v", payload1)
	}
	pendingTask, err := st.GetTask(ctx, payload1.TaskID)
	if err != nil || pendingTask.Status != store.TaskStatusPending || pendingTask.ExternalID != "ACME-42" {
		t.Fatalf("expected pending local task linked to ACME-42, got task=%+v err=%v", pendingTask, err)
	}

	mockCh.mu.Lock()
	if len(mockCh.sentCards) != 1 || !strings.Contains(mockCh.sentCards[0].Card.Summary, "ACME-42") {
		mockCh.mu.Unlock()
		t.Fatalf("expected owner DM card referencing ACME-42, got %+v", mockCh.sentCards)
	}
	mockCh.mu.Unlock()

	// 2. Owner confirms via generic /approve (or quote-reply without explicit keyword):
	//    defaults to decision_code -> coder, calls HandoffTask on ACME-42 with 0 Execute calls, and replays idempotently.
	out1, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res1.Approval.ID,
		Action:     sdk.ApprovalActionApprove,
		ActorID:    "ou_owner",
		Channel:    "dingtalk",
	})
	if err != nil || out1.Status != store.ApprovalApproved {
		t.Fatalf("expected approval confirm to succeed, got out=%+v err=%v", out1, err)
	}
	if len(orch.handoffReqs) != 1 || len(orch.executeReqs) != 0 {
		t.Fatalf("expected 1 HandoffTask and 0 Execute calls (no duplicate issue), got handoff=%d exec=%d",
			len(orch.handoffReqs), len(orch.executeReqs))
	}
	hr := orch.handoffReqs[0]
	if hr.ExternalID != "ACME-42" || hr.ToAgent != "coder" || hr.Role != "implement" || !hr.Wake ||
		hr.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"agent"] != "Coder Display" {
		t.Fatalf("unexpected HandoffTask request: %+v", hr)
	}
	dispatchedTask, err := st.GetTask(ctx, payload1.TaskID)
	if err != nil || dispatchedTask.Status != TaskStatusDispatched || dispatchedTask.AgentName != "coder" {
		t.Fatalf("expected existing local task updated to dispatched/coder, got task=%+v err=%v", dispatchedTask, err)
	}
	if dupOut, dupErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res1.Approval.ID,
		Action:     sdk.ApprovalActionDecisionCode,
		ActorID:    "ou_owner",
		Channel:    "dingtalk",
	}); dupErr != nil || dupOut.Status != "already_decided" || len(orch.handoffReqs) != 1 {
		t.Fatalf("expected idempotent replay without second handoff, got out=%+v err=%v handoffs=%d", dupOut, dupErr, len(orch.handoffReqs))
	}

	// 3. Second feature request dismissed by owner via quote-reply -> silently closes ACME-43 with no_wake=true.
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-2",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall please add dark mode toggle for reports",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyMessageID:    "om_src_cf_2",
		},
	})
	if err != nil || res2.Approval == nil {
		t.Fatalf("second code_fix event failed: res=%+v err=%v", res2, err)
	}
	var payload2 ApprovalPayload
	if uErr := json.Unmarshal([]byte(res2.Approval.PayloadJSON), &payload2); uErr != nil {
		t.Fatal(uErr)
	}
	dmDismiss, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-dismiss",
		Channel:  "dingtalk",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "忽略，先不做这个",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
			sdk.MetaKeyReplyTo:  res2.Approval.ExternalRef,
		},
	})
	if err != nil || dmDismiss.Status != "control" {
		t.Fatalf("expected quote-reply dismiss to succeed, got res=%+v err=%v", dmDismiss, err)
	}
	closedTask, err := st.GetTask(ctx, payload2.TaskID)
	if err != nil || closedTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected dismissed pre-created task closed, got task=%+v err=%v", closedTask, err)
	}
	if len(orch.syncs) != 1 || orch.syncs[0].status != store.TaskStatusClosed ||
		orch.syncs[0].fields[sdk.TrackerSyncFieldNoWake] != true ||
		orch.syncs[0].fields["external_id"] != "ACME-43" {
		t.Fatalf("expected silent tracker close for ACME-43, got %+v", orch.syncs)
	}
	if len(orch.handoffReqs) != 1 || len(orch.executeReqs) != 0 {
		t.Fatalf("dismiss must not dispatch or handoff, got handoff=%d exec=%d", len(orch.handoffReqs), len(orch.executeReqs))
	}

	// 4. Ambiguous owner quote-reply on pre-ticketed code_fix gate defaults to decision_code ("coder").
	res3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-3",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall please support JSON export",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil || res3.Approval == nil {
		t.Fatalf("third code_fix event failed: res=%+v err=%v", res3, err)
	}
	dmApprove, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-confirm-3",
		Channel:  "dingtalk",
		ActorID:  "ou_owner",
		ThreadID: "dm:ou_owner",
		Kind:     "message",
		Text:     "同意按这个方案做",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeDirect,
			sdk.MetaKeyQuotedText: "Decision Gate | " + res3.Approval.ID,
		},
	})
	if err != nil || dmApprove.Status != "control" {
		t.Fatalf("expected quote-reply confirm to succeed, got res=%+v err=%v", dmApprove, err)
	}
	if len(orch.handoffReqs) != 2 || orch.handoffReqs[1].ToAgent != "coder" || orch.handoffReqs[1].ExternalID != "ACME-44" {
		t.Fatalf("expected second handoff to coder for ACME-44, got %+v", orch.handoffReqs)
	}
}

func TestCodeFixDecisionGateFallbackWithoutDraftOrchestrator(t *testing.T) {
	ctx := context.Background()

	// Case A: Non-DraftTicketOrchestrator executor (echo / capturePromptExecutor) still creates code_fix gate & dispatches to coder on /approve.
	eng, _, capExec, _, cls := newDecisionGateTestEngine(t)
	cls.verdict = intake.IntentClassification{
		Intent:         guard.IntentCodeFix,
		Confidence:     0.95,
		Reason:         "add new CLI flag",
		EvidenceStatus: intake.EvidenceSufficient,
	}
	resA, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-fallback-a",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall add --dry-run flag to export",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || resA.Approval == nil || capExec.calls != 0 {
		t.Fatalf("expected 0-token decision gate without pre-ticket, got res=%+v err=%v calls=%d", resA, err, capExec.calls)
	}
	outA, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: resA.Approval.ID,
		Action:     sdk.ApprovalActionApprove,
		ActorID:    "ou_owner",
		Channel:    "feishu",
	})
	if err != nil || outA.Status != store.ApprovalApproved || capExec.calls != 1 || capExec.lastReq.AgentName != "coder" {
		t.Fatalf("expected /approve on code_fix gate to dispatch directly to coder, got out=%+v err=%v calls=%d agent=%q",
			outA, err, capExec.calls, capExec.lastReq.AgentName)
	}

	// Case B: CreateDraftTicket fails -> fail-open to DecisionGate, and /approve falls back to Execute on coder.
	failingOrch := &draftTicketMockExecutor{draftErr: errors.New("tracker unavailable")}
	engB, _, _, _ := newCodeFixDraftTicketTestEngine(t, failingOrch)
	resB, err := engB.HandleEvent(ctx, sdk.Event{
		ID:       "ev-cf-fallback-b",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "oc_ops_group",
		Kind:     "message",
		Text:     "@oncall add webhook retry metric",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || resB.Approval == nil || len(failingOrch.draftReqs) != 1 || len(failingOrch.executeReqs) != 0 {
		t.Fatalf("expected fail-open decision gate after draft error, got res=%+v err=%v drafts=%d exec=%d",
			resB, err, len(failingOrch.draftReqs), len(failingOrch.executeReqs))
	}
	outB, err := engB.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: resB.Approval.ID,
		Action:     sdk.ApprovalActionApprove,
		ActorID:    "ou_owner",
		Channel:    "dingtalk",
	})
	if err != nil || outB.Status != store.ApprovalApproved || len(failingOrch.executeReqs) != 1 || failingOrch.executeReqs[0].AgentName != "coder" {
		t.Fatalf("expected /approve fallback to Execute on coder, got out=%+v err=%v execs=%+v",
			outB, err, failingOrch.executeReqs)
	}
}

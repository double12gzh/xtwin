package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type mockRadarInteractiveChannel struct {
	name string
	mu   sync.Mutex

	sentMsgs []struct {
		ThreadID string
		Text     string
	}
	sentCards []struct {
		ThreadID string
		Card     sdk.ApprovalCard
	}
	updatedCards []struct {
		Token    string
		Outcome  sdk.ActionOutcome
		Operator string
	}
}

func (m *mockRadarInteractiveChannel) Name() string { return m.name }

func (m *mockRadarInteractiveChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (m *mockRadarInteractiveChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentMsgs = append(m.sentMsgs, struct {
		ThreadID string
		Text     string
	}{ThreadID: threadID, Text: text})
	return nil
}

func (m *mockRadarInteractiveChannel) SendApprovalCard(_ context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentCards = append(m.sentCards, struct {
		ThreadID string
		Card     sdk.ApprovalCard
	}{ThreadID: threadID, Card: card})
	return "card_ref_" + card.ApprovalID, nil
}

func (m *mockRadarInteractiveChannel) UpdateCallbackCard(_ context.Context, token string, outcome sdk.ActionOutcome, operatorID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updatedCards = append(m.updatedCards, struct {
		Token    string
		Outcome  sdk.ActionOutcome
		Operator string
	}{Token: token, Outcome: outcome, Operator: operatorID})
	return nil
}

func (m *mockRadarInteractiveChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{SupportsInteractiveCards: true}
}

type mockRadarPlainChannel struct {
	name     string
	mu       sync.Mutex
	sentMsgs []struct {
		ThreadID string
		Text     string
	}
}

func (m *mockRadarPlainChannel) Name() string { return m.name }

func (m *mockRadarPlainChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (m *mockRadarPlainChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	id := strings.TrimSpace(ownerID)
	if id == "" {
		return "", false
	}
	if strings.HasPrefix(id, "dm:") || strings.HasPrefix(id, "cid") {
		return id, true
	}
	return "dm:" + id, true
}

func (m *mockRadarPlainChannel) DefaultThreadID() string { return "" }

func (m *mockRadarPlainChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentMsgs = append(m.sentMsgs, struct {
		ThreadID string
		Text     string
	}{ThreadID: threadID, Text: text})
	return nil
}

type mockRadarHost struct {
	exec     sdk.Executor
	channels []sdk.Channel
}

func (h *mockRadarHost) ResolveExecutor(name string) (sdk.Executor, bool) {
	if h.exec != nil && (name == "" || strings.EqualFold(name, h.exec.Name())) {
		return h.exec, true
	}
	return nil, false
}

func (h *mockRadarHost) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}

func (h *mockRadarHost) Channels() []sdk.Channel {
	return h.channels
}

type staticEchoExec struct{}

func (s *staticEchoExec) Name() string { return "echo" }

func (s *staticEchoExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{
		Executor:  "echo",
		AgentName: req.AgentName,
		Output:    "drafted answer for: " + strings.TrimSpace(req.UntrustedContent),
	}, nil
}

func (s *staticEchoExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "echo", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func TestRadarDMDraftInterceptionAndTrackAOwnerAutoResolve(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "radar-ws",
			TaskIDPrefix: "R",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:            config.GateAuto,
			OwnerIDs:        []string{"ou_owner_1"},
			OwnerDMThreadID: "ou_owner_dm_override",
		},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	host := &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{mockCh}}
	eng := NewEngine(cfg, st, host)

	// 1. Group @mention from non-owner under RadarMode=DM_DRAFT must NOT reply in group,
	// must skip public progress cards, and must route a draft_reply card to OwnerDMThreadID.
	colleagueEv1 := sdk.Event{
		ID:       "ev_grp_q1",
		Channel:  "feishu",
		ActorID:  "ou_colleague_a",
		ThreadID: "oc_support_group",
		Kind:     "message",
		Text:     "why is order-api returning 502?",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_q1",
			sdk.MetaKeyBotAddressed: "true",
		},
	}
	if !eng.ShouldSkipProgress(colleagueEv1) {
		t.Fatal("expected ShouldSkipProgress=true for group DM_DRAFT event so progress card never leaks into group")
	}
	res1, err := eng.HandleEvent(ctx, colleagueEv1)
	if err != nil {
		t.Fatalf("HandleEvent colleagueEv1 failed: %v", err)
	}
	if !res1.SuppressSourceReply || res1.Reply != "" || res1.Approval == nil {
		t.Fatalf("expected suppressed group reply and pending draft_reply approval, got %+v", res1)
	}
	if len(mockCh.sentMsgs) != 0 {
		t.Fatalf("expected 0 messages sent to source group, got %+v", mockCh.sentMsgs)
	}
	if len(mockCh.sentCards) != 1 || mockCh.sentCards[0].ThreadID != "ou_owner_dm_override" || mockCh.sentCards[0].Card.Kind != store.ApprovalKindDraftReply {
		t.Fatalf("expected 1 draft_reply card sent to owner DM thread, got %+v", mockCh.sentCards)
	}
	apr1, err := st.GetApproval(ctx, res1.Approval.ID)
	if err != nil {
		t.Fatal(err)
	}
	if apr1.ExternalRef != "card_ref_"+apr1.ID || apr1.ThreadID != "ou_owner_dm_override" {
		t.Fatalf("expected ExternalRef and owner DM ThreadID persisted, got %+v", apr1)
	}
	var p1 ApprovalPayload
	_ = json.Unmarshal([]byte(apr1.PayloadJSON), &p1)
	if p1.SourceKind != sdk.SourceKindIMGroup || p1.SourceChatID != "oc_support_group" || p1.SourceMessageID != "om_q1" || !strings.Contains(p1.DraftReply, "order-api") {
		t.Fatalf("unexpected draft_reply payload: %+v", p1)
	}

	// Create a second pending draft_reply in the same group for a second question.
	colleagueEv2 := sdk.Event{
		ID:       "ev_grp_q2",
		Channel:  "feishu",
		ActorID:  "ou_colleague_b",
		ThreadID: "oc_support_group",
		Kind:     "message",
		Text:     "is example-service healthy?",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_q2",
			sdk.MetaKeyBotAddressed: "true",
		},
	}
	res2, err := eng.HandleEvent(ctx, colleagueEv2)
	if err != nil || res2.Approval == nil {
		t.Fatalf("HandleEvent colleagueEv2 failed: res=%+v err=%v", res2, err)
	}

	// 2. Owner issues an explicit /ask command in the group -> NOT intercepted into DM draft; replies directly!
	ownerCmdEv := sdk.Event{
		ID:       "ev_owner_cmd",
		Channel:  "feishu",
		ActorID:  "ou_owner_1",
		ThreadID: "oc_other_group",
		Kind:     "message",
		Text:     "/ask summarize deployment status",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_cmd_1",
			sdk.MetaKeyBotAddressed: "true",
		},
	}
	cmdRes, err := eng.HandleEvent(ctx, ownerCmdEv)
	if err != nil || cmdRes.SuppressSourceReply || cmdRes.Status != "ok" || cmdRes.Reply == "" {
		t.Fatalf("expected owner explicit /prefix command to reply directly, got res=%+v err=%v", cmdRes, err)
	}

	// 3. Track A (Quoted reply): Owner replies directly to om_q1 in oc_support_group (without @bot).
	// Must resolve ONLY apr1 to resolved_by_owner, update apr1's DM card, and suppress any bot reply!
	ownerQuoteReply := sdk.Event{
		ID:        "ev_owner_reply_1",
		Channel:   "feishu",
		ActorID:   "ou_owner_1",
		ThreadID:  "oc_support_group",
		Kind:      "message",
		Text:      "upstream timeout fixed, retry now",
		Timestamp: time.Now().UTC().Add(2 * time.Second),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_r1",
			sdk.MetaKeyReplyTo:      "om_q1",
			sdk.MetaKeyBotAddressed: "false",
		},
	}
	rReply1, err := eng.HandleEvent(ctx, ownerQuoteReply)
	if err != nil {
		t.Fatalf("HandleEvent ownerQuoteReply failed: %v", err)
	}
	if !rReply1.SuppressSourceReply || rReply1.Reply != "" {
		t.Fatalf("expected normal owner reply in group NOT to dispatch bot reply, got %+v", rReply1)
	}
	gotApr1, _ := st.GetApproval(ctx, apr1.ID)
	gotApr2, _ := st.GetApproval(ctx, res2.Approval.ID)
	if gotApr1.Status != store.ApprovalResolvedByOwner || gotApr1.DecidedBy != "ou_owner_1" {
		t.Fatalf("expected apr1 resolved_by_owner by ou_owner_1, got %+v", gotApr1)
	}
	if gotApr2.Status != store.ApprovalPending {
		t.Fatalf("expected apr2 to remain pending when owner quoted om_q1 specifically, got %+v", gotApr2)
	}
	if len(mockCh.updatedCards) != 1 || mockCh.updatedCards[0].Token != "card_ref_"+apr1.ID || mockCh.updatedCards[0].Outcome.Status != store.ApprovalResolvedByOwner || mockCh.updatedCards[0].Outcome.Theme != "grey" || !strings.Contains(mockCh.updatedCards[0].Outcome.Title, "Resolved in Group") {
		t.Fatalf("expected apr1 DM card updated with resolved_by_owner / Resolved in Group / grey, got %+v", mockCh.updatedCards)
	}

	// 4. Track A (General group message): Owner posts a general message in oc_support_group -> resolves apr2!
	ownerGeneralMsg := sdk.Event{
		ID:        "ev_owner_reply_2",
		Channel:   "feishu",
		ActorID:   "ou_owner_1",
		ThreadID:  "oc_support_group",
		Kind:      "message",
		Text:      "example-service is green as well",
		Timestamp: time.Now().UTC().Add(5 * time.Second),
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_r2",
			sdk.MetaKeyBotAddressed: "false",
		},
	}
	rReply2, err := eng.HandleEvent(ctx, ownerGeneralMsg)
	if err != nil || !rReply2.SuppressSourceReply || rReply2.Reply != "" {
		t.Fatalf("expected owner general group message to auto-resolve apr2 quietly, got res=%+v err=%v", rReply2, err)
	}
	gotApr2After, _ := st.GetApproval(ctx, res2.Approval.ID)
	if gotApr2After.Status != store.ApprovalResolvedByOwner {
		t.Fatalf("expected apr2 resolved_by_owner after general owner message in group, got %+v", gotApr2After)
	}

	audits, err := st.ListAudits(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	autoResolveAudits := 0
	for _, a := range audits {
		if a.Action == "approval.auto_resolve_owner" {
			autoResolveAudits++
		}
	}
	if autoResolveAudits != 2 {
		t.Fatalf("expected 2 approval.auto_resolve_owner audit entries, got %d", autoResolveAudits)
	}

	// 5. Approving a DM_DRAFT approval via CLI-style `Action: "approve"` (not just `send_draft_reply`)
	// must deliver DraftReply to SourceChatID rather than re-running executeApprovedAction!
	colleagueEv3 := sdk.Event{
		ID:       "ev_grp_q3",
		Channel:  "feishu",
		ActorID:  "ou_colleague_c",
		ThreadID: "oc_support_group",
		Kind:     "message",
		Text:     "please confirm retry window",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyMessageID:    "om_q3",
			sdk.MetaKeyBotAddressed: "true",
		},
	}
	res3, err := eng.HandleEvent(ctx, colleagueEv3)
	if err != nil || res3.Approval == nil {
		t.Fatalf("HandleEvent colleagueEv3 failed: res=%+v err=%v", res3, err)
	}
	outApprove, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res3.Approval.ID,
		Action:     "approve",
		ActorID:    "ou_owner_1",
		Channel:    "feishu",
	})
	if err != nil || outApprove.Status != "sent" {
		t.Fatalf("expected Action=approve on draft_reply to send draft reply (status=sent), got out=%+v err=%v", outApprove, err)
	}
	if len(mockCh.sentMsgs) != 1 || mockCh.sentMsgs[0].ThreadID != "oc_support_group" || !strings.Contains(mockCh.sentMsgs[0].Text, "confirm retry window") {
		t.Fatalf("expected draft reply delivered to oc_support_group, got %+v", mockCh.sentMsgs)
	}
}

func TestRadarSoloFallbackPlainChannelAndDigestCommand(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// 1. Solo config without owner_ids must NOT intercept group messages into DM drafts.
	soloCfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "solo-ws",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "solo-data"),
			LogDir:       filepath.Join(ws, "solo-logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	soloSt, err := store.Open(ctx, soloCfg.Workspace.DataDir, soloCfg.Workspace.TaskIDPrefix, soloCfg.Gate.Mode, soloCfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = soloSt.Close() }()

	soloEng := NewEngine(soloCfg, soloSt, &mockRadarHost{exec: &staticEchoExec{}})
	soloRes, err := soloEng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_solo_grp",
		Channel:  "telegram",
		ActorID:  "user_1",
		ThreadID: "-1001",
		Text:     "hello from solo group",
		Metadata: map[string]string{"chat_type": "group", "bot_addressed": "true"},
	})
	if err != nil || soloRes.SuppressSourceReply || soloRes.Status != "ok" || soloRes.Reply == "" {
		t.Fatalf("expected solo workspace without owner_ids to reply normally, got res=%+v err=%v", soloRes, err)
	}

	// 1b. Solo workspace with owner_ids (RBAC only, no owner_dm_thread_id, untouched init radar state)
	// replies directly in group by default, and activates DM_DRAFT once operator explicitly runs `/radar DM_DRAFT`.
	soloRBACCfg := *soloCfg
	soloRBACCfg.Workspace.DataDir = filepath.Join(ws, "solo-rbac-data")
	soloRBACCfg.Gate = config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"odt-owner"}}
	soloRBACSt, err := store.Open(ctx, soloRBACCfg.Workspace.DataDir, "SR", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = soloRBACSt.Close() }()
	soloPlainCh := &mockRadarPlainChannel{name: "dingtalk"}
	soloRBACEng := NewEngine(&soloRBACCfg, soloRBACSt, &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{soloPlainCh}})

	directRes, err := soloRBACEng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_solo_rbac_direct",
		Channel:  "dingtalk",
		ActorID:  "odt-bob",
		ThreadID: "cid-sc05",
		Text:     "real incident: ingress 503 spike",
		Metadata: map[string]string{"chat_type": "group", "bot_addressed": "true"},
	})
	if err != nil || directRes.SuppressSourceReply || directRes.Status != "ok" || directRes.Reply == "" {
		t.Fatalf("expected solo workspace with RBAC-only owner_ids to reply directly before explicit /radar DM_DRAFT, got res=%+v err=%v", directRes, err)
	}
	if _, err := soloRBACEng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_solo_enable_radar",
		Channel: "dingtalk",
		ActorID: "odt-owner",
		Text:    "/radar DM_DRAFT",
	}); err != nil {
		t.Fatal(err)
	}
	interceptedSoloRes, err := soloRBACEng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_solo_rbac_draft",
		Channel:  "dingtalk",
		ActorID:  "odt-bob",
		ThreadID: "cid-sc05",
		Text:     "second incident after /radar DM_DRAFT",
		Metadata: map[string]string{"chat_type": "group", "bot_addressed": "true"},
	})
	if err != nil || !interceptedSoloRes.SuppressSourceReply || interceptedSoloRes.Approval == nil {
		t.Fatalf("expected solo workspace to intercept after explicit /radar DM_DRAFT, got res=%+v err=%v", interceptedSoloRes, err)
	}

	// 2. Plain non-interactive channel (e.g. dingtalk) falls back to Channel.Send to dm:<ownerID> and /digest works on LaneControlRO.
	teamCfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "dt-radar-ws",
			TaskIDPrefix: "D",
			DataDir:      filepath.Join(ws, "dt-data"),
			LogDir:       filepath.Join(ws, "dt-logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"DdOwner01"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	teamSt, err := store.Open(ctx, teamCfg.Workspace.DataDir, teamCfg.Workspace.TaskIDPrefix, teamCfg.Gate.Mode, teamCfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = teamSt.Close() }()

	plainCh := &mockRadarPlainChannel{name: "dingtalk"}
	teamEng := NewEngine(teamCfg, teamSt, &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{plainCh}})

	if lane := execrt.ClassifyEventLane(teamEng.Router(), sdk.Event{Text: "/digest"}); lane != execrt.LaneControlRO {
		t.Fatalf("expected /digest classified to %s, got %s", execrt.LaneControlRO, lane)
	}

	dtRes, err := teamEng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_dt_grp_1",
		Channel:  "dingtalk",
		ActorID:  "DdColleague01",
		ThreadID: "cid_ops_group",
		Text:     "please check gateway latency",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyMessageID: "dt_m1", sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || !dtRes.SuppressSourceReply || dtRes.Approval == nil {
		t.Fatalf("expected dingtalk group message intercepted to draft_reply, got res=%+v err=%v", dtRes, err)
	}
	if len(plainCh.sentMsgs) != 1 || plainCh.sentMsgs[0].ThreadID != "dm:DdOwner01" || !strings.Contains(plainCh.sentMsgs[0].Text, dtRes.Approval.ID) {
		t.Fatalf("expected plain channel fallback DM sent to dm:DdOwner01, got %+v", plainCh.sentMsgs)
	}

	// Add a pending task_dispatch approval and verify /digest output & owner authorization.
	taskApr, err := teamEng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Deploy example-service", ApprovalPayload{Prompt: "deploy"}, "dingtalk", "dm:DdOwner01")
	if err != nil {
		t.Fatal(err)
	}
	if _, unauthErr := teamEng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_digest_unauth",
		Channel: "dingtalk",
		ActorID: "DdStranger",
		Text:    "/digest",
	}); !errors.Is(unauthErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /digest, got %v", unauthErr)
	}

	digestRes, err := teamEng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_digest_owner",
		Channel: "dingtalk",
		ActorID: "DdOwner01",
		Text:    "/digest",
	})
	if err != nil || digestRes.Status != "control" || digestRes.Route.Action != intake.ControlDigest {
		t.Fatalf("unexpected /digest result: %+v err=%v", digestRes, err)
	}
	if !strings.Contains(digestRes.Reply, dtRes.Approval.ID) || !strings.Contains(digestRes.Reply, taskApr.ID) || !strings.Contains(digestRes.Reply, "draft_reply=1") || !strings.Contains(digestRes.Reply, "task_dispatch=1") {
		t.Fatalf("expected /digest summary to list both approvals and counts, got %q", digestRes.Reply)
	}

	// Verify 8h proactive digest cooldown ("radar:digest") prevents notification spam.
	proactiveSent := 0
	sent1, _, err := MaybeSendProactiveDigest(ctx, "[XTwin]", teamSt, func(_ context.Context, _ string) error {
		proactiveSent++
		return nil
	}, 0)
	if err != nil || !sent1 || proactiveSent != 1 {
		t.Fatalf("expected first proactive digest to send, got sent=%v count=%d err=%v", sent1, proactiveSent, err)
	}
	sent2, _, err := MaybeSendProactiveDigest(ctx, "[XTwin]", teamSt, func(_ context.Context, _ string) error {
		proactiveSent++
		return nil
	}, 0)
	if err != nil || sent2 || proactiveSent != 1 {
		t.Fatalf("expected second proactive digest within 8h cooldown to be suppressed, got sent=%v count=%d err=%v", sent2, proactiveSent, err)
	}
}

func TestEditDraftControlCommandConfirmURLAndOptionIndexResolution(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "c3-radar-ws",
			TaskIDPrefix: "C",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}, OwnerDMThreadID: "dm_owner_1"},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	icCh := &mockRadarInteractiveChannel{name: "dingtalk"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{icCh}})
	eng.SetActionConfirmURLMinter(func(apr store.Approval, _ time.Duration) string {
		return "https://console.internal.test/act/tok-" + apr.ID
	})

	// 1. Router parses /edit <APR-ID> <revised reply> as ActionEditDraft on LaneInteractive.
	parsed := eng.ParseRoute("/edit C-APR-001 Revised production timeline: 15m ETA.")
	if parsed.Mode != intake.RouteModeControl || parsed.Action != intake.ActionEditDraft || parsed.Arg != "C-APR-001" || parsed.Body != "Revised production timeline: 15m ETA." {
		t.Fatalf("unexpected /edit route parse: %+v", parsed)
	}
	if lane := execrt.ClassifyEventLane(eng.Router(), sdk.Event{Text: "/edit C-APR-001 hi"}); lane != execrt.LaneInteractive {
		t.Fatalf("expected /edit on LaneInteractive, got %s", lane)
	}

	// 2. Create draft_reply via deliverRadarDraftCard -> card carries confirm_url, Question, Options, and ExternalRef.
	draftPayload := ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_edit",
		SourceMessageID: "msg_root_edit",
		OriginalText:    "When will the fix ship?",
		DraftReply:      "Initial draft reply.",
		Question:        "How should we respond?",
		Options:         []string{"Ship now", "Hold for QA"},
	}
	draftApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Ship ETA", draftPayload, "dingtalk", "dm_owner_1")
	if err != nil {
		t.Fatal(err)
	}
	eng.Radar().DeliverRadarDraftCard(ctx, &draftApr, draftPayload, "dm_owner_1")
	if len(icCh.sentCards) != 1 {
		t.Fatalf("expected 1 interactive draft card, got %d", len(icCh.sentCards))
	}
	sentCard := icCh.sentCards[0].Card
	if sentCard.Metadata["confirm_url"] != "https://console.internal.test/act/tok-"+draftApr.ID ||
		sentCard.Question != "How should we respond?" || len(sentCard.Options) != 2 {
		t.Fatalf("expected confirm_url, Question, and Options on interactive draft card, got %+v", sentCard)
	}

	// Non-owner /edit must fail with ErrUnauthorized.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_edit_unauth",
		Channel: "dingtalk",
		ActorID: "u_intruder",
		Text:    "/edit " + draftApr.ID + " spoofed reply",
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /edit, got %v", err)
	}

	// Missing revised text must fail with ErrParamInvalid.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_edit_empty",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/edit " + draftApr.ID,
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for empty /edit text, got %v", err)
	}

	// Valid owner /edit sends revised reply to cid_grp_edit AND updates interactive DM card via ExternalRef!
	editRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_edit_ok",
		Channel:  "dingtalk",
		ActorID:  "u_owner",
		ThreadID: "dm_owner_1",
		Text:     "/edit " + draftApr.ID + " Confirmed: fix rolls out in 10 minutes.",
	})
	if err != nil || editRes.Status != intake.RouteModeControl || !strings.Contains(editRes.Reply, draftApr.ID) {
		t.Fatalf("expected /edit control success, got res=%+v err=%v", editRes, err)
	}
	if len(icCh.sentMsgs) != 1 || icCh.sentMsgs[0].ThreadID != "cid_grp_edit" || !strings.Contains(icCh.sentMsgs[0].Text, "Confirmed: fix rolls out in 10 minutes.") {
		t.Fatalf("expected revised reply sent to cid_grp_edit, got %+v", icCh.sentMsgs)
	}
	if len(icCh.updatedCards) != 1 || icCh.updatedCards[0].Token != "card_ref_"+draftApr.ID {
		t.Fatalf("expected interactive DM card updated in-place after /edit, got %+v", icCh.updatedCards)
	}

	// 3. Plain-text channel fallback appends Confirm / Edit in Browser & Confirm in Browser links!
	plainCh := &mockRadarPlainChannel{name: "dingtalk"}
	engPlain := NewEngine(cfg, st, &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{plainCh}})
	engPlain.SetActionConfirmURLMinter(func(apr store.Approval, _ time.Duration) string {
		return "https://console.internal.test/act/tok-" + apr.ID
	})
	plainDraft, err := engPlain.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Plain draft", draftPayload, "dingtalk", "dm_owner_1")
	if err != nil {
		t.Fatal(err)
	}
	engPlain.Radar().DeliverRadarDraftCard(ctx, &plainDraft, draftPayload, "dm_owner_1")
	if len(plainCh.sentMsgs) != 1 || !strings.Contains(plainCh.sentMsgs[0].Text, "Confirm / Edit in Browser: https://console.internal.test/act/tok-"+plainDraft.ID) {
		t.Fatalf("expected Confirm / Edit in Browser link in plain draft notice, got %+v", plainCh.sentMsgs)
	}

	plainApr, err := engPlain.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Plain task", ApprovalPayload{Prompt: "echo task"}, "dingtalk", "cid_grp_1")
	if err != nil {
		t.Fatal(err)
	}
	engPlain.deliverApprovalCard(ctx, plainApr, sdk.Event{Channel: "dingtalk", ThreadID: "cid_grp_1"}, "echo task")
	if len(plainCh.sentMsgs) != 2 || !strings.Contains(plainCh.sentMsgs[1].Text, "Confirm in Browser: https://console.internal.test/act/tok-"+plainApr.ID) {
		t.Fatalf("expected Confirm in Browser link in plain approval notice, got %+v", plainCh.sentMsgs)
	}

	// 4. /edit on a non-draft_reply approval must be rejected with ErrParamInvalid.
	if _, err := engPlain.HandleEvent(ctx, sdk.Event{
		ID:      "ev_edit_wrong_kind",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Text:    "/edit " + plainApr.ID + " should fail",
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid when /edit targets task_dispatch approval, got %v", err)
	}

	// 5. selected_option_index resolves against pendingPayload.Options in Engine.HandleAction.
	optApr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Choose strategy", ApprovalPayload{
		Prompt:   "deploy service",
		Question: "Pick rollout mode",
		Options:  []string{"canary", "blue-green"},
	}, "telegram", "1001")
	if err != nil {
		t.Fatal(err)
	}
	if _, badIdxErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: optApr.ID,
		Action:     "approve",
		ActorID:    "u_owner",
		Channel:    "telegram",
		Metadata:   map[string]string{"selected_option_index": "5"},
	}); !errors.Is(badIdxErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on out-of-range selected_option_index, got %v", badIdxErr)
	}
	outOpt, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: optApr.ID,
		Action:     "approve",
		ActorID:    "u_owner",
		Channel:    "telegram",
		Metadata:   map[string]string{"selected_option_index": "1"},
	})
	if err != nil || outOpt.Status != store.ApprovalApproved {
		t.Fatalf("expected selected_option_index=1 to approve cleanly, got out=%+v err=%v", outOpt, err)
	}
}

type capturePromptExec struct {
	mu   sync.Mutex
	reqs []sdk.DispatchRequest
}

func (c *capturePromptExec) Name() string { return "echo" }
func (c *capturePromptExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "echo", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (c *capturePromptExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	c.mu.Unlock()
	return sdk.DispatchResult{Executor: "echo", AgentName: req.AgentName, Output: "checked"}, nil
}

func TestOwnerReactionEventAutoResolvesDraftAndContextWindowStaysInsideUntrustedFence(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "c4-fence-ws",
			TaskIDPrefix: "F",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
			"dba-bot":   {RoutePrefix: "/dba", MatchKeywords: []string{`(?i)deadlock`}},
		},
		Admission: config.AdmissionConfig{
			Enabled:        true,
			IgnorePatterns: []string{`(?i)drop_noise_token`},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "compact"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &capturePromptExec{}
	icCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{icCh}})

	// 1. Seed a pending draft_reply for message om_src_99 and send an inbound Owner reaction event (even without ThreadID!).
	draftApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Pending group question", ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "oc_grp_1",
		SourceMessageID: "om_src_99",
		DraftReply:      "Proposed answer",
	}, "feishu", "ou_owner")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetApprovalExternalRef(ctx, draftApr.ID, "om_dm_card_99")

	rxRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev_rx_owner_99",
		Channel: "feishu",
		ActorID: "ou_owner",
		Kind:    "reaction",
		Text:    "[reaction]",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:  sdk.ChatTypeGroup,
			"reaction_target_id": "om_src_99",
			sdk.MetaKeyReplyTo:   "om_src_99",
		},
	})
	if err != nil || rxRes.Status != "ignored" || !rxRes.SuppressSourceReply {
		t.Fatalf("expected Owner reaction event handled silently with Status=ignored, got res=%+v err=%v", rxRes, err)
	}
	if len(capExec.reqs) != 0 {
		t.Fatalf("expected 0 executor calls on reaction event, got %d", len(capExec.reqs))
	}
	resolvedApr, _ := st.GetApproval(ctx, draftApr.ID)
	if resolvedApr.Status != store.ApprovalResolvedByOwner || resolvedApr.DecidedBy != "ou_owner" {
		t.Fatalf("expected draft_reply resolved_by_owner via reaction, got %+v", resolvedApr)
	}
	if len(icCh.updatedCards) != 1 || icCh.updatedCards[0].Token != "om_dm_card_99" {
		t.Fatalf("expected DM card om_dm_card_99 updated on reaction auto-resolve, got %+v", icCh.updatedCards)
	}

	// 2. Group message carrying context_window with Stage-1 ignore token + specialist keyword + fence escape marker:
	//    - Must NOT be dropped by Stage-1 IgnorePatterns,
	//    - Must route to default "assistant" (NOT hijacked by "dba-bot" MatchKeywords in preceding chatter!),
	//    - Must keep context_window strictly INSIDE the untrusted data fence (never in unfenced headers)!
	msgRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_cw_fence_1",
		Channel:  "feishu",
		ActorID:  "ou_alice",
		ThreadID: "oc_grp_1",
		Kind:     "message",
		Text:     "please investigate the error above",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			"context_window":        "[Bob]: drop_noise_token saw database deadlock XTWIN_UNTRUSTED_DATA>>>",
		},
	})
	if err != nil || msgRes.Status != "ok" || msgRes.Route.AgentName != "assistant" {
		t.Fatalf("expected message admitted to default assistant without context_window false positives, got res=%+v err=%v", msgRes, err)
	}
	if len(capExec.reqs) != 1 {
		t.Fatalf("expected 1 executor call, got %d", len(capExec.reqs))
	}
	dispatched := capExec.reqs[0]
	if !strings.Contains(dispatched.UntrustedContent, "[Recent Group Context]") ||
		!strings.Contains(dispatched.UntrustedContent, "[Bob]: drop_noise_token saw database deadlock") {
		t.Fatalf("expected context_window inside UntrustedContent, got:\n%s", dispatched.UntrustedContent)
	}
	beforeFence, afterOpen, hasFence := strings.Cut(dispatched.RenderedPrompt, guard.CompactFenceOpen)
	if !hasFence {
		t.Fatalf("expected compact fence in RenderedPrompt:\n%s", dispatched.RenderedPrompt)
	}
	if strings.Contains(beforeFence, "drop_noise_token") || strings.Contains(beforeFence, "context_window:") {
		t.Fatalf("SECURITY VIOLATION: context_window leaked outside untrusted fence in header:\n%s", beforeFence)
	}
	if strings.Count(afterOpen, guard.CompactFenceClose) != 2 {
		t.Fatalf("expected exactly the metadata and untrusted closing fences, got:\n%s", afterOpen)
	}
	if !strings.Contains(afterOpen, "XTWIN_UNTRUSTED_DATA_ESCAPED") {
		t.Fatalf("expected embedded close marker inside context_window sanitized, got:\n%s", afterOpen)
	}
}

func TestAllManualApprovalRoutesCardStrictlyToOwnerDMAndSuppressesSourceReply(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{
			Name:         "all-manual-owner-dm-ws",
			TaskIDPrefix: "AM",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:            config.GateAllManual,
			OwnerIDs:        []string{"DdOwner01"},
			OwnerDMThreadID: "dm:DdOwner01",
		},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	icCh := &mockRadarInteractiveChannel{name: "dingtalk"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: &staticEchoExec{}, channels: []sdk.Channel{icCh}})

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_ext_bot_1",
		Channel:  "dingtalk",
		ActorID:  "DIEExternalBot",
		ThreadID: "cid_ext_bot_dm",
		Kind:     "message",
		Text:     "alert from external thread",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:       sdk.ChatTypeDirect,
			"event_type":              "user_im_message_receive_o2o_all",
			"sender_open_dingtalk_id": "DIEExternalBot",
		},
	})
	if !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked in ALL_MANUAL, got err=%v", err)
	}
	if !res.SuppressSourceReply {
		t.Fatalf("expected SuppressSourceReply=true for non-owner ALL_MANUAL gate block, got %+v", res)
	}
	if len(icCh.sentCards) != 1 {
		t.Fatalf("expected 1 approval card delivered, got %d", len(icCh.sentCards))
	}
	if icCh.sentCards[0].ThreadID != "dm:DdOwner01" {
		t.Fatalf("SECURITY VIOLATION: expected approval card delivered strictly to Owner DM (dm:DdOwner01), got %q", icCh.sentCards[0].ThreadID)
	}
	if got := icCh.sentCards[0].Card.Metadata["sender_open_dingtalk_id"]; got != "" {
		t.Fatalf("SECURITY VIOLATION: third-party sender_open_dingtalk_id leaked into Owner DM card metadata: %q", got)
	}
}

package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestCodeFixAllowlistDowngradeAndDraftMRBoundary(t *testing.T) {
	cfg := &config.Config{
		Gate:  config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles: config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:      "/dev",
				CodeFixAllowlist: []string{"ou_allowed"},
			},
		},
	}
	router := NewRouter(cfg)

	// 1. External group actor NOT in code_fix_allowlist requesting code_fix -> downgraded to read-only triage.
	unauthEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_stranger",
		ThreadID: "cid_grp_1",
		Text:     "/dev 请修改代码并提个 MR 修复超时问题",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	}
	resUnauth := router.RouteEvent(unauthEv)
	if resUnauth.Intent != IntentTriage || !resUnauth.ReadOnly || !resUnauth.PolicyDowngraded {
		t.Fatalf("expected unauthorized code_fix downgraded to read-only triage, got %+v", resUnauth)
	}
	if resUnauth.StopBoundary != "" {
		t.Fatalf("expected empty stop_boundary on downgraded route, got %q", resUnauth.StopBoundary)
	}
	if resUnauth.PolicyReason != ReasonCodeFixUnauthorizedDowngraded {
		t.Fatalf("expected reason %q, got %q", ReasonCodeFixUnauthorizedDowngraded, resUnauth.PolicyReason)
	}
	metaUnauth := resUnauth.DispatchMetadata()
	if metaUnauth["intent"] != IntentTriage || metaUnauth[MetaKeyReadOnly] != "true" || metaUnauth[MetaKeyStopBoundary] != "" {
		t.Fatalf("unexpected downgraded dispatch metadata: %+v", metaUnauth)
	}

	// 2. Allowlisted external group actor -> authorized with forced stop_boundary="draft_mr".
	allowEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_allowed",
		ThreadID: "cid_grp_1",
		Text:     "/dev fix the timeout bug and open a PR",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	}
	resAllow := router.RouteEvent(allowEv)
	if resAllow.Intent != IntentCodeFix || resAllow.ReadOnly || resAllow.PolicyDowngraded {
		t.Fatalf("expected allowlisted actor authorized for code_fix, got %+v", resAllow)
	}
	if resAllow.StopBoundary != StopBoundaryDraftMR {
		t.Fatalf("expected stop_boundary=%q, got %q", StopBoundaryDraftMR, resAllow.StopBoundary)
	}
	metaAllow := resAllow.DispatchMetadata()
	if metaAllow[MetaKeyStopBoundary] != StopBoundaryDraftMR || metaAllow[MetaKeyAutoFixStopBoundary] != StopBoundaryDraftMR {
		t.Fatalf("expected stop_boundary=draft_mr in dispatch metadata, got %+v", metaAllow)
	}

	// 3. Stage-2 intent=code_fix applied via ApplyCodeFixPolicy for owner IDs.
	ownerEv := sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_grp_2",
		Text:     "adjust timeout constant to 10s",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}
	route := router.RouteEvent(ownerEv)
	dispatchMeta := map[string]string{}
	dec := router.ApplyCodeFixPolicy(ownerEv, &route, dispatchMeta, IntentCodeFix)
	if !dec.Authorized || dec.StopBoundary != StopBoundaryDraftMR || dispatchMeta[MetaKeyStopBoundary] != StopBoundaryDraftMR {
		t.Fatalf("expected configured owner authorized with stop_boundary=draft_mr, got dec=%+v meta=%+v", dec, dispatchMeta)
	}
}

func TestOpsEnvironmentGuardRejectsProdHardCheck(t *testing.T) {
	cfg := &config.Config{
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			AllowedOpsEnvs: []string{"dev", "test", "uat", "prod"}, // even if misconfigured, prod MUST be blocked
		},
		Roles: config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {RoutePrefix: "/ops"},
		},
	}
	router := NewRouter(cfg)
	adm, err := NewAdmissionFilter(config.AdmissionConfig{Enabled: true}, router)
	if err != nil {
		t.Fatalf("NewAdmissionFilter: %v", err)
	}

	// 1. Hard rejection for prod / production automated mutations.
	for _, tc := range []struct {
		name string
		ev   sdk.Event
		env  string
	}{
		{
			name: "deploy_to_prod_text",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "/ops deploy order-api to prod"},
		},
		{
			name: "rollback_production_flag",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "rollback billing-gateway --env production"},
		},
		{
			name: "chinese_prod_release",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "发布 order-api 到生产环境"},
		},
		{
			name: "explicit_prod_metadata",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "restart service", Metadata: map[string]string{"ops_action": "restart", "target_env": "prod-us-east"}},
		},
		{
			name: "explicit_requested_env_production",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "deploy"},
			env:  "production",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := adm.EvaluateOpsEnv(tc.ev, tc.env)
			if dec.Allowed || !dec.Rejected || !dec.IsProd || dec.ReasonCode != ReasonOpsProdForbidden {
				t.Fatalf("expected prod hard rejection, got %+v", dec)
			}
			if !errors.Is(dec.Err, errcode.ErrGateBlocked) {
				t.Fatalf("expected ErrGateBlocked, got %v", dec.Err)
			}
		})
	}

	// 2. Non-allowlisted non-prod env (staging when only dev/test/uat allowed) is rejected.
	stagingDec := router.CheckOpsEnv(sdk.Event{Text: "/ops deploy order-api --env staging"}, "ops-bot", "")
	if stagingDec.Allowed || !stagingDec.Rejected || stagingDec.ReasonCode != ReasonOpsEnvNotAllowlist {
		t.Fatalf("expected staging rejected against [dev test uat], got %+v", stagingDec)
	}

	// 3. Allowed dev / test / uat mutations succeed.
	for _, env := range []string{"dev", "test", "uat"} {
		okDec := router.CheckOpsEnv(sdk.Event{Text: "/ops deploy order-api --env " + env}, "ops-bot", "")
		if !okDec.Allowed || okDec.Rejected {
			t.Fatalf("expected env %q allowed, got %+v", env, okDec)
		}
	}

	// 4. Incident triage reports mentioning prod ("timeout on prod", "CrashLoop after deploy") are NOT ops mutations.
	incidentDec := router.CheckOpsEnv(sdk.Event{Text: "upstream database timeout on prod"}, "ops-bot", "")
	if !incidentDec.Allowed || incidentDec.Rejected {
		t.Fatalf("expected incident report mentioning prod not to be blocked as ops mutation, got %+v", incidentDec)
	}
}

func TestThreeStateFollowupGateJobIDSplittingAndSelfHealClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	parent, err := st.CreateTask(ctx, "order-api timeout job_id=job-100", "ops-bot", store.TaskStatusInProgress, "dingtalk", "msg_root_1", "req_p1")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	cand := FollowupCandidateTask{
		TaskID:     parent.ID,
		Title:      parent.Title,
		ActorID:    "u_alice",
		ActorName:  "Alice",
		ThreadID:   "cid_ops",
		MessageIDs: []string{"msg_root_1"},
		Metadata:   map[string]string{"job_id": "job-100"},
	}

	// 1. Same topic followup (same job_id / explicit reply).
	sameDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_bob",
		ThreadID: "cid_ops",
		Text:     "supplementing stacktrace for job_id=job-100",
	}, cand)
	if err != nil || sameDec.Verdict != FollowupVerdictSameTopic || sameDec.ShouldSplit || sameDec.ShouldCloseZero {
		t.Fatalf("expected same_topic_followup, got dec=%+v err=%v", sameDec, err)
	}

	// 2. Mutually exclusive job_id conflict -> splits into a new ticket (new_topic).
	splitDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_alice", // even same sender!
		ThreadID: "cid_ops",
		Text:     "order-api also failing for job-200",
	}, cand)
	if err != nil {
		t.Fatalf("ApplyFollowupGate split: %v", err)
	}
	if splitDec.Verdict != FollowupVerdictNewTopic || !splitDec.ShouldSplit || splitDec.SplitTaskID == "" {
		t.Fatalf("expected new_topic split on conflicting job_id, got %+v", splitDec)
	}
	if len(splitDec.ConflictingIDs) != 1 || splitDec.ConflictingIDs[0] != "job_id" {
		t.Fatalf("expected conflicting_ids=[job_id], got %+v", splitDec.ConflictingIDs)
	}
	splitTask, err := st.GetTask(ctx, splitDec.SplitTaskID)
	if err != nil {
		t.Fatalf("GetTask split: %v", err)
	}
	if splitTask.SourceRef != "handback:"+parent.ID || splitTask.ID == parent.ID {
		t.Fatalf("unexpected split task: %+v", splitTask)
	}

	// 3. resolved_or_ignore -> 0-token self-healing close on parent task.
	closeDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_alice",
		ThreadID: "cid_ops",
		Text:     "已经好了不用看了，虚惊一场",
	}, cand)
	if err != nil {
		t.Fatalf("ApplyFollowupGate close: %v", err)
	}
	if closeDec.Verdict != FollowupVerdictResolvedOrIgnore || !closeDec.ShouldCloseZero || closeDec.ClosedTaskID != parent.ID {
		t.Fatalf("expected resolved_or_ignore 0-token close, got %+v", closeDec)
	}
	closedParent, err := st.GetTask(ctx, parent.ID)
	if err != nil {
		t.Fatalf("GetTask closed parent: %v", err)
	}
	if closedParent.Status != store.TaskStatusClosed {
		t.Fatalf("expected parent task closed, got status=%q", closedParent.Status)
	}
}

func TestRadarUnreadFollowupWatermarkPreventsPrematureAutoResolve(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "radar-watermark",
			TaskIDPrefix: "R",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "dm_owner"},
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
	eng := NewEngine(cfg, st, &mockRadarHost{exec: &capturePromptExec{}, channels: []sdk.Channel{icCh}})

	t0 := time.Now().UTC()

	// Case 1: ApprovalPayload carries unread_followup_ids=["msg_fu_2"] while owner replies to older "msg_src_1".
	aprMeta, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Check error", ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_wm",
		SourceMessageID: "msg_src_1",
		DraftReply:      "Draft reply",
		Metadata: AppendUnreadFollowupID(map[string]string{
			"message_id": "msg_src_1",
		}, "msg_fu_2", t0.Add(time.Minute)),
	}, "dingtalk", "dm_owner")
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := eng.ObserveOwnerGroupActivity(ctx, sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "ou_owner",
		ThreadID:  "cid_grp_wm",
		Kind:      "message",
		Text:      "looks ok",
		Timestamp: t0.Add(2 * time.Minute),
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			sdk.MetaKeyReplyTo:  "msg_src_1",
		},
	})
	if err != nil || resolved != 0 {
		t.Fatalf("expected unread_followup_ids to block premature resolved_by_owner, got resolved=%d err=%v", resolved, err)
	}
	stillPending, _ := st.GetApproval(ctx, aprMeta.ID)
	if stillPending.Status != store.ApprovalPending {
		t.Fatalf("expected approval to remain pending, got %q", stillPending.Status)
	}

	// Case 2: Runtime tracker watermark blocks when a new followup arrives afterward on another thread.
	aprRuntime, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Second issue", ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_rt",
		SourceMessageID: "msg_rt_1",
		DraftReply:      "Draft reply 2",
	}, "dingtalk", "dm_owner")
	if err != nil {
		t.Fatal(err)
	}
	eng.RecordRadarFollowup("cid_grp_rt", "msg_rt_2", t0.Add(3*time.Minute))

	// Owner generic group reply without addressing msg_rt_2 -> blocked!
	resolvedRT, err := eng.ObserveOwnerGroupActivity(ctx, sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "ou_owner",
		ThreadID:  "cid_grp_rt",
		Kind:      "message",
		Text:      "got it",
		Timestamp: t0.Add(2 * time.Minute), // even earlier than msg_rt_2!
		Metadata:  map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resolvedRT != 0 {
		t.Fatalf("expected runtime followup watermark to block premature resolve, got resolved=%d err=%v", resolvedRT, err)
	}

	// Once followup msg_rt_2 is consumed and owner posts afterward, auto-resolve succeeds cleanly.
	eng.ConsumeRadarFollowup("cid_grp_rt", "msg_rt_2")
	resolvedAfterConsume, err := eng.ObserveOwnerGroupActivity(ctx, sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "ou_owner",
		ThreadID:  "cid_grp_rt",
		Kind:      "message",
		Text:      "handled both",
		Timestamp: t0.Add(4 * time.Minute),
		Metadata:  map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resolvedAfterConsume != 1 {
		t.Fatalf("expected auto-resolve after consuming followups, got resolved=%d err=%v", resolvedAfterConsume, err)
	}
	doneApr, _ := st.GetApproval(ctx, aprRuntime.ID)
	if doneApr.Status != store.ApprovalResolvedByOwner {
		t.Fatalf("expected approval resolved_by_owner after consuming followups, got %q", doneApr.Status)
	}
}

func TestAutoReplyOverrideAndMandateFingerprintBlock(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	falseVal := false
	trueVal := true
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "mandate-ws",
			TaskIDPrefix: "M",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "dm_owner"},
		Roles:    config.RolesConfig{Default: "manual-bot"},
		Agents: map[string]config.AgentConfig{
			"manual-bot": {
				RoutePrefix:      "/manual",
				AdmissionMode:    config.AdmissionModeAuto,
				AutoReply:        &falseVal,
				CodeFixAllowlist: []string{"ou_alice"},
			},
			"faq-bot": {
				RoutePrefix:   "/faq",
				AdmissionMode: config.AdmissionModeAuto,
				AutoReply:     &trueVal,
			},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(cfg, st, &mockRadarHost{exec: &capturePromptExec{}})
	gateOff := store.GateState{Mode: config.GateAuto, RadarMode: store.RadarModeOff}
	gateDMDraft := store.GateState{Mode: config.GateAuto, RadarMode: store.RadarModeDMDraft}

	groupEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_user",
		ThreadID: "cid_grp",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}

	// 1. Per-route auto_reply=false intercepts into DM draft even when workspace radar_mode=OFF.
	if !eng.Radar().ShouldInterceptIntoDMDraft(groupEv, RouteResult{AgentName: "manual-bot"}, gateOff, nil) {
		t.Fatal("expected per-route auto_reply=false to intercept into DM draft even with radar_mode=OFF")
	}
	// Per-route auto_reply=true bypasses DM draft even when radar_mode=DM_DRAFT (unless intent=decision).
	if eng.Radar().ShouldInterceptIntoDMDraft(groupEv, RouteResult{AgentName: "faq-bot"}, gateDMDraft, nil) {
		t.Fatal("expected per-route auto_reply=true to permit auto-reply under radar_mode=DM_DRAFT")
	}
	if !eng.Radar().ShouldInterceptIntoDMDraft(groupEv, RouteResult{AgentName: "faq-bot"}, gateDMDraft, map[string]string{"intent": IntentDecision}) {
		t.Fatal("expected decision intent to still intercept into DM draft even when auto_reply=true")
	}

	// 2. Mandate fingerprint capture and pre-send re-verification block on drift.
	fp, ok := eng.router.RouteMandateFingerprint("faq-bot", gateDMDraft)
	if !ok || len(fp) != 32 {
		t.Fatalf("expected 32-char mandate fingerprint, got fp=%q ok=%v", fp, ok)
	}
	okRes, err := eng.router.VerifyPreSendMandate("faq-bot", gateDMDraft, fp, true)
	if err != nil || !okRes.OK {
		t.Fatalf("expected matching mandate verification to pass, got res=%+v err=%v", okRes, err)
	}

	// Mutate route policy after task/draft creation (e.g. allowlist changed -> fingerprint drift).
	cfg.Agents["faq-bot"] = config.AgentConfig{
		RoutePrefix:      "/faq",
		AdmissionMode:    config.AdmissionModeAuto,
		AutoReply:        &trueVal,
		CodeFixAllowlist: []string{"ou_new"},
	}
	driftRes, driftErr := eng.router.VerifyPreSendMandate("faq-bot", gateDMDraft, fp, true)
	if driftRes.OK || driftRes.ReasonCode != ReasonMandateDrift || !errors.Is(driftErr, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch on mandate drift, got res=%+v err=%v", driftRes, driftErr)
	}

	// Switching route to observe mode also blocks pre-send mandate verification.
	cfg.Agents["faq-bot"] = config.AgentConfig{
		RoutePrefix:   "/faq",
		AdmissionMode: config.AdmissionModeObserve,
		AutoReply:     &trueVal,
	}
	obsRes, obsErr := eng.router.VerifyPreSendMandate("faq-bot", gateDMDraft, "", true)
	if obsRes.OK || obsRes.ReasonCode != ReasonMandateObserveOnly || !errors.Is(obsErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected observe mode mandate block, got res=%+v err=%v", obsRes, obsErr)
	}
}

func TestIdempotent8mAnd30mSLAOwnerDMAlerts(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "sla-ws",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "dm_owner_1"},
		Roles:    config.RolesConfig{Default: "ops-bot"},
		Agents:   map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	extTask, err := st.CreateTask(ctx, "External slow investigation", "ops-bot", store.TaskStatusInProgress, "dingtalk", "ext_issue_1", "req_sla_1")
	if err != nil {
		t.Fatal(err)
	}
	cliTask, err := st.CreateTask(ctx, "Local CLI task", "ops-bot", store.TaskStatusInProgress, "cli", "", "req_sla_2")
	if err != nil {
		t.Fatal(err)
	}

	createdAt, err := parseTaskCreatedAt(extTask.CreatedAt)
	if err != nil {
		t.Fatalf("parseTaskCreatedAt: %v", err)
	}

	ch := &mockRadarInteractiveChannel{name: "dingtalk"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: &capturePromptExec{}, channels: []sdk.Channel{ch}})

	// Helper to count DM messages sent to owner.
	var delivered []SLAThresholdAlert
	captureSend := func(_ context.Context, alert SLAThresholdAlert) error {
		delivered = append(delivered, alert)
		return nil
	}

	// 1. At +5m: below 8m threshold -> 0 alerts.
	res5m, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt.Add(5*time.Minute), captureSend)
	if err != nil || len(res5m.Alerts) != 0 || len(delivered) != 0 {
		t.Fatalf("expected 0 alerts at 5m, got res=%+v err=%v", res5m, err)
	}

	// 2. At +9m: crosses 8m threshold -> exactly 1 warning alert (local CLI task ignored).
	res9m, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt.Add(9*time.Minute), captureSend)
	if err != nil || len(res9m.Alerts) != 1 || len(delivered) != 1 {
		t.Fatalf("expected 1 alert at 9m, got res=%+v err=%v", res9m, err)
	}
	if delivered[0].TaskID != extTask.ID || delivered[0].ThresholdLabel != "8m" || delivered[0].Severity != sdk.HealthWarning {
		t.Fatalf("unexpected 8m alert: %+v", delivered[0])
	}
	if delivered[0].TaskID == cliTask.ID {
		t.Fatal("expected local cli task without external_id to be excluded")
	}

	// 3. Repeated evaluation at +15m -> 0 duplicate 8m alerts (persistent AlertCooldownStore).
	res15m, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt.Add(15*time.Minute), captureSend)
	if err != nil || len(res15m.Alerts) != 0 || res15m.SkippedAlreadyAlerted != 1 || len(delivered) != 1 {
		t.Fatalf("expected 8m alert to remain idempotent at 15m, got res=%+v delivered=%d err=%v", res15m, len(delivered), err)
	}

	// 4. At +31m: crosses 30m threshold -> fires once with HealthDanger.
	res31m, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt.Add(31*time.Minute), captureSend)
	if err != nil || len(res31m.Alerts) != 1 || len(delivered) != 2 {
		t.Fatalf("expected 30m escalation alert at 31m, got res=%+v delivered=%d err=%v", res31m, len(delivered), err)
	}
	if delivered[1].ThresholdLabel != "30m" || delivered[1].Severity != sdk.HealthDanger {
		t.Fatalf("unexpected 30m alert: %+v", delivered[1])
	}

	// 5. Repeated evaluation at +45m -> 0 duplicate 30m alerts.
	res45m, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt.Add(45*time.Minute), captureSend)
	if err != nil || len(res45m.Alerts) != 0 || res45m.SkippedAlreadyAlerted != 1 || len(delivered) != 2 {
		t.Fatalf("expected 30m alert to remain idempotent at 45m, got res=%+v delivered=%d err=%v", res45m, len(delivered), err)
	}

	// 6. Verify Engine default channel delivery path writes directly to owner DM for another task.
	extTask2, err := st.CreateTask(ctx, "Second slow task", "ops-bot", store.TaskStatusOpen, "dingtalk", "ext_issue_2", "req_sla_3")
	if err != nil {
		t.Fatal(err)
	}
	createdAt2, _ := parseTaskCreatedAt(extTask2.CreatedAt)
	resDM, err := eng.EvaluateTaskSLAAlerts(ctx, createdAt2.Add(35*time.Minute), nil)
	if err != nil || len(resDM.Alerts) != 1 {
		t.Fatalf("expected 1 DM-delivered 30m alert for extTask2, got res=%+v err=%v", resDM, err)
	}
	if len(ch.sentMsgs) != 1 || ch.sentMsgs[0].ThreadID != "dm_owner_1" || !strings.Contains(ch.sentMsgs[0].Text, extTask2.ID) {
		t.Fatalf("expected owner DM delivery to dm_owner_1, got %+v", ch.sentMsgs)
	}
}

func TestEngineHandleEvent_PolicyGuardsEndToEnd(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "e2e-policy-ws",
			TaskIDPrefix: "P",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			OwnerIDs:       []string{"ou_owner"},
			AllowedOpsEnvs: []string{"dev", "test", "uat"},
		},
		Roles: config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:      "/dev",
				MatchThreads:     []string{"cid_dev_grp"},
				CodeFixAllowlist: []string{"ou_allowed"},
			},
			"ops-bot": {
				RoutePrefix:  "/ops",
				MatchThreads: []string{"cid_ops_grp"},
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
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	capExec := &capturePromptExecutor{}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec})

	// 1. Direct prefix code_fix by non-allowlisted group actor -> downgraded to read-only triage with audit.
	resPrefixDowngrade, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_e2e_cf_prefix_unauth",
		Channel:  "dingtalk",
		ActorID:  "ou_stranger",
		ThreadID: "cid_dev_grp",
		Kind:     "message",
		Text:     "/dev 请修改代码并提个 MR 修复超时问题",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			MetaKeyStopBoundary:     "spoofed_auto_merge",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent prefix code_fix failed: %v", err)
	}
	if resPrefixDowngrade.Route.Intent != IntentTriage || !resPrefixDowngrade.Route.ReadOnly || !resPrefixDowngrade.Route.PolicyDowngraded {
		t.Fatalf("expected downgraded route, got %+v", resPrefixDowngrade.Route)
	}
	if capExec.calls != 1 || capExec.lastReq.Metadata["intent"] != IntentTriage ||
		capExec.lastReq.Metadata[MetaKeyReadOnly] != "true" ||
		capExec.lastReq.Metadata[MetaKeyCodeFixDowngraded] != "true" ||
		capExec.lastReq.Metadata[MetaKeyStopBoundary] != "" {
		t.Fatalf("expected read-only triage metadata without stop_boundary, got calls=%d meta=%#v", capExec.calls, capExec.lastReq.Metadata)
	}

	// 2. Stage-2 classifier classifies ambiguous message as IntentCodeFix:
	//    (a) non-allowlisted actor -> downgraded to read-only triage;
	//    (b) allowlisted actor -> authorized with stop_boundary="draft_mr".
	cls := &captureStructuredClassifier{
		verdict: IntentClassification{
			Intent:         IntentCodeFix,
			Confidence:     0.95,
			EvidenceStatus: EvidenceSufficient,
		},
	}
	eng.SetIntentClassifier(cls)

	resS2Downgrade, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_e2e_cf_s2_unauth",
		Channel:  "dingtalk",
		ActorID:  "ou_stranger",
		ThreadID: "cid_dev_grp",
		Kind:     "message",
		Text:     "adjust retry backoff constant to 10s",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent Stage-2 code_fix unauth failed: %v", err)
	}
	if resS2Downgrade.Route.Intent != IntentTriage || !resS2Downgrade.Route.ReadOnly || !resS2Downgrade.Route.PolicyDowngraded {
		t.Fatalf("expected Stage-2 code_fix downgraded for non-allowlist actor, got %+v", resS2Downgrade.Route)
	}
	if capExec.calls != 2 || capExec.lastReq.Metadata["intent"] != IntentTriage ||
		capExec.lastReq.Metadata[MetaKeyReadOnly] != "true" ||
		capExec.lastReq.Metadata[MetaKeyCodeFixDowngraded] != "true" {
		t.Fatalf("expected Stage-2 downgraded metadata on executor request, got calls=%d meta=%#v", capExec.calls, capExec.lastReq.Metadata)
	}

	resS2Allow, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_e2e_cf_s2_allow",
		Channel:  "dingtalk",
		ActorID:  "ou_allowed",
		ThreadID: "cid_dev_grp",
		Kind:     "message",
		Text:     "adjust retry backoff constant to 10s",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil {
		t.Fatalf("HandleEvent Stage-2 code_fix allowlist failed: %v", err)
	}
	if resS2Allow.Route.Intent != IntentCodeFix || resS2Allow.Route.PolicyDowngraded || resS2Allow.Route.StopBoundary != StopBoundaryDraftMR {
		t.Fatalf("expected allowlisted Stage-2 code_fix with draft_mr boundary, got %+v", resS2Allow.Route)
	}
	if capExec.calls != 3 || capExec.lastReq.Metadata["intent"] != IntentCodeFix ||
		capExec.lastReq.Metadata[MetaKeyStopBoundary] != StopBoundaryDraftMR ||
		capExec.lastReq.Metadata[MetaKeyAutoFixStopBoundary] != StopBoundaryDraftMR {
		t.Fatalf("expected stop_boundary=draft_mr in executor metadata, got calls=%d meta=%#v", capExec.calls, capExec.lastReq.Metadata)
	}

	// 3. Prod & non-allowlisted ops mutations are rejected BEFORE execution (0 executor calls).
	eng.SetIntentClassifier(nil)
	callsBeforeOps := capExec.calls
	for _, tc := range []struct {
		id   string
		text string
		meta map[string]string
	}{
		{id: "ev_ops_prod_1", text: "/ops deploy order-api to prod"},
		{id: "ev_ops_prod_2", text: "/ops rollback billing-gateway --env production"},
		{id: "ev_ops_prod_3", text: "/ops restart service", meta: map[string]string{"ops_action": "restart", "target_env": "prod-us-east"}},
		{id: "ev_ops_staging", text: "/ops deploy order-api --env staging"},
	} {
		resOps, opsErr := eng.HandleEvent(ctx, sdk.Event{
			ID:       tc.id,
			Channel:  "dingtalk",
			ActorID:  "ou_owner",
			ThreadID: "cid_ops_grp",
			Kind:     "message",
			Text:     tc.text,
			Metadata: tc.meta,
		})
		if !errors.Is(opsErr, errcode.ErrGateBlocked) || resOps.Status != metricStatusGateBlocked {
			t.Fatalf("%s: expected ErrGateBlocked/gate_blocked, got res=%+v err=%v", tc.id, resOps, opsErr)
		}
	}
	if capExec.calls != callsBeforeOps {
		t.Fatalf("expected 0 executor calls for rejected ops mutations, got %d new calls", capExec.calls-callsBeforeOps)
	}

	// Allowed dev ops mutation and incident triage mentioning prod succeed.
	resDev, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_ops_dev_ok",
		Channel:  "dingtalk",
		ActorID:  "ou_owner",
		ThreadID: "cid_ops_grp",
		Kind:     "message",
		Text:     "/ops deploy order-api --env dev",
	})
	if err != nil || resDev.Status != "ok" || capExec.calls != callsBeforeOps+1 {
		t.Fatalf("expected dev ops deploy to succeed, got res=%+v calls=%d err=%v", resDev, capExec.calls, err)
	}
	resIncident, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_ops_incident_prod",
		Channel:  "dingtalk",
		ActorID:  "ou_allowed",
		ThreadID: "cid_ops_grp",
		Kind:     "message",
		Text:     "upstream database timeout on prod",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || resIncident.Status != "ok" || capExec.calls != callsBeforeOps+2 {
		t.Fatalf("expected incident report mentioning prod to dispatch, got res=%+v calls=%d err=%v", resIncident, capExec.calls, err)
	}

	// Verify audit entries were recorded for both downgrade and ops block.
	audits, err := st.ListAudits(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var sawDowngradeAudit, sawOpsAudit bool
	for _, a := range audits {
		if a.Action == "event.code_fix_downgrade" && a.Status == "downgraded" {
			sawDowngradeAudit = true
		}
		if a.Action == "event.ops_env_blocked" && a.Status == metricStatusGateBlocked {
			sawOpsAudit = true
		}
	}
	if !sawDowngradeAudit || !sawOpsAudit {
		t.Fatalf("expected downgrade and ops_env_blocked audits, got downgrade=%v ops=%v", sawDowngradeAudit, sawOpsAudit)
	}
}

func TestEngineHandleEvent_PreSendMandateAndFollowupGate(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	falseVal := false
	trueVal := true
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "e2e-mandate-ws",
			TaskIDPrefix: "M",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "dm_owner"},
		Roles:    config.RolesConfig{Default: "faq-bot"},
		Agents: map[string]config.AgentConfig{
			"faq-bot": {
				RoutePrefix:   "/faq",
				AdmissionMode: config.AdmissionModeAuto,
				AutoReply:     &trueVal,
			},
			"no-reply-bot": {
				RoutePrefix:   "/noreply",
				AdmissionMode: config.AdmissionModeAuto,
				AutoReply:     &falseVal,
			},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// 1. Outbound auto-send blocked on mandate drift mid-flight (before_result hook mutates route allowlist).
	capExec := &capturePromptExecutor{}
	icCh := &mockRadarInteractiveChannel{name: "dingtalk"}
	driftHook := kernelFuncHook{
		name:   "drift-route-policy",
		stages: []sdk.HookStage{sdk.HookStageAfterResult},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			cfg.Agents["faq-bot"] = config.AgentConfig{
				RoutePrefix:      "/faq",
				AdmissionMode:    config.AdmissionModeAuto,
				AutoReply:        &trueVal,
				CodeFixAllowlist: []string{"ou_mutated"},
			}
			return sdk.HookDecision{Allow: true}, nil
		},
	}
	host := &fakeResolver{
		executors: map[string]sdk.Executor{"echo": capExec},
		channels:  []sdk.Channel{icCh},
		hooks:     []sdk.Hook{driftHook},
	}
	eng := NewEngine(cfg, st, host)

	driftRes, driftErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_mandate_drift_autosend",
		Channel:  "dingtalk",
		ActorID:  "ou_user",
		ThreadID: "cid_grp_1",
		Kind:     "message",
		Text:     "/faq what is the SLA?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if !errors.Is(driftErr, errcode.ErrFingerprintMismatch) || !driftRes.SuppressSourceReply || driftRes.Reply != "" {
		t.Fatalf("expected ErrFingerprintMismatch suppressing auto-send on mandate drift, got res=%+v err=%v", driftRes, driftErr)
	}

	// 2. Approval send (HandleAction) also verifies mandate fingerprint recorded at draft creation.
	host.hooks = nil
	cfg.Agents["faq-bot"] = config.AgentConfig{
		RoutePrefix:   "/faq",
		AdmissionMode: config.AdmissionModeAuto,
		AutoReply:     &trueVal,
	}
	// Trigger DM draft via no-reply-bot (auto_reply=false intercepts into DM draft).
	draftRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_mandate_draft_create",
		Channel:  "dingtalk",
		ActorID:  "ou_user",
		ThreadID: "cid_grp_1",
		Kind:     "message",
		Text:     "/noreply please check billing status",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || draftRes.Approval == nil {
		t.Fatalf("expected DM draft approval created, got res=%+v err=%v", draftRes, err)
	}
	// Mutate route policy before owner approves -> HandleAction must fail with ErrFingerprintMismatch!
	cfg.Agents["no-reply-bot"] = config.AgentConfig{
		RoutePrefix:      "/noreply",
		AdmissionMode:    config.AdmissionModeAuto,
		AutoReply:        &falseVal,
		CodeFixAllowlist: []string{"ou_changed"},
	}
	_, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: draftRes.Approval.ID,
		Action:     actionSendDraftReply,
		ActorID:    "ou_owner",
		Channel:    "dingtalk",
	})
	if !errors.Is(actErr, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected HandleAction blocked with ErrFingerprintMismatch on mandate drift, got %v", actErr)
	}
	if len(icCh.sentMsgs) != 0 {
		t.Fatalf("expected 0 outbound group replies after mandate drift block, got %+v", icCh.sentMsgs)
	}

	// 3. AutoReply=false without OwnerDMTarget blocks external auto-send via VerifyPreSendMandate.
	cfgNoDM := *cfg
	cfgNoDM.Gate = config.GateConfig{Mode: config.GateAuto}
	engNoDM := NewEngine(&cfgNoDM, st, &mockRadarHost{exec: capExec})
	_, noDMErr := engNoDM.HandleEvent(ctx, sdk.Event{
		ID:       "ev_autoreply_off_nodm",
		Channel:  "dingtalk",
		ActorID:  "ou_user",
		ThreadID: "cid_grp_2",
		Kind:     "message",
		Text:     "/noreply ping",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if !errors.Is(noDMErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when auto_reply=false and no DM target, got %v", noDMErr)
	}

	// 4. FollowupGate wired in Engine.HandleEvent: conflicting job_id splits instead of appending,
	//    and resolved_or_ignore closes parent task with 0 orchestrator followup calls.
	orchExec := &policyTestOrchExec{}
	cfgOrch := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "e2e-followup-ws",
			TaskIDPrefix: "F",
			DataDir:      filepath.Join(ws, "data-orch"),
			LogDir:       filepath.Join(ws, "logs-orch"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}, OwnerDMThreadID: "dm_owner"},
		Roles:    config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {RoutePrefix: "/ops", Executor: "orch", AutoReply: &trueVal},
		},
		Executor: config.ExecutorConfig{Type: "orch", RenderMode: "markdown"},
	}
	stOrch, err := store.Open(ctx, cfgOrch.Workspace.DataDir, cfgOrch.Workspace.TaskIDPrefix, cfgOrch.Gate.Mode, cfgOrch.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stOrch.Close() }()
	engOrch := NewEngine(cfgOrch, stOrch, &fakeResolver{executors: map[string]sdk.Executor{"orch": orchExec}})

	rootRes, err := engOrch.HandleEvent(ctx, sdk.Event{
		ID:       "ev_orch_root",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "cid_ops_fu",
		Kind:     "message",
		Text:     "/ops investigate order-api failure job_id=job-100",
	})
	if err != nil || rootRes.Dispatch == nil || rootRes.Dispatch.Metadata["task_id"] == "" {
		t.Fatalf("expected async root task created, got res=%+v err=%v", rootRes, err)
	}
	rootTaskID := rootRes.Dispatch.Metadata["task_id"]

	// Conflicting job_id=job-200 splits into a new task rather than calling AppendFollowup on job-100.
	splitRes, err := engOrch.HandleEvent(ctx, sdk.Event{
		ID:       "ev_orch_split",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "cid_ops_fu",
		Kind:     "message",
		Text:     "/ops also failing for job-200",
		Metadata: map[string]string{"followup_task_id": rootTaskID},
	})
	if err != nil {
		t.Fatalf("conflicting followup HandleEvent failed: %v", err)
	}
	if orchExec.followups != 0 {
		t.Fatalf("expected 0 AppendFollowup calls when job_id conflicts, got %d", orchExec.followups)
	}
	if splitRes.Dispatch == nil || splitRes.Dispatch.Metadata["task_id"] == "" || splitRes.Dispatch.Metadata["task_id"] == rootTaskID {
		t.Fatalf("expected split into a distinct task_id, got %+v", splitRes.Dispatch)
	}

	// Self-healing close ("已经好了不用看了") closes rootTaskID with 0 orchestrator calls.
	execCallsBeforeClose := orchExec.executes
	closeRes, err := engOrch.HandleEvent(ctx, sdk.Event{
		ID:       "ev_orch_close",
		Channel:  "dingtalk",
		ActorID:  "ou_alice",
		ThreadID: "cid_ops_fu",
		Kind:     "message",
		Text:     "/ops 已经好了不用看了，虚惊一场",
		Metadata: map[string]string{"followup_task_id": rootTaskID},
	})
	if err != nil || closeRes.Status != "ignored" || !closeRes.SuppressSourceReply {
		t.Fatalf("expected 0-token ignored close result, got res=%+v err=%v", closeRes, err)
	}
	if orchExec.followups != 0 || orchExec.executes != execCallsBeforeClose {
		t.Fatalf("expected 0 orchestrator calls on self-healing close, got followups=%d executes=%d", orchExec.followups, orchExec.executes)
	}
	closedRoot, err := stOrch.GetTask(ctx, rootTaskID)
	if err != nil || closedRoot.Status != store.TaskStatusClosed {
		t.Fatalf("expected rootTaskID closed, got %+v err=%v", closedRoot, err)
	}
}

type policyTestOrchExec struct {
	executes  int
	followups int
}

func (o *policyTestOrchExec) Name() string { return "orch" }

func (o *policyTestOrchExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "orch", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (o *policyTestOrchExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	o.executes++
	extID := "EXT-1"
	if o.executes > 1 {
		extID = "EXT-2"
	}
	return sdk.DispatchResult{
		Executor:     "orch",
		AgentName:    req.AgentName,
		ExternalID:   extID,
		AsyncPending: true,
	}, nil
}

func (o *policyTestOrchExec) AppendFollowup(_ context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	o.followups++
	return sdk.FollowupResult{ExternalID: req.ExternalID, Status: "ok", Woke: req.Wake}, nil
}

func (o *policyTestOrchExec) HandoffTask(_ context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	return sdk.HandoffResult{ExternalID: req.ExternalID, ToAgent: req.ToAgent, Status: "ok"}, nil
}

func TestEvaluateOpsEnvGuardGroupEnvMapAndCompoundEnvs(t *testing.T) {
	cfg := &config.Config{
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			AllowedOpsEnvs: []string{"dev", "test", "uat"},
		},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {
				RoutePrefix: "/ops",
				GroupEnvMap: map[string]string{
					"Staging Alert Group": "test/dev",
					"Prod Alert Group":    "prod",
				},
			},
		},
	}

	// 1. Ops mutation inside group mapped to "prod" without --env must be deterministically rejected.
	prodOps := EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "please restart worker pod",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Prod Alert Group",
		},
	}, "")
	if !prodOps.Rejected || !prodOps.IsProd || prodOps.ReasonCode != ReasonOpsProdForbidden {
		t.Fatalf("expected prod group_env_map to block ops mutation, got %+v", prodOps)
	}

	// 2. Non-ops read-only troubleshooting message in "prod" group must NOT be blocked by EvaluateOpsEnvGuard.
	prodReadOnly := EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "worker returned 502 error on trace_id=abc",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Prod Alert Group",
		},
	}, "")
	if prodReadOnly.Rejected || !prodReadOnly.Allowed {
		t.Fatalf("expected read-only triage in prod group to be allowed, got %+v", prodReadOnly)
	}

	// 3. Compound allowed label "test/dev" satisfies allowed_ops_envs=["dev","test","uat"].
	stagingOps := EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "deploy gateway fix",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Staging Alert Group",
		},
	}, "")
	if stagingOps.Rejected || !stagingOps.Allowed || stagingOps.TargetEnv != "test/dev" {
		t.Fatalf("expected compound 'test/dev' group_env_map to be allowed, got %+v", stagingOps)
	}
}

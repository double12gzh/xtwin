package kernel

import (
	"context"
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

type stubRadarStore struct {
	mu        sync.Mutex
	gate      store.GateState
	tasks     []store.Task
	approvals []store.Approval
	cooldowns map[string]time.Time
}

func (s *stubRadarStore) GetGateState(context.Context) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate, nil
}

func (s *stubRadarStore) SetGateMode(_ context.Context, mode, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.Mode = mode
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubRadarStore) SetPaused(_ context.Context, paused bool, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.Paused = paused
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubRadarStore) SetExecutorType(_ context.Context, executorType, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.ExecutorType = executorType
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubRadarStore) SetRadarMode(_ context.Context, radarMode, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.RadarMode = radarMode
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubRadarStore) CreateTask(context.Context, string, string, string, string, string, string) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubRadarStore) GetTask(context.Context, string) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubRadarStore) ListTasks(_ context.Context, limit int) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && len(s.tasks) > limit {
		return append([]store.Task(nil), s.tasks[:limit]...), nil
	}
	return append([]store.Task(nil), s.tasks...), nil
}

func (s *stubRadarStore) ListTasksByStatus(context.Context, string, int) ([]store.Task, error) {
	return nil, nil
}

func (s *stubRadarStore) UpdateTaskStatus(context.Context, string, string, string, int, string, string) error {
	return nil
}

func (s *stubRadarStore) UpdateTask(context.Context, string, store.TaskPatch) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubRadarStore) HandoffTask(context.Context, store.TaskHandoffRequest) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubRadarStore) CreateApproval(context.Context, store.Approval) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubRadarStore) GetApproval(context.Context, string) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubRadarStore) ListApprovals(_ context.Context, _ string, limit int) ([]store.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && len(s.approvals) > limit {
		return append([]store.Approval(nil), s.approvals[:limit]...), nil
	}
	return append([]store.Approval(nil), s.approvals...), nil
}

func (s *stubRadarStore) TransitionApproval(context.Context, string, string, string) (store.Approval, bool, error) {
	return store.Approval{}, false, nil
}

func (s *stubRadarStore) SetApprovalExternalRef(context.Context, string, string) error {
	return nil
}

func (s *stubRadarStore) MarkApprovalUncertain(context.Context, string, string, string) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubRadarStore) ReopenApproval(context.Context, string) error {
	return nil
}

func (s *stubRadarStore) ShouldSendAlert(_ context.Context, key string, cooldown time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cooldowns == nil {
		return true, nil
	}
	last, ok := s.cooldowns[key]
	if !ok {
		return true, nil
	}
	return time.Since(last) >= cooldown, nil
}

func (s *stubRadarStore) MarkAlertSent(_ context.Context, key, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cooldowns == nil {
		s.cooldowns = make(map[string]time.Time)
	}
	s.cooldowns[key] = time.Now().UTC()
	return nil
}

func TestRadarServiceStandaloneNilAndOwnerChecks(t *testing.T) {
	var nilSvc *RadarService
	if nilSvc.IsConfiguredOwner("owner-1") {
		t.Fatal("expected nil RadarService IsConfiguredOwner to return false")
	}
	if nilSvc.HasOwnerDMTarget() {
		t.Fatal("expected nil RadarService HasOwnerDMTarget to return false")
	}
	if nilSvc.ResolveOwnerDMThread(context.Background(), "dingtalk") != "" {
		t.Fatal("expected nil RadarService ResolveOwnerDMThread to return empty string")
	}
	if nilSvc.ShouldInterceptIntoDMDraft(sdk.Event{}, intake.RouteResult{}, store.GateState{}, nil) {
		t.Fatal("expected nil RadarService ShouldInterceptIntoDMDraft to return false")
	}
	nilSvc.RecordRadarFollowup("t1", "m1", time.Now())
	nilSvc.ConsumeRadarFollowup("t1", "m1")

	var typedNilStore *stubRadarStore
	svc := NewRadarService(RadarServiceDeps{
		Cfg: &config.Config{
			Gate: config.GateConfig{
				OwnerIDs: []string{"  ou_owner_1 ", "", "ou_owner_2"},
			},
		},
		Store: typedNilStore,
	})
	if !svc.IsConfiguredOwner("ou_owner_1") || !svc.IsConfiguredOwner(" ou_owner_2 ") {
		t.Fatal("expected trimmed configured owner IDs to match")
	}
	if svc.IsConfiguredOwner("ou_stranger") || svc.IsConfiguredOwner("   ") {
		t.Fatal("expected non-owner and blank actor IDs to be rejected")
	}
	if !svc.HasOwnerDMTarget() {
		t.Fatal("expected HasOwnerDMTarget=true when OwnerIDs are configured")
	}

	// Typed-nil Store must be guarded safely without panicking.
	slaRes, err := svc.EvaluateTaskSLAAlerts(context.Background(), time.Now(), nil)
	if err != nil || len(slaRes.Alerts) != 0 {
		t.Fatalf("expected empty SLA result for typed-nil store, got res=%+v err=%v", slaRes, err)
	}

	emptyCfgSvc := NewRadarService(RadarServiceDeps{Cfg: &config.Config{}})
	if emptyCfgSvc.HasOwnerDMTarget() {
		t.Fatal("expected HasOwnerDMTarget=false when neither OwnerDMThreadID nor OwnerIDs is set")
	}
	dmOnlySvc := NewRadarService(RadarServiceDeps{
		Cfg: &config.Config{Gate: config.GateConfig{OwnerDMThreadID: "dm_explicit_1"}},
	})
	if !dmOnlySvc.HasOwnerDMTarget() {
		t.Fatal("expected HasOwnerDMTarget=true when OwnerDMThreadID is configured")
	}
}

func TestRadarServiceStandaloneShouldInterceptIntoDMDraft(t *testing.T) {
	autoTrue := true
	autoFalse := false
	cfg := &config.Config{
		Preset: config.PresetTeam,
		Gate: config.GateConfig{
			OwnerIDs:        []string{"ou_owner"},
			OwnerDMThreadID: "dm_owner",
		},
		Agents: map[string]config.AgentConfig{
			"manual-bot": {AutoReply: &autoFalse},
			"faq-bot":    {AutoReply: &autoTrue},
			"ops-bot":    {},
		},
	}
	svc := NewRadarService(RadarServiceDeps{
		Cfg:    cfg,
		Router: intake.NewRouter(cfg),
	})

	groupEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_colleague",
		ThreadID: "cid_group_1",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}
	dmEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_colleague",
		ThreadID: "cid_dm_1",
	}
	ownerGroupEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_owner",
		ThreadID: "cid_group_1",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}

	gateOff := store.GateState{RadarMode: store.RadarModeOff}
	gateDMDraft := store.GateState{RadarMode: store.RadarModeDMDraft}

	if svc.ShouldInterceptIntoDMDraft(dmEv, intake.RouteResult{AgentName: "ops-bot"}, gateDMDraft, nil) {
		t.Fatal("expected non-group/non-comment DM event not to intercept")
	}
	if svc.ShouldInterceptIntoDMDraft(ownerGroupEv, intake.RouteResult{AgentName: "ops-bot"}, gateDMDraft, nil) {
		t.Fatal("expected configured owner event not to intercept into DM draft")
	}
	if !svc.ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "manual-bot"}, gateOff, nil) {
		t.Fatal("expected auto_reply=false route to intercept even when radar_mode=OFF")
	}
	if svc.ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "faq-bot"}, gateDMDraft, nil) {
		t.Fatal("expected auto_reply=true route to skip DM draft interception")
	}
	if !svc.ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "faq-bot"}, gateDMDraft, map[string]string{guard.MetaKeyIntent: guard.IntentDecision}) {
		t.Fatal("expected decision intent to force DM draft interception")
	}
	if !svc.ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "ops-bot"}, gateDMDraft, nil) {
		t.Fatal("expected default ops-bot group event under DM_DRAFT to intercept")
	}
	if svc.ShouldInterceptIntoDMDraft(groupEv, intake.RouteResult{AgentName: "ops-bot"}, gateOff, nil) {
		t.Fatal("expected default ops-bot group event under OFF not to intercept")
	}
}

func TestRadarServiceStandaloneFollowupWatermarks(t *testing.T) {
	svc := NewRadarService(RadarServiceDeps{
		Router: intake.NewRouter(&config.Config{}),
	})

	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	svc.RecordRadarFollowup("thread_1", "msg_101", t0)
	svc.RecordRadarFollowup("thread_1", "msg_102", t0.Add(2*time.Minute))

	blocked, ids := svc.HasBlockingUnreadFollowups(nil, "thread_1", "msg_100", t0.Add(time.Minute))
	if !blocked || len(ids) == 0 {
		t.Fatalf("expected unread followups to block auto-resolve, got blocked=%v ids=%v", blocked, ids)
	}

	svc.ConsumeRadarFollowup("thread_1", "msg_102")
	blockedAfter, idsAfter := svc.HasBlockingUnreadFollowups(nil, "thread_1", "msg_102", t0.Add(3*time.Minute))
	if blockedAfter {
		t.Fatalf("expected consumed followups to unblock auto-resolve, got blocked=%v ids=%v", blockedAfter, idsAfter)
	}

	// Verify concurrent watermark operations remain race-clean.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			thread := "thread_concurrent"
			msgID := "msg_" + string(rune('a'+idx))
			svc.RecordRadarFollowup(thread, msgID, t0.Add(time.Duration(idx)*time.Second))
			_, _ = svc.HasBlockingUnreadFollowups(nil, thread, msgID, t0.Add(time.Minute))
			svc.ConsumeRadarFollowup(thread, msgID)
		}(i)
	}
	wg.Wait()
}

func TestRadarServiceStandaloneEvaluateTaskSLAAlerts(t *testing.T) {
	ctx := context.Background()
	createdAt := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	st := &stubRadarStore{
		tasks: []store.Task{
			{
				ID:         "T-101",
				Title:      "Slow external investigation",
				AgentName:  "ops-bot",
				Status:     store.TaskStatusInProgress,
				Channel:    "dingtalk",
				ExternalID: "ext-101",
				CreatedAt:  createdAt.Format(time.RFC3339),
			},
			{
				ID:        "T-102",
				Title:     "Local CLI task",
				AgentName: "ops-bot",
				Status:    store.TaskStatusInProgress,
				Channel:   "cli",
				CreatedAt: createdAt.Format(time.RFC3339),
			},
		},
	}

	ch := &mockRadarPlainChannel{name: "dingtalk"}
	var audits []string
	svc := NewRadarService(RadarServiceDeps{
		Cfg: &config.Config{
			Gate: config.GateConfig{
				OwnerIDs:        []string{"ou_owner"},
				OwnerDMThreadID: "dm_owner_1",
			},
		},
		Store: st,
		ResolveChannel: func(preferred string) sdk.Channel {
			if preferred == "dingtalk" {
				return ch
			}
			return nil
		},
		RecordAudit: func(_ context.Context, _ string, action, target, status, _ string, _ int64) {
			audits = append(audits, action+":"+target+":"+status)
		},
	})

	// Before 8m threshold: 0 alerts.
	earlyRes, err := svc.EvaluateTaskSLAAlerts(ctx, createdAt.Add(5*time.Minute), nil)
	if err != nil || len(earlyRes.Alerts) != 0 || len(ch.sentMsgs) != 0 {
		t.Fatalf("expected 0 alerts before threshold, got res=%+v sent=%d err=%v", earlyRes, len(ch.sentMsgs), err)
	}

	// Past 8m threshold: delivers 1 DM alert and records audit without Engine.
	res, err := svc.EvaluateTaskSLAAlerts(ctx, createdAt.Add(10*time.Minute), nil)
	if err != nil || len(res.Alerts) != 1 {
		t.Fatalf("expected 1 SLA alert at +10m, got res=%+v err=%v", res, err)
	}
	if len(ch.sentMsgs) != 1 || ch.sentMsgs[0].ThreadID != "dm_owner_1" || !strings.Contains(ch.sentMsgs[0].Text, "T-101") {
		t.Fatalf("expected DM SLA alert for T-101 on dm_owner_1, got %+v", ch.sentMsgs)
	}
	if len(audits) != 1 || !strings.HasPrefix(audits[0], "task.sla_owner_alert:T-101:") {
		t.Fatalf("expected recorded SLA audit entry, got %v", audits)
	}

	// Cooldown prevents duplicate 8m alert on immediate re-evaluation.
	dupRes, err := svc.EvaluateTaskSLAAlerts(ctx, createdAt.Add(12*time.Minute), nil)
	if err != nil || len(dupRes.Alerts) != 0 || dupRes.SkippedAlreadyAlerted != 1 {
		t.Fatalf("expected cooldown to skip duplicate 8m alert, got res=%+v err=%v", dupRes, err)
	}
}

func TestShouldAutoReplyAsyncCompletionPolicyMatrix(t *testing.T) {
	autoTrue := true
	autoFalse := false
	cfg := &config.Config{
		Gate: config.GateConfig{
			OwnerIDs:        []string{"owner-1"},
			OwnerDMThreadID: "dm:owner-1",
		},
		Agents: map[string]config.AgentConfig{
			"auto-agent":   {AutoReply: &autoTrue},
			"manual-agent": {AutoReply: &autoFalse},
			"unset-agent":  {},
		},
	}
	svc := NewRadarService(RadarServiceDeps{
		Cfg:    cfg,
		Router: intake.NewRouter(cfg),
	})

	gateAutoLowRisk := store.GateState{Mode: config.GateAutoLowRisk, RadarMode: store.RadarModeDMDraft}
	gateAllManual := store.GateState{Mode: config.GateAllManual, RadarMode: store.RadarModeDMDraft}
	gatePaused := store.GateState{Mode: config.GateAutoLowRisk, RadarMode: store.RadarModeDMDraft, Paused: true}
	gateRadarAuto := store.GateState{Mode: config.GateAutoLowRisk, RadarMode: store.RadarModeAutoLowRisk}

	if !svc.ShouldAutoReplyAsyncCompletion("auto-agent", gateAutoLowRisk, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected explicit auto_reply=true under AUTO_LOW_RISK to allow async auto-reply")
	}
	if svc.ShouldAutoReplyAsyncCompletion("manual-agent", gateRadarAuto, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected explicit auto_reply=false to hold even under radar AUTO_LOW_RISK")
	}
	if svc.ShouldAutoReplyAsyncCompletion("unset-agent", gateAutoLowRisk, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected unset auto_reply under DM_DRAFT to hold as draft_reply")
	}
	if !svc.ShouldAutoReplyAsyncCompletion("unset-agent", gateRadarAuto, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected unset auto_reply under radar AUTO_LOW_RISK to allow async auto-reply")
	}
	if svc.ShouldAutoReplyAsyncCompletion("auto-agent", gateAllManual, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected ALL_MANUAL gate to block async auto-reply")
	}
	if svc.ShouldAutoReplyAsyncCompletion("auto-agent", gatePaused, "cid_grp", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected paused gate to block async auto-reply")
	}
	if svc.ShouldAutoReplyAsyncCompletion("auto-agent", gateAutoLowRisk, "cid_grp", sdk.SourceKindIMGroup, guard.IntentDecision) {
		t.Fatal("expected decision intent to block async auto-reply")
	}
	if svc.ShouldAutoReplyAsyncCompletion("auto-agent", gateAutoLowRisk, "dm:owner-1", sdk.SourceKindIMGroup, "") {
		t.Fatal("expected DM thread not to auto-reply")
	}
}

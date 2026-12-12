package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type steerableLiveMockExecutor struct {
	mu           sync.Mutex
	startedCh    chan struct{}
	releaseCh    chan struct{}
	steeredTexts []string
	aborted      bool
}

func (m *steerableLiveMockExecutor) Name() string { return "mock-steerable" }

func (m *steerableLiveMockExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSessions:     true,
		SupportsSteer:        true,
		SupportsAbort:        true,
		SupportsSystemPrompt: true,
	}
}

func (m *steerableLiveMockExecutor) Execute(ctx context.Context, _ sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if m.startedCh != nil {
		close(m.startedCh)
	}
	select {
	case <-m.releaseCh:
		return sdk.DispatchResult{Executor: m.Name(), Output: "completed without interruption"}, nil
	case <-ctx.Done():
		return sdk.DispatchResult{}, ctx.Err()
	}
}

func (m *steerableLiveMockExecutor) Steer(_ context.Context, _ string, content string) error {
	m.mu.Lock()
	m.steeredTexts = append(m.steeredTexts, content)
	m.mu.Unlock()
	return nil
}

func (m *steerableLiveMockExecutor) Abort(_ context.Context, _ string) error {
	m.mu.Lock()
	m.aborted = true
	m.mu.Unlock()
	return nil
}

func (m *steerableLiveMockExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.Name(), Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type mandateAsyncMock struct {
	mu        sync.Mutex
	followups []sdk.FollowupRequest
}

func (m *mandateAsyncMock) Name() string { return "mock-async" }

func (m *mandateAsyncMock) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: m.Name(), AgentName: req.AgentName, ExternalID: "EXT-1", AsyncPending: true}, nil
}

func (m *mandateAsyncMock) AppendFollowup(_ context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	m.mu.Lock()
	m.followups = append(m.followups, req)
	m.mu.Unlock()
	return sdk.FollowupResult{ExternalID: req.ExternalID, Status: "ok"}, nil
}

func (m *mandateAsyncMock) HandoffTask(_ context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	return sdk.HandoffResult{ExternalID: req.ExternalID, ToAgent: req.ToAgent, Status: "ok"}, nil
}

func (m *mandateAsyncMock) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.Name(), Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type mandatePluginResolver struct {
	executors map[string]sdk.Executor
}

func (r *mandatePluginResolver) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := r.executors[name]
	return ex, ok
}

func (r *mandatePluginResolver) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}

func TestMandateSnapshotCapturedAndIncrementalPolicyChangedNotice(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "mandate-live-ws",
			TaskIDPrefix: "ML",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder": {
				RoutePrefix:      "/coder",
				AdmissionMode:    config.AdmissionModeAuto,
				CodeFixAllowlist: []string{"alice"},
				Executor:         "mock-steerable",
			},
		},
		Executor: config.ExecutorConfig{Type: "mock-steerable", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	liveExec := &steerableLiveMockExecutor{
		startedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	asyncBackend := &mandateAsyncMock{}
	eng := NewEngine(cfg, st, &mandatePluginResolver{
		executors: map[string]sdk.Executor{
			"mock-steerable": liveExec,
			"mock-async":     asyncBackend,
		},
	})

	// 1. Start a live steerable task in background so it is active when policy reloads.
	type execOutcome struct {
		res HandleResult
		err error
	}
	doneCh := make(chan execOutcome, 1)
	go func() {
		r, e := eng.HandleEvent(ctx, sdk.Event{
			ID:       "ev-live-1",
			Channel:  "feishu",
			ActorID:  "alice",
			ThreadID: "oc_live_1",
			Kind:     "message",
			Text:     "/coder investigate latency",
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
		})
		doneCh <- execOutcome{res: r, err: e}
	}()

	select {
	case <-liveExec.startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live steerable executor to start")
	}

	// Also create a live async orchestrator task bound to mock-async.
	asyncTask, err := st.CreateTask(ctx, "Async task", "async-dev", TaskStatusDispatched, "feishu", "EXT-LIVE-1", "req-async-1")
	if err != nil {
		t.Fatal(err)
	}
	asyncTask, err = st.UpdateTask(ctx, asyncTask.ID, store.TaskPatch{
		PolicyVersion:    eng.CurrentPolicyVersion(ctx),
		MandateBasisJSON: `{"policy_version":"` + eng.CurrentPolicyVersion(ctx) + `","agent_name":"async-dev","actor_id":"alice"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Reload policy config with changed tools/owners & new agent -> must emit non-destructive
	// incremental policy-changed notice without aborting the active run or blocking its completion!
	updatedCfg := *cfg
	updatedCfg.Gate.OwnerIDs = []string{"owner-1", "owner-2"}
	updatedCfg.Agents = map[string]config.AgentConfig{
		"coder": {
			RoutePrefix:      "/coder",
			AdmissionMode:    config.AdmissionModeAuto,
			CodeFixAllowlist: []string{"alice"},
			Tools:            []string{"read_file"},
			Executor:         "mock-steerable",
		},
		"async-dev": {
			RoutePrefix:      "/async",
			AdmissionMode:    config.AdmissionModeAuto,
			CodeFixAllowlist: []string{"bob"},
			Executor:         "mock-async",
		},
	}
	report, err := eng.ReloadPolicy(ctx, &updatedCfg, "allowlist_updated")
	if err != nil {
		t.Fatalf("ReloadPolicy failed: %v", err)
	}
	if report.AffectedTasks < 2 || len(report.Notices) < 2 {
		t.Fatalf("expected >= 2 affected tasks notified on policy reload, got %+v", report)
	}

	// Release the active run and verify it completes cleanly without being killed/aborted.
	close(liveExec.releaseCh)
	out := <-doneCh
	if out.err != nil || out.res.Status != "ok" {
		t.Fatalf("expected live steerable task to complete cleanly after policy reload, got res=%+v err=%v", out.res, out.err)
	}
	liveExec.mu.Lock()
	aborted := liveExec.aborted
	steeredCount := len(liveExec.steeredTexts)
	var steeredJoined string
	if steeredCount > 0 {
		steeredJoined = strings.Join(liveExec.steeredTexts, "\n")
	}
	liveExec.mu.Unlock()
	if aborted {
		t.Fatal("expected active run NOT to be aborted on policy reload")
	}
	if steeredCount == 0 || !strings.Contains(steeredJoined, "policy-changed") {
		t.Fatalf("expected incremental policy-changed steer notice, got count=%d text=%q", steeredCount, steeredJoined)
	}

	// Verify async task received non-destructive followup (Wake=false).
	asyncBackend.mu.Lock()
	followups := append([]sdk.FollowupRequest(nil), asyncBackend.followups...)
	asyncBackend.mu.Unlock()
	if len(followups) == 0 || followups[0].Wake || !strings.Contains(followups[0].Content, "policy-changed") {
		t.Fatalf("expected non-destructive Wake=false policy-changed followup for async task, got %+v", followups)
	}

	// Verify original immutable MandateBasis snapshot on task was preserved.
	tasks, err := st.ListTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var liveTask store.Task
	for _, tk := range tasks {
		if tk.ID != asyncTask.ID {
			liveTask = tk
			break
		}
	}
	if liveTask.ID == "" || liveTask.PolicyVersion == "" || liveTask.MandateBasisJSON == "" {
		t.Fatalf("expected PolicyVersion and MandateBasisJSON captured on live task, got %+v", liveTask)
	}
	if liveTask.PolicyVersion == report.CurrentPolicyVersion {
		t.Fatalf("expected original task PolicyVersion %q to stay immutable vs new %q", liveTask.PolicyVersion, report.CurrentPolicyVersion)
	}
}

type taskBindingMockExecutor struct {
	mu    sync.Mutex
	calls int
}

func (m *taskBindingMockExecutor) Name() string { return "task-exec" }

func (m *taskBindingMockExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSessions:     true,
		SupportsSystemPrompt: true,
	}
}

func (m *taskBindingMockExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()
	return sdk.DispatchResult{Executor: m.Name(), AgentName: req.AgentName, Output: "handled: " + req.AgentName}, nil
}

func (m *taskBindingMockExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.Name(), Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func TestRevalidateMandateRejectsEndedTaskOnAllowlistRemovalAndModeDowngrade(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "mandate-reval-ws",
			TaskIDPrefix: "MR",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "coder"},
		Router:   config.RouterConfig{DropUnmatchedGroupEvents: true},
		Agents: map[string]config.AgentConfig{
			"coder": {
				RoutePrefix:      "/coder",
				AdmissionMode:    config.AdmissionModeAuto,
				CodeFixAllowlist: []string{"alice"},
				Executor:         "task-exec",
			},
		},
		Executor: config.ExecutorConfig{Type: "task-exec", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	capExec := &taskBindingMockExecutor{}
	eng := NewEngine(cfg, st, &mandatePluginResolver{
		executors: map[string]sdk.Executor{"task-exec": capExec},
	})
	eng.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))

	// 1. Alice (in CodeFixAllowlist) initiates a code_fix task in group thread oc_reval_1.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-reval-1",
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
		Kind:     "message",
		Text:     "/coder 修改代码并提个 PR 修复超时",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil || res1.Status != "ok" {
		t.Fatalf("initial code_fix dispatch failed: res=%+v err=%v", res1, err)
	}

	tasks, err := st.ListTasks(ctx, 10)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 persisted task, got %+v err=%v", tasks, err)
	}
	task := tasks[0]
	basis, ok := guard.ParseMandateBasis(task.MandateBasisJSON)
	if !ok || !basis.CodeFixAuthorized || basis.ActorID != "alice" {
		t.Fatalf("expected immutable MandateBasis with CodeFixAuthorized=true and actor=alice, got %+v (raw=%s)", basis, task.MandateBasisJSON)
	}

	// Mark task closed (ended) with valid owner subscription.
	if err := st.UpdateTaskStatus(ctx, task.ID, store.TaskStatusClosed, "", 0, "", ""); err != nil {
		t.Fatal(err)
	}
	closedTask, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 2. While policy is unchanged, RevalidateMandate succeeds.
	okReval := eng.RevalidateMandate(ctx, closedTask, sdk.Event{
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
	})
	if !okReval.Valid {
		t.Fatalf("expected RevalidateMandate valid before policy change, got %+v", okReval)
	}

	// 3. Remove alice from CodeFixAllowlist -> RevalidateMandate rejects resume, refuses silent resume,
	// and falls back cleanly to normal intake/eval (DropUnmatchedGroupEvents -> ignored).
	removedCfg := *cfg
	removedCfg.Agents = map[string]config.AgentConfig{
		"coder": {
			RoutePrefix:      "/coder",
			AdmissionMode:    config.AdmissionModeAuto,
			CodeFixAllowlist: []string{"bob"},
			Executor:         "task-exec",
		},
	}
	if _, err := eng.ReloadPolicy(ctx, &removedCfg, "remove_alice"); err != nil {
		t.Fatal(err)
	}

	rejReval := eng.RevalidateMandate(ctx, closedTask, sdk.Event{
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
	})
	if rejReval.Valid || rejReval.ReasonCode != guard.ReasonMandateAllowlistRemoved {
		t.Fatalf("expected ReasonMandateAllowlistRemoved on allowlist removal, got %+v", rejReval)
	}

	capExec.mu.Lock()
	prevCalls := capExec.calls
	capExec.mu.Unlock()
	fallbackRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-reval-followup-unauth",
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
		Kind:     "message",
		Text:     "请继续按刚才的方案改代码",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || fallbackRes.Status != "ignored" {
		t.Fatalf("expected silent resume refused and fallen back to ignored, got res=%+v err=%v", fallbackRes, err)
	}
	capExec.mu.Lock()
	afterCalls := capExec.calls
	capExec.mu.Unlock()
	if afterCalls != prevCalls {
		t.Fatalf("expected 0 executor calls when silent resume refused, got %d -> %d", prevCalls, afterCalls)
	}
	stillClosed, _ := st.GetTask(ctx, closedTask.ID)
	if stillClosed.Status != store.TaskStatusClosed {
		t.Fatalf("expected closed task NOT reopened after RevalidateMandate rejection, got status=%q", stillClosed.Status)
	}

	// Verify explicit /coder command from alice goes through normal intake/eval and downgrades to read-only triage.
	explicitRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-reval-explicit-after-removal",
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
		Kind:     "message",
		Text:     "/coder 修改代码并提个 PR",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil || explicitRes.Status != "ok" || !explicitRes.Route.ReadOnly || !explicitRes.Route.PolicyDowngraded {
		t.Fatalf("expected explicit command to enter normal intake/eval and downgrade to read_only triage, got res=%+v err=%v", explicitRes, err)
	}

	// 4. Test admission_mode downgrade (auto -> observe) also triggers RevalidateMandate rejection.
	downgradeCfg := *cfg
	downgradeCfg.Agents = map[string]config.AgentConfig{
		"coder": {
			RoutePrefix:      "/coder",
			AdmissionMode:    config.AdmissionModeObserve,
			CodeFixAllowlist: []string{"alice"},
			Executor:         "task-exec",
		},
	}
	if _, err := eng.ReloadPolicy(ctx, &downgradeCfg, "mode_downgraded"); err != nil {
		t.Fatal(err)
	}
	modeReval := eng.RevalidateMandate(ctx, closedTask, sdk.Event{
		Channel:  "feishu",
		ActorID:  "alice",
		ThreadID: "oc_reval_1",
	})
	if modeReval.Valid || modeReval.ReasonCode != guard.ReasonMandateModeDowngraded {
		t.Fatalf("expected ReasonMandateModeDowngraded on observe downgrade, got %+v", modeReval)
	}
}

func TestPauseResumeCycleShiftsApprovalAndTaskDeadlinesInKernel(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "pause-shift-ws",
			TaskIDPrefix: "PS",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}, OwnerDMThreadID: "dm_owner"},
		Roles:    config.RolesConfig{Default: "ops"},
		Agents:   map[string]config.AgentConfig{"ops": {RoutePrefix: "/ops", Executor: "echo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	base := now
	eng := NewEngine(cfg, st, &mockRadarHost{exec: &capturePromptExecutor{}})
	eng.SetNowFunc(func() time.Time { return now })

	task, err := st.CreateTask(ctx, "Inspect cluster", "ops", store.TaskStatusInProgress, "feishu", "ext-sla-1", "req-ps-1")
	if err != nil {
		t.Fatal(err)
	}
	dl := store.FormatTimestampFlexible(now.Add(10 * time.Minute))
	if _, err := st.UpdateTask(ctx, task.ID, store.TaskPatch{DeadlineAt: &dl}); err != nil {
		t.Fatal(err)
	}

	apr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "ops", "Restart staging pod", ApprovalPayload{
		TaskID: task.ID,
		Prompt: "restart staging",
		Metadata: map[string]string{
			"actor_id":         "owner-1",
			MetaKeyApprovalTTL: "10m",
		},
	}, "feishu", "oc_ops")
	if err != nil {
		t.Fatal(err)
	}
	if apr.ExpiresAt != dl || apr.PolicyVersion == "" || apr.MandateBasisJSON == "" {
		t.Fatalf("expected approval mandate snapshot and 10m expiry %s, got %+v", dl, apr)
	}

	// Pause at T+2m via /pause control command.
	now = now.Add(2 * time.Minute)
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-pause-1",
		Channel: "cli",
		ActorID: "owner-1",
		Text:    "/pause",
	}); err != nil {
		t.Fatalf("/pause failed: %v", err)
	}

	// At T+7m while paused: HandleAction is blocked and approval remains pending.
	now = now.Add(5 * time.Minute)
	if _, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "owner-1",
		Channel:    "feishu",
	}); !errors.Is(actErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked while paused, got %v", actErr)
	}

	// Advance to T+12m (past original T+10m!) and send /resume -> 10m pause duration shifts deadlines to T+20m.
	now = now.Add(5 * time.Minute)
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-resume-1",
		Channel: "cli",
		ActorID: "owner-1",
		Text:    "/resume",
	}); err != nil {
		t.Fatalf("/resume failed: %v", err)
	}

	wantShifted := store.FormatTimestampFlexible(base.Add(20 * time.Minute))
	gotTask, _ := st.GetTask(ctx, task.ID)
	gotApr, _ := st.GetApproval(ctx, apr.ID)
	if gotTask.DeadlineAt != wantShifted || gotApr.ExpiresAt != wantShifted {
		t.Fatalf("expected deadlines shifted to %s after 10m pause, got task=%s apr=%s", wantShifted, gotTask.DeadlineAt, gotApr.ExpiresAt)
	}

	// Approving at T+13m succeeds without false expiry!
	now = now.Add(1 * time.Minute)
	outcome, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if err != nil || outcome.Status != store.ApprovalApproved {
		t.Fatalf("expected approval to succeed after pause/resume deadline shift, got outcome=%+v err=%v", outcome, err)
	}

	// SLA evaluation at T+13m must see active elapsed = 3m (13m - 10m paused), so 0 8m SLA alerts fire!
	var slaAlerts []guard.SLAThresholdAlert
	slaRes, err := eng.EvaluateTaskSLAAlerts(ctx, now, func(_ context.Context, alert guard.SLAThresholdAlert) error {
		slaAlerts = append(slaAlerts, alert)
		return nil
	})
	if err != nil || len(slaRes.Alerts) != 0 || len(slaAlerts) != 0 {
		t.Fatalf("expected 0 SLA alerts for 3m active elapsed (10m paused), got res=%+v alerts=%+v err=%v", slaRes, slaAlerts, err)
	}
}

func TestMandateReloadAndRevalidateConcurrentRace(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "mandate-race-ws",
			TaskIDPrefix: "MRC",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder": {
				RoutePrefix:      "/coder",
				AdmissionMode:    config.AdmissionModeAuto,
				CodeFixAllowlist: []string{"alice"},
				Executor:         "echo",
			},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SetRadarMode(ctx, store.RadarModeOff, "owner-1"); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(cfg, st, &mockRadarHost{exec: &capturePromptExecutor{}})
	closedTask, err := st.CreateTask(ctx, "Race task", "coder", store.TaskStatusClosed, "feishu", "", "req-race")
	if err != nil {
		t.Fatal(err)
	}
	basis := guard.BuildMandateBasis(cfg, "coder", store.GateState{Mode: config.GateAuto}, "alice", "feishu", "oc_race", false, guard.StopBoundaryDraftMR, true, time.Now().UTC())
	closedTask, err = st.UpdateTask(ctx, closedTask.ID, store.TaskPatch{
		PolicyVersion:    basis.PolicyVersion,
		MandateBasisJSON: guard.MarshalMandateBasis(basis),
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			nextCfg := *cfg
			allow := []string{"alice"}
			if idx%2 == 1 {
				allow = []string{"bob"}
			}
			nextCfg.Agents = map[string]config.AgentConfig{
				"coder": {
					RoutePrefix:      "/coder",
					AdmissionMode:    config.AdmissionModeAuto,
					CodeFixAllowlist: allow,
					Executor:         "echo",
				},
			}
			_, _ = eng.ReloadPolicy(ctx, &nextCfg, "concurrent_reload")
			_ = eng.RevalidateMandate(ctx, closedTask, sdk.Event{Channel: "feishu", ActorID: "alice", ThreadID: "oc_race"})
			_ = eng.PolicyChangeNotices()
		}(i)
	}
	wg.Wait()
}

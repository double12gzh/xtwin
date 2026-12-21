package kernel

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type slowTracker struct {
	name      string
	delay     time.Duration
	syncCalls atomic.Int32
	lastCtxIC atomic.Bool
}

func (t *slowTracker) Name() string { return t.name }
func (t *slowTracker) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: t.name, Kind: string(sdk.PluginKindTracker), State: sdk.HealthHealthy}
}
func (t *slowTracker) SyncTask(ctx context.Context, _ string, _ string, _ map[string]any) error {
	t.lastCtxIC.Store(sdk.IsInteractiveExecution(ctx))
	time.Sleep(t.delay)
	t.syncCalls.Add(1)
	return nil
}

type slowInteractiveChannel struct {
	name    string
	delay   time.Duration
	mu      sync.Mutex
	updates []string
}

func (c *slowInteractiveChannel) Name() string { return c.name }
func (c *slowInteractiveChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *slowInteractiveChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (c *slowInteractiveChannel) SendApprovalCard(_ context.Context, _ string, card sdk.ApprovalCard) (string, error) {
	return "card_ref_" + card.ApprovalID, nil
}
func (c *slowInteractiveChannel) UpdateCallbackCard(ctx context.Context, token string, _ sdk.ActionOutcome, _ string) error {
	if sdk.IsInteractiveExecution(ctx) {
		c.mu.Lock()
		c.updates = append(c.updates, "interactive:"+token)
		c.mu.Unlock()
	} else {
		time.Sleep(c.delay)
		c.mu.Lock()
		c.updates = append(c.updates, token)
		c.mu.Unlock()
	}
	return nil
}
func (c *slowInteractiveChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{SupportsInteractiveCards: true}
}

type sideEffectTestHost struct {
	exec     sdk.Executor
	channels []sdk.Channel
	trackers []sdk.Tracker
}

func (h *sideEffectTestHost) ResolveExecutor(name string) (sdk.Executor, bool) {
	if h.exec != nil && (name == "" || name == "echo") {
		return h.exec, true
	}
	return nil, false
}
func (h *sideEffectTestHost) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (h *sideEffectTestHost) Channels() []sdk.Channel { return h.channels }
func (h *sideEffectTestHost) Trackers() []sdk.Tracker { return h.trackers }

func newSideEffectTestEngine(t *testing.T, ch sdk.Channel, tr sdk.Tracker) (*Engine, *store.Store) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "se-ws",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner_1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := &sideEffectTestHost{
		exec:     &staticEchoExec{},
		channels: []sdk.Channel{ch},
		trackers: []sdk.Tracker{tr},
	}
	return NewEngine(cfg, st, host), st
}

func TestAsyncSideEffectsAckCloseAndExternalCardUpdate(t *testing.T) {
	ctx := context.Background()

	// 1. Default sync mode keeps closeAndSyncExternalTask synchronous.
	syncTr := &slowTracker{name: "multica", delay: 60 * time.Millisecond}
	syncCh := &slowInteractiveChannel{name: "dingtalk", delay: 60 * time.Millisecond}
	syncEng, syncSt := newSideEffectTestEngine(t, syncCh, syncTr)

	syncTask, err := syncSt.CreateTask(ctx, "Sync report", "assistant", store.TaskStatusPending, "dingtalk", "ISS-SYNC-1", "req-sync-1")
	if err != nil {
		t.Fatal(err)
	}
	syncApr, err := syncEng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Sync ack", ApprovalPayload{
		TaskID:   syncTask.ID,
		Metadata: map[string]string{sdk.MetaKeyExternalID: "ISS-SYNC-1"},
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = syncEng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: syncApr.ID,
		Action:     sdk.ApprovalActionAckClose,
		ActorID:    "owner_1",
		Channel:    "dingtalk",
	}); err != nil {
		t.Fatal(err)
	}
	if syncTr.syncCalls.Load() != 1 {
		t.Fatalf("expected default sync mode to finish SyncTask before return, got %d", syncTr.syncCalls.Load())
	}

	// 2. Async mode returns quickly for ack_close while SQLite task is already closed,
	//    and DrainSideEffects waits until tracker sync + audit duration finish.
	asyncTr := &slowTracker{name: "multica", delay: 220 * time.Millisecond}
	asyncCh := &slowInteractiveChannel{name: "dingtalk", delay: 220 * time.Millisecond}
	asyncEng, asyncSt := newSideEffectTestEngine(t, asyncCh, asyncTr)
	asyncEng.EnableAsyncSideEffects()

	task, err := asyncSt.CreateTask(ctx, "Async report", "assistant", store.TaskStatusPending, "dingtalk", "ISS-ASYNC-1", "req-async-1")
	if err != nil {
		t.Fatal(err)
	}
	apr, err := asyncEng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Async ack", ApprovalPayload{
		TaskID:   task.ID,
		Metadata: map[string]string{sdk.MetaKeyExternalID: "ISS-ASYNC-1"},
	}, "dingtalk", "dm:owner_1")
	if err != nil {
		t.Fatal(err)
	}
	if err = asyncSt.SetApprovalExternalRef(ctx, apr.ID, "card_ref_"+apr.ID); err != nil {
		t.Fatal(err)
	}
	apr.ExternalRef = "card_ref_" + apr.ID

	start := time.Now()
	outcome, err := asyncEng.HandleAction(sdk.WithInteractiveExecution(ctx, true), sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     sdk.ApprovalActionAckClose,
		ActorID:    "owner_1",
		Channel:    "dingtalk",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("expected async ack_close to return before 220ms tracker sync, took %v", elapsed)
	}
	gotTask, err := asyncSt.GetTask(ctx, task.ID)
	if err != nil || gotTask.Status != store.TaskStatusClosed {
		t.Fatalf("expected local SQLite task closed synchronously, got %+v err=%v", gotTask, err)
	}

	// 3. updateExternalApprovalCard also returns immediately when async mode is enabled.
	cardStart := time.Now()
	asyncEng.updateExternalApprovalCard(sdk.WithInteractiveExecution(ctx, true), apr, "dingtalk", outcome, "owner_1")
	if cardElapsed := time.Since(cardStart); cardElapsed >= 120*time.Millisecond {
		t.Fatalf("expected async updateExternalApprovalCard to return before 220ms channel update, took %v", cardElapsed)
	}

	drainCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err = asyncEng.DrainSideEffects(drainCtx); err != nil {
		t.Fatalf("DrainSideEffects failed: %v", err)
	}
	if asyncTr.syncCalls.Load() != 1 {
		t.Fatalf("expected tracker SyncTask called once after drain, got %d", asyncTr.syncCalls.Load())
	}
	if asyncTr.lastCtxIC.Load() {
		t.Fatal("expected async side-effect ctx marked non-interactive")
	}
	asyncCh.mu.Lock()
	updates := append([]string(nil), asyncCh.updates...)
	asyncCh.mu.Unlock()
	if len(updates) != 1 || updates[0] != "card_ref_"+apr.ID {
		t.Fatalf("expected non-interactive external card update for card_ref_%s, got %+v", apr.ID, updates)
	}
	audits, err := asyncSt.ListAudits(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	foundSyncAudit := false
	for _, a := range audits {
		if a.Action == "tracker.sync_silent_close" && a.Target == task.ID {
			if a.DurationMS < 100 {
				t.Fatalf("expected recorded tracker.sync_silent_close duration >= 100ms, got %d", a.DurationMS)
			}
			foundSyncAudit = true
		}
	}
	if !foundSyncAudit {
		t.Fatalf("expected tracker.sync_silent_close audit entry for %s", task.ID)
	}
}

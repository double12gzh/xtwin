package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubMenuStore struct {
	mu        sync.Mutex
	gate      store.GateState
	approvals []store.Approval
	tasks     []store.Task
}

func (s *stubMenuStore) GetGateState(context.Context) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate, nil
}

func (s *stubMenuStore) SetGateMode(_ context.Context, mode, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.Mode = mode
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubMenuStore) SetPaused(_ context.Context, paused bool, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.Paused = paused
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubMenuStore) SetExecutorType(_ context.Context, executorType, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.ExecutorType = executorType
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubMenuStore) SetRadarMode(_ context.Context, radarMode, actor string) (store.GateState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.RadarMode = radarMode
	s.gate.UpdatedBy = actor
	return s.gate, nil
}

func (s *stubMenuStore) CreateTask(context.Context, string, string, string, string, string, string) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubMenuStore) GetTask(context.Context, string) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubMenuStore) ListTasks(_ context.Context, limit int) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && len(s.tasks) > limit {
		return append([]store.Task(nil), s.tasks[:limit]...), nil
	}
	return append([]store.Task(nil), s.tasks...), nil
}

func (s *stubMenuStore) ListTasksByStatus(context.Context, string, int) ([]store.Task, error) {
	return nil, nil
}

func (s *stubMenuStore) UpdateTaskStatus(context.Context, string, string, string, int, string, string) error {
	return nil
}

func (s *stubMenuStore) UpdateTask(context.Context, string, store.TaskPatch) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubMenuStore) HandoffTask(context.Context, store.TaskHandoffRequest) (store.Task, error) {
	return store.Task{}, nil
}

func (s *stubMenuStore) CreateApproval(context.Context, store.Approval) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubMenuStore) GetApproval(_ context.Context, id string) (store.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, apr := range s.approvals {
		if apr.ID == id {
			return apr, nil
		}
	}
	return store.Approval{}, errcode.ErrParamInvalid.WithMsg("approval not found")
}

func (s *stubMenuStore) ListApprovals(_ context.Context, _ string, limit int) ([]store.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && len(s.approvals) > limit {
		return append([]store.Approval(nil), s.approvals[:limit]...), nil
	}
	return append([]store.Approval(nil), s.approvals...), nil
}

func (s *stubMenuStore) TransitionApproval(context.Context, string, string, string) (store.Approval, bool, error) {
	return store.Approval{}, false, nil
}

func (s *stubMenuStore) SetApprovalExternalRef(context.Context, string, string) error {
	return nil
}

func (s *stubMenuStore) MarkApprovalUncertain(context.Context, string, string, string) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubMenuStore) ReopenApproval(context.Context, string) error {
	return nil
}

func TestMenuServiceStandaloneRevisionAndCacheInvalidation(t *testing.T) {
	var nilSvc *MenuService
	if got := nilSvc.MenuRevision(); got != 0 {
		t.Fatalf("expected nil MenuService MenuRevision=0, got %d", got)
	}
	if got := nilSvc.InvalidateMenuCache(); got != 0 {
		t.Fatalf("expected nil MenuService InvalidateMenuCache=0, got %d", got)
	}

	var typedNilStore *stubMenuStore
	svc := NewMenuService(MenuServiceDeps{
		Cfg: &config.Config{
			Workspace: config.WorkspaceConfig{DataDir: filepath.Join(t.TempDir(), "data")},
		},
		Store: typedNilStore,
	})
	if svc.MenuRevision() != 0 {
		t.Fatalf("expected initial revision 0, got %d", svc.MenuRevision())
	}

	// Typed-nil Store must be guarded safely without panicking.
	_, err := svc.HandleMenu(context.Background(), sdk.Event{ID: "ev-nil-store", Channel: "dingtalk"}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionMenu}, time.Now())
	if !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for typed-nil store, got %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = svc.MenuRevision()
				_ = svc.InvalidateMenuCache()
			}
		}()
	}
	wg.Wait()

	if svc.MenuRevision() != 80 {
		t.Fatalf("expected monotonic revision 80 after concurrent invalidations, got %d", svc.MenuRevision())
	}
}

func TestMenuServiceStandaloneHelpCardAndMenuProjection(t *testing.T) {
	ctx := context.Background()
	st := &stubMenuStore{
		gate: store.GateState{
			Mode:         config.GateAllManual,
			RadarMode:    store.RadarModeDMDraft,
			ExecutorType: "echo",
		},
		approvals: []store.Approval{
			{ID: "APR-1", Kind: store.ApprovalKindTaskDispatch, TargetAgent: "coder", Subject: "Ship patch 1", Status: store.ApprovalPending},
			{ID: "APR-2", Kind: store.ApprovalKindTaskDispatch, TargetAgent: "coder", Subject: "Ship patch 2", Status: store.ApprovalPending},
			{ID: "APR-3", Kind: store.ApprovalKindTaskDispatch, TargetAgent: "coder", Subject: "Ship patch 3", Status: store.ApprovalPending},
		},
		tasks: []store.Task{
			{ID: "T-1", Title: "Audit logs", AgentName: "ops", Status: "in_progress"},
			{ID: "T-2", Title: "Review PR", AgentName: "reviewer", Status: "in_progress"},
			{ID: "T-3", Title: "Closed item", AgentName: "ops", Status: "done"},
			{ID: "T-4", Title: "Follow up", AgentName: "assistant", Status: "pending"},
		},
	}

	var audited []string
	svc := NewMenuService(MenuServiceDeps{
		Cfg: &config.Config{
			Identity: config.IdentityConfig{DisplayName: "SoloTwin", ReplyPrefix: "[Solo]"},
			Roles:    config.RolesConfig{Default: "assistant"},
			Agents: map[string]config.AgentConfig{
				"assistant": {RoutePrefix: "/ask"},
				"coder":     {RoutePrefix: "/code"},
			},
			Executor: config.ExecutorConfig{Type: "echo"},
		},
		Store: st,
		RecordAudit: func(_ context.Context, _ string, action, target, status, _ string, _ int64) {
			audited = append(audited, action+":"+target+":"+status)
		},
	})

	helpRes, err := svc.HandleHelpCard(ctx, sdk.Event{
		ID:        "ev-help-1",
		RequestID: "req-help-1",
		Channel:   "dingtalk",
	}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionHelp}, time.Now())
	if err != nil {
		t.Fatalf("HandleHelpCard failed: %v", err)
	}
	if helpRes.MenuCard == nil || helpRes.MenuCard.Title != "SoloTwin 使用帮助" {
		t.Fatalf("unexpected help MenuCard: %+v", helpRes.MenuCard)
	}
	if !strings.Contains(helpRes.MenuCard.Markdown, "/ask · /code") {
		t.Fatalf("expected agent route prefixes in help markdown, got:\n%s", helpRes.MenuCard.Markdown)
	}
	if len(helpRes.MenuCard.Buttons) != 5 {
		t.Fatalf("expected 5 help buttons, got %d", len(helpRes.MenuCard.Buttons))
	}
	hasApprovalsBtn := false
	for _, b := range helpRes.MenuCard.Buttons {
		if b.Label == "待审批列表" {
			hasApprovalsBtn = true
			break
		}
	}
	if !hasApprovalsBtn {
		t.Fatalf("expected 待审批列表 button in help card, got %+v", helpRes.MenuCard.Buttons)
	}

	// 3 pending approvals + 3 active tasks (1 done task filtered out) = 6 items -> 2 pages.
	menuRes, err := svc.HandleMenu(ctx, sdk.Event{
		ID:        "ev-menu-p1",
		RequestID: "req-menu-p1",
		Channel:   "dingtalk",
		ActorID:   "u_owner",
	}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionMenu}, time.Now())
	if err != nil {
		t.Fatalf("HandleMenu page 1 failed: %v", err)
	}
	if menuRes.MenuCard == nil || menuRes.MenuCard.Page != 1 || menuRes.MenuCard.TotalPages != 2 {
		t.Fatalf("expected page 1/2 MenuCard, got %+v", menuRes.MenuCard)
	}
	if !strings.Contains(menuRes.Reply, "[Solo] Control Menu (Page 1/2)") {
		t.Fatalf("unexpected menu reply: %q", menuRes.Reply)
	}

	// Clicking Gate button updates GateMode via MenuStore and calls RecordAudit without Engine.
	gateBtn := menuRes.MenuCard.Buttons[0]
	menuAfterGate, err := svc.HandleMenu(ctx, sdk.Event{
		ID:      "ev-menu-gate",
		Channel: "dingtalk",
		ActorID: "u_owner",
		Kind:    "card",
		Metadata: map[string]string{
			sdk.MetaKeyMenuIntentID: gateBtn.IntentID,
		},
	}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionMenu}, time.Now())
	if err != nil {
		t.Fatalf("HandleMenu gate callback failed: %v", err)
	}
	if menuAfterGate.GateState == nil || menuAfterGate.GateState.Mode != config.GateAuto {
		t.Fatalf("expected gate updated to AUTO, got %+v", menuAfterGate.GateState)
	}
	if len(audited) != 1 || audited[0] != "menu.set_gate:AUTO:ok" {
		t.Fatalf("expected audit callback recorded, got %+v", audited)
	}

	// Page 2 projection renders remaining active item.
	menuP2, err := svc.HandleMenu(ctx, sdk.Event{
		ID:      "ev-menu-p2",
		Channel: "dingtalk",
		ActorID: "u_owner",
	}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionMenu, Arg: "2"}, time.Now())
	if err != nil {
		t.Fatalf("HandleMenu page 2 failed: %v", err)
	}
	if menuP2.MenuCard == nil || menuP2.MenuCard.Page != 2 || !strings.Contains(menuP2.MenuCard.Markdown, "T-4") {
		t.Fatalf("expected T-4 on page 2, got %+v", menuP2.MenuCard)
	}
}

type countingHealthChannel struct {
	stubMenuHealthChannel
	calls atomic.Int64
}

func (c *countingHealthChannel) Health(ctx context.Context) sdk.HealthReport {
	c.calls.Add(1)
	return c.stubMenuHealthChannel.Health(ctx)
}

func TestMenuServiceStandaloneRefreshMenuHealth(t *testing.T) {
	st := &stubMenuStore{
		gate: store.GateState{Mode: config.GateAuto, RadarMode: store.RadarModeDMDraft, ExecutorType: "echo"},
	}
	svc := NewMenuService(MenuServiceDeps{
		Cfg: &config.Config{
			Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
			Executor: config.ExecutorConfig{Type: "echo"},
		},
		Store: st,
	})

	warnCh := &countingHealthChannel{
		stubMenuHealthChannel: stubMenuHealthChannel{
			name:   "dingtalk",
			state:  sdk.HealthDanger,
			detail: "auth failed with token=sk-secret-abc123",
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.StartMenuHealthRefresher(ctx, []sdk.Channel{warnCh}, 20*time.Millisecond)
	}()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if warnCh.calls.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if warnCh.calls.Load() < 1 {
		t.Fatalf("expected RefreshMenuHealth to probe channel at least once, got %d", warnCh.calls.Load())
	}

	res, err := svc.HandleMenu(WithSourceChannel(context.Background(), warnCh), sdk.Event{
		ID:      "ev-health-menu",
		Channel: "dingtalk",
		ActorID: "u_owner",
	}, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionMenu}, time.Now())
	if err != nil {
		t.Fatalf("HandleMenu failed: %v", err)
	}
	if res.MenuCard == nil || !strings.HasPrefix(res.MenuCard.Markdown, "> ⚠️ **Channel Notice**: auth failed") {
		t.Fatalf("expected SWR health notice at top of Markdown, got:\n%v", res.MenuCard)
	}
	if strings.Contains(res.MenuCard.Markdown, "sk-secret-abc123") {
		t.Fatalf("expected secret redacted from MenuCard Markdown, got:\n%s", res.MenuCard.Markdown)
	}
}

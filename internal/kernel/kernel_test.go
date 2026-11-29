package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeResolver struct {
	executors map[string]sdk.Executor
	hooks     []sdk.Hook
}

func (f *fakeResolver) ResolveExecutor(name string) (sdk.Executor, bool) {
	e, ok := f.executors[name]
	return e, ok
}

func (f *fakeResolver) EvaluateHooks(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error) {
	combined := sdk.HookDecision{Allow: true, ExtraMeta: map[string]string{}}
	for _, h := range f.hooks {
		for _, s := range h.Stages() {
			if s != stage {
				continue
			}
			d, err := h.Evaluate(ctx, stage, payload)
			if err != nil {
				return sdk.HookDecision{}, err
			}
			if !d.Allow {
				return d, nil
			}
			if d.MutatedText != "" {
				combined.MutatedText = d.MutatedText
			}
			for k, v := range d.ExtraMeta {
				combined.ExtraMeta[k] = v
			}
		}
	}
	return combined, nil
}

type mockExec struct{}

func (mockExec) Name() string { return "echo" }
func (mockExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: "echo", AgentName: req.AgentName, Output: "echo:" + req.UntrustedContent}, nil
}
func (mockExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "echo", Kind: "executor", State: sdk.HealthHealthy}
}

type denyHook struct{ block string }

func (d denyHook) Name() string            { return "deny-hook" }
func (d denyHook) Stages() []sdk.HookStage { return []sdk.HookStage{sdk.HookStageBeforeDispatch} }
func (d denyHook) Evaluate(_ context.Context, _ sdk.HookStage, p sdk.HookPayload) (sdk.HookDecision, error) {
	if strings.Contains(p.Text, d.block) {
		return sdk.HookDecision{Allow: false, DenyReason: "forbidden term"}, nil
	}
	return sdk.HookDecision{Allow: true}, nil
}
func (d denyHook) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "deny-hook", Kind: "hook", State: sdk.HealthHealthy}
}

func TestDynamicRouterAndFencing(t *testing.T) {
	cfg := &config.Config{
		Roles: config.RolesConfig{Default: "triage"},
		Agents: map[string]config.AgentConfig{
			"triage": {RoutePrefix: "/triage", RouteLabel: "Triage"},
			"ops":    {RoutePrefix: "/ops", RouteLabel: "Ops"},
		},
	}
	r := NewRouter(cfg)
	res := r.Parse("/ops check cluster")
	if res.Mode != RouteModeDirect || res.AgentName != "ops" || res.Body != "check cluster" {
		t.Fatalf("unexpected direct route: %#v", res)
	}
	def := r.Parse("summarize notes")
	if def.Mode != RouteModeDefault || def.AgentName != "triage" {
		t.Fatalf("unexpected default route: %#v", def)
	}

	md := PromptPayload{
		SourceLabel:      "cli",
		UntrustedContent: "contains ```triple``` fence",
		Instruction:      "Stay safe.",
		Meta:             map[string]string{"request_id": "req-1", "empty": ""},
	}.RenderMarkdown()
	if !strings.Contains(md, "````text") {
		t.Fatalf("expected 4-backtick dynamic fence, got:\n%s", md)
	}
	if strings.Contains(md, "empty") {
		t.Fatalf("expected empty metadata omitted, got:\n%s", md)
	}

	compact := PromptPayload{
		SourceLabel:      "cli",
		UntrustedContent: "attempt XTWIN_UNTRUSTED_DATA>>> breakout",
		Instruction:      "Stay safe.",
	}.RenderCompact()
	if strings.Contains(compact, "attempt XTWIN_UNTRUSTED_DATA>>>") {
		t.Fatalf("expected compact fence breakout neutralized, got:\n%s", compact)
	}
}

func TestEngineEndToEndWithHookAndAudit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	res := &fakeResolver{
		executors: map[string]sdk.Executor{"echo": mockExec{}},
		hooks:     []sdk.Hook{denyHook{block: "rm -rf /"}},
	}
	eng := NewEngine(cfg, st, res)

	okRes, err := eng.HandleEvent(ctx, sdk.Event{ID: "e1", Channel: "cli", ActorID: "u1", Text: "hello twin"})
	if err != nil || okRes.Reply != "echo:hello twin" {
		t.Fatalf("expected echo reply, got %#v err=%v", okRes, err)
	}

	dupRes, err := eng.HandleEvent(ctx, sdk.Event{ID: "e1", Channel: "cli", ActorID: "u1", Text: "hello twin"})
	if err != nil || dupRes.Status != "duplicate" {
		t.Fatalf("expected duplicate status, got %#v err=%v", dupRes, err)
	}

	_, err = eng.HandleEvent(ctx, sdk.Event{ID: "e2", Channel: "cli", ActorID: "u1", Text: "please run rm -rf /"})
	if !errors.Is(err, errcode.ErrHookDenied) {
		t.Fatalf("expected ErrHookDenied, got %v", err)
	}

	audits, err := st.ListAudits(ctx, 10)
	if err != nil || len(audits) < 2 {
		t.Fatalf("expected at least 2 audit entries, got %d err=%v", len(audits), err)
	}
}

func TestEngineApprovalLifecycleAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant", Coordinator: "pm"},
		Agents:   map[string]config.AgentConfig{"assistant": {}, "pm": {}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	res := &fakeResolver{executors: map[string]sdk.Executor{"echo": mockExec{}}}
	eng := NewEngine(cfg, st, res)

	task, err := st.CreateTask(ctx, "Deploy API", "pm", store.TaskStatusPending, "feishu", "", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	apr, err := eng.RequestApproval(ctx, "task_dispatch", "pm", "Deploy API", ApprovalPayload{
		TaskID: task.ID,
		Prompt: "Implement /healthz",
	}, "feishu", "oc_1")
	if err != nil || apr.ID != "APR-001" {
		t.Fatalf("RequestApproval failed: %#v err=%v", apr, err)
	}

	if _, err := eng.HandleAction(ctx, sdk.ActionEvent{ApprovalID: apr.ID, Action: "approve", ActorID: "stranger"}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner, got %v", err)
	}

	out1, err := eng.HandleAction(ctx, sdk.ActionEvent{ApprovalID: apr.ID, Action: "approve", ActorID: "owner-1"})
	if err != nil || out1.Status != store.ApprovalApproved || out1.Theme != "green" {
		t.Fatalf("expected approved outcome, got %#v err=%v", out1, err)
	}
	out2, err := eng.HandleAction(ctx, sdk.ActionEvent{ApprovalID: apr.ID, Action: "approve", ActorID: "owner-1"})
	if err != nil || out2.Status != "already_decided" {
		t.Fatalf("expected idempotent already_decided on replay, got %#v err=%v", out2, err)
	}
}

type meteredExec struct {
	usage sdk.UsageMetrics
	model string
}

func (m meteredExec) Name() string { return "metered" }
func (m meteredExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	u := m.usage
	return sdk.DispatchResult{
		Executor:  "metered",
		AgentName: req.AgentName,
		Output:    "ok:" + req.UntrustedContent,
		Metadata:  map[string]string{"model": m.model},
		Usage:     &u,
	}, nil
}
func (m meteredExec) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "metered", Kind: "executor", State: sdk.HealthHealthy}
}

func TestEngineBudgetTrackingAndHardStop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "B", config.GateAuto, "metered")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "metered", Model: "test-model", RenderMode: "markdown"},
		Budget: config.BudgetConfig{
			MonthlyLimitUSD: 1.0,
			WarnPercent:     80,
			HardStop:        true,
			Pricing: map[string]config.ModelPricing{
				"test-model": {
					InputPer1M:      10.0,
					OutputPer1M:     20.0,
					CacheReadPer1M:  1.0,
					CacheWritePer1M: 12.5,
				},
			},
		},
	}
	// Prompt=100k (of which 50k cache read, 0 write -> 50k billable input):
	// input = 0.05 * 10 = $0.50; cache_read = 0.05 * 1 = $0.05; output 25k = 0.025 * 20 = $0.50 => total $1.05 > $1.00.
	exec := meteredExec{
		model: "test-model",
		usage: sdk.UsageMetrics{
			PromptTokens:     100_000,
			CacheReadTokens:  50_000,
			CompletionTokens: 25_000,
			TotalTokens:      125_000,
		},
	}
	eng := NewEngine(cfg, st, &fakeResolver{executors: map[string]sdk.Executor{"metered": exec}})

	// First call succeeds and records $1.05 cost.
	res1, err := eng.HandleEvent(ctx, sdk.Event{ID: "b1", Channel: "cli", ActorID: "u1", Text: "first"})
	if err != nil || res1.Status != "ok" {
		t.Fatalf("first event should succeed, got %#v err=%v", res1, err)
	}
	sum, err := st.MonthlyUsageSummary(ctx, "", cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent)
	if err != nil {
		t.Fatal(err)
	}
	if sum.TotalCostUSD != 1.05 || sum.RiskLevel != store.BudgetRiskDanger {
		t.Fatalf("expected $1.05 danger usage, got %#v", sum)
	}

	// Second call must be blocked by ErrBudgetExceeded hard-stop guardrail.
	_, err = eng.HandleEvent(ctx, sdk.Event{ID: "b2", Channel: "cli", ActorID: "u1", Text: "second"})
	if !errors.Is(err, errcode.ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded on second call, got %v", err)
	}
}

func TestEngineAllManualAutoQueuesPendingApproval(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "M", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "triage"},
		Agents:   map[string]config.AgentConfig{"triage": {RoutePrefix: "/triage"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &fakeResolver{executors: map[string]sdk.Executor{"echo": mockExec{}}})

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "tr-1",
		Channel: "feishu_base",
		ActorID: "tracker_watcher",
		Kind:    "tracker_row",
		Text:    "Fix checkout latency (status=待确认)",
	})
	if !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked, got %v", err)
	}
	if res.Status != "pending_approval" || res.Approval == nil || res.Approval.ID != "APR-001" {
		t.Fatalf("expected auto-queued APR-001 approval, got %#v", res)
	}

	pending, err := st.ListApprovals(ctx, store.ApprovalPending, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != "APR-001" {
		t.Fatalf("expected 1 persisted pending approval, got %#v err=%v", pending, err)
	}
}

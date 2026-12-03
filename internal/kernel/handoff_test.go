package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestTaskHandoffBuiltinToolAndDistinctReviewerGate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Preset: config.PresetTeam,
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			MaxHandoffHops: 3,
		},
		Roles: config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder":    {RoutePrefix: "/code"},
			"reviewer": {RoutePrefix: "/review"},
			"release":  {RoutePrefix: "/release"},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, host)
	tp := eng.BuiltinToolProvider()

	tools, err := tp.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range tools {
		if d.QualifiedName == ToolNameTaskHandoff {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s in BuiltinToolProvider, got %+v", ToolNameTaskHandoff, tools)
	}

	task, err := st.CreateTask(ctx, "Add circuit breaker to order-api", "coder", store.TaskStatusOpen, "cli", "", "req-ho-k1")
	if err != nil {
		t.Fatal(err)
	}

	// Unreviewed task fails VerifyTaskReviewGate.
	if err := VerifyTaskReviewGate(task, "sha-v1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected unreviewed task to fail VerifyTaskReviewGate with ErrGateBlocked, got %v", err)
	}

	// 1. Coder hands off implementation (hop 1).
	coderCtx := sdk.WithAgentName(ctx, "coder")
	res1, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"implemented breaker","commit_sha":"sha-v1","role":"implement"}`)
	if err != nil || res1.IsError {
		t.Fatalf("implement handoff failed: res=%+v err=%v", res1, err)
	}

	// 2. Coder attempts self-review (hop 2) -> reviewed_by MUST remain empty and VerifyTaskReviewGate MUST still fail!
	res2, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"self-lgtm","commit_sha":"sha-v1","role":"review"}`)
	if err != nil || !strings.Contains(res2.Content, `"review_recorded":false`) {
		t.Fatalf("expected self-review to set review_recorded=false, got res=%+v err=%v", res2, err)
	}
	afterSelf, _ := st.GetTask(ctx, task.ID)
	if err := VerifyTaskReviewGate(afterSelf, "sha-v1"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected self-reviewed task to fail VerifyTaskReviewGate, got %v", err)
	}

	// 3. Distinct reviewer approves sha-v1 (hop 3) -> VerifyTaskReviewGate passes for sha-v1 and fails for sha-v2!
	revCtx := sdk.WithAgentName(ctx, "reviewer")
	res3, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"release","summary":"verified tests","commit_sha":"sha-v1","role":"review"}`)
	if err != nil || !strings.Contains(res3.Content, `"review_recorded":true`) {
		t.Fatalf("expected distinct reviewer to record review, got res=%+v err=%v", res3, err)
	}
	afterRev, _ := st.GetTask(ctx, task.ID)
	if err := VerifyTaskReviewGate(afterRev, "sha-v1"); err != nil {
		t.Fatalf("expected VerifyTaskReviewGate to pass on sha-v1, got %v", err)
	}
	if err := VerifyTaskReviewGate(afterRev, "sha-v2"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected VerifyTaskReviewGate to reject mismatched HEAD sha-v2, got %v", err)
	}

	// 4. 4th hop exceeds max_handoff_hops=3 -> rejected with ErrGateBlocked!
	relCtx := sdk.WithAgentName(ctx, "release")
	_, hopErr := tp.CallTool(relCtx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"coder","summary":"ping-pong","commit_sha":"sha-v1","role":"implement"}`)
	if !errors.Is(hopErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on exceeding max_handoff_hops=3, got %v", hopErr)
	}

	// 5. Review without commit_sha must NOT record review_recorded=true!
	taskNoSHA, err := st.CreateTask(ctx, "Check empty review sha", "coder", store.TaskStatusOpen, "cli", "", "req-ho-k2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tp.CallTool(coderCtx, ToolNameTaskHandoff, `{"task_id":"`+taskNoSHA.ID+`","to_agent":"reviewer","summary":"impl","commit_sha":"sha-a","role":"implement"}`); err != nil {
		t.Fatal(err)
	}
	resEmptySHA, err := tp.CallTool(revCtx, ToolNameTaskHandoff, `{"task_id":"`+taskNoSHA.ID+`","to_agent":"release","summary":"forgot sha","role":"review"}`)
	if err != nil || !strings.Contains(resEmptySHA.Content, `"review_recorded":false`) {
		t.Fatalf("expected review without commit_sha to report review_recorded=false, got %+v err=%v", resEmptySHA, err)
	}

	// 6. Approved action execution (Engine.HandleAction) propagates sdk.AgentNameFromContext to custom executors!
	var capturedAgent string
	reg := sdk.NewRegistry()
	reg.RegisterExecutor(&agentCapturingExecutor{
		name: "cap-exec",
		onExec: func(execCtx context.Context) {
			capturedAgent = sdk.AgentNameFromContext(execCtx)
		},
	})
	cfg.Executor.Type = "cap-exec"
	if _, err := st.SetExecutorType(ctx, "cap-exec", "test"); err != nil {
		t.Fatal(err)
	}
	host2, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng2 := NewEngine(cfg, st, host2)
	apr, err := eng2.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "reviewer", "Run review dispatch", ApprovalPayload{Prompt: "inspect diff"}, "cli", "th-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.HandleAction(WithTrustedControlPlane(ctx), sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "cli-operator",
		Channel:    "cli",
		Metadata:   map[string]string{MetaTrustedControlPlane: "true"},
	}); err != nil {
		t.Fatalf("HandleAction failed: %v", err)
	}
	if capturedAgent != "reviewer" {
		t.Fatalf("expected executeApprovedAction to propagate sdk.AgentNameFromContext='reviewer', got %q", capturedAgent)
	}
}

type agentCapturingExecutor struct {
	name   string
	onExec func(context.Context)
}

func (e *agentCapturingExecutor) Name() string { return e.name }
func (e *agentCapturingExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: "executor", State: sdk.HealthHealthy}
}
func (e *agentCapturingExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if e.onExec != nil {
		e.onExec(ctx)
	}
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok"}, nil
}

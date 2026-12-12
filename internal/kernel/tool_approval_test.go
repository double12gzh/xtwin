package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type e2eToolProvider struct {
	mu           sync.Mutex
	defs         []sdk.ToolDefinition
	calls        []string
	onCall       func(qualifiedName, argsJSON string)
	returnOutput string
}

func (p *e2eToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return p.defs, nil
}

func (p *e2eToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p.onCall != nil {
		p.onCall(qualifiedName, argsJSON)
	}
	p.mu.Lock()
	p.calls = append(p.calls, qualifiedName+":"+argsJSON)
	p.mu.Unlock()
	out := p.returnOutput
	if out == "" {
		out = "tool_ok:" + qualifiedName
	}
	return sdk.ToolCallResult{Content: out}, nil
}

func (p *e2eToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (p *e2eToolProvider) Close() error                                { return nil }

func (p *e2eToolProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

type e2eInteractiveChannel struct {
	name  string
	mu    sync.Mutex
	cards []sdk.ApprovalCard
	msgs  []string
}

func (c *e2eInteractiveChannel) Name() string { return c.name }
func (c *e2eInteractiveChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, threadID+":"+text)
	c.mu.Unlock()
	return nil
}
func (c *e2eInteractiveChannel) SendApprovalCard(_ context.Context, _ string, card sdk.ApprovalCard) (string, error) {
	c.mu.Lock()
	c.cards = append(c.cards, card)
	c.mu.Unlock()
	return "card-ref-" + card.ApprovalID, nil
}
func (c *e2eInteractiveChannel) UpdateCallbackCard(_ context.Context, _ string, _ sdk.ActionOutcome, _ string) error {
	return nil
}
func (c *e2eInteractiveChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (c *e2eInteractiveChannel) capturedCards() []sdk.ApprovalCard {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]sdk.ApprovalCard, len(c.cards))
	copy(cp, c.cards)
	return cp
}

func setupToolApprovalTestEngine(
	t *testing.T,
	llmHandler http.HandlerFunc,
	tools *e2eToolProvider,
	patterns []string,
) (*Engine, *store.Store, *e2eInteractiveChannel) {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(llmHandler)
	t.Cleanup(srv.Close)

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	streamFalse := false
	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: t.TempDir(),
		Workspace: config.WorkspaceConfig{
			Name:         "tool-approval-e2e",
			TaskIDPrefix: "T",
			DataDir:      t.TempDir(),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}, OwnerDMThreadID: "dm:owner-1"},
		Roles:    config.RolesConfig{Default: "ops"},
		Agents: map[string]config.AgentConfig{
			"ops": {
				RoutePrefix:          "/ops",
				RequireApprovalTools: patterns,
			},
		},
		Executor: config.ExecutorConfig{
			Type:       "openai",
			Model:      "gpt-4o-mini",
			BaseURL:    srv.URL,
			Stream:     &streamFalse,
			Timeout:    "5s",
			RenderMode: "markdown",
		},
	}

	ch := &e2eInteractiveChannel{name: "feishu"}
	reg := sdk.NewRegistry()
	reg.RegisterChannel(ch)
	host, err := pluginhost.Load(cfg, reg, builtin.DefaultExecutorsWithSessions(cfg, tools, st)...)
	if err != nil {
		t.Fatal(err)
	}
	return NewEngine(cfg, st, host), st, ch
}

func TestKernelToolApprovalRejectBlocksExecution(t *testing.T) {
	ctx := context.Background()
	tools := &e2eToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "node", Name: "git_fetch", QualifiedName: "node__git_fetch"},
		},
	}
	eng, st, ch := setupToolApprovalTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-rej-1",
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{
							{
								"id":   "tc-node-1",
								"type": "function",
								"function": map[string]any{
									"name":      "node__git_fetch",
									"arguments": `{"node":"prod-1","repo":"api"}`,
								},
							},
						},
					},
				},
			},
			"usage": map[string]any{"prompt_tokens": 25, "completion_tokens": 10, "total_tokens": 35},
		})
	}, tools, []string{"node__*"})

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-rej-1",
		Channel:  "feishu",
		ThreadID: "th-ops-1",
		ActorID:  "owner-1",
		Text:     "/ops fetch api repo on prod-1",
	})
	if err != nil {
		t.Fatalf("HandleEvent returned unexpected error: %v", err)
	}
	if res.Status != metricStatusPendingApproval || res.Approval == nil || res.Approval.ID != "APR-001" {
		t.Fatalf("expected pending_approval APR-001, got %+v", res)
	}
	if res.Approval.Kind != store.ApprovalKindToolApproval || res.Approval.TargetFingerprint == "" {
		t.Fatalf("expected tool_approval with non-empty fingerprint, got %+v", res.Approval)
	}
	if res.Attention == nil || res.Attention.Kind != sdk.AttentionKindApproval {
		t.Fatalf("expected structured Attention on HandleResult, got %+v", res.Attention)
	}
	if tools.callCount() != 0 {
		t.Fatalf("expected 0 tool executions before approval, got %d", tools.callCount())
	}
	cards := ch.capturedCards()
	if len(cards) != 1 || cards[0].Kind != store.ApprovalKindToolApproval || cards[0].Attention == nil {
		t.Fatalf("expected 1 delivered approval card with Attention, got %+v", cards)
	}

	outcome, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: res.Approval.ID,
		Action:     "reject",
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if actErr != nil {
		t.Fatalf("HandleAction(reject) failed: %v", actErr)
	}
	if outcome.Status != store.ApprovalRejected {
		t.Fatalf("expected rejected outcome, got %+v", outcome)
	}
	if tools.callCount() != 0 {
		t.Fatalf("expected rejected tool call never to execute, got %d", tools.callCount())
	}
	persisted, getErr := st.GetApproval(ctx, res.Approval.ID)
	if getErr != nil || persisted.Status != store.ApprovalRejected {
		t.Fatalf("expected persisted rejected approval, got %+v err=%v", persisted, getErr)
	}
}

func TestKernelToolApprovalApproveOnceViaEffectRunnerAndNonBlockingSQLite(t *testing.T) {
	ctx := context.Background()
	inTool := make(chan struct{})
	releaseTool := make(chan struct{})
	var execCounter atomic.Int32

	tools := &e2eToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "mcp", Name: "write_file", QualifiedName: "mcp__write_file"},
		},
		returnOutput: `{"written":true,"path":"prod.env"}`,
		onCall: func(qualifiedName, argsJSON string) {
			if execCounter.Add(1) == 1 {
				close(inTool)
				<-releaseTool
			}
		},
	}

	var llmCalls atomic.Int32
	eng, st, ch := setupToolApprovalTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		round := llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-e2e-1",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "tc-write-1",
									"type": "function",
									"function": map[string]any{
										"name":      "mcp__write_file",
										"arguments": `{"path":"prod.env","content":"MODE=safe"}`,
									},
								},
							},
						},
					},
				},
				"usage": map[string]any{"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42},
			})
			return
		}
		if round == 2 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-e2e-2",
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "Updated prod.env safely."}},
				},
				"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10, "total_tokens": 60},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-e2e-3",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Follow-up confirmed: prod.env is updated."}},
			},
			"usage": map[string]any{"prompt_tokens": 55, "completion_tokens": 11, "total_tokens": 66},
		})
	}, tools, []string{"mcp__write*"})

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-apr-1",
		Channel:  "feishu",
		ThreadID: "th-ops-2",
		ActorID:  "owner-1",
		Text:     "/ops write prod.env",
	})
	if err != nil {
		t.Fatalf("HandleEvent failed: %v", err)
	}
	if res.Status != metricStatusPendingApproval || res.Approval == nil {
		t.Fatalf("expected pending_approval result, got %+v", res)
	}
	apr := res.Approval
	if cards := ch.capturedCards(); len(cards) != 1 || cards[0].ApprovalID != apr.ID {
		t.Fatalf("expected delivered approval card for %s, got %+v", apr.ID, cards)
	}

	// Verify fingerprint mismatch blocks execution before transitioning approval.
	if _, fpErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "owner-1",
		Channel:    "feishu",
		Metadata:   map[string]string{"expected_fingerprint": "deadbeefdeadbeefdeadbeefdeadbeef"},
	}); !errors.Is(fpErr, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch on bad expected_fingerprint, got %v", fpErr)
	}
	if tools.callCount() != 0 {
		t.Fatalf("expected 0 executions after fingerprint mismatch, got %d", tools.callCount())
	}

	// Run approve in a goroutine so we can verify SQLite reads/writes are NOT blocked while tool I/O executes.
	type actionRes struct {
		outcome sdk.ActionOutcome
		err     error
	}
	approveCh := make(chan actionRes, 1)
	go func() {
		out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: apr.ID,
			Action:     "approve",
			ActorID:    "owner-1",
			Channel:    "feishu",
			Metadata:   map[string]string{"expected_fingerprint": apr.TargetFingerprint},
		})
		approveCh <- actionRes{outcome: out, err: actErr}
	}()

	select {
	case <-inTool:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approved tool execution to start")
	}

	// Concurrent SQLite read & write must complete immediately without SQLITE_BUSY while tool is running.
	dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, gsErr := st.GetGateState(dbCtx); gsErr != nil {
		t.Fatalf("SQLite read blocked during approved tool execution: %v", gsErr)
	}
	if _, taskErr := st.CreateTask(dbCtx, "concurrent-task", "ops", store.TaskStatusOpen, "feishu", "th-other", "req-conc"); taskErr != nil {
		t.Fatalf("SQLite write blocked during approved tool execution: %v", taskErr)
	}

	close(releaseTool)
	gotApprove := <-approveCh
	if gotApprove.err != nil {
		t.Fatalf("HandleAction(approve) failed: %v", gotApprove.err)
	}
	if gotApprove.outcome.Status != store.ApprovalApproved || !strings.Contains(gotApprove.outcome.Body, "Updated prod.env safely.") {
		t.Fatalf("unexpected approve outcome: %+v", gotApprove.outcome)
	}
	if tools.callCount() != 1 || execCounter.Load() != 1 {
		t.Fatalf("expected tool executed exactly once, got callCount=%d counter=%d", tools.callCount(), execCounter.Load())
	}

	// Verify Outbox Effect exists with exact idempotency key and succeeded status.
	idemKey := "approval:" + apr.ID + ":" + apr.TargetFingerprint
	effs, effErr := st.ListEffects(ctx, store.EffectStatusSucceeded, 20)
	if effErr != nil {
		t.Fatalf("ListEffects failed: %v", effErr)
	}
	foundEff := false
	for _, eff := range effs {
		if eff.IdempotencyKey == idemKey && eff.EffectKind == "approval.tool_approval" {
			foundEff = true
			break
		}
	}
	if !foundEff {
		t.Fatalf("expected succeeded outbox effect for %q, got %+v", idemKey, effs)
	}

	// Duplicate approval click is idempotent and never re-executes the guarded tool.
	dupOutcome, dupErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if dupErr != nil || dupOutcome.Status != "already_decided" {
		t.Fatalf("expected already_decided on duplicate click, got out=%+v err=%v", dupOutcome, dupErr)
	}
	if tools.callCount() != 1 {
		t.Fatalf("expected tool callCount to remain 1 after duplicate click, got %d", tools.callCount())
	}

	// Subsequent user turn in same thread sees resumed assistant output in OpenAI session memory.
	followRes, followErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-apr-2",
		Channel:  "feishu",
		ThreadID: "th-ops-2",
		ActorID:  "owner-1",
		Text:     "/ops confirm status",
	})
	if followErr != nil || followRes.Reply != "Follow-up confirmed: prod.env is updated." {
		t.Fatalf("expected resumed session continuity on follow-up turn, got res=%+v err=%v", followRes, followErr)
	}
}

func TestKernelToolApprovalConcurrentApproveRace(t *testing.T) {
	ctx := context.Background()
	var execCounter atomic.Int32
	tools := &e2eToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "node", Name: "switch_or_worktree", QualifiedName: "node__switch_or_worktree"},
		},
		onCall: func(_, _ string) {
			execCounter.Add(1)
		},
	}
	var llmCalls atomic.Int32
	eng, _, _ := setupToolApprovalTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		round := llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-race-1",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "tc-race-1",
									"type": "function",
									"function": map[string]any{
										"name":      "node__switch_or_worktree",
										"arguments": `{"repo":"app","branch":"hotfix"}`,
									},
								},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "cmpl-race-2",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "Switched branch."}}},
		})
	}, tools, []string{"node__*"})

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-race-1",
		Channel:  "feishu",
		ThreadID: "th-race-1",
		ActorID:  "owner-1",
		Text:     "/ops switch hotfix",
	})
	if err != nil || res.Approval == nil {
		t.Fatalf("HandleEvent failed: res=%+v err=%v", res, err)
	}

	const racers = 4
	startGate := make(chan struct{})
	outcomes := make(chan sdk.ActionOutcome, racers)
	errs := make(chan error, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
				ApprovalID: res.Approval.ID,
				Action:     "approve",
				ActorID:    "owner-1",
				Channel:    "feishu",
			})
			if actErr != nil {
				errs <- actErr
				return
			}
			outcomes <- out
		}()
	}
	close(startGate)
	wg.Wait()
	close(outcomes)
	close(errs)

	for actErr := range errs {
		t.Fatalf("unexpected concurrent HandleAction error: %v", actErr)
	}
	approvedCount := 0
	alreadyCount := 0
	for out := range outcomes {
		switch out.Status {
		case store.ApprovalApproved:
			approvedCount++
		case "already_decided":
			alreadyCount++
		default:
			t.Fatalf("unexpected outcome status: %+v", out)
		}
	}
	if approvedCount != 1 || alreadyCount != racers-1 {
		t.Fatalf("expected 1 approved and %d already_decided, got approved=%d already=%d", racers-1, approvedCount, alreadyCount)
	}
	if execCounter.Load() != 1 || tools.callCount() != 1 {
		t.Fatalf("expected guarded tool to execute exactly once under race, got counter=%d callCount=%d", execCounter.Load(), tools.callCount())
	}
}

type stubNonResumingExecutor struct {
	name string
}

func (e *stubNonResumingExecutor) Name() string { return e.name }
func (e *stubNonResumingExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok"}, nil
}
func (e *stubNonResumingExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type stubCustomResumerExecutor struct {
	name    string
	resumed atomic.Int32
}

func (e *stubCustomResumerExecutor) Name() string { return e.name }
func (e *stubCustomResumerExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok"}, nil
}
func (e *stubCustomResumerExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (e *stubCustomResumerExecutor) ResumeApprovedTool(_ context.Context, req guard.ToolApprovalResumeRequest) (guard.ToolApprovalResumeResult, error) {
	e.resumed.Add(1)
	return guard.ToolApprovalResumeResult{
		ToolName:   req.ToolName,
		ToolOutput: "custom_resumed:" + req.ToolName,
		Resumed:    true,
		Dispatch:   sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "custom_resumed:" + req.ToolName},
	}, nil
}

func TestResolveToolApprovalResumerViaExecutorProviderWithoutOpenAI(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "plain-exec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: t.TempDir(),
		Workspace:     config.WorkspaceConfig{Name: "custom-resumer-test", TaskIDPrefix: "T", DataDir: t.TempDir()},
		Gate:          config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:         config.RolesConfig{Default: "ops"},
		Agents:        map[string]config.AgentConfig{"ops": {RoutePrefix: "/ops"}},
		Executor:      config.ExecutorConfig{Type: "plain-exec"},
	}

	plainExec := &stubNonResumingExecutor{name: "plain-exec"}
	customResumer := &stubCustomResumerExecutor{name: "custom-resumer"}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), plainExec, customResumer)
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}
	if _, hasOpenAI := host.ResolveExecutor("openai"); hasOpenAI {
		t.Fatal("test setup must not register an openai executor")
	}

	eng := NewEngine(cfg, st, host)
	apr, err := eng.RequestApproval(ctx, store.ApprovalKindToolApproval, "ops", "run guarded tool", ApprovalPayload{
		OriginalText: "/ops run",
		Metadata: map[string]string{
			store.ApprovalMetaToolName:     "mcp__write_file",
			store.ApprovalMetaToolArgsJSON: `{"path":"a.txt"}`,
			store.ApprovalMetaToolExecutor: "plain-exec",
		},
	}, "feishu", "th-custom-1")
	if err != nil {
		t.Fatalf("RequestApproval failed: %v", err)
	}

	resumer, resErr := eng.resolveToolApprovalResumer(ctx, apr, ApprovalPayload{
		Metadata: map[string]string{store.ApprovalMetaToolExecutor: "plain-exec"},
	})
	if resErr != nil {
		t.Fatalf("expected custom resumer resolved via ExecutorProvider, got err: %v", resErr)
	}
	if resumer != customResumer {
		t.Fatalf("expected customResumer, got %T", resumer)
	}

	outcome, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     "approve",
		ActorID:    "owner-1",
		Channel:    "feishu",
	})
	if actErr != nil {
		t.Fatalf("HandleAction(approve) failed: %v", actErr)
	}
	if outcome.Status != store.ApprovalApproved || !strings.Contains(outcome.Body, "custom_resumed:mcp__write_file") {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if customResumer.resumed.Load() != 1 {
		t.Fatalf("expected custom resumer invoked once, got %d", customResumer.resumed.Load())
	}
}

func TestResolveToolApprovalResumerReturnsErrorWhenNoneCapable(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "plain-exec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: t.TempDir(),
		Workspace:     config.WorkspaceConfig{Name: "no-resumer-test", TaskIDPrefix: "T", DataDir: t.TempDir()},
		Roles:         config.RolesConfig{Default: "ops"},
		Agents:        map[string]config.AgentConfig{"ops": {}},
		Executor:      config.ExecutorConfig{Type: "plain-exec"},
	}

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), &stubNonResumingExecutor{name: "plain-exec"})
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}
	eng := NewEngine(cfg, st, host)
	_, resErr := eng.resolveToolApprovalResumer(ctx, store.Approval{ID: "APR-1", TargetAgent: "ops"}, ApprovalPayload{
		Metadata: map[string]string{store.ApprovalMetaToolExecutor: "plain-exec"},
	})
	if !errors.Is(resErr, errcode.ErrExecutorFailed) {
		t.Fatalf("expected ErrExecutorFailed when no resumer is mounted, got %v", resErr)
	}
}

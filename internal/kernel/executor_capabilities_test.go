package kernel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type capabilityCaptureExecutor struct {
	name string
	caps sdk.ExecutorCapabilities
	reqs []sdk.DispatchRequest
}

func (c *capabilityCaptureExecutor) Name() string { return c.name }
func (c *capabilityCaptureExecutor) Capabilities() sdk.ExecutorCapabilities {
	return c.caps
}
func (c *capabilityCaptureExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (c *capabilityCaptureExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	c.reqs = append(c.reqs, req)
	return sdk.DispatchResult{Executor: c.name, AgentName: req.AgentName, Output: "ok"}, nil
}

func TestEngineDispatchHonorsExecutorCapabilities(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	soulPath := filepath.Join(ws, "agents", "coder", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soulPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(soulPath, []byte("TRUSTED_SOUL_CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(ws, "repo")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatal(err)
	}

	fullCap := &capabilityCaptureExecutor{
		name: "full-cap",
		caps: sdk.ExecutorCapabilities{
			SupportsSessions:       true,
			SupportsStreaming:      true,
			SupportsToolsAllowlist: true,
			SupportsCWD:            true,
			SupportsSystemPrompt:   true,
			SupportsUsageMetrics:   true,
			RequiresSubprocess:     true,
		},
	}
	minimalCap := &capabilityCaptureExecutor{
		name: "minimal-cap",
		caps: sdk.ExecutorCapabilities{},
	}
	legacyNoCap := &captureDispatchExec{name: "legacy-nocap"}

	cfg := &config.Config{
		WorkspaceRoot: ws,
		Workspace:     config.WorkspaceConfig{Name: "cap-ws", TaskIDPrefix: "C", DataDir: filepath.Join(ws, "data")},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:         config.RolesConfig{Default: "minimal"},
		CommandGuards: []config.CommandGuardConfig{{Binary: "dws", BlockedTokens: []string{"send"}}},
		Agents: map[string]config.AgentConfig{
			"full": {
				RoutePrefix: "/full",
				Executor:    "full-cap",
				SoulFile:    soulPath,
				CWD:         workDir,
				Tools:       []string{"read", "bash"},
			},
			"minimal": {
				RoutePrefix: "/min",
				Executor:    "minimal-cap",
				SoulFile:    soulPath,
				CWD:         workDir,
				Tools:       []string{"read", "bash"},
			},
			"legacy": {
				RoutePrefix: "/legacy",
				Executor:    "legacy-nocap",
				SoulFile:    soulPath,
				CWD:         workDir,
				Tools:       []string{"read"},
			},
		},
		Executor: config.ExecutorConfig{Type: "minimal-cap", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, "C", config.GateAuto, "minimal-cap")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host := &multiExecHost{
		execs: map[string]sdk.Executor{
			"full-cap":     fullCap,
			"minimal-cap":  minimalCap,
			"legacy-nocap": legacyNoCap,
			"echo":         builtin.NewEchoExecutor(cfg),
		},
	}
	eng := NewEngine(cfg, st, host)

	// 1. Minimal capability executor: omits SystemPrompt, ToolsAllowlist, CWD, command-guard shims, and task binding.
	if _, err := eng.HandleEvent(ctx, sdk.Event{ID: "cap-min-1", Channel: "cli", ActorID: "u1", Text: "/min hello"}); err != nil {
		t.Fatalf("HandleEvent minimal failed: %v", err)
	}
	if len(minimalCap.reqs) != 1 {
		t.Fatalf("expected 1 minimalCap dispatch, got %d", len(minimalCap.reqs))
	}
	minReq := minimalCap.reqs[0]
	if minReq.SystemPrompt != "" {
		t.Fatalf("expected SystemPrompt omitted when SupportsSystemPrompt=false, got %q", minReq.SystemPrompt)
	}
	if minReq.CWD != "" {
		t.Fatalf("expected CWD omitted when SupportsCWD=false, got %q", minReq.CWD)
	}
	if minReq.ToolsAllowlist != nil {
		t.Fatalf("expected ToolsAllowlist omitted when SupportsToolsAllowlist=false, got %#v", minReq.ToolsAllowlist)
	}
	if _, hasWorkerBin := minReq.Metadata[config.MetaKeyWorkerBinDir]; hasWorkerBin {
		t.Fatalf("expected command guard worker_bin_dir skipped when RequiresSubprocess=false, got %#v", minReq.Metadata)
	}
	tasksAfterMin, err := st.ListTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasksAfterMin) != 0 {
		t.Fatalf("expected 0 bound tasks for zero-capability executor, got %d", len(tasksAfterMin))
	}

	// 2. Full capability executor: injects SystemPrompt, ToolsAllowlist, CWD, command-guard shims, and binds task.
	if _, err := eng.HandleEvent(ctx, sdk.Event{ID: "cap-full-1", Channel: "cli", ActorID: "u1", Text: "/full hello"}); err != nil {
		t.Fatalf("HandleEvent full failed: %v", err)
	}
	if len(fullCap.reqs) != 1 {
		t.Fatalf("expected 1 fullCap dispatch, got %d", len(fullCap.reqs))
	}
	fullReq := fullCap.reqs[0]
	if !strings.Contains(fullReq.SystemPrompt, "TRUSTED_SOUL_CONTENT") {
		t.Fatalf("expected SystemPrompt injected when SupportsSystemPrompt=true, got %q", fullReq.SystemPrompt)
	}
	if fullReq.CWD != workDir {
		t.Fatalf("expected CWD=%q when SupportsCWD=true, got %q", workDir, fullReq.CWD)
	}
	if len(fullReq.ToolsAllowlist) != 2 {
		t.Fatalf("expected ToolsAllowlist preserved when SupportsToolsAllowlist=true, got %#v", fullReq.ToolsAllowlist)
	}
	if strings.TrimSpace(fullReq.Metadata[config.MetaKeyWorkerBinDir]) == "" {
		t.Fatalf("expected command guard worker_bin_dir wired when RequiresSubprocess=true")
	}
	tasksAfterFull, err := st.ListTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasksAfterFull) != 1 {
		t.Fatalf("expected 1 bound task for full-capability executor, got %d", len(tasksAfterFull))
	}

	// 3. Legacy executor without CapabilityExecutor preserves backward-compatible pass-through.
	if _, err := eng.HandleEvent(ctx, sdk.Event{ID: "cap-leg-1", Channel: "cli", ActorID: "u1", Text: "/legacy hello"}); err != nil {
		t.Fatalf("HandleEvent legacy failed: %v", err)
	}
	if len(legacyNoCap.reqs) != 1 {
		t.Fatalf("expected 1 legacyNoCap dispatch, got %d", len(legacyNoCap.reqs))
	}
	legReq := legacyNoCap.reqs[0]
	if !strings.Contains(legReq.SystemPrompt, "TRUSTED_SOUL_CONTENT") || legReq.CWD != workDir || len(legReq.ToolsAllowlist) != 1 {
		t.Fatalf("expected legacy executor pass-through preserved, got %#v", legReq)
	}

	// 4. Help/status reply surfaces active executor capabilities when declared.
	if _, err := st.SetExecutorType(ctx, "full-cap", "owner-1"); err != nil {
		t.Fatal(err)
	}
	gate, err := st.GetGateState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reply := eng.buildHelpOrStatusReply(ctx, sdk.Event{Channel: "feishu", ThreadID: "oc_1"}, intake.RouteResult{AgentName: "full"}, gate)
	if !strings.Contains(reply, "executor=full-cap capabilities=[sessions,streaming,tools_allowlist,cwd,system_prompt,usage_metrics,subprocess]") {
		t.Fatalf("expected capabilities surfaced in status reply, got:\n%s", reply)
	}
}

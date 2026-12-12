package cli

import (
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestResolveACPMountConfigAndDefaultIsolation(t *testing.T) {
	// Default solo config does not mount ACP.
	soloCfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Executor:      config.ExecutorConfig{Type: "echo"},
		Agents:        map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
	}
	if _, ok := resolveACPMountConfig(soloCfg); ok {
		t.Fatal("expected solo echo config not to mount ACP")
	}

	host, err := pluginhost.Load(soloCfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load soloCfg: %v", err)
	}
	mountConfiguredAdapters(soloCfg, nil, host)
	if _, ok := host.ResolveExecutor("acp"); ok {
		t.Fatal("expected ACP not mounted for default solo config")
	}

	// Explicit executors.acp.enabled=true mounts ACP.
	enabledCfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Executor:      config.ExecutorConfig{Type: "echo"},
		Executors: config.ExecutorsConfig{
			ACP: &config.ACPExecutorConfig{Enabled: true, CLIBin: "claude-acp"},
		},
		Agents: map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
	}
	if got, ok := resolveACPMountConfig(enabledCfg); !ok || got.CLIBin != "claude-acp" {
		t.Fatalf("expected resolveACPMountConfig true with CLIBin=claude-acp, got ok=%v cfg=%+v", ok, got)
	}
	host2, err := pluginhost.Load(enabledCfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load enabledCfg: %v", err)
	}
	mountConfiguredAdapters(enabledCfg, nil, host2)
	ex, ok := host2.ResolveExecutor("acp")
	if !ok || ex == nil {
		t.Fatal("expected ACP executor mounted when executors.acp.enabled=true")
	}
	if caps := sdk.ResolveExecutorCapabilities(ex); !caps.SupportsSessions || !caps.SupportsSystemPrompt {
		t.Fatalf("unexpected mounted ACP capabilities: %+v", caps)
	}

	// Agent targeting executor=acp mounts ACP even without executors.acp section.
	agentCfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Executor:      config.ExecutorConfig{Type: "echo"},
		Agents: map[string]config.AgentConfig{
			"coder": {RoutePrefix: "/code", Executor: "acp"},
		},
	}
	if got, ok := resolveACPMountConfig(agentCfg); !ok || !got.Enabled {
		t.Fatalf("expected agent.executor=acp to enable ACP mount, got ok=%v cfg=%+v", ok, got)
	}
}

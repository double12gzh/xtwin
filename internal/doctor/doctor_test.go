package doctor

import (
	"context"
	"testing"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestDoctorHealthyWorkspace(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:     config.PresetSolo,
		ConfigPath: ws + "/config.yaml",
		Workspace: config.WorkspaceConfig{
			Name:         "test-twin",
			TaskIDPrefix: "T",
			DataDir:      ws + "/data",
			PluginsDir:   ws + "/plugins",
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Description: "demo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)
	if !sum.OK || sum.OverallState != sdk.HealthHealthy {
		t.Fatalf("expected healthy doctor summary, got %#v", sum)
	}
}

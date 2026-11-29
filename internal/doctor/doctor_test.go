package doctor

import (
	"context"
	"strings"
	"testing"
	"time"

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

func TestEvaluateCursorFreshnessSkipsOneShotTrackerRows(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-5 * time.Minute).Format(time.RFC3339)
	stale := now.Add(-3 * time.Hour).Format(time.RFC3339)

	// Stale one-shot tracker_row:* dedup markers must not trigger sync_freshness warning
	// while periodic job:* cursors remain fresh.
	rep := evaluateCursorFreshness([]store.SyncCursor{
		{Key: "job:tracker_watcher", UpdatedAt: fresh},
		{Key: "job:oauth_check", UpdatedAt: fresh},
		{Key: "tracker_row:feishu_base:rec1", UpdatedAt: stale},
		{Key: "tracker_row:feishu_base:rec2", UpdatedAt: stale},
	}, now)
	if rep.State != sdk.HealthHealthy || !strings.Contains(rep.Detail, "2 sync cursor(s) fresh") {
		t.Fatalf("expected healthy sync_freshness skipping tracker_row cursors, got %#v", rep)
	}

	// Only one-shot tracker_row:* markers recorded -> still healthy.
	repOnlyRows := evaluateCursorFreshness([]store.SyncCursor{
		{Key: "tracker_row:feishu_base:rec1", UpdatedAt: stale},
	}, now)
	if repOnlyRows.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy when only tracker_row cursors exist, got %#v", repOnlyRows)
	}

	// Stale periodic job:* cursor must still warn.
	repStaleJob := evaluateCursorFreshness([]store.SyncCursor{
		{Key: "job:tracker_watcher", UpdatedAt: stale},
		{Key: "job:oauth_check", UpdatedAt: fresh},
	}, now)
	if repStaleJob.State != sdk.HealthWarning || !strings.Contains(repStaleJob.Detail, "1/2") {
		t.Fatalf("expected warning for stale job cursor, got %#v", repStaleJob)
	}
}

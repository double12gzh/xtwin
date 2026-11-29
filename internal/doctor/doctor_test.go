package doctor

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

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

func findDoctorCheck(t *testing.T, sum Summary, name string) sdk.HealthReport {
	t.Helper()
	for _, c := range sum.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("missing doctor check %q in %#v", name, sum.Checks)
	return sdk.HealthReport{}
}

func backdateDoctorSQL(t *testing.T, dbPath, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("backdateDoctorSQL(%q) failed: %v", query, err)
	}
}

func TestDoctorOutboxUncertainAndDeferredQueue(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:     config.PresetSolo,
		ConfigPath: ws + "/config.yaml",
		Workspace: config.WorkspaceConfig{
			Name:         "test-outbox-doc",
			TaskIDPrefix: "T",
			DataDir:      ws + "/data",
			PluginsDir:   ws + "/plugins",
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Description: "demo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
		Outbox:   config.OutboxConfig{DeferredMaxItems: 2},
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

	// 1. Fresh workspace -> both checks healthy.
	sumEmpty := Run(ctx, cfg, st, host)
	if chk := findDoctorCheck(t, sumEmpty, "outbox_uncertain"); chk.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy outbox_uncertain on empty store, got %#v", chk)
	}
	if chk := findDoctorCheck(t, sumEmpty, "deferred_queue"); chk.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy deferred_queue on empty store, got %#v", chk)
	}

	// 2. Recent uncertain effect (<=5m) -> still healthy with hint.
	eff, _, err := st.ReserveEffect(ctx, "reply", "k-doc-1", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, "{}"); err != nil {
		t.Fatal(err)
	}
	sumRecent := Run(ctx, cfg, st, host)
	if chk := findDoctorCheck(t, sumRecent, "outbox_uncertain"); chk.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy outbox_uncertain when <=5m old, got %#v", chk)
	}

	// 3. Stalled uncertain effect (>5m) + full deferred queue (2/2) -> both warn, overall OK stays true!
	staleTS := time.Now().UTC().Add(-15 * time.Minute).Format(time.RFC3339)
	backdateDoctorSQL(t, st.DBPath(), `UPDATE effects SET updated_at = ? WHERE id = ?`, staleTS, eff.ID)

	d1, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ev-1", `{"text":"one"}`, "timeout", time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ev-2", `{"text":"two"}`, "timeout", time.Hour, 2); err != nil {
		t.Fatal(err)
	}
	backdateDoctorSQL(t, st.DBPath(), `UPDATE deferred_events SET created_at = ? WHERE id = ?`, staleTS, d1.ID)

	sumWarn := Run(ctx, cfg, st, host)
	if !sumWarn.OK || sumWarn.OverallState != sdk.HealthWarning {
		t.Fatalf("expected warning summary with OK=true (never danger), got %#v", sumWarn)
	}
	outboxChk := findDoctorCheck(t, sumWarn, "outbox_uncertain")
	if outboxChk.State != sdk.HealthWarning || !strings.Contains(outboxChk.ActionHint, "xtwin effect reconcile") {
		t.Fatalf("unexpected outbox_uncertain check: %#v", outboxChk)
	}
	defChk := findDoctorCheck(t, sumWarn, "deferred_queue")
	if defChk.State != sdk.HealthWarning || !strings.Contains(defChk.Detail, "2") || !strings.Contains(defChk.Detail, "capacity=2") {
		t.Fatalf("unexpected deferred_queue check: %#v", defChk)
	}
}

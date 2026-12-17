package doctor

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/knowledge"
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

	// 4. Mark d2 replayed and exhaust d1 to dead_letter -> pending=0, dead_letter=1 STILL warns in doctor!
	pendingAll, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range pendingAll {
		if item.ID == d1.ID {
			for i := 0; i < 12; i++ {
				if incErr := st.IncrementDeferredAttempt(ctx, d1.ID, "poison"); incErr != nil {
					t.Fatal(incErr)
				}
			}
		} else {
			if mErr := st.MarkDeferredReplayed(ctx, item.ID); mErr != nil {
				t.Fatal(mErr)
			}
		}
	}
	sumDL := Run(ctx, cfg, st, host)
	dlChk := findDoctorCheck(t, sumDL, "deferred_queue")
	if dlChk.State != sdk.HealthWarning || !strings.Contains(dlChk.Detail, "dead-letter") {
		t.Fatalf("expected HealthWarning for dead-letter deferred event when pending=0, got %#v", dlChk)
	}
}

func TestDoctorDisabledKnowledgeOmitsKBCards(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:     config.PresetSolo,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-solo-no-kb",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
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
		t.Fatalf("expected healthy solo summary, got %#v", sum)
	}
	for _, c := range sum.Checks {
		if c.Name == doctorCheckKBIndexFreshness || c.Name == doctorCheckKBHealth {
			t.Fatalf("expected KB doctor card %q to be omitted when knowledge.enabled=false, got %#v", c.Name, c)
		}
	}
}

func TestDoctorKnowledgeIndexFreshnessAndHealth(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(vaultDir, "01-Notes", "guide.md")
	cleanNote := "---\ntitle: Guide\nstatus: published\ncuration_tier: published\n---\n\nHealthy note.\n"
	if err := os.WriteFile(notePath, []byte(cleanNote), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:     config.PresetTeam,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-kb-doc",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Description: "demo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults: []config.VaultConfig{
				{
					ID:       "default",
					Mode:     config.VaultModeLocal,
					RootPath: vaultDir,
				},
			},
		},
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

	// 1. Un-synced vault warns on kb_index_freshness while kb_health is healthy and OK=true.
	sumUnsynced := Run(ctx, cfg, st, host)
	if !sumUnsynced.OK || sumUnsynced.OverallState != sdk.HealthWarning {
		t.Fatalf("expected warning with OK=true before sync, got %#v", sumUnsynced)
	}
	freshUnsynced := findDoctorCheck(t, sumUnsynced, doctorCheckKBIndexFreshness)
	if freshUnsynced.State != sdk.HealthWarning || !strings.Contains(freshUnsynced.Detail, "pending_changes=1") || !strings.Contains(freshUnsynced.ActionHint, "xtwin kb sync") {
		t.Fatalf("unexpected kb_index_freshness before sync: %#v", freshUnsynced)
	}
	healthClean := findDoctorCheck(t, sumUnsynced, doctorCheckKBHealth)
	if healthClean.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy kb_health for clean note, got %#v", healthClean)
	}

	// 2. After SyncVault, both checks become healthy.
	vaults, _, err := knowledge.BuildVaults(cfg.Knowledge, knowledge.WithGitStore(st), knowledge.WithGitDataDir(cfg.Workspace.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	syncer := knowledge.NewConfiguredSyncer(st, cfg.Knowledge)
	if _, syncErr := syncer.SyncVault(ctx, vaults[0], false); syncErr != nil {
		t.Fatal(syncErr)
	}

	sumSynced := Run(ctx, cfg, st, host)
	if !sumSynced.OK || sumSynced.OverallState != sdk.HealthHealthy {
		t.Fatalf("expected healthy summary after sync, got %#v", sumSynced)
	}
	if chk := findDoctorCheck(t, sumSynced, doctorCheckKBIndexFreshness); chk.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy kb_index_freshness after sync, got %#v", chk)
	}
	if chk := findDoctorCheck(t, sumSynced, doctorCheckKBHealth); chk.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy kb_health after sync, got %#v", chk)
	}

	// 3. Embedding enabled without cached vectors triggers warning (fail-open, never danger).
	cfg.Knowledge.Embedding.Enabled = true
	sumNoEmb := Run(ctx, cfg, st, host)
	if !sumNoEmb.OK || sumNoEmb.OverallState != sdk.HealthWarning {
		t.Fatalf("expected warning with OK=true when embeddings missing, got %#v", sumNoEmb)
	}
	if chk := findDoctorCheck(t, sumNoEmb, doctorCheckKBIndexFreshness); chk.State != sdk.HealthWarning || !strings.Contains(chk.Detail, "missing_embeddings=1") {
		t.Fatalf("expected missing_embeddings=1 warning, got %#v", chk)
	}
	cfg.Knowledge.Embedding.Enabled = false

	// 4. Scheduler enabled with stale job:kb_vault_sync cursor warns (never danger).
	cfg.Scheduler.Enabled = true
	staleTS := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	if _, err := st.AdvanceCursor(ctx, kbSyncCursorKey, staleTS, "run-1"); err != nil {
		t.Fatal(err)
	}
	backdateDoctorSQL(t, st.DBPath(), `UPDATE sync_cursors SET updated_at = ? WHERE key = ?`, staleTS, kbSyncCursorKey)
	sumStaleCur := Run(ctx, cfg, st, host)
	if !sumStaleCur.OK {
		t.Fatalf("expected OK=true on stale kb_vault_sync cursor, got %#v", sumStaleCur)
	}
	if chk := findDoctorCheck(t, sumStaleCur, doctorCheckKBIndexFreshness); chk.State != sdk.HealthWarning || !strings.Contains(chk.Detail, kbSyncCursorKey) {
		t.Fatalf("expected stale cursor warning on kb_index_freshness, got %#v", chk)
	}
	cfg.Scheduler.Enabled = false

	// 5. Broken wikilink + expired note + pending draft -> kb_health warns with OK=true (never danger).
	brokenNote := "---\ntitle: Broken Guide\nstatus: published\ncuration_tier: published\nvalid_until: \"2020-01-01\"\n---\n\nReferences [[missing-target]].\n"
	if err := os.WriteFile(notePath, []byte(brokenNote), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, syncErr := syncer.SyncVault(ctx, vaults[0], true); syncErr != nil {
		t.Fatal(syncErr)
	}
	if _, err := st.InsertKBDraft(ctx, store.KBDraft{
		VaultID:       "default",
		DraftRelPath:  "00-Drafts/pending.md",
		TargetRelPath: "01-Notes/pending.md",
		Status:        store.KBDraftStatusPendingReview,
		CreatedBy:     "assistant",
	}); err != nil {
		t.Fatal(err)
	}

	sumLintWarn := Run(ctx, cfg, st, host)
	if !sumLintWarn.OK || sumLintWarn.OverallState != sdk.HealthWarning {
		t.Fatalf("expected warning with OK=true on lint issues, got %#v", sumLintWarn)
	}
	healthWarn := findDoctorCheck(t, sumLintWarn, doctorCheckKBHealth)
	if healthWarn.State != sdk.HealthWarning ||
		!strings.Contains(healthWarn.Detail, "broken_wikilinks=1") ||
		!strings.Contains(healthWarn.Detail, "expired=1") ||
		!strings.Contains(healthWarn.Detail, "pending_drafts=1") ||
		!strings.Contains(healthWarn.ActionHint, "xtwin kb lint") {
		t.Fatalf("unexpected kb_health warning: %#v", healthWarn)
	}
}

func TestDoctorSemanticExitCodesAndMacOSTCCCheck(t *testing.T) {
	if code := ClassifyExitCode([]sdk.HealthReport{
		{Name: "workspace_config", Kind: "core", State: sdk.HealthHealthy},
	}, 0, 0); code != 0 {
		t.Fatalf("expected exit code 0 for healthy checks, got %d", code)
	}
	if code := ClassifyExitCode([]sdk.HealthReport{
		{Name: "mcp:notes", Kind: "mcp", State: sdk.HealthDanger},
	}, 0, 0); code != 1 {
		t.Fatalf("expected exit code 1 for recoverable runtime danger, got %d", code)
	}
	if code := ClassifyExitCode([]sdk.HealthReport{
		{Name: "outbox_uncertain", Kind: "outbox", State: sdk.HealthWarning},
	}, 1, 0); code != 2 {
		t.Fatalf("expected exit code 2 when uncertain outbox effects > 0, got %d", code)
	}
	if code := ClassifyExitCode([]sdk.HealthReport{
		{Name: "deferred_queue", Kind: "outbox", State: sdk.HealthWarning},
	}, 0, 1); code != 2 {
		t.Fatalf("expected exit code 2 when dead_letter deferred events > 0, got %d", code)
	}
	if code := ClassifyExitCode([]sdk.HealthReport{
		{Name: "sqlite_store", Kind: "store", State: sdk.HealthDanger},
	}, 1, 1); code != 3 {
		t.Fatalf("expected exit code 3 for store danger (highest priority), got %d", code)
	}

	fakeHome := t.TempDir()
	docsWS := filepath.Join(fakeHome, "Documents", "my-twin")
	tccCheck, hasTCC := checkMacOSTCCForOS("darwin", fakeHome, &config.Config{
		WorkspaceRoot: docsWS,
		Workspace: config.WorkspaceConfig{
			DataDir: filepath.Join(docsWS, "data"),
		},
	})
	if !hasTCC || tccCheck.State != sdk.HealthWarning || !strings.Contains(tccCheck.ActionHint, "EX_NOPERM") {
		t.Fatalf("expected HealthWarning for ~/Documents workspace on darwin, got hasTCC=%v chk=%#v", hasTCC, tccCheck)
	}
}

func TestDoctorPromptCharacterBudgetWarning(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	soulFile := filepath.Join(ws, "SOUL.md")
	if err := os.WriteFile(soulFile, []byte(strings.Repeat("a", 25000)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		ConfigPath:    filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "prompt-budget-ws",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "ops-bot"},
		Agents:   map[string]config.AgentConfig{"ops-bot": {SoulFile: soulFile}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)
	chk := findDoctorCheck(t, sum, "prompt_budget")
	if chk.State != sdk.HealthWarning || !strings.Contains(chk.Detail, "ops-bot") {
		t.Fatalf("expected prompt_budget HealthWarning for >24000 rune prompt, got %#v", chk)
	}
	if sum.ExitCode != ExitCodeHealthy {
		t.Fatalf("expected soft prompt_budget warning to keep exit_code=0, got %d", sum.ExitCode)
	}

	// Broken {{fragment:...}} in workspace SOUL.md must warn in agent_souls, and KB code_drift must surface in kb_health!
	if err := os.WriteFile(soulFile, []byte("Persona\n{{fragment:missing-frag}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	driftNote := "---\ntitle: Drift Runbook\nstatus: published\ncode_refs:\n  - internal/missing/handler.go\n---\n\nCheck handler.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "drift.md"), []byte(driftNote), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Repos = map[string]config.RepoConfig{"order-api": {Path: repoDir}}
	cfg.Knowledge = config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
	}
	sumFragAndDrift := Run(ctx, cfg, st, host)
	soulChk := findDoctorCheck(t, sumFragAndDrift, "agent_souls")
	if soulChk.State != sdk.HealthWarning || !strings.Contains(soulChk.Detail, "fragment") {
		t.Fatalf("expected agent_souls HealthWarning for missing SOUL.md fragment, got %#v", soulChk)
	}
	kbChk := findDoctorCheck(t, sumFragAndDrift, doctorCheckKBHealth)
	if kbChk.State != sdk.HealthWarning || !strings.Contains(kbChk.Detail, "code_drift=1") {
		t.Fatalf("expected kb_health HealthWarning reporting code_drift=1, got %#v", kbChk)
	}
}

func TestDoctorKBIndexFreshnessSkipsCatalogIndexOnlyVault(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, knowledge.CatalogIndexRelPath), []byte("# Catalog\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:     config.PresetSolo,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-kb-catalog-only",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Description: "demo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults: []config.VaultConfig{
				{
					ID:       "default",
					Mode:     config.VaultModeLocal,
					RootPath: vaultDir,
				},
			},
		},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Verify SyncVault also ignores _index.md (kb_notes remains empty) and checkKBIndexFreshness reports healthy.
	vaults, _, err := knowledge.BuildVaults(cfg.Knowledge, knowledge.WithGitStore(st), knowledge.WithGitDataDir(cfg.Workspace.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	syncer := knowledge.NewConfiguredSyncer(st, cfg.Knowledge)
	if _, syncErr := syncer.SyncVault(ctx, vaults[0], false); syncErr != nil {
		t.Fatal(syncErr)
	}

	notes, err := st.ListKBNotes(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("expected kb_notes to stay empty for _index.md-only vault, got %d", len(notes))
	}

	rep := checkKBIndexFreshness(ctx, cfg, st)
	if rep.State != sdk.HealthHealthy {
		t.Fatalf("expected kb_index_freshness healthy for _index.md-only vault, got %#v", rep)
	}
	if !strings.Contains(rep.Detail, "0 file(s), 0 indexed note(s)") {
		t.Fatalf("expected 0 file(s) and 0 indexed note(s) in detail, got %q", rep.Detail)
	}
}

func isolateRuntimeModelEnv(t *testing.T, dir string) (piModels, ompConfig, ompModels, telemetry string) {
	t.Helper()
	piModels = filepath.Join(dir, "pi", "models.json")
	ompConfig = filepath.Join(dir, "omp", "config.yml")
	ompModels = filepath.Join(dir, "omp", "models.yml")
	telemetry = filepath.Join(dir, "telemetry.jsonl")
	t.Setenv(envPiModelsPath, piModels)
	t.Setenv(envOMPConfigPath, ompConfig)
	t.Setenv(envOMPModelsPath, ompModels)
	t.Setenv(envModelTelemetryPath, telemetry)
	return piModels, ompConfig, ompModels, telemetry
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newMinimalSoloConfig(ws string) *config.Config {
	return &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		ConfigPath:    filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "solo-runtime-check",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Description: "demo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
}

func TestDoctorModelRuntimeMissingFilesSkippedCleanlyForSolo(t *testing.T) {
	ws := t.TempDir()
	isolateRuntimeModelEnv(t, ws)
	cfg := newMinimalSoloConfig(ws)

	rep := checkModelRuntimeHealth(cfg)
	if rep.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy skipped state when neither runtime config exists, got %#v", rep)
	}
	if !strings.Contains(rep.Detail, "skipped") {
		t.Fatalf("expected skipped detail when runtime configs absent, got %q", rep.Detail)
	}
}

func TestDoctorModelRuntimeBrokenAndValidFallbackChains(t *testing.T) {
	ws := t.TempDir()
	piModels, ompConfig, _, _ := isolateRuntimeModelEnv(t, ws)

	writeTestFile(t, piModels, `{
  "providers": {
    "acme": {
      "models": [
        {"id": "fast-chat"},
        {"id": "deep-reasoner"}
      ]
    }
  }
}`)
	writeTestFile(t, ompConfig, `modelRoles:
  plan: acme/deep-reasoner:high
  slow: acme/fast-chat:medium
retry:
  fallbackChains:
    plan:
      - acme/deep-reasoner:medium
      - acme/fast-chat:high
    slow:
      - acme/deep-reasoner:high
`)
	cfg := newMinimalSoloConfig(ws)

	repHealthy := checkModelRuntimeHealth(cfg)
	if repHealthy.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy runtime fallback check for valid effort-degradation and cross-role targets, got %#v", repHealthy)
	}

	// Broken target reference in fallbackChains -> HealthWarning.
	writeTestFile(t, ompConfig, `modelRoles:
  default: acme/fast-chat
retry:
  fallbackChains:
    default:
      - acme/fast-chat:low
      - acme/missing-ghost-model:medium
`)
	repBroken := checkModelRuntimeHealth(cfg)
	if repBroken.State != sdk.HealthWarning {
		t.Fatalf("expected HealthWarning for broken fallbackChains target, got %#v", repBroken)
	}
	if !strings.Contains(repBroken.Detail, "broken fallbackChains[default]") || !strings.Contains(repBroken.Detail, "acme/missing-ghost-model:medium") {
		t.Fatalf("unexpected broken fallback detail: %#v", repBroken)
	}
}

func TestDoctorModelRuntimeCyclicFallbackChains(t *testing.T) {
	ws := t.TempDir()
	piModels, ompConfig, _, _ := isolateRuntimeModelEnv(t, ws)

	writeTestFile(t, piModels, `{
  "providers": {
    "acme": {
      "models": [
        {"id": "model-a"},
        {"id": "model-b"},
        {"id": "model-c"}
      ]
    }
  }
}`)

	// 1. Multi-hop cycle across fallbackChains keys: model-a -> model-b -> model-c -> model-a
	writeTestFile(t, ompConfig, `retry:
  fallbackChains:
    acme/model-a:
      - acme/model-b
    acme/model-b:
      - acme/model-c
    acme/model-c:
      - acme/model-a
`)
	cfg := newMinimalSoloConfig(ws)
	repMulti := checkModelRuntimeHealth(cfg)
	if repMulti.State != sdk.HealthWarning || !strings.Contains(repMulti.Detail, "cyclic fallbackChains") {
		t.Fatalf("expected cyclic fallbackChains warning for 3-node cycle, got %#v", repMulti)
	}

	// 2. Direct self-loop: model-a -> model-a
	writeTestFile(t, ompConfig, `retry:
  fallbackChains:
    acme/model-a:
      - acme/model-a
`)
	repSelf := checkModelRuntimeHealth(cfg)
	if repSelf.State != sdk.HealthWarning || !strings.Contains(repSelf.Detail, "cyclic fallbackChains self-reference") {
		t.Fatalf("expected self-reference cycle warning, got %#v", repSelf)
	}

	// 3. Role falling back to its exact own primary model+effort.
	writeTestFile(t, ompConfig, `modelRoles:
  default: acme/model-a:medium
retry:
  fallbackChains:
    default:
      - acme/model-a:medium
`)
	repRoleSelf := checkModelRuntimeHealth(cfg)
	if repRoleSelf.State != sdk.HealthWarning || !strings.Contains(repRoleSelf.Detail, "cyclic fallbackChains self-reference via role default") {
		t.Fatalf("expected role self-reference cycle warning, got %#v", repRoleSelf)
	}
}

func TestDoctorModelRuntimeAbnormalTelemetryAndConfigOverride(t *testing.T) {
	ws := t.TempDir()
	// Verify override via config.Executor.Env works even without process env vars.
	piModels := filepath.Join(ws, "custom-pi.json")
	ompConfig := filepath.Join(ws, "custom-omp.yml")
	telemetry := filepath.Join(ws, "custom-telemetry.jsonl")

	writeTestFile(t, piModels, `{"providers":{"acme":{"models":[{"id":"m1"}]}}}`)
	writeTestFile(t, ompConfig, "modelRoles:\n  default: acme/m1\n")

	// 12 calls with 3 HTTP 500 errors -> 25.0% >= 15.0% -> abnormal error rate warning.
	var lines []string
	for i := 0; i < 9; i++ {
		lines = append(lines, `{"model":"acme/m1","status":200}`)
	}
	for i := 0; i < 3; i++ {
		lines = append(lines, `{"model":"acme/m1","status":500,"err":"upstream timeout"}`)
	}
	// Low sample count (2/2) for another model should not trigger threshold (<10 calls).
	lines = append(lines, `{"model":"acme/low-vol","status":502}`, `{"model":"acme/low-vol","status":502}`)
	writeTestFile(t, telemetry, strings.Join(lines, "\n")+"\n")

	// Clear env vars so config.Executor.Env overrides are exercised directly.
	t.Setenv(envPiModelsPath, "")
	t.Setenv(envOMPConfigPath, "")
	t.Setenv(envOMPModelsPath, "")
	t.Setenv(envModelTelemetryPath, "")

	cfg := newMinimalSoloConfig(ws)
	cfg.Executor.Env = map[string]string{
		envPiModelsPath:       piModels,
		envOMPConfigPath:      ompConfig,
		envModelTelemetryPath: telemetry,
	}

	rep := checkModelRuntimeHealth(cfg)
	if rep.State != sdk.HealthWarning {
		t.Fatalf("expected HealthWarning for abnormal error-rate telemetry, got %#v", rep)
	}
	if !strings.Contains(rep.Detail, `abnormal error rate for "acme/m1": 3/12 (25.0%`) {
		t.Fatalf("expected acme/m1 25.0%% error rate in detail, got %#v", rep)
	}
	if strings.Contains(rep.Detail, "acme/low-vol") {
		t.Fatalf("did not expect low-volume model (<10 calls) to trigger error rate alert: %#v", rep)
	}
}

type legacyDoctorTestExecutor struct{ name string }

func (l legacyDoctorTestExecutor) Name() string { return l.name }
func (l legacyDoctorTestExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: l.name, AgentName: req.AgentName, Output: "ok"}, nil
}
func (l legacyDoctorTestExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: l.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy, Detail: "legacy ok"}
}

func TestDoctorSurfacesExecutorCapabilities(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:     config.PresetTeam,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-caps-doc",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:  config.GateConfig{Mode: config.GateAuto},
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {Executor: "openai"},
			"runner":    {Executor: "cli"},
			"legacy":    {Executor: "legacy-l3"},
		},
		Executor: config.ExecutorConfig{
			Type:    "echo",
			Model:   "gpt-4o-mini",
			BaseURL: "http://127.0.0.1:11434/v1",
			Command: []string{"sh"},
		},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(legacyDoctorTestExecutor{name: "legacy-l3"}); err != nil {
		t.Fatal(err)
	}
	host, err := pluginhost.Load(cfg, reg, builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)
	if !sum.OK || sum.OverallState != sdk.HealthHealthy {
		t.Fatalf("expected healthy summary, got %#v", sum)
	}
	if len(sum.ExecutorCapabilities) != 4 {
		t.Fatalf("expected 4 active executor capabilities entries, got %#v", sum.ExecutorCapabilities)
	}
	if sum.ExecutorCapabilities["echo"] != (sdk.ExecutorCapabilities{}) {
		t.Fatalf("unexpected echo capabilities: %+v", sum.ExecutorCapabilities["echo"])
	}
	if !sum.ExecutorCapabilities["openai"].SupportsSessions || !sum.ExecutorCapabilities["openai"].SupportsStreaming || !sum.ExecutorCapabilities["openai"].SupportsSystemPrompt || !sum.ExecutorCapabilities["openai"].SupportsToolsAllowlist {
		t.Fatalf("unexpected openai capabilities: %+v", sum.ExecutorCapabilities["openai"])
	}
	if !sum.ExecutorCapabilities["cli"].SupportsCWD || !sum.ExecutorCapabilities["cli"].RequiresSubprocess {
		t.Fatalf("unexpected cli capabilities: %+v", sum.ExecutorCapabilities["cli"])
	}
	if sum.ExecutorCapabilities["legacy-l3"] != (sdk.ExecutorCapabilities{}) {
		t.Fatalf("expected conservative zero defaults for legacy-l3, got %+v", sum.ExecutorCapabilities["legacy-l3"])
	}

	openaiChk := findDoctorCheck(t, sum, "openai")
	if !strings.Contains(openaiChk.Detail, "[capabilities: sessions,streaming,tools_allowlist,system_prompt,usage_metrics]") {
		t.Fatalf("expected capabilities summary in openai health detail, got %q", openaiChk.Detail)
	}
	echoChk := findDoctorCheck(t, sum, "echo")
	if !strings.Contains(echoChk.Detail, "[capabilities: none]") {
		t.Fatalf("expected [capabilities: none] in echo health detail, got %q", echoChk.Detail)
	}
}

type legacyDoctorTestChannel struct{ name string }

func (c legacyDoctorTestChannel) Name() string { return c.name }
func (c legacyDoctorTestChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (c legacyDoctorTestChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy, Detail: "legacy channel ok"}
}

type capDoctorTestChannel struct {
	legacyDoctorTestChannel
	caps sdk.ChannelCapabilities
}

func (c capDoctorTestChannel) ChannelCapabilities() sdk.ChannelCapabilities { return c.caps }

func TestDoctorSurfacesChannelCapabilities(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:     config.PresetTeam,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-channel-caps-doc",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Executor: "echo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	reg := sdk.NewRegistry()
	if err := reg.RegisterChannel(legacyDoctorTestChannel{name: "legacy-ch"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterChannel(capDoctorTestChannel{
		legacyDoctorTestChannel: legacyDoctorTestChannel{name: "rich-ch"},
		caps: sdk.ChannelCapabilities{
			SupportsInboundListen:    true,
			SupportsInteractiveCards: true,
			SupportsAttachments:      true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	host, err := pluginhost.Load(cfg, reg, builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)
	if !sum.OK || sum.OverallState != sdk.HealthHealthy {
		t.Fatalf("expected healthy summary, got %#v", sum)
	}
	if len(sum.ChannelCapabilities) != 2 {
		t.Fatalf("expected 2 channel capabilities entries, got %#v", sum.ChannelCapabilities)
	}
	if sum.ChannelCapabilities["legacy-ch"] != (sdk.ChannelCapabilities{}) {
		t.Fatalf("unexpected legacy-ch capabilities: %+v", sum.ChannelCapabilities["legacy-ch"])
	}
	wantRich := sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsInteractiveCards: true,
		SupportsAttachments:      true,
	}
	if sum.ChannelCapabilities["rich-ch"] != wantRich {
		t.Fatalf("unexpected rich-ch capabilities: %+v", sum.ChannelCapabilities["rich-ch"])
	}

	richChk := findDoctorCheck(t, sum, "rich-ch")
	if !strings.Contains(richChk.Detail, "[capabilities: inbound_listen,interactive_cards,attachments]") {
		t.Fatalf("expected capabilities summary in rich-ch health detail, got %q", richChk.Detail)
	}
	legacyChk := findDoctorCheck(t, sum, "legacy-ch")
	if !strings.Contains(legacyChk.Detail, "[capabilities: none]") {
		t.Fatalf("expected [capabilities: none] in legacy-ch health detail, got %q", legacyChk.Detail)
	}
}

func TestDoctorProbesAllL2PluginKinds(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"healthy","detail":"l2 service ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	pluginsDir := filepath.Join(ws, "plugins")
	jobDir := filepath.Join(pluginsDir, "l2-stdio-job")
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		t.Fatal(err)
	}
	jobScript := "#!/bin/sh\ncat >/dev/null\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"result\":{\"state\":\"healthy\",\"detail\":\"stdio job ready\"}}\\n'\n"
	if err := os.WriteFile(filepath.Join(jobDir, "job.sh"), []byte(jobScript), 0o700); err != nil {
		t.Fatal(err)
	}
	jobManifest := "api_version: xtwin.io/v1alpha1\nname: l2-stdio-job\nversion: 0.1.0\nkind: job\ntransport: stdio\ncommand: [\"sh\", \"job.sh\"]\ninterval: 2m\n"
	if err := os.WriteFile(filepath.Join(jobDir, "plugin.yaml"), []byte(jobManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:     config.PresetTeam,
		ConfigPath: filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-l2-doc",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   pluginsDir,
		},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {Executor: "echo"}},
		Executor: config.ExecutorConfig{Type: "echo"},
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "l2-wh-ch",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindChannel,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/channel",
				Env:        map[string]string{"XTWIN_CHANNEL_CAPABILITIES": "inbound_listen,interactive_cards"},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "l2-wh-tr",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindTracker,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/tracker",
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "l2-wh-fg",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindForge,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/forge",
			},
		},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)
	if !sum.OK || sum.OverallState != sdk.HealthHealthy {
		t.Fatalf("expected healthy summary for L2 plugins, got %#v", sum)
	}
	if caps, ok := sum.ChannelCapabilities["l2-wh-ch"]; !ok || !caps.SupportsInboundListen || !caps.SupportsInteractiveCards {
		t.Fatalf("expected l2-wh-ch capabilities surfaced in doctor summary, got %#v", sum.ChannelCapabilities)
	}
	chChk := findDoctorCheck(t, sum, "l2-wh-ch")
	if !strings.Contains(chChk.Detail, "[capabilities: inbound_listen,interactive_cards]") {
		t.Fatalf("expected capabilities in l2-wh-ch health detail, got %q", chChk.Detail)
	}
	if chk := findDoctorCheck(t, sum, "l2-wh-tr"); chk.Kind != string(sdk.PluginKindTracker) || chk.State != sdk.HealthHealthy {
		t.Fatalf("unexpected l2-wh-tr check: %#v", chk)
	}
	if chk := findDoctorCheck(t, sum, "l2-wh-fg"); chk.Kind != string(sdk.PluginKindForge) || chk.State != sdk.HealthHealthy {
		t.Fatalf("unexpected l2-wh-fg check: %#v", chk)
	}
	if chk := findDoctorCheck(t, sum, "l2-stdio-job"); chk.Kind != string(sdk.PluginKindJob) || chk.State != sdk.HealthHealthy {
		t.Fatalf("unexpected l2-stdio-job check: %#v", chk)
	}
}

func TestCheckMacOSTCCCodeRootsReadability(t *testing.T) {
	fakeHome := t.TempDir()
	safeWS := filepath.Join(fakeHome, ".xtwin", "ws")
	docsWS := filepath.Join(fakeHome, "Documents", "ws-in-docs")
	repoDir := filepath.Join(fakeHome, "Documents", "repos", "app")
	for _, dir := range []string{safeWS, docsWS, repoDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Daemon runtime path inside ~/Documents always warns even if readable.
	chkRuntime, hasRuntime := checkMacOSTCCWithProbe("darwin", fakeHome, &config.Config{
		WorkspaceRoot: docsWS,
		Workspace:     config.WorkspaceConfig{DataDir: filepath.Join(docsWS, "data")},
	}, func(string) error { return nil })
	if !hasRuntime || chkRuntime.State != sdk.HealthWarning {
		t.Fatalf("expected runtime TCC warning even when readable, got has=%v chk=%#v", hasRuntime, chkRuntime)
	}

	cfgSafeRuntimeWithDocsRepo := &config.Config{
		WorkspaceRoot: safeWS,
		Workspace: config.WorkspaceConfig{
			DataDir:    filepath.Join(safeWS, "data"),
			LogDir:     filepath.Join(safeWS, "logs"),
			PluginsDir: filepath.Join(safeWS, "plugins"),
		},
		Repos: map[string]config.RepoConfig{
			"app": {Path: repoDir},
		},
	}

	// 2. External CodeRoots() inside ~/Documents do not warn when readable.
	if chk, has := checkMacOSTCCWithProbe("darwin", fakeHome, cfgSafeRuntimeWithDocsRepo, func(string) error { return nil }); has {
		t.Fatalf("expected readable code root in ~/Documents not to warn, got %#v", chk)
	}

	// 3. External CodeRoots() inside ~/Documents warn when unreadable due to permission error.
	chkBlocked, hasBlocked := checkMacOSTCCWithProbe("darwin", fakeHome, cfgSafeRuntimeWithDocsRepo, func(string) error {
		return fs.ErrPermission
	})
	if !hasBlocked || chkBlocked.State != sdk.HealthWarning || !strings.Contains(chkBlocked.Detail, repoDir) {
		t.Fatalf("expected warning mentioning blocked repo %q, got has=%v chk=%#v", repoDir, hasBlocked, chkBlocked)
	}

	// 4. Non-darwin OS never triggers macOS TCC warning.
	if chk, has := checkMacOSTCCWithProbe("linux", fakeHome, cfgSafeRuntimeWithDocsRepo, func(string) error {
		return fs.ErrPermission
	}); has {
		t.Fatalf("expected no macOS TCC warning on linux, got %#v", chk)
	}
}

func TestDoctorKBCodeDriftInfoAndConfigDriftChecks(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	repoDir := filepath.Join(ws, "repo")
	for _, d := range []string{vaultDir, repoDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	note := "---\ntitle: Remote Service\nstatus: published\n---\nReferences `src/service/handler.go` and `scripts/excluded.py`.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "remote.md"), []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		ConfigPath:    filepath.Join(ws, "config.yaml"),
		Workspace: config.WorkspaceConfig{
			Name:         "test-drift",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(ws, "data"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Gate: config.GateConfig{
			Mode:            config.GateAllManual,
			OwnerDMThreadID: "${UNSET_OWNER_DM}",
		},
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {
				Description:  "demo",
				Executor:     "echo",
				MatchThreads: []string{""},
			},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
		Repos: map[string]config.RepoConfig{
			"svc": {Path: repoDir},
		},
		RemoteNodes: map[string]config.RemoteNodeConfig{
			"gpu": {Host: "${REMOTE_HOST}"},
		},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults: []config.VaultConfig{
				{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir},
			},
			Lint: config.KnowledgeLintConfig{
				CodeDriftSeverity:  "info",
				IgnoreCodePrefixes: []string{"scripts/"},
			},
		},
	}

	// Store initialized with mismatched executor ("pi") and mismatched initial gate mode ("AUTO", updated_by="init").
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "pi")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	v, err := knowledge.NewLocalVault(cfg.Knowledge.Vaults[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := knowledge.NewSyncer(st).SyncVault(ctx, v, false); err != nil {
		t.Fatal(err)
	}

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}

	sum := Run(ctx, cfg, st, host)

	// kb_health remains Healthy under code_drift_severity=info while still showing code_drift=1.
	kbChk := findDoctorCheck(t, sum, "kb_health")
	if kbChk.State != sdk.HealthHealthy || !strings.Contains(kbChk.Detail, "code_drift=1") {
		t.Fatalf("expected healthy kb_health with code_drift=1 under info severity, got %#v", kbChk)
	}

	// gate_state_drift fires for both executor mismatch and init mode mismatch.
	driftChk := findDoctorCheck(t, sum, "gate_state_drift")
	if driftChk.State != sdk.HealthWarning ||
		!strings.Contains(driftChk.Detail, "executor_type mismatch") ||
		!strings.Contains(driftChk.Detail, "gate_mode mismatch") {
		t.Fatalf("unexpected gate_state_drift check: %#v", driftChk)
	}

	// unresolved_env_vars flags unresolved ${...} and empty match_threads without leaking secrets.
	envChk := findDoctorCheck(t, sum, "unresolved_env_vars")
	if envChk.State != sdk.HealthWarning ||
		!strings.Contains(envChk.Detail, "gate.owner_dm_thread_id") ||
		!strings.Contains(envChk.Detail, "remote_nodes.gpu.host") ||
		!strings.Contains(envChk.Detail, "agents.assistant.match_threads[0]") {
		t.Fatalf("unexpected unresolved_env_vars check: %#v", envChk)
	}

	// Align executor_type and simulate an intentional runtime /mode switch (updated_by="operator") -> no gate_state_drift!
	if _, err := st.SetExecutorType(ctx, "echo", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetGateMode(ctx, config.GateAuto, "operator"); err != nil {
		t.Fatal(err)
	}
	sumRuntimeMode := Run(ctx, cfg, st, host)
	for _, c := range sumRuntimeMode.Checks {
		if c.Name == "gate_state_drift" {
			t.Fatalf("expected no gate_state_drift after intentional operator mode change, got %#v", c)
		}
	}

	// DingTalk owner_dm_thread_id configured as cid... or dm:cid... emits dingtalk_owner_dm warning.
	cfg.Channels.DingTalk = &config.DingTalkChannelConfig{Enabled: true}
	cfg.Gate.OwnerDMThreadID = "cid_not_a_dm"
	sumCid := Run(ctx, cfg, st, host)
	dmChk := findDoctorCheck(t, sumCid, "dingtalk_owner_dm")
	if dmChk.State != sdk.HealthWarning || !strings.Contains(dmChk.ActionHint, "dm:<openDingTalkId>") {
		t.Fatalf("unexpected dingtalk_owner_dm check: %#v", dmChk)
	}
}

func TestInspectModelRuntimeStructuredReport(t *testing.T) {
	tmp := t.TempDir()
	piPath := filepath.Join(tmp, "models.json")
	ompCfg := filepath.Join(tmp, "omp-config.yml")
	ompModels := filepath.Join(tmp, "omp-models.yml")
	telPath := filepath.Join(tmp, "telemetry.jsonl")

	if err := os.WriteFile(piPath, []byte(`{
  "providers": {
    "acme": {
      "models": [{"id": "acme-a"}, {"id": "acme-b"}]
    }
  },
  "fallbackChains": {
    "acme-a": ["acme-b", "acme-missing"],
    "acme-b": ["acme-a"]
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(ompCfg, []byte(""), 0o600)
	_ = os.WriteFile(ompModels, []byte(""), 0o600)

	var lines []string
	for i := 0; i < 10; i++ {
		lines = append(lines, `{"model":"acme-b","status":500}`)
	}
	_ = os.WriteFile(telPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600)

	t.Setenv("XTWIN_PI_MODELS_PATH", piPath)
	t.Setenv("XTWIN_OMP_CONFIG_PATH", ompCfg)
	t.Setenv("XTWIN_OMP_MODELS_PATH", ompModels)
	t.Setenv("XTWIN_MODEL_TELEMETRY_PATH", telPath)

	rep := InspectModelRuntime(nil)
	if !rep.HasCatalog || rep.KnownModelCount < 2 {
		t.Fatalf("expected populated runtime catalog, got %+v", rep)
	}
	if len(rep.BrokenReferences) == 0 || !strings.Contains(rep.BrokenReferences[0], "acme-missing") {
		t.Fatalf("expected broken reference for acme-missing, got %+v", rep.BrokenReferences)
	}
	if len(rep.Cycles) == 0 {
		t.Fatalf("expected cycle detection for acme-a <-> acme-b, got %+v", rep.Cycles)
	}
	if len(rep.HighErrorModels) != 1 || rep.HighErrorModels[0] != "acme-b" {
		t.Fatalf("expected high error model acme-b, got %+v", rep.HighErrorModels)
	}
}

func TestDoctorSummaryIncludesCapabilitiesReport(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		ConfigPath:    filepath.Join(ws, "config.yaml"),
		Workspace:     config.WorkspaceConfig{Name: "acme-cap-test"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Executor:      config.ExecutorConfig{Type: "echo"},
		Web:           config.WebConfig{Enabled: true},
		Capabilities:  config.CapabilitiesConfig{Dismissed: []string{capabilities.IDChannelFeishu}},
		Roles:         config.RolesConfig{Default: "assistant"},
		Agents:        map[string]config.AgentConfig{"assistant": {}},
	}

	summary := Run(context.Background(), cfg, nil, nil)
	if !summary.OK {
		t.Fatalf("expected healthy summary, got %+v", summary)
	}
	if summary.Capabilities == nil {
		t.Fatalf("expected non-nil Summary.Capabilities")
	}
	if summary.Capabilities.Summary.Total != len(capabilities.Catalog()) {
		t.Fatalf("expected %d capabilities, got %d", len(capabilities.Catalog()), summary.Capabilities.Summary.Total)
	}
	webStatus, ok := summary.Capabilities.Find(capabilities.IDChannelWeb)
	if !ok || webStatus.State != capabilities.StateEnabled {
		t.Fatalf("expected channel.web enabled, got %+v", webStatus)
	}
	feishuStatus, ok := summary.Capabilities.Find(capabilities.IDChannelFeishu)
	if !ok || feishuStatus.State != capabilities.StateExplicitlyDisabled {
		t.Fatalf("expected channel.feishu explicitly_disabled, got %+v", feishuStatus)
	}

	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if _, hasCaps := decoded["capabilities"]; !hasCaps {
		t.Fatalf("expected capabilities field in JSON summary: %s", string(raw))
	}
}

type barrierDoctorHook struct {
	name    string
	entered *atomic.Int32
	ready   chan struct{}
}

func (b barrierDoctorHook) Name() string            { return b.name }
func (b barrierDoctorHook) Stages() []sdk.HookStage { return []sdk.HookStage{sdk.HookStageBeforeRoute} }
func (b barrierDoctorHook) Evaluate(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (b barrierDoctorHook) Health(_ context.Context) sdk.HealthReport {
	if b.entered.Add(1) == 2 {
		close(b.ready)
	}
	select {
	case <-b.ready:
		return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindHook), State: sdk.HealthHealthy}
	case <-time.After(2 * time.Second):
		return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindHook), State: sdk.HealthDanger, Detail: "sequential execution"}
	}
}

type barrierDoctorTools struct {
	entered *atomic.Int32
	ready   chan struct{}
}

func (b barrierDoctorTools) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return nil, nil
}
func (b barrierDoctorTools) CallTool(_ context.Context, _, _ string) (sdk.ToolCallResult, error) {
	return sdk.ToolCallResult{}, nil
}
func (b barrierDoctorTools) Health(_ context.Context) []sdk.HealthReport {
	if b.entered.Add(1) == 2 {
		close(b.ready)
	}
	select {
	case <-b.ready:
		return []sdk.HealthReport{{Name: "node:demo-node", Kind: "remote_node", State: sdk.HealthHealthy}}
	case <-time.After(2 * time.Second):
		return []sdk.HealthReport{{Name: "node:demo-node", Kind: "remote_node", State: sdk.HealthDanger, Detail: "sequential execution"}}
	}
}
func (b barrierDoctorTools) Close() error { return nil }

func TestDoctorRunWithOptionsReportsProgressAndParallelizesProbes(t *testing.T) {
	ws := t.TempDir()
	var entered atomic.Int32
	ready := make(chan struct{})

	cfg := &config.Config{
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		ConfigPath:    filepath.Join(ws, "config.yaml"),
		Workspace:     config.WorkspaceConfig{Name: "acme-progress"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Executor:      config.ExecutorConfig{Type: "echo"},
		Roles:         config.RolesConfig{Default: "assistant"},
		Agents:        map[string]config.AgentConfig{"assistant": {}},
		RemoteNodes: map[string]config.RemoteNodeConfig{
			"demo-node": {Host: "demo.example.com"},
		},
	}
	reg := sdk.NewRegistry()
	_ = reg.RegisterHook(barrierDoctorHook{name: "demo-hook", entered: &entered, ready: ready})
	_ = reg.RegisterExecutor(builtin.NewEchoExecutor(cfg))
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}

	type progEvent struct {
		done  int
		total int
		stage string
	}
	var (
		progMu sync.Mutex
		events []progEvent
	)
	summary := RunWithOptions(
		context.Background(),
		cfg,
		nil,
		host,
		barrierDoctorTools{entered: &entered, ready: ready},
		RunOptions{
			OnProgress: func(done, total int, stage string) {
				progMu.Lock()
				events = append(events, progEvent{done: done, total: total, stage: stage})
				progMu.Unlock()
			},
		},
	)

	if !summary.OK {
		t.Fatalf("expected healthy parallel summary, got %+v", summary)
	}
	if len(events) < 4 {
		t.Fatalf("expected multiple progress events, got %+v", events)
	}
	last := events[len(events)-1]
	if last.done != last.total || last.total != doctorProgressTotalSteps || last.stage == "" {
		t.Fatalf("expected final progress event (%d/%d), got %+v", doctorProgressTotalSteps, doctorProgressTotalSteps, last)
	}
	prevDone := -1
	for _, ev := range events {
		if ev.done < prevDone || ev.total != doctorProgressTotalSteps || strings.TrimSpace(ev.stage) == "" {
			t.Fatalf("expected monotonic progress with non-empty stage, got %+v", events)
		}
		prevDone = ev.done
	}

	// Verify deterministic ordering: active executor check appears before non-executor hook and remote node check.
	var echoIdx, hookIdx, nodeIdx = -1, -1, -1
	for i, chk := range summary.Checks {
		switch chk.Name {
		case "echo":
			echoIdx = i
		case "demo-hook":
			hookIdx = i
		case "node:demo-node":
			nodeIdx = i
		}
	}
	if echoIdx < 0 || hookIdx < 0 || nodeIdx < 0 || !(echoIdx < hookIdx && hookIdx < nodeIdx) {
		t.Fatalf("unexpected check ordering (echo=%d hook=%d node=%d): %+v", echoIdx, hookIdx, nodeIdx, summary.Checks)
	}
}

type syncDoctorTestExecutor struct {
	legacyDoctorTestExecutor
}

func (syncDoctorTestExecutor) SyncCapabilities() sdk.SyncCapabilities {
	return sdk.SyncCapabilities{Writable: []string{sdk.SyncFieldAgents}}
}
func (syncDoctorTestExecutor) CollectSyncSnapshot(_ context.Context, _ sdk.SyncSnapshotRequest) (sdk.RemoteSyncSnapshot, error) {
	return sdk.RemoteSyncSnapshot{}, nil
}
func (syncDoctorTestExecutor) ApplySyncOps(_ context.Context, _ sdk.SyncApplyRequest) (sdk.SyncApplyReport, error) {
	return sdk.SyncApplyReport{}, nil
}

func TestCheckOrchestratorSync(t *testing.T) {
	// 1. Workspace without sync/orchestrator-sync.yaml -> omitted cleanly.
	wsEmpty := t.TempDir()
	cfgEmpty := &config.Config{
		WorkspaceRoot: wsEmpty,
		ConfigPath:    filepath.Join(wsEmpty, "config.yaml"),
	}
	if _, ok := checkOrchestratorSync(cfgEmpty, nil); ok {
		t.Fatalf("expected hasSync=false when sync/orchestrator-sync.yaml is absent")
	}

	// 2. Valid config.yaml + SOUL.md + matching sync/orchestrator-sync.yaml -> healthy with live verify hint.
	wsValid := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsValid, "agents", "assistant"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsValid, "sync"), 0o750); err != nil {
		t.Fatal(err)
	}
	configYAML := "version: \"1\"\npreset: solo\nworkspace:\n  name: demo-sync\nroles:\n  default: assistant\nagents:\n  assistant:\n    description: Demo assistant\n    soul_file: ./agents/assistant/SOUL.md\n"
	if err := os.WriteFile(filepath.Join(wsValid, "config.yaml"), []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsValid, "agents", "assistant", "SOUL.md"), []byte("You are assistant."), 0o600); err != nil {
		t.Fatal(err)
	}
	syncYAML := "version: \"1\"\ntarget_plugin: sample-orch\nagents:\n  - role_key: assistant\n"
	if err := os.WriteFile(filepath.Join(wsValid, "sync", "orchestrator-sync.yaml"), []byte(syncYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCfg, err := config.LoadIsolated(wsValid, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(syncDoctorTestExecutor{legacyDoctorTestExecutor: legacyDoctorTestExecutor{name: "sample-orch"}}); err != nil {
		t.Fatal(err)
	}
	host, err := pluginhost.Load(loadedCfg, reg, builtin.DefaultExecutors(loadedCfg)...)
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}
	rep, ok := checkOrchestratorSync(loadedCfg, host)
	if !ok {
		t.Fatalf("expected hasSync=true for valid manifest")
	}
	if rep.Name != "orchestrator_sync" || rep.State != sdk.HealthHealthy || !strings.Contains(rep.ActionHint, "xtwin sync verify-drift --live") {
		t.Fatalf("unexpected healthy orchestrator_sync report: %+v", rep)
	}

	// 3. Local drift (agent in orchestrator-sync.yaml missing from config.yaml) -> warning.
	driftSyncYAML := "version: \"1\"\ntarget_plugin: sample-orch\nagents:\n  - role_key: assistant\n  - role_key: ghost-agent\n"
	if err := os.WriteFile(filepath.Join(wsValid, "sync", "orchestrator-sync.yaml"), []byte(driftSyncYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	driftRep, ok := checkOrchestratorSync(loadedCfg, host)
	if !ok {
		t.Fatalf("expected hasSync=true for manifest with local drift")
	}
	if driftRep.Name != "orchestrator_sync" || driftRep.State != sdk.HealthWarning {
		t.Fatalf("expected HealthWarning for local drift, got %+v", driftRep)
	}
}

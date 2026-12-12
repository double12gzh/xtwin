package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubTracker struct {
	synced       map[string]string
	syncedFields map[string]map[string]any
	syncErr      error
	records      []sdk.TrackerRecord
}

func (s *stubTracker) Name() string { return "stub_tracker" }
func (s *stubTracker) SyncTask(_ context.Context, taskID, status string, fields map[string]any) error {
	if s.synced == nil {
		s.synced = map[string]string{}
	}
	if s.syncedFields == nil {
		s.syncedFields = map[string]map[string]any{}
	}
	s.synced[taskID] = status
	s.syncedFields[taskID] = fields
	return s.syncErr
}
func (s *stubTracker) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "stub_tracker", Kind: "tracker", State: sdk.HealthHealthy}
}
func (s *stubTracker) PollRecords(_ context.Context, _ int) ([]sdk.TrackerRecord, error) {
	return s.records, nil
}

func TestForgePRReconcilerAndTrackerWatcherJobs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RD", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	task, err := st.CreateTask(ctx, "Add endpoint", "dev", store.TaskStatusPROpen, "cli", "", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, task.ID, store.TaskStatusPROpen, "demo", 42, "https://example/pr/42", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, task.ID, store.TaskPatch{SourceRef: "rec_demo_42"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AcquireSlot(ctx, "demo", task.ID, "dev", "pr"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		WorkspaceRoot: t.TempDir(),
		Repos: map[string]config.RepoConfig{
			"demo": {Short: "demo", Forge: "github", Owner: "acme", Repo: "demo"},
		},
		Trackers: config.TrackersConfig{
			FeishuBase: &config.FeishuBaseTrackerConfig{TriggerStatuses: []string{"pending"}},
		},
	}

	tr := &stubTracker{
		records: []sdk.TrackerRecord{
			{RecordID: "rec-1", Title: "New feature", Status: "pending", Hash: "hash-a"},
			{RecordID: "rec-2", Title: "Done item", Status: "done", Hash: "hash-b"},
		},
	}

	recJob := NewForgePRReconcilerJob(cfg, st, []sdk.Tracker{tr})
	recJob.fetcher = func(_ context.Context, _ config.RepoConfig, prNum int) (sdk.PRSummary, error) {
		return sdk.PRSummary{Number: prNum, State: "closed", Merged: true, Head: "feat/demo-42", HTMLURL: "https://example/pr/42"}, nil
	}

	var emitted []sdk.Event
	watchJob := NewTrackerWatcherJob(cfg, st, []sdk.WatchableTracker{tr}, func(_ context.Context, ev sdk.Event) error {
		emitted = append(emitted, ev)
		return nil
	})

	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(recJob)
	runner.Register(watchJob)

	res, err := runner.RunOnce(ctx, "forge_pr_reconciler", false)
	if err != nil || res.Checked != 1 || res.Changed != 1 {
		t.Fatalf("unexpected reconciler result: %#v err=%v", res, err)
	}
	if tr.synced[task.ID] != store.TaskStatusMerged {
		t.Fatalf("expected tracker synced as merged, got %#v", tr.synced)
	}
	if sf := tr.syncedFields[task.ID]; sf["record_id"] != "rec_demo_42" || sf["head"] != "feat/demo-42" || sf["repo"] != "demo" {
		t.Fatalf("expected source_ref and head forwarded to tracker SyncTask, got %#v", sf)
	}
	// Verify tracker sync failure raises an alert instead of silently hiding drift.
	taskFail, err := st.CreateTask(ctx, "Closed PR", "dev", store.TaskStatusPROpen, "cli", "", "req-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, taskFail.ID, store.TaskPatch{Repo: "demo", PRNumber: 43, PRURL: "https://example/pr/43"}); err != nil {
		t.Fatal(err)
	}
	tr.syncErr = errors.New("bitable write rejected")
	resErr, err := recJob.Run(ctx, false)
	if err != nil || resErr.Changed != 1 || len(resErr.Alerts) != 1 || resErr.Alerts[0].Severity != sdk.HealthWarning {
		t.Fatalf("expected warning alert on tracker sync error, got %#v err=%v", resErr, err)
	}
	tr.syncErr = nil
	// Verify empty PR HTMLURL falls back to stored task.PRURL.
	taskFallback, err := st.CreateTask(ctx, "Fallback URL PR", "dev", store.TaskStatusPROpen, "cli", "", "req-3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, taskFallback.ID, store.TaskPatch{Repo: "demo", PRNumber: 44, PRURL: "https://example/pr/44"}); err != nil {
		t.Fatal(err)
	}
	recJob.fetcher = func(_ context.Context, _ config.RepoConfig, prNum int) (sdk.PRSummary, error) {
		return sdk.PRSummary{Number: prNum, State: "closed", Merged: true, HTMLURL: ""}, nil
	}
	if _, err := recJob.Run(ctx, false); err != nil {
		t.Fatalf("fallback URL reconcile failed: %v", err)
	}
	if sf := tr.syncedFields[taskFallback.ID]; sf["pr_url"] != "https://example/pr/44" {
		t.Fatalf("expected stored task PRURL preserved when forge omits HTMLURL, got %#v", sf)
	}
	// Verify concurrency slot was released.
	if err := st.AcquireSlot(ctx, "demo", "RD-999", "dev", "next"); err != nil {
		t.Fatalf("expected slot released after merge, got %v", err)
	}

	wRes1, err := runner.RunOnce(ctx, "tracker_watcher", false)
	if err != nil || wRes1.Changed != 1 || len(emitted) != 1 {
		t.Fatalf("expected 1 triggered row on first poll: %#v emitted=%d err=%v", wRes1, len(emitted), err)
	}
	wRes2, err := runner.RunOnce(ctx, "tracker_watcher", false)
	if err != nil || wRes2.Changed != 0 {
		t.Fatalf("expected 0 triggers on unchanged second poll, got %#v err=%v", wRes2, err)
	}

	cursors, err := st.ListCursors(ctx)
	if err != nil || len(cursors) < 2 {
		t.Fatalf("expected job & tracker sync cursors recorded, got %#v err=%v", cursors, err)
	}
}

type stubChannel struct {
	name  string
	state sdk.HealthState
}

func (c *stubChannel) Name() string { return c.name }
func (c *stubChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (c *stubChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: "channel", State: c.state, Detail: "stub health: " + string(c.state)}
}

func execTestSQL(t *testing.T, dbPath, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("execTestSQL(%q) failed: %v", query, err)
	}
}

func TestDeferredReplayerJob_FIFO_DryRun_HealthAndErrors(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RD", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: t.TempDir()},
		Outbox:    config.OutboxConfig{DeferredMaxItems: 200},
	}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	ch := &stubChannel{name: "feishu", state: sdk.HealthDanger}
	host.MountChannel(ch, "test")

	// Nil-sink tolerance for `xtwin job list` / dry-run.
	nilSinkJob := NewDeferredReplayerJob(cfg, st, host, nil)
	if nilSinkJob.Name() != JobDeferredReplayer || nilSinkJob.Interval() != 2*time.Minute {
		t.Fatalf("unexpected job metadata: name=%s interval=%s", nilSinkJob.Name(), nilSinkJob.Interval())
	}

	// Enqueue 3 events: 2 valid CLI events (out-of-order created_at to test FIFO) + 1 unhealthy channel event + 1 expired event.
	dLater, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-later", `{"text":"second"}`, "remote timeout", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	dFirst, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-first", `{"text":"first"}`, "remote timeout", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	dBlocked, _, err := st.EnqueueDeferredEvent(ctx, "feishu", "ext-feishu", `{"text":"from feishu"}`, "feishu down", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	dExpired, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-expired", `{"text":"expired"}`, "stale", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}

	base := time.Now().UTC()
	execTestSQL(t, st.DBPath(), `UPDATE deferred_events SET created_at = ? WHERE id = ?`, base.Add(-20*time.Minute).Format(time.RFC3339), dFirst.ID)
	execTestSQL(t, st.DBPath(), `UPDATE deferred_events SET created_at = ? WHERE id = ?`, base.Add(-10*time.Minute).Format(time.RFC3339), dLater.ID)
	execTestSQL(t, st.DBPath(), `UPDATE deferred_events SET created_at = ? WHERE id = ?`, base.Add(-5*time.Minute).Format(time.RFC3339), dBlocked.ID)
	execTestSQL(t, st.DBPath(), `UPDATE deferred_events SET expires_at = ? WHERE id = ?`, base.Add(-1*time.Minute).Format(time.RFC3339), dExpired.ID)

	// Dry-run with nil sink must not panic and must mutate zero rows.
	dryRes, err := nilSinkJob.Run(ctx, true)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dryRes.Checked != 3 || dryRes.Changed != 2 {
		t.Fatalf("expected checked=3 (excluding expired), changed=2 (excluding danger feishu), got %#v", dryRes)
	}
	pendingAfterDry, err := st.ListPendingDeferredEvents(ctx, 50)
	if err != nil || len(pendingAfterDry) != 3 {
		t.Fatalf("expected 3 pending rows untouched after dry-run, got %d err=%v", len(pendingAfterDry), err)
	}

	// Live run with nil sink returns informative error and never panics or marks replayed.
	if _, err := nilSinkJob.Run(ctx, false); err == nil {
		t.Fatalf("expected error when running live with nil sink")
	}

	// Sink error on first item should increment attempts without marking replayed.
	failFirst := true
	var replayed []sdk.Event
	job := NewDeferredReplayerJob(cfg, st, host, func(_ context.Context, ev sdk.Event) error {
		if failFirst && ev.ID == "ext-first" {
			failFirst = false
			return errors.New("transient replay error token=secret123")
		}
		replayed = append(replayed, ev)
		return nil
	})
	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(job)

	res1, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("run1 failed: %v", err)
	}
	// ext-first failed (attempt bumped), ext-later succeeded, ext-feishu skipped on HealthDanger.
	if res1.Checked != 3 || res1.Changed != 1 {
		t.Fatalf("expected checked=3 changed=1 on run1, got %#v", res1)
	}
	if len(replayed) != 1 || replayed[0].ID != "ext-later" || replayed[0].Channel != "cli" {
		t.Fatalf("unexpected replayed slice on run1: %#v", replayed)
	}

	// Recover feishu health; now ext-first and ext-feishu should replay in FIFO order.
	ch.state = sdk.HealthHealthy
	res2, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	if res2.Checked != 2 || res2.Changed != 2 {
		t.Fatalf("expected checked=2 changed=2 on run2, got %#v", res2)
	}
	if len(replayed) != 3 || replayed[1].ID != "ext-first" || replayed[2].ID != "ext-feishu" {
		t.Fatalf("expected FIFO replay [ext-later, ext-first, ext-feishu], got %#v", replayed)
	}

	// Queue should now be empty.
	pendingFinal, err := st.ListPendingDeferredEvents(ctx, 50)
	if err != nil || len(pendingFinal) != 0 {
		t.Fatalf("expected 0 pending deferred events, got %d err=%v", len(pendingFinal), err)
	}
}

func TestDataRetentionPrunerJob_DryRun_And_Safety(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RD", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Outbox: config.OutboxConfig{RetentionDays: 30},
	}
	pruner := NewDataRetentionPrunerJob(cfg, st)
	if pruner.Name() != JobDataRetentionPruner {
		t.Fatalf("unexpected name: %s", pruner.Name())
	}
	if pruner.Interval() > 60*time.Minute || pruner.Interval() <= 0 {
		t.Fatalf("data_retention_pruner interval must be >0 and <=60m to avoid sync_freshness warnings, got %s", pruner.Interval())
	}

	// Seed inbound_dedup (1 expired, 1 fresh).
	if _, err := st.RecordInboundDedup(ctx, "cli", "ev-exp", "accepted", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordInboundDedup(ctx, "cli", "ev-fresh", "accepted", 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	// Seed deferred_events (1 expired, 1 fresh).
	dExp, _, err := st.EnqueueDeferredEvent(ctx, "cli", "def-exp", `{"text":"old"}`, "timeout", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	dFresh, _, err := st.EnqueueDeferredEvent(ctx, "cli", "def-fresh", `{"text":"new"}`, "timeout", 24*time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}

	// Seed effects (old succeeded, old dropped, recent succeeded, old running, old unknown).
	effOldSucc, _, err := st.ReserveEffect(ctx, "reply", "k-old-succ", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effOldSucc.ID, store.EffectStatusSucceeded, "{}"); err != nil {
		t.Fatal(err)
	}
	effOldDrop, _, err := st.ReserveEffect(ctx, "reply", "k-old-drop", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effOldDrop.ID, store.EffectStatusDropped, "{}"); err != nil {
		t.Fatal(err)
	}
	effNewSucc, _, err := st.ReserveEffect(ctx, "reply", "k-new-succ", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effNewSucc.ID, store.EffectStatusSucceeded, "{}"); err != nil {
		t.Fatal(err)
	}
	effOldRun, _, err := st.ReserveEffect(ctx, "reply", "k-old-run", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	effOldUnk, _, err := st.ReserveEffect(ctx, "reply", "k-old-unk", "{}", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effOldUnk.ID, store.EffectStatusUnknown, "{}"); err != nil {
		t.Fatal(err)
	}

	if err := st.RecordAudit(ctx, store.AuditEntry{Actor: "tester", Action: "keep.audit", Target: "x", Status: "ok", Summary: "must survive"}); err != nil {
		t.Fatal(err)
	}

	oldTS := time.Now().UTC().Add(-45 * 24 * time.Hour).Format(time.RFC3339)
	expiredTS := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	execTestSQL(t, st.DBPath(), `UPDATE inbound_dedup SET expires_at = ? WHERE event_id = 'ev-exp'`, expiredTS)
	execTestSQL(t, st.DBPath(), `UPDATE deferred_events SET expires_at = ? WHERE id = ?`, expiredTS, dExp.ID)
	execTestSQL(t, st.DBPath(), `UPDATE effects SET updated_at = ? WHERE id IN (?, ?, ?, ?)`, oldTS, effOldSucc.ID, effOldDrop.ID, effOldRun.ID, effOldUnk.ID)
	execTestSQL(t, st.DBPath(), `UPDATE audit_logs SET created_at = ?`, oldTS)

	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(pruner)

	// Dry-run deletes zero rows.
	dryRes, err := runner.RunOnce(ctx, JobDataRetentionPruner, true)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dryRes.Changed != 0 {
		t.Fatalf("expected 0 changed on dry-run, got %#v", dryRes)
	}

	// Live prune deletes 1 dedup + 1 deferred + 2 old terminal effects = 4.
	liveRes, err := runner.RunOnce(ctx, JobDataRetentionPruner, false)
	if err != nil {
		t.Fatalf("live prune failed: %v", err)
	}
	if liveRes.Changed != 4 {
		t.Fatalf("expected 4 pruned records, got %#v", liveRes)
	}

	// Verify running and unknown and fresh succeeded survive.
	remainingEffects, err := st.ListEffects(ctx, store.EffectFilterAll, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(remainingEffects) != 3 {
		t.Fatalf("expected 3 surviving effects (old running, old unknown, new succeeded), got %#v", remainingEffects)
	}
	pendingDef, err := st.ListPendingDeferredEvents(ctx, 50)
	if err != nil || len(pendingDef) != 1 || pendingDef[0].ID != dFresh.ID {
		t.Fatalf("expected only fresh deferred event to survive, got %#v err=%v", pendingDef, err)
	}
	dup, err := st.RecordInboundDedup(ctx, "cli", "ev-fresh", "accepted", time.Hour)
	if err != nil || !dup {
		t.Fatalf("expected ev-fresh dedup key to survive, dup=%v err=%v", dup, err)
	}
	audits, err := st.ListAudits(ctx, 20)
	if err != nil || len(audits) < 1 {
		t.Fatalf("expected audit_logs to remain preserved, got %#v err=%v", audits, err)
	}
}

func TestKBVaultSyncJob_DisabledDryRunIncrementalAndCursor(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "n1.md"), []byte("---\ntitle: Note One\nstatus: published\n---\nhello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Disabled -> healthy no-op.
	disabledCfg := &config.Config{Knowledge: config.KnowledgeConfig{Enabled: false}}
	disabledJob := NewKBVaultSyncJob(disabledCfg, st)
	if disabledJob.Name() != JobKBVaultSync || disabledJob.Interval() <= 0 || disabledJob.Interval() > 60*time.Minute {
		t.Fatalf("unexpected job metadata: name=%s interval=%s", disabledJob.Name(), disabledJob.Interval())
	}
	disRes, err := disabledJob.Run(ctx, false)
	if err != nil || !strings.Contains(disRes.Summary, "disabled") {
		t.Fatalf("expected disabled no-op, got %#v err=%v", disRes, err)
	}

	// 2. Enabled -> dry-run reports pending change without mutating kb_notes.
	cfg := &config.Config{
		WorkspaceRoot: ws,
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
		},
	}
	job := NewKBVaultSyncJob(cfg, st)
	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(job)

	dryRes, err := runner.RunOnce(ctx, JobKBVaultSync, true)
	if err != nil || dryRes.Checked != 1 || dryRes.Changed != 1 {
		t.Fatalf("expected dry-run checked=1 changed=1, got %#v err=%v", dryRes, err)
	}
	notesAfterDry, err := st.ListKBNotes(ctx, "default")
	if err != nil || len(notesAfterDry) != 0 {
		t.Fatalf("expected 0 kb_notes after dry-run, got %d err=%v", len(notesAfterDry), err)
	}

	// 3. Live run indexes note and advances sync_cursors["job:kb_vault_sync"].
	live1, err := runner.RunOnce(ctx, JobKBVaultSync, false)
	if err != nil || live1.Checked != 1 || live1.Changed != 1 {
		t.Fatalf("expected live1 checked=1 changed=1, got %#v err=%v", live1, err)
	}
	notesAfterLive, err := st.ListKBNotes(ctx, "default")
	if err != nil || len(notesAfterLive) != 1 {
		t.Fatalf("expected 1 kb_note after live run, got %d err=%v", len(notesAfterLive), err)
	}

	// 4. Unchanged second live run skips without changes.
	live2, err := runner.RunOnce(ctx, JobKBVaultSync, false)
	if err != nil || live2.Checked != 1 || live2.Changed != 0 {
		t.Fatalf("expected live2 checked=1 changed=0, got %#v err=%v", live2, err)
	}

	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundCursor := false
	for _, c := range cursors {
		if c.Key == "job:"+JobKBVaultSync {
			foundCursor = true
		}
	}
	if !foundCursor {
		t.Fatalf("expected sync_cursor for job:%s, got %#v", JobKBVaultSync, cursors)
	}
}

func TestKBVaultSyncJob_AllVaultsFailDoesNotAdvanceCursor(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ws := t.TempDir()
	blocker := filepath.Join(ws, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenVaultDir := filepath.Join(blocker, "vault")

	// 1. All vaults fail -> returns error with alert and does NOT advance sync_cursors["job:kb_vault_sync"].
	allFailCfg := &config.Config{
		WorkspaceRoot: ws,
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults:  []config.VaultConfig{{ID: "broken", Mode: config.VaultModeLocal, RootPath: brokenVaultDir}},
		},
	}
	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(NewKBVaultSyncJob(allFailCfg, st))

	failRes, failErr := runner.RunOnce(ctx, JobKBVaultSync, false)
	if failErr == nil {
		t.Fatalf("expected error when all vaults fail to sync, got nil (res=%#v)", failRes)
	}
	if len(failRes.Alerts) != 1 || failRes.Alerts[0].Key != "kb_vault_sync:broken" {
		t.Fatalf("expected 1 alert for broken vault, got %#v", failRes.Alerts)
	}
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cursors {
		if c.Key == "job:"+JobKBVaultSync {
			t.Fatalf("expected job:%s cursor NOT to advance when all vaults fail, got %#v", JobKBVaultSync, c)
		}
	}

	// 2. Partial failure (1 healthy + 1 broken) -> succeeds with alert and advances cursor.
	healthyVaultDir := filepath.Join(ws, "healthy-vault")
	if err := os.MkdirAll(filepath.Join(healthyVaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(healthyVaultDir, "01-Notes", "ok.md"), []byte("# OK\ncontent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	partialCfg := &config.Config{
		WorkspaceRoot: ws,
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults: []config.VaultConfig{
				{ID: "healthy", Mode: config.VaultModeLocal, RootPath: healthyVaultDir},
				{ID: "broken", Mode: config.VaultModeLocal, RootPath: brokenVaultDir},
			},
		},
	}
	partialRunner := NewRunner(st, nil, nil, time.Hour)
	partialRunner.Register(NewKBVaultSyncJob(partialCfg, st))

	partRes, partErr := partialRunner.RunOnce(ctx, JobKBVaultSync, false)
	if partErr != nil {
		t.Fatalf("expected nil error on partial vault sync failure, got %v", partErr)
	}
	if partRes.Checked != 1 || partRes.Changed != 1 || len(partRes.Alerts) != 1 {
		t.Fatalf("expected checked=1 changed=1 alerts=1, got %#v", partRes)
	}
	cursors, err = st.ListCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundCursor := false
	for _, c := range cursors {
		if c.Key == "job:"+JobKBVaultSync {
			foundCursor = true
		}
	}
	if !foundCursor {
		t.Fatalf("expected job:%s cursor advanced on partial success, got %#v", JobKBVaultSync, cursors)
	}
}

func TestDeferredReplayerJob_TransientFailureThenRetryWithEngineDedup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RD", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var aiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := aiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"transient 500"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-retry-ok",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "recovered reply"}},
			},
		})
	}))
	defer srv.Close()

	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Timeout: "5s",
		},
		Outbox: config.OutboxConfig{DedupTTL: "24h", DeferredMaxItems: 200},
	}

	reg := sdk.NewRegistry()
	reg.RegisterExecutor(builtin.NewOpenAIExecutor(cfg))
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	// 1. Seed a deferred event whose first replay hits OpenAI HTTP 500.
	ev1JSON, _ := json.Marshal(sdk.Event{
		ID:      "ev-transient-1",
		Channel: "cli",
		ActorID: "user-1",
		Kind:    "message",
		Text:    "please process after outage",
	})
	def1, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-transient-1", string(ev1JSON), "upstream 500", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}

	var lastReply string
	job := NewDeferredReplayerJob(cfg, st, host, func(runCtx context.Context, ev sdk.Event) error {
		res, handleErr := eng.HandleEvent(runCtx, ev)
		if handleErr == nil {
			lastReply = res.Reply
		}
		return handleErr
	})
	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(job)

	// Attempt 1: HTTP 500 fails -> attempts incremented, replayed_at stays empty, inbound_dedup must NOT stay poisoned.
	res1, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce attempt 1 failed unexpectedly: %v", err)
	}
	if res1.Checked != 1 || res1.Changed != 0 || aiCalls.Load() != 1 {
		t.Fatalf("unexpected attempt 1 state: res=%#v aiCalls=%d", res1, aiCalls.Load())
	}
	if seen, err := st.HasInboundDedup(ctx, "cli", "ev-transient-1"); err != nil || seen {
		t.Fatalf("expected inbound_dedup released after transient replay failure, seen=%v err=%v", seen, err)
	}
	pending1, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending1) != 1 || pending1[0].ID != def1.ID || pending1[0].Attempts != 1 || pending1[0].ReplayedAt != "" {
		t.Fatalf("expected def1 still pending with attempts=1, got %#v err=%v", pending1, err)
	}

	// Attempt 2: HTTP 200 recovers -> aiCalls == 2, output delivered, replayed_at set, inbound_dedup recorded.
	res2, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce attempt 2 failed: %v", err)
	}
	if res2.Checked != 1 || res2.Changed != 1 || aiCalls.Load() != 2 || lastReply != "recovered reply" {
		t.Fatalf("unexpected attempt 2 recovery: res=%#v aiCalls=%d reply=%q", res2, aiCalls.Load(), lastReply)
	}
	if seen, err := st.HasInboundDedup(ctx, "cli", "ev-transient-1"); err != nil || !seen {
		t.Fatalf("expected inbound_dedup recorded after successful replay, seen=%v err=%v", seen, err)
	}
	pending2, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending2) != 0 {
		t.Fatalf("expected 0 pending deferred events after recovery, got %#v err=%v", pending2, err)
	}

	// 2. Duplicate deferred replay after successful execution must be deduped without double-executing AI.
	if _, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-transient-1-dup", string(ev1JSON), "duplicate queue", time.Hour, 200); err != nil {
		t.Fatal(err)
	}
	resDup, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce duplicate failed: %v", err)
	}
	if resDup.Checked != 1 || resDup.Changed != 1 || aiCalls.Load() != 2 {
		t.Fatalf("expected duplicate deferred event marked replayed without extra AI call, res=%#v aiCalls=%d", resDup, aiCalls.Load())
	}

	// 3. Gate paused (ErrGateBlocked) on Attempt 1 -> resume -> Attempt 2 succeeds.
	if _, err := st.SetPaused(ctx, true, "owner-1"); err != nil {
		t.Fatal(err)
	}
	ev2JSON, _ := json.Marshal(sdk.Event{
		ID:      "ev-paused-1",
		Channel: "cli",
		ActorID: "user-1",
		Kind:    "message",
		Text:    "replay after resume",
	})
	if _, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-paused-1", string(ev2JSON), "gate paused", time.Hour, 200); err != nil {
		t.Fatal(err)
	}
	resPaused, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce while paused failed: %v", err)
	}
	if resPaused.Checked != 1 || resPaused.Changed != 0 || aiCalls.Load() != 2 {
		t.Fatalf("expected paused replay skipped without AI call, res=%#v aiCalls=%d", resPaused, aiCalls.Load())
	}
	if _, err := st.SetPaused(ctx, false, "owner-1"); err != nil {
		t.Fatal(err)
	}
	resResumed, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce after resume failed: %v", err)
	}
	if resResumed.Checked != 1 || resResumed.Changed != 1 || aiCalls.Load() != 3 {
		t.Fatalf("expected resumed replay to execute once (aiCalls=3), res=%#v aiCalls=%d", resResumed, aiCalls.Load())
	}
}

func TestDeferredReplayerJobOverlappingInFlightFailingAttemptDoesNotRetire(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var (
		aiCalls      atomic.Int32
		call1Started = make(chan struct{})
		releaseCall1 = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := aiCalls.Add(1)
		if n == 1 {
			close(call1Started)
			<-releaseCall1
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"slow upstream 500"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-race-2",
			"choices":[{"message":{"role":"assistant","content":"recovered after overlap"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
		}`))
	}))
	defer srv.Close()

	t.Setenv("OPENAI_API_KEY", "sk-test-race")
	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Timeout: "5s",
		},
		Outbox: config.OutboxConfig{DedupTTL: "24h", DeferredMaxItems: 200},
	}

	reg := sdk.NewRegistry()
	reg.RegisterExecutor(builtin.NewOpenAIExecutor(cfg))
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	evJSON, _ := json.Marshal(sdk.Event{
		ID:      "ev-overlap-1",
		Channel: "cli",
		ActorID: "user-1",
		Kind:    "message",
		Text:    "do not retire while in-flight",
	})
	def, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ev-overlap-1", string(evJSON), "upstream 500", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}

	var (
		replyMu   sync.Mutex
		lastReply string
	)
	sink := func(runCtx context.Context, ev sdk.Event) error {
		res, hErr := eng.HandleEvent(runCtx, ev)
		if hErr == nil && res.Reply != "" {
			replyMu.Lock()
			lastReply = res.Reply
			replyMu.Unlock()
		}
		return hErr
	}
	job1 := NewDeferredReplayerJob(cfg, st, host, sink)
	job2 := NewDeferredReplayerJob(cfg, st, host, sink)

	type runOut struct {
		res sdk.JobResult
		err error
	}
	j1Done := make(chan runOut, 1)
	go func() {
		r, rErr := job1.Run(ctx, false)
		j1Done <- runOut{res: r, err: rErr}
	}()

	<-call1Started

	// Concurrent job2 pass while job1 is in-flight in OpenAI must NOT mark DEF-* replayed.
	resOverlap, errOverlap := job2.Run(ctx, false)
	if errOverlap != nil {
		close(releaseCall1)
		t.Fatalf("overlapping job2.Run failed unexpectedly: %v", errOverlap)
	}
	if resOverlap.Checked != 1 || resOverlap.Changed != 0 {
		close(releaseCall1)
		t.Fatalf("expected overlapping job2.Run to record 0 replayed, got %+v", resOverlap)
	}

	pendingMid, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pendingMid) != 1 || pendingMid[0].ID != def.ID || pendingMid[0].ReplayedAt != "" {
		close(releaseCall1)
		t.Fatalf("expected deferred event NOT retired while attempt 1 in-flight, got %+v err=%v", pendingMid, err)
	}

	// Release call 1 -> HTTP 500 -> job1 finishes with 0 replayed and releases inbound_dedup.
	close(releaseCall1)
	out1 := <-j1Done
	if out1.err != nil || out1.res.Changed != 0 {
		t.Fatalf("expected failing job1.Run to leave event un-replayed, got res=%+v err=%v", out1.res, out1.err)
	}

	pendingAfterFail, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pendingAfterFail) != 1 || pendingAfterFail[0].ID != def.ID || pendingAfterFail[0].ReplayedAt != "" {
		t.Fatalf("expected deferred event still pending after failing attempt 1, got %+v err=%v", pendingAfterFail, err)
	}
	if seen, sErr := st.HasInboundDedup(ctx, "cli", "ev-overlap-1"); sErr != nil || seen {
		t.Fatalf("expected inbound_dedup released after failing attempt 1, seen=%v err=%v", seen, sErr)
	}

	// Subsequent retry succeeds with HTTP 200 and retires the deferred event cleanly.
	resRecover, errRecover := job2.Run(ctx, false)
	if errRecover != nil || resRecover.Checked != 1 || resRecover.Changed != 1 || aiCalls.Load() != 2 {
		t.Fatalf("expected recovery replay to succeed (aiCalls=2), got res=%+v aiCalls=%d err=%v", resRecover, aiCalls.Load(), errRecover)
	}
	replyMu.Lock()
	gotReply := lastReply
	replyMu.Unlock()
	if gotReply != "recovered after overlap" {
		t.Fatalf("expected recovered reply, got %q", gotReply)
	}
	pendingAfterRecover, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pendingAfterRecover) != 0 {
		t.Fatalf("expected 0 pending deferred events after recovery, got %+v err=%v", pendingAfterRecover, err)
	}
}

func TestCronScheduleTimezoneMatchingAndNext(t *testing.T) {
	// 1. Standard 5-field expression in Asia/Shanghai (UTC+8): 09:30 weekdays (mon-fri).
	schedSH, err := ParseCronWithTimezone("30 9 * * mon-fri", "Asia/Shanghai")
	if err != nil {
		t.Fatalf("ParseCronWithTimezone(Asia/Shanghai) failed: %v", err)
	}
	// Monday 2026-12-07 01:30 UTC == Monday 2026-12-07 09:30 CST (Asia/Shanghai) -> match!
	matchUTC := time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)
	if !schedSH.Matches(matchUTC) {
		t.Fatalf("expected %s to match 30 9 * * mon-fri in Asia/Shanghai", matchUTC)
	}
	// Saturday 2026-12-12 01:30 UTC == Saturday 09:30 CST -> no match!
	satUTC := time.Date(2026, 12, 12, 1, 30, 0, 0, time.UTC)
	if schedSH.Matches(satUTC) {
		t.Fatalf("expected Saturday %s NOT to match mon-fri", satUTC)
	}
	// Next after Friday 2026-12-11 09:30 CST (01:30 UTC) jumps over weekend to Monday 2026-12-14 09:30 CST (01:30 UTC).
	friMatchUTC := time.Date(2026, 12, 11, 1, 30, 0, 0, time.UTC)
	nextMon := schedSH.Next(friMatchUTC)
	wantMonUTC := time.Date(2026, 12, 14, 1, 30, 0, 0, time.UTC)
	if !nextMon.Equal(wantMonUTC) {
		t.Fatalf("expected Next after Friday to be %s, got %s", wantMonUTC, nextMon)
	}

	// 2. Half-hour offset timezone (Asia/Kolkata, UTC+5:30): Next must align to local wall-clock :00!
	schedIST, err := ParseCronWithTimezone("0 */2 * * *", "Asia/Kolkata")
	if err != nil {
		t.Fatalf("ParseCronWithTimezone(Asia/Kolkata) failed: %v", err)
	}
	// 2026-12-07 03:45 UTC == 2026-12-07 09:15 IST -> next match is 10:00 IST == 04:30 UTC.
	nextIST := schedIST.Next(time.Date(2026, 12, 7, 3, 45, 0, 0, time.UTC))
	wantISTinUTC := time.Date(2026, 12, 7, 4, 30, 0, 0, time.UTC)
	if !nextIST.Equal(wantISTinUTC) {
		t.Fatalf("expected Next in Asia/Kolkata to be %s (10:00 IST), got %s", wantISTinUTC, nextIST.UTC())
	}

	// 3. Vixie DOM + DOW union semantics: "0 0 15 * 1" matches both 15th of month AND Mondays.
	schedUnion, err := ParseCron("0 0 15 * 1")
	if err != nil {
		t.Fatal(err)
	}
	if !schedUnion.Matches(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) { // Monday Dec 7
		t.Fatal("expected Monday Dec 7 to match 0 0 15 * 1")
	}
	if !schedUnion.Matches(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) { // Tuesday Dec 15
		t.Fatal("expected 15th Dec 15 to match 0 0 15 * 1")
	}
	if schedUnion.Matches(time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)) { // Wednesday Dec 16
		t.Fatal("expected Wednesday Dec 16 NOT to match 0 0 15 * 1")
	}

	// 4. Reject invalid cron expressions and invalid timezones.
	invalidCases := []struct {
		expr string
		tz   string
	}{
		{"", "UTC"},
		{"* * * *", "UTC"},
		{"* * * * * *", "UTC"},
		{"60 * * * *", "UTC"},
		{"*/0 * * * *", "UTC"},
		{"5-1 * * * *", "UTC"},
		{"* * * * *", "Mars/Olympus"},
	}
	for _, tc := range invalidCases {
		if _, badErr := ParseCronWithTimezone(tc.expr, tc.tz); !errors.Is(badErr, errcode.ErrParamInvalid) && !errors.Is(badErr, errcode.ErrParamMissing) {
			t.Errorf("ParseCronWithTimezone(%q, %q) expected invalid/missing error, got %v", tc.expr, tc.tz, badErr)
		}
	}
}

func TestCronRunnerOverlapGuardAndAgentWakeup(t *testing.T) {
	ctx := context.Background()

	// 1. Direct OverlapGuard verification.
	var guard OverlapGuard
	rel1, ok1 := guard.TryAcquire("daily_brief")
	if !ok1 {
		t.Fatal("expected first OverlapGuard acquire to succeed")
	}
	if _, ok2 := guard.TryAcquire("daily_brief"); ok2 {
		t.Fatal("expected overlapping OverlapGuard acquire on same key to be skipped")
	}
	rel1()
	rel3, ok3 := guard.TryAcquire("daily_brief")
	if !ok3 {
		t.Fatal("expected OverlapGuard acquire after release to succeed")
	}
	rel3()

	// 2. Concurrent Runner.RunOnce + RunDueCron skips overlapping execution via OverlapGuard.
	runner := NewRunner(nil, nil, nil, time.Hour)
	started := make(chan struct{})
	releaseRun := make(chan struct{})
	var runs atomic.Int32
	if err := runner.RegisterCron(CronJobSpec{
		Name:     "slow_cron",
		Schedule: "*/5 * * * *",
		Timezone: "Asia/Shanghai",
		Fn: func(_ context.Context, _ bool) (sdk.JobResult, error) {
			if runs.Add(1) == 1 {
				close(started)
				<-releaseRun
			}
			return sdk.JobResult{Changed: 1, Summary: "ran"}, nil
		},
	}); err != nil {
		t.Fatalf("RegisterCron failed: %v", err)
	}

	list := runner.List()
	if len(list) != 1 || list[0].Cron != "*/5 * * * *" || list[0].Timezone != "Asia/Shanghai" {
		t.Fatalf("unexpected cron job listing: %+v", list)
	}

	firstDone := make(chan sdk.JobResult, 1)
	go func() {
		res, _ := runner.RunOnce(ctx, "slow_cron", false)
		firstDone <- res
	}()
	<-started

	// Trigger overlapping tick via RunDueCron at a matching minute -> must be skipped by OverlapGuard!
	tickTime := time.Date(2026, 12, 7, 1, 5, 0, 0, time.UTC) // 09:05 CST
	overlapResults, err := runner.RunDueCron(ctx, tickTime, false)
	if err != nil {
		close(releaseRun)
		t.Fatalf("RunDueCron failed: %v", err)
	}
	if len(overlapResults) != 1 || !strings.Contains(overlapResults[0].Summary, "skipped") || runs.Load() != 1 {
		close(releaseRun)
		t.Fatalf("expected overlapping cron run skipped by OverlapGuard, got results=%+v runs=%d", overlapResults, runs.Load())
	}

	// Same minute invoked again is also deduplicated by minute watermark.
	dupResults, err := runner.RunDueCron(ctx, tickTime.Add(20*time.Second), false)
	if err != nil || len(dupResults) != 0 {
		close(releaseRun)
		t.Fatalf("expected duplicate trigger in same minute to be skipped, got %+v err=%v", dupResults, err)
	}

	close(releaseRun)
	<-firstDone

	// 3. NewAgentWakeupCronSpec wakes local agent on matching minute.
	var wokenEvents []sdk.Event
	wakeSpec := NewAgentWakeupCronSpec("morning_brief", "3 9 * * *", "UTC", "assistant", "Summarize daily inbox", "cron", "th-cron", func(_ context.Context, ev sdk.Event) error {
		wokenEvents = append(wokenEvents, ev)
		return nil
	})
	if err := runner.RegisterCron(wakeSpec); err != nil {
		t.Fatalf("RegisterCron(wakeSpec) failed: %v", err)
	}
	wakeResults, err := runner.RunDueCron(ctx, time.Date(2026, 12, 7, 9, 3, 0, 0, time.UTC), false)
	if err != nil || len(wakeResults) != 1 || wakeResults[0].Changed != 1 {
		t.Fatalf("expected morning_brief wakeup run, got %+v err=%v", wakeResults, err)
	}
	if len(wokenEvents) != 1 || wokenEvents[0].Metadata["target_agent"] != "assistant" || wokenEvents[0].Text != "Summarize daily inbox" {
		t.Fatalf("unexpected woken agent event: %+v", wokenEvents)
	}
}

func TestSchedulerRunsL2JobPlugin(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	jobDir := filepath.Join(pluginsDir, "l2-sync-job")
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"result\":{\"checked\":4,\"changed\":2,\"summary\":\"l2 sync completed\"}}\\n'\n"
	if err := os.WriteFile(filepath.Join(jobDir, "job.sh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := "api_version: xtwin.io/v1alpha1\nname: l2-sync-job\nversion: 0.1.0\nkind: job\ntransport: stdio\ncommand: [\"sh\", \"job.sh\"]\ninterval: 90s\n"
	if err := os.WriteFile(filepath.Join(jobDir, "plugin.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := pluginhost.Load(&config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}

	runner := NewRunner(st, nil, nil, time.Hour)
	runner.RegisterHostJobs(host)

	listed := runner.List()
	if len(listed) != 1 || listed[0].Name != "l2-sync-job" || listed[0].Interval != "1m30s" {
		t.Fatalf("expected l2-sync-job listed with 1m30s interval, got %+v", listed)
	}

	res, err := runner.RunOnce(ctx, "l2-sync-job", false)
	if err != nil {
		t.Fatalf("RunOnce(l2-sync-job) failed: %v", err)
	}
	if res.Checked != 4 || res.Changed != 2 || res.Summary != "l2 sync completed" {
		t.Fatalf("unexpected L2 job result: %+v", res)
	}
	cursors, err := st.ListCursors(ctx)
	if err != nil {
		t.Fatalf("ListCursors failed: %v", err)
	}
	foundCursor := false
	for _, cur := range cursors {
		if cur.Key == "job:l2-sync-job" && cur.CursorTime != "" {
			foundCursor = true
			break
		}
	}
	if !foundCursor {
		t.Fatalf("expected sync cursor advanced for job:l2-sync-job, got %+v", cursors)
	}
}

func TestDeferredReplayerJob_RateLimitNotBeforeBackoffAndRecovery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "RL", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var aiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := aiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "cmpl-rl-ok",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "rate limit cleared"}}},
			"usage":   map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
	}))
	defer srv.Close()

	streamFalse := false
	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Timeout: "5s",
			Stream:  &streamFalse,
		},
		Outbox: config.OutboxConfig{DedupTTL: "24h", DeferredMaxItems: 200},
	}

	reg := sdk.NewRegistry()
	reg.RegisterExecutor(builtin.NewOpenAIExecutor(cfg))
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	evJSON, _ := json.Marshal(sdk.Event{
		ID:      "ev-rl-1",
		Channel: "cli",
		ActorID: "user-1",
		Kind:    "message",
		Text:    "retry after rate limit",
	})
	def, _, err := st.EnqueueDeferredEvent(ctx, "cli", "ext-rl-1", string(evJSON), "HTTP 429", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}

	var (
		replyMu   sync.Mutex
		lastReply string
	)
	job := NewDeferredReplayerJob(cfg, st, host, func(runCtx context.Context, ev sdk.Event) error {
		res, hErr := eng.HandleEvent(runCtx, ev)
		if hErr == nil {
			replyMu.Lock()
			lastReply = res.Reply
			replyMu.Unlock()
		}
		return hErr
	})
	runner := NewRunner(st, nil, nil, time.Hour)
	runner.Register(job)

	// Attempt 1: 429 with Retry-After: 1 -> sets not_before_at in the future.
	res1, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce attempt 1 failed: %v", err)
	}
	if res1.Checked != 1 || res1.Changed != 0 || aiCalls.Load() != 1 {
		t.Fatalf("expected 1 checked, 0 changed, 1 AI call on rate limit, got res=%+v calls=%d", res1, aiCalls.Load())
	}

	// Immediate second run MUST NOT replay early while not_before_at is in the future!
	resEarly, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce early check failed: %v", err)
	}
	if resEarly.Checked != 0 || resEarly.Changed != 0 || aiCalls.Load() != 1 {
		t.Fatalf("expected future not_before_at event NOT replayed early, got res=%+v calls=%d", resEarly, aiCalls.Load())
	}

	trace, traceErr := st.TraceWhy(ctx, def.ID)
	if traceErr != nil || len(trace.DeferredEvents) != 1 {
		t.Fatalf("TraceWhy(%s) failed: trace=%+v err=%v", def.ID, trace, traceErr)
	}
	storedNotBefore := trace.DeferredEvents[0].NotBeforeAt
	nbTime, parseErr := time.Parse(time.RFC3339, storedNotBefore)
	if parseErr != nil {
		t.Fatalf("expected valid RFC3339 not_before_at, got %q err=%v", storedNotBefore, parseErr)
	}

	// Wait until wall clock reaches stored not_before_at, then replay succeeds.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().UTC().Before(nbTime) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for not_before_at=%s", storedNotBefore)
		}
		time.Sleep(50 * time.Millisecond)
	}

	resRecover, err := runner.RunOnce(ctx, JobDeferredReplayer, false)
	if err != nil {
		t.Fatalf("RunOnce recovery failed: %v", err)
	}
	replyMu.Lock()
	gotReply := lastReply
	replyMu.Unlock()
	if resRecover.Checked != 1 || resRecover.Changed != 1 || aiCalls.Load() != 2 || gotReply != "rate limit cleared" {
		t.Fatalf("expected replay after not_before_at elapsed, got res=%+v calls=%d reply=%q", resRecover, aiCalls.Load(), gotReply)
	}
	pendingAfter, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("expected 0 pending deferred events after recovery, got %+v err=%v", pendingAfter, err)
	}
}

func TestEngineOpenAIFallbackUsageLogsAttribution(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "FB", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"primary down"}}`))
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "cmpl-fb-usage",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "answered by fallback"}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 500, "total_tokens": 1500},
		})
	}))
	defer fallbackSrv.Close()

	streamFalse := false
	cfg := &config.Config{
		Identity: config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "expensive-primary",
			BaseURL: primarySrv.URL,
			Stream:  &streamFalse,
			Fallbacks: []config.ExecutorFallbackConfig{
				{Name: "cheap-backup", BaseURL: fallbackSrv.URL, Model: "cheap-fallback"},
			},
		},
		Budget: config.BudgetConfig{
			Pricing: map[string]config.ModelPricing{
				"expensive-primary": {InputPer1M: 100.0, OutputPer1M: 200.0},
				"cheap-fallback":    {InputPer1M: 1.0, OutputPer1M: 2.0},
			},
		},
		Outbox: config.OutboxConfig{DedupTTL: "24h", DeferredMaxItems: 200},
	}

	reg := sdk.NewRegistry()
	reg.RegisterExecutor(builtin.NewOpenAIExecutorWithSessions(cfg, nil, st))
	host, err := pluginhost.Load(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-usage-fb-1",
		Channel: "cli",
		ActorID: "owner-1",
		Kind:    "message",
		Text:    "hello fallback",
	})
	if err != nil || res.Reply != "answered by fallback" {
		t.Fatalf("HandleEvent failed: res=%+v err=%v", res, err)
	}

	profiles, err := st.AgentUsageProfiles(ctx, "")
	if err != nil || len(profiles) != 1 {
		t.Fatalf("expected 1 agent usage profile, got %+v err=%v", profiles, err)
	}
	// 1000 input @ $1/1M ($0.001) + 500 output @ $2/1M ($0.001) = $0.002 (NOT expensive-primary's $0.20).
	if profiles[0].PrimaryModel != "cheap-fallback" || profiles[0].ActualCostUSD != 0.002 {
		t.Fatalf("expected usage_logs attributed to cheap-fallback ($0.002), got %+v", profiles[0])
	}
}

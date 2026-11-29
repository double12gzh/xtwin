package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func execCLITestSQL(t *testing.T, dbPath, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("execCLITestSQL(%q) failed: %v", query, err)
	}
}

func TestEffectDeferredAndReliabilityJobsCLI(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "rel-twin")

	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	// Verify job list exposes both M1.3 jobs.
	jobListOut, err := runCLIForTest(t, "job", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("job list failed: %v\nout=%s", err, jobListOut)
	}
	if !strings.Contains(jobListOut, "deferred_replayer") || !strings.Contains(jobListOut, "data_retention_pruner") {
		t.Fatalf("expected deferred_replayer and data_retention_pruner in job list:\n%s", jobListOut)
	}

	cfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := st.DBPath()

	// Seed effects: 1 unknown, 1 running, 1 old succeeded, 1 old unknown.
	effUnk, _, err := st.ReserveEffect(ctx, "reply", "cli-unk-1", `{"msg":"hi"}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effUnk.ID, store.EffectStatusUnknown, `{}`); err != nil {
		t.Fatal(err)
	}
	effRun, _, err := st.ReserveEffect(ctx, "reply", "cli-run-1", `{"msg":"run"}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	effOldSucc, _, err := st.ReserveEffect(ctx, "reply", "cli-old-succ", `{}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, effOldSucc.ID, store.EffectStatusSucceeded, `{}`); err != nil {
		t.Fatal(err)
	}

	// Seed deferred events (out-of-order timestamps to check FIFO).
	def2, _, err := st.EnqueueDeferredEvent(ctx, "cli", "def-ext-2", `{"text":"second cli msg"}`, "outage", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	def1, _, err := st.EnqueueDeferredEvent(ctx, "cli", "def-ext-1", `{"text":"first cli msg"}`, "outage", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	defExp, _, err := st.EnqueueDeferredEvent(ctx, "cli", "def-ext-exp", `{"text":"expired"}`, "outage", time.Hour, 200)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordInboundDedup(ctx, "cli", "dedup-exp", "accepted", time.Hour); err != nil {
		t.Fatal(err)
	}
	// Close store before running CLI subcommands (single-writer SQLite lock discipline).
	_ = st.Close()

	now := time.Now().UTC()
	execCLITestSQL(t, dbPath, `UPDATE deferred_events SET created_at = ? WHERE id = ?`, now.Add(-15*time.Minute).Format(time.RFC3339), def1.ID)
	execCLITestSQL(t, dbPath, `UPDATE deferred_events SET created_at = ? WHERE id = ?`, now.Add(-5*time.Minute).Format(time.RFC3339), def2.ID)
	execCLITestSQL(t, dbPath, `UPDATE deferred_events SET expires_at = ? WHERE id = ?`, now.Add(-1*time.Minute).Format(time.RFC3339), defExp.ID)
	execCLITestSQL(t, dbPath, `UPDATE inbound_dedup SET expires_at = ? WHERE event_id = 'dedup-exp'`, now.Add(-1*time.Minute).Format(time.RFC3339))
	execCLITestSQL(t, dbPath, `UPDATE effects SET updated_at = ? WHERE id IN (?, ?)`, now.Add(-45*24*time.Hour).Format(time.RFC3339), effOldSucc.ID, effRun.ID)

	// 1. effect list --status uncertain
	uncOut, err := runCLIForTest(t, "effect", "list", "--workspace", ws, "--status", "uncertain")
	if err != nil {
		t.Fatalf("effect list uncertain failed: %v\nout=%s", err, uncOut)
	}
	var uncObj struct {
		OK    bool           `json:"ok"`
		Count int            `json:"count"`
		Items []store.Effect `json:"items"`
	}
	if err := json.Unmarshal([]byte(uncOut), &uncObj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, uncOut)
	}
	if !uncObj.OK || uncObj.Count != 2 {
		t.Fatalf("expected 2 uncertain effects, got %#v", uncObj)
	}

	// 2. effect list --status all
	allOut, err := runCLIForTest(t, "effect", "list", "--workspace", ws, "--status", "all")
	if err != nil {
		t.Fatalf("effect list all failed: %v\nout=%s", err, allOut)
	}
	var allObj struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
	}
	if err := json.Unmarshal([]byte(allOut), &allObj); err != nil || !allObj.OK || allObj.Count != 3 {
		t.Fatalf("expected 3 total effects, got %#v err=%v", allObj, err)
	}

	// 3. effect list --status invalid_filter -> ErrParamInvalid (1002)
	_, err = runCLIForTest(t, "effect", "list", "--workspace", ws, "--status", "invalid_filter")
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid_filter, got %v", err)
	}

	// 4. effect reconcile validation failures
	if _, err := runCLIForTest(t, "effect", "reconcile", effUnk.ID, "--workspace", ws, "--to", "succeeded", "--evidence", "   "); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty evidence, got %v", err)
	}
	if _, err := runCLIForTest(t, "effect", "reconcile", effUnk.ID, "--workspace", ws, "--to", "bogus", "--evidence", "ok"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid --to, got %v", err)
	}

	// 5. effect reconcile valid + secret redaction + audit_logs
	recOut, err := runCLIForTest(t, "effect", "reconcile", effUnk.ID, "--workspace", ws, "--to", "succeeded", "--evidence", "verified token=secret_abc_123")
	if err != nil {
		t.Fatalf("effect reconcile failed: %v\nout=%s", err, recOut)
	}
	var recObj struct {
		OK     bool         `json:"ok"`
		Effect store.Effect `json:"effect"`
	}
	if err := json.Unmarshal([]byte(recOut), &recObj); err != nil || !recObj.OK {
		t.Fatalf("invalid reconcile JSON: %v\nout=%s", err, recOut)
	}
	if recObj.Effect.Status != store.EffectStatusSucceeded || strings.Contains(recObj.Effect.ReconcileEvidence, "secret_abc_123") {
		t.Fatalf("expected succeeded and redacted evidence, got %#v", recObj.Effect)
	}
	if recObj.Effect.ReconciledBy != "cli-operator" {
		t.Fatalf("expected default actor cli-operator, got %q", recObj.Effect.ReconciledBy)
	}

	// Re-reconciling terminal effect must fail with ErrParamInvalid.
	if _, err := runCLIForTest(t, "effect", "reconcile", effUnk.ID, "--workspace", ws, "--to", "dropped", "--evidence", "retry"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on terminal effect, got %v", err)
	}

	auditOut, err := runCLIForTest(t, "audit", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("audit list failed: %v", err)
	}
	if !strings.Contains(auditOut, "effect.reconcile") || !strings.Contains(auditOut, effUnk.ID) {
		t.Fatalf("expected audit log for effect.reconcile targeting %s, got:\n%s", effUnk.ID, auditOut)
	}

	// 6. deferred list -> FIFO order (def1 before def2), expired excluded.
	defListOut, err := runCLIForTest(t, "deferred", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("deferred list failed: %v\nout=%s", err, defListOut)
	}
	var defListObj struct {
		OK    bool                  `json:"ok"`
		Count int                   `json:"count"`
		Items []store.DeferredEvent `json:"items"`
	}
	if err := json.Unmarshal([]byte(defListOut), &defListObj); err != nil || !defListObj.OK || defListObj.Count != 2 {
		t.Fatalf("expected 2 pending deferred items, got %#v err=%v", defListObj, err)
	}
	if defListObj.Items[0].ID != def1.ID || defListObj.Items[1].ID != def2.ID {
		t.Fatalf("expected FIFO order [%s, %s], got [%s, %s]", def1.ID, def2.ID, defListObj.Items[0].ID, defListObj.Items[1].ID)
	}

	// 7. deferred replay --dry-run leaves items untouched.
	dryReplayOut, err := runCLIForTest(t, "deferred", "replay", "--workspace", ws, "--dry-run")
	if err != nil {
		t.Fatalf("deferred replay --dry-run failed: %v\nout=%s", err, dryReplayOut)
	}
	var dryReplayObj struct {
		OK       bool `json:"ok"`
		DryRun   bool `json:"dry_run"`
		Checked  int  `json:"checked"`
		Replayed int  `json:"replayed"`
	}
	if err := json.Unmarshal([]byte(dryReplayOut), &dryReplayObj); err != nil || !dryReplayObj.OK || !dryReplayObj.DryRun || dryReplayObj.Replayed != 2 {
		t.Fatalf("unexpected dry-run replay JSON: %#v err=%v", dryReplayObj, err)
	}

	// 8. deferred replay (live) replays both and empties queue.
	liveReplayOut, err := runCLIForTest(t, "deferred", "replay", "--workspace", ws)
	if err != nil {
		t.Fatalf("deferred replay failed: %v\nout=%s", err, liveReplayOut)
	}
	var liveReplayObj struct {
		OK       bool `json:"ok"`
		DryRun   bool `json:"dry_run"`
		Checked  int  `json:"checked"`
		Replayed int  `json:"replayed"`
	}
	if err := json.Unmarshal([]byte(liveReplayOut), &liveReplayObj); err != nil || !liveReplayObj.OK || liveReplayObj.DryRun || liveReplayObj.Replayed != 2 {
		t.Fatalf("unexpected live replay JSON: %#v err=%v", liveReplayObj, err)
	}

	defListAfterOut, err := runCLIForTest(t, "deferred", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("deferred list after replay failed: %v", err)
	}
	if !strings.Contains(defListAfterOut, `"count":0`) && !strings.Contains(defListAfterOut, `"count": 0`) {
		t.Fatalf("expected 0 pending deferred items after replay, got:\n%s", defListAfterOut)
	}

	// 9. job run data_retention_pruner deletes old terminal effects, expired dedup, expired deferred, while keeping running effect.
	pruneOut, err := runCLIForTest(t, "job", "run", "data_retention_pruner", "--workspace", ws)
	if err != nil {
		t.Fatalf("job run data_retention_pruner failed: %v\nout=%s", err, pruneOut)
	}
	if !strings.Contains(pruneOut, `"changed": 3`) && !strings.Contains(pruneOut, `"changed":3`) {
		t.Fatalf("expected 3 pruned items (1 dedup + 1 expired deferred + 1 old succeeded), got:\n%s", pruneOut)
	}

	// Verify old running effect survived pruning.
	runListOut, err := runCLIForTest(t, "effect", "list", "--workspace", ws, "--status", "running")
	if err != nil {
		t.Fatalf("effect list running failed: %v", err)
	}
	if !strings.Contains(runListOut, effRun.ID) {
		t.Fatalf("expected running effect %s to survive pruning, got:\n%s", effRun.ID, runListOut)
	}
}

//go:build e2e

package e2e_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBatch5BlackBoxGovernanceWhyBackupScheduleAndCostRecommend(t *testing.T) {
	t.Parallel()
	e := newInitializedSoloEnv(t)

	repoDir := filepath.Join(e.wsDir, "repos", "order-api")
	if err := os.MkdirAll(filepath.Join(repoDir, "internal", "svc"), 0o750); err != nil {
		t.Fatal(err)
	}
	e.writeFile(t, "repos/order-api/internal/svc/live.go", "package svc\n")
	e.writeFile(t, "agents/fragments/shared-policy.md", "Never log raw credentials or customer tokens.")
	e.writeFile(t, "agents/assistant/SOUL.md", "You are ops-assistant.\n\n{{fragment:shared-policy}}\n")

	e.writeFile(t, "vault/01-Notes/legacy-sop.md", "---\ntitle: Legacy Order SOP\nstatus: published\nsummary: Legacy runbook before v2 migration.\ntags:\n  - ops\ncode_refs:\n  - internal/svc/deleted.go\n---\n\nCheck `internal/svc/deleted.go` for order retries.\n")
	e.writeFile(t, "vault/01-Notes/v2-sop.md", "---\ntitle: V2 Order SOP\nstatus: published\nsummary: Active runbook for order-api v2.\ntags:\n  - ops\ncode_refs:\n  - internal/svc/live.go\n---\n\nCheck `internal/svc/live.go` for order retries.\n")
	e.writeFile(t, "vault/01-Notes/overview.md", "---\ntitle: Overview\nstatus: published\nsummary: Links to order SOP.\n---\n\nFollow [[01-Notes/legacy-sop]] during incidents.\n")

	e.writeConfig(t, `version: "1"
preset: team
workspace:
  name: batch5-e2e
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - ops-owner
admission:
  enabled: true
roles:
  default: assistant
agents:
  assistant:
    description: Operations assistant
    route_prefix: /ask
    soul_file: agents/assistant/SOUL.md
    model: pro-flagship
repos:
  order-api:
    path: repos/order-api
executor:
  type: echo
  model: pro-flagship
  max_system_prompt_chars: 40
knowledge:
  enabled: true
  auto_curate_on_close: true
  vaults:
    - id: default
      mode: local
      root_path: vault
budget:
  monthly_limit_usd: 100
  pricing:
    pro-flagship:
      input_per_1m: 15.0
      output_per_1m: 75.0
      cache_read_per_1m: 1.5
      cache_write_per_1m: 18.75
    lite-fast:
      input_per_1m: 0.5
      output_per_1m: 2.0
      cache_read_per_1m: 0.05
      cache_write_per_1m: 0.6
`)

	// 1. Task 14: kb sync, kb lint (code_drift), kb search (0.7 demotion + banner), kb index, kb supersede, kb graduate -> L1 pack!
	assertJSONOK(t, e.runCLI(t, "kb", "sync"))

	lintRes := e.runCLI(t, "kb", "lint")
	assertJSONOK(t, lintRes)
	if !strings.Contains(lintRes.Stdout, `"code_drift"`) || !strings.Contains(lintRes.Stdout, "internal/svc/deleted.go") {
		t.Fatalf("expected code_drift in kb lint output, got:\n%s", lintRes.Stdout)
	}

	searchRes := e.runCLI(t, "kb", "search", "order retries")
	assertJSONOK(t, searchRes)
	if !strings.Contains(searchRes.Stdout, "Referenced code paths changed; verify current source") {
		t.Fatalf("expected code-drift banner in kb search output, got:\n%s", searchRes.Stdout)
	}

	idxRes := e.runCLI(t, "kb", "index")
	assertJSONOK(t, idxRes)
	idxContent := e.readFile(t, "vault/_index.md")
	if !strings.Contains(idxContent, "[[01-Notes/v2-sop.md]]") {
		t.Fatalf("expected compact _index.md catalog entry, got:\n%s", idxContent)
	}

	supRes := e.runCLI(t, "kb", "supersede", "01-Notes/legacy-sop.md", "--by", "01-Notes/v2-sop.md")
	assertJSONOK(t, supRes)
	if !strings.Contains(e.readFile(t, "vault/01-Notes/overview.md"), "[[01-Notes/v2-sop]]") {
		t.Fatalf("expected wikilink in overview.md rewritten to v2-sop, got:\n%s", e.readFile(t, "vault/01-Notes/overview.md"))
	}

	gradRes := e.runCLI(t, "kb", "graduate", "--note", "01-Notes/v2-sop.md", "--min-hits", "1")
	assertJSONOK(t, gradRes)
	queuedSlice, _ := gradRes.RawJSON["queued"].([]any)
	if len(queuedSlice) != 1 {
		t.Fatalf("expected 1 queued graduation candidate, got:\n%s", gradRes.Stdout)
	}
	qMap, _ := queuedSlice[0].(map[string]any)
	gradAprID, _ := qMap["approval_id"].(string)
	packSlug, _ := qMap["pack_slug"].(string)

	aprRes := e.runCLI(t, "approval", "approve", gradAprID, "--actor", "ops-owner")
	assertJSONOK(t, aprRes)
	if _, err := os.Stat(filepath.Join(e.wsDir, "plugins", packSlug, "SKILL.md")); err != nil {
		t.Fatalf("expected graduated SKILL.md on disk: %v", err)
	}

	// 2. Task 15: xtwin why <approval_id> & xtwin route eval --cases
	whyRes := e.runCLI(t, "why", gradAprID)
	assertJSONOK(t, whyRes)
	if !strings.Contains(whyRes.Stdout, `"kb.graduate"`) || !strings.Contains(whyRes.Stdout, `"timeline"`) {
		t.Fatalf("expected kb.graduate in xtwin why timeline, got:\n%s", whyRes.Stdout)
	}

	e.writeFile(t, "cases.json", `[
  {"id":"c1","channel":"feishu","chat_type":"group","actor_id":"u1","text":"/ask check order-api","expected_allowed":true,"expected_agent":"assistant"},
  {"id":"c2","channel":"feishu","chat_type":"group","actor_id":"u1","text":"ok","expected_allowed":false}
]`)
	evalRes := e.runCLI(t, "route", "eval", "--cases", filepath.Join(e.wsDir, "cases.json"))
	assertJSONOK(t, evalRes)
	if evalRes.RawJSON["pass_rate"] != float64(1) {
		t.Fatalf("expected pass_rate=1 on route eval, got:\n%s", evalRes.Stdout)
	}

	// 3. Task 17: job schedule, scheduled, cancel, and run scheduled_actions
	schCancelRes := e.runCLI(t, "job", "schedule", "--at", "+2h", "--agent", "assistant", "--prompt", "Cancel this check")
	assertJSONOK(t, schCancelRes)
	cancelAct, _ := schCancelRes.RawJSON["action"].(map[string]any)
	cancelID, _ := cancelAct["id"].(string)
	assertJSONOK(t, e.runCLI(t, "job", "cancel", cancelID))

	dueRFC := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339)
	schDueRes := e.runCLI(t, "job", "schedule", "--at", dueRFC, "--agent", "assistant", "--prompt", "Verify v2 metrics")
	assertJSONOK(t, schDueRes)
	assertJSONOK(t, e.runCLI(t, "job", "run", "scheduled_actions"))

	listConsumed := e.runCLI(t, "job", "scheduled", "--status", "consumed")
	assertJSONOK(t, listConsumed)
	if listConsumed.RawJSON["count"] != float64(1) {
		t.Fatalf("expected 1 consumed scheduled action, got:\n%s", listConsumed.Stdout)
	}

	// 4. Task 18: doctor prompt_budget warning (max_system_prompt_chars=40 with expanded SOUL.md + graduated SKILL.md) & usage recommend
	docRes := e.runCLI(t, "doctor")
	if docRes.ExitCode != 0 || !strings.Contains(docRes.Stdout, `"prompt_budget"`) {
		t.Fatalf("expected exit 0 doctor output containing prompt_budget check, got code=%d out=%s", docRes.ExitCode, docRes.Stdout)
	}

	db := e.openDB(t)
	_, err := db.Exec(`INSERT INTO usage_logs (request_id, actor, agent_name, executor, model, prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens, cost_usd, created_at)
		VALUES ('req-u1', 'ops-owner', 'assistant', 'openai', 'pro-flagship', 20000, 1000, 15000, 0, 21000, 0.1725, '2026-10-10T10:00:00Z')`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	recRes := e.runCLI(t, "usage", "recommend", "--month", "2026-10")
	assertJSONOK(t, recRes)
	if !strings.Contains(recRes.Stdout, `"lite-fast"`) {
		t.Fatalf("expected lite-fast Pareto recommendation, got:\n%s", recRes.Stdout)
	}

	// 5. Task 16: store backup -> corrupt SQLite file -> exit code 3 + .corrupt.<unix> snapshot -> store restore!
	bkpRes := e.runCLI(t, "store", "backup")
	assertJSONOK(t, bkpRes)
	bkpMap, _ := bkpRes.RawJSON["backup"].(map[string]any)
	bkpPath, _ := bkpMap["backup_path"].(string)

	dbPath := filepath.Join(e.wsDir, "data", "xtwin.db")
	if err := os.WriteFile(dbPath, []byte("CORRUPTED_SQLITE_FILE_HEADER_FOR_E2E_TEST"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptRes := e.runCLI(t, "task", "list")
	if corruptRes.ExitCode != 3 {
		t.Fatalf("expected exit code 3 on corrupt SQLite file, got code=%d stdout=%s stderr=%s", corruptRes.ExitCode, corruptRes.Stdout, corruptRes.Stderr)
	}
	entries, _ := os.ReadDir(filepath.Join(e.wsDir, "data"))
	foundSnap := false
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "xtwin.db.corrupt.") {
			foundSnap = true
		}
	}
	if !foundSnap {
		t.Fatal("expected xtwin.db.corrupt.<unix> forensic snapshot in data/")
	}

	restoreRes := e.runCLI(t, "store", "restore", bkpPath)
	assertJSONOK(t, restoreRes)
	assertJSONOK(t, e.runCLI(t, "task", "list"))
}

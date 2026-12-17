package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLISyncPlanApplyAndVerifyDrift(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
executor:
  type: echo
executors:
  multica:
    enabled: true
    cli_bin: /nonexistent/multica
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are Triage.\n{{fragment:rule}}")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "rule.md"), "Always cite logs.")
	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), `version: "1"
target_plugin: multica
projects:
  - key: ops
    display_name: Ops Project
agents:
  - role_key: triage
    display_name: Ops Triage
    skills: []
autopilots: []
`)

	planOut, err := runCLIForTest(t, "sync", "plan", "--workspace", ws)
	if err != nil || !strings.Contains(planOut, `"Ops Triage"`) || !strings.Contains(planOut, `"instructions_sha256"`) {
		t.Fatalf("xtwin sync plan failed: err=%v out=%s", err, planOut)
	}

	applyOut, err := runCLIForTest(t, "sync", "apply", "--workspace", ws)
	if err != nil || !strings.Contains(applyOut, `"dry-run"`) {
		t.Fatalf("xtwin sync apply dry-run failed: err=%v out=%s", err, applyOut)
	}

	vdOut, err := runCLIForTest(t, "sync", "verify-drift", "--workspace", ws)
	if err != nil || !strings.Contains(vdOut, `"drift_count": 0`) {
		t.Fatalf("xtwin sync verify-drift failed: err=%v out=%s", err, vdOut)
	}

	// Drifted SSOT exits non-zero while printing structured report with ok=false.
	if err := os.WriteFile(filepath.Join(ws, "agents", "triage", "SOUL.md"), []byte("Bad {{UNRESOLVED}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	failOut, err := runCLIForTest(t, "sync", "verify-drift", "--workspace", ws)
	if err == nil {
		t.Fatal("expected verify-drift to fail when SSOT has unexpanded placeholder")
	}
	if !strings.Contains(failOut, `"ok": false`) || !strings.Contains(failOut, `"drift_count"`) {
		t.Fatalf("expected structured ok=false JSON with drift_count on failure, got: %s", failOut)
	}
}

func TestCLISyncVerifyDriftWithConfigIncludes(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
includes:
  - config.d/agents.yaml
roles:
  default: triage
executor:
  type: echo
executors:
  multica:
    enabled: true
    cli_bin: /nonexistent/multica
`)
	mustWriteWSFile(t, filepath.Join(ws, "config.d", "agents.yaml"), `agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are Triage.\n{{fragment:rule}}")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "rule.md"), "Always cite logs.")
	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), `version: "1"
target_plugin: multica
projects:
  - key: ops
    display_name: Ops Project
agents:
  - role_key: triage
    display_name: Ops Triage
    skills: []
autopilots: []
`)

	vdOut, err := runCLIForTest(t, "sync", "verify-drift", "--workspace", ws)
	if err != nil {
		t.Fatalf("xtwin sync verify-drift with includes failed: err=%v out=%s", err, vdOut)
	}
	if !strings.Contains(vdOut, `"ok": true`) || !strings.Contains(vdOut, `"drift_count": 0`) {
		t.Fatalf("expected ok=true and drift_count=0 in output: %s", vdOut)
	}
}

func TestCLISyncResolvesTargetByManifestPlugin(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
executor:
  type: echo
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are Triage.")
	manifest := func(target string) string {
		return "version: \"1\"\n" + target + "agents:\n  - role_key: triage\n"
	}

	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), manifest(""))
	if out, err := runCLIForTest(t, "sync", "plan", "--workspace", ws); err == nil || !strings.Contains(err.Error()+out, "target_plugin") {
		t.Fatalf("expected target_plugin required error, got err=%v out=%s", err, out)
	}

	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), manifest("target_plugin: multica\n"))
	if out, err := runCLIForTest(t, "sync", "plan", "--workspace", ws); err == nil || !strings.Contains(err.Error()+out, "not mounted") {
		t.Fatalf("expected unmounted target error (no silent multica fallback), got err=%v out=%s", err, out)
	}

	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), manifest("target_plugin: echo\n"))
	if out, err := runCLIForTest(t, "sync", "verify-drift", "--workspace", ws); err == nil || !strings.Contains(err.Error()+out, "does not implement sdk.SyncTarget") {
		t.Fatalf("expected non-sync plugin error, got err=%v out=%s", err, out)
	}
}

func TestCLISyncApplyDryRunReportsUnsupported(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
executor:
  type: echo
executors:
  multica:
    enabled: true
    cli_bin: /nonexistent/multica
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are Triage.")
	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), `version: "1"
target_plugin: multica
workspace_settings:
  co_authored_by_enabled: true
agents:
  - role_key: triage
`)
	out, err := runCLIForTest(t, "sync", "apply", "--workspace", ws, "--skip-unsupported")
	if err != nil || !strings.Contains(out, `"workspace_settings.co_authored_by_enabled"`) || !strings.Contains(out, `"dry-run"`) {
		t.Fatalf("expected dry-run listing readable unsupported setting, got err=%v out=%s", err, out)
	}
	planOut, err := runCLIForTest(t, "sync", "plan", "--workspace", ws)
	if err != nil || !strings.Contains(planOut, `"unsupported"`) || !strings.Contains(planOut, `"readable": true`) {
		t.Fatalf("expected plan to list unsupported fields, got err=%v out=%s", err, planOut)
	}
}

func TestCLIForgeIssueCommands(t *testing.T) {
	ws := t.TempDir()
	remoteCreates := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 5, "title": "Existing bug", "state": "open", "html_url": "https://git.example/acme/demo/issues/5"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/issues":
			remoteCreates++
			var req map[string]any
			_ = json.Unmarshal(bodyBytes, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 6, "title": req["title"], "state": "open", "html_url": "https://git.example/acme/demo/issues/6",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "title": "Existing bug", "state": "open"})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/issues/5/comments":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 99})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/demo/issues/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 5, "title": "Existing bug", "state": "closed"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_GH_TOK", "ghp_testtoken_123456")
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: ops
agents:
  ops:
    soul_file: ./agents/ops/SOUL.md
repos:
  demo:
    forge: github
    api_base: `+srv.URL+`
    owner: acme
    repo: demo
    token_env: TEST_GH_TOK
executor:
  type: echo
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "ops", "SOUL.md"), "Ops.")

	// 1. --dry-run create
	dryOut, err := runCLIForTest(t, "forge", "issue", "create", "--workspace", ws, "--repo", "demo", "--title", "Outage X", "--idempotency-key", "outage-x", "--dry-run")
	if err != nil || !strings.Contains(dryOut, `"dry_run": true`) {
		t.Fatalf("dry-run create failed: err=%v out=%s", err, dryOut)
	}

	// 2. Live create + local idempotent replay hits DB cache (remoteCreates stays 1).
	out1, err := runCLIForTest(t, "forge", "issue", "create", "--workspace", ws, "--repo", "demo", "--title", "Outage X", "--idempotency-key", "outage-x", "--task-id", "T-1")
	if err != nil || !strings.Contains(out1, `"number": 6`) {
		t.Fatalf("issue create 1 failed: err=%v out=%s", err, out1)
	}
	out2, err := runCLIForTest(t, "forge", "issue", "create", "--workspace", ws, "--repo", "demo", "--title", "Outage X", "--idempotency-key", "outage-x")
	if err != nil || !strings.Contains(out2, `"reused": true`) || remoteCreates != 1 {
		t.Fatalf("expected idempotent replay without second POST: err=%v creates=%d out=%s", err, remoteCreates, out2)
	}

	// 3. list, get, comment, close
	if listOut, err := runCLIForTest(t, "forge", "issue", "list", "--workspace", ws, "--repo", "demo"); err != nil || !strings.Contains(listOut, `"Existing bug"`) {
		t.Fatalf("issue list failed: err=%v out=%s", err, listOut)
	}
	if getOut, err := runCLIForTest(t, "forge", "issue", "get", "--workspace", ws, "--repo", "demo", "--number", "5"); err != nil || !strings.Contains(getOut, `"number": 5`) {
		t.Fatalf("issue get failed: err=%v out=%s", err, getOut)
	}
	if _, err := runCLIForTest(t, "forge", "issue", "comment", "--workspace", ws, "--repo", "demo", "--number", "5", "--body", "Checked"); err != nil {
		t.Fatalf("issue comment failed: %v", err)
	}
	if closeOut, err := runCLIForTest(t, "forge", "issue", "close", "--workspace", ws, "--repo", "demo", "--number", "5"); err != nil || !strings.Contains(closeOut, `"closed"`) {
		t.Fatalf("issue close failed: err=%v out=%s", err, closeOut)
	}
}

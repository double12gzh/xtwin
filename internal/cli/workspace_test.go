package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestWorkspaceVerifyPassesOnPresetsAndValidNestedWorkspace(t *testing.T) {
	for _, preset := range []string{"solo", "team"} {
		t.Run("preset_"+preset, func(t *testing.T) {
			ws := filepath.Join("..", "..", "presets", preset)
			out, err := runCLIForTest(t, "workspace", "verify", "--workspace", ws)
			if err != nil {
				t.Fatalf("expected preset %s to verify cleanly, got err=%v\nout=%s", preset, err, out)
			}
			var obj map[string]any
			if jErr := json.Unmarshal([]byte(out), &obj); jErr != nil {
				t.Fatalf("invalid JSON output: %v\nout=%s", jErr, out)
			}
			if obj["ok"] != true || obj["violation_count"] != float64(0) {
				t.Fatalf("unexpected verify payload for %s: %#v", preset, obj)
			}
		})
	}
	t.Run("init_rd_team", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "rd-team-ws")
		if initOut, initErr := runCLIForTest(t, "init", "--preset", "rd-team", "--dir", ws); initErr != nil {
			t.Fatalf("init rd-team failed: %v\nout=%s", initErr, initOut)
		}
		out, err := runCLIForTest(t, "workspace", "verify", "--workspace", ws)
		if err != nil {
			t.Fatalf("expected initialized rd-team workspace to verify cleanly, got err=%v\nout=%s", err, out)
		}
		var obj map[string]any
		if jErr := json.Unmarshal([]byte(out), &obj); jErr != nil {
			t.Fatalf("invalid JSON output: %v\nout=%s", jErr, out)
		}
		if obj["ok"] != true || obj["violation_count"] != float64(0) {
			t.Fatalf("unexpected verify payload for initialized rd-team: %#v", obj)
		}
	})

	// Custom workspace with depth-3 nested fragments, mounted references/*.md, and safe /Users/<name> placeholder.
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Read-only triage router
    soul_file: ./agents/triage/SOUL.md
  worker:
    description: Scoped worker
    soul_file: ./agents/worker/SOUL.md
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "leaf.md"), "Never leak credentials (placeholder /Users/<name>).")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "mid.md"), "Safety:\n{{fragment:leaf}}")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "top.md"), "Core:\n{{fragment:mid}}")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are read-only triage.\n{{fragment:top}}")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "worker", "SOUL.md"), "You are worker. Consult references/runbook.md before deploy.")

	packDir := filepath.Join(ws, "plugins", "ops-pack")
	mustWriteWSFile(t, filepath.Join(packDir, "plugin.yaml"), `api_version: xtwin.io/v1alpha1
name: ops-pack
version: 0.1.0
kind: pack
transport: declarative
attach_to:
  - worker
`)
	mustWriteWSFile(t, filepath.Join(packDir, "SKILL.md"), "---\nname: ops-pack\ndescription: Scoped worker pack\n---\nSee references/runbook.md for steps.")
	mustWriteWSFile(t, filepath.Join(packDir, "references", "runbook.md"), "# Runbook\nUse relative ./scripts/check.sh and /home/<username>/app.")

	out, err := runCLIForTest(t, "workspace", "verify", "--workspace", ws)
	if err != nil {
		t.Fatalf("expected valid workspace verify to pass, got %v\nout=%s", err, out)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, out)
	}
	if obj["ok"] != true || obj["agent_count"] != float64(2) || obj["plugin_count"] != float64(1) {
		t.Fatalf("unexpected verify summary: %#v", obj)
	}
}

func TestWorkspaceVerifyRejectsViolations(t *testing.T) {
	setupWS := func(t *testing.T, soulBody string) string {
		t.Helper()
		ws := t.TempDir()
		mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Read-only intake triage
    soul_file: ./agents/triage/SOUL.md
  worker:
    description: Execution worker
    soul_file: ./agents/worker/SOUL.md
`)
		mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "Read-only triage assistant.")
		mustWriteWSFile(t, filepath.Join(ws, "agents", "worker", "SOUL.md"), soulBody)
		return ws
	}

	assertRuleViolation := func(t *testing.T, ws, wantRule string) {
		t.Helper()
		out, err := runCLIForTest(t, "workspace", "verify", "--workspace", ws)
		if !errors.Is(err, errcode.ErrConfigInvalid) {
			t.Fatalf("expected ErrConfigInvalid for rule %s, got err=%v\nout=%s", wantRule, err, out)
		}
		var obj struct {
			OK         bool                 `json:"ok"`
			Violations []WorkspaceViolation `json:"violations"`
		}
		if jErr := json.Unmarshal([]byte(out), &obj); jErr != nil {
			t.Fatalf("expected pure JSON on stdout, got parse err=%v\nout=%s", jErr, out)
		}
		if obj.OK {
			t.Fatalf("expected ok=false for rule %s, got %#v", wantRule, obj)
		}
		for _, v := range obj.Violations {
			if v.Rule == wantRule {
				return
			}
		}
		t.Fatalf("expected violation rule %q, got %+v", wantRule, obj.Violations)
	}

	t.Run("budget_overflow", func(t *testing.T) {
		ws := setupWS(t, strings.Repeat("x", 22001))
		assertRuleViolation(t, ws, rulePromptBudget)
	})

	t.Run("unexpanded_placeholder", func(t *testing.T) {
		ws := setupWS(t, "Worker prompt with {{UNEXPANDED_VAR}} left behind.")
		assertRuleViolation(t, ws, ruleUnexpandedPlaceholder)
	})

	t.Run("conflicting_patch_phrase", func(t *testing.T) {
		ws := setupWS(t, "最高优先级，覆盖下文冲突描述：始终按此执行。")
		assertRuleViolation(t, ws, ruleConflictingPatchPhrase)
	})

	t.Run("dead_reference_md", func(t *testing.T) {
		ws := setupWS(t, "Consult references/nonexistent-guide.md before acting.")
		assertRuleViolation(t, ws, ruleBrokenReferencePath)
	})

	t.Run("unmounted_pack_reference_md", func(t *testing.T) {
		ws := setupWS(t, "Consult references/secret-ops.md before acting.")
		otherPack := filepath.Join(ws, "plugins", "other-pack")
		mustWriteWSFile(t, filepath.Join(otherPack, "plugin.yaml"), `api_version: xtwin.io/v1alpha1
name: other-pack
version: 0.1.0
kind: pack
transport: declarative
attach_to:
  - triage
`)
		mustWriteWSFile(t, filepath.Join(otherPack, "references", "secret-ops.md"), "Unmounted to worker.")
		assertRuleViolation(t, ws, ruleBrokenReferencePath)
	})

	t.Run("readonly_write_command_violation", func(t *testing.T) {
		ws := setupWS(t, "Worker ok.")
		mustWriteWSFile(t, filepath.Join(ws, "agents", "triage", "SOUL.md"), "You are triage. Never run git push directly.")
		assertRuleViolation(t, ws, ruleReadOnlyWriteCommand)
	})

	t.Run("pii_users_home_leak", func(t *testing.T) {
		ws := setupWS(t, "Check /Users/alice/private/keys.txt for context.")
		assertRuleViolation(t, ws, rulePIIPersonalPath)

		wsLinux := setupWS(t, "Check /home/bob/notes.md for context.")
		assertRuleViolation(t, wsLinux, rulePIIPersonalPath)
	})

	t.Run("nested_fragment_cycle", func(t *testing.T) {
		ws := setupWS(t, "Worker {{fragment:cyc-a}}")
		mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "cyc-a.md"), "A -> {{fragment:cyc-b}}")
		mustWriteWSFile(t, filepath.Join(ws, "agents", "fragments", "cyc-b.md"), "B -> {{fragment:cyc-a}}")
		assertRuleViolation(t, ws, ruleFragmentExpansion)
	})

	t.Run("invalid_skill_frontmatter", func(t *testing.T) {
		ws := setupWS(t, "Worker ok.")
		badPack := filepath.Join(ws, "plugins", "bad-skill-pack")
		mustWriteWSFile(t, filepath.Join(badPack, "plugin.yaml"), "api_version: xtwin.io/v1alpha1\nname: bad-skill-pack\nkind: pack\ntransport: declarative\n")
		mustWriteWSFile(t, filepath.Join(badPack, "SKILL.md"), "# Missing YAML frontmatter\n")
		assertRuleViolation(t, ws, ruleInvalidSkillFrontmatter)
	})
}

func TestWorkspacePublishAtomicSnapshotAndGuards(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: solo
workspace:
  name: snap-demo
roles:
  default: assistant
agents:
  assistant:
    description: Personal assistant
    soul_file: ./agents/assistant/SOUL.md
`)
	mustWriteWSFile(t, filepath.Join(ws, ".env"), "OPENAI_API_KEY=dummy-test-val\n")
	soulSrc := filepath.Join(ws, "agents", "assistant", "SOUL.md")
	mustWriteWSFile(t, soulSrc, "Initial clean SOUL.")
	mustWriteWSFile(t, filepath.Join(ws, "plugins", "helper", "plugin.yaml"), `api_version: xtwin.io/v1alpha1
name: helper
version: 0.1.0
kind: pack
transport: declarative
attach_to:
  - "*"
`)
	staleSrc := filepath.Join(ws, "plugins", "helper", "SKILL.md")
	mustWriteWSFile(t, staleSrc, "---\nname: helper\ndescription: Helper skill pack\n---\nSkill v1.")

	target := filepath.Join(t.TempDir(), "runtime-snap")
	// Pre-populate runtime data/ and logs/ plus a shared hardlink that publish must break.
	mustWriteWSFile(t, filepath.Join(target, "data", "xtwin.db"), "RUNTIME_DB_KEEP")
	mustWriteWSFile(t, filepath.Join(target, "logs", "daemon.log"), "RUNTIME_LOG_KEEP")
	mustWriteWSFile(t, filepath.Join(target, "config.local.yaml"), "web:\n  enabled: true\n")
	soulDst := filepath.Join(target, "agents", "assistant", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soulDst), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(soulSrc, soulDst); err != nil {
		t.Fatal(err)
	}

	// 1. Atomic publish succeeds, breaks hardlink into fresh inode, and keeps data/ & logs/ intact.
	out, err := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target)
	if err != nil {
		t.Fatalf("workspace publish failed: %v\nout=%s", err, out)
	}
	var pubObj map[string]any
	if err := json.Unmarshal([]byte(out), &pubObj); err != nil {
		t.Fatalf("invalid publish JSON: %v\nout=%s", err, out)
	}
	if pubObj["ok"] != true || pubObj["migrated_links"] != float64(1) {
		t.Fatalf("unexpected publish response: %#v", pubObj)
	}

	srcFI, err := os.Lstat(soulSrc)
	if err != nil {
		t.Fatal(err)
	}
	dstFI, err := os.Lstat(soulDst)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcFI, dstFI) {
		t.Fatal("expected published snapshot file to have a fresh independent physical inode, not shared hardlink")
	}
	if dstFI.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected published snapshot file to be a regular file, not a symlink")
	}
	if gotDB, _ := os.ReadFile(filepath.Join(target, "data", "xtwin.db")); string(gotDB) != "RUNTIME_DB_KEEP" {
		t.Fatalf("expected runtime data/xtwin.db preserved, got %q", string(gotDB))
	}
	if gotLocal, _ := os.ReadFile(filepath.Join(target, "config.local.yaml")); string(gotLocal) != "web:\n  enabled: true\n" {
		t.Fatalf("expected runtime config.local.yaml preserved, got %q", string(gotLocal))
	}

	// 2. Second publish with no changes reports unchanged > 0, published == 0.
	out2, err := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target)
	if err != nil {
		t.Fatalf("second workspace publish failed: %v\nout=%s", err, out2)
	}
	var pub2 map[string]any
	_ = json.Unmarshal([]byte(out2), &pub2)
	if pub2["published"] != float64(0) || pub2["unchanged"] == float64(0) {
		t.Fatalf("expected idempotent second publish with 0 published, got %#v", pub2)
	}

	// 3. Removing a source file prunes it from snapshot on next publish without touching data/.
	_ = os.Remove(staleSrc)
	out3, err := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target)
	if err != nil {
		t.Fatalf("third publish failed: %v\nout=%s", err, out3)
	}
	var pub3 map[string]any
	_ = json.Unmarshal([]byte(out3), &pub3)
	if pub3["removed"] != float64(1) {
		t.Fatalf("expected 1 removed file from snapshot, got %#v", pub3)
	}
	if _, err := os.Stat(filepath.Join(target, "plugins", "helper", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("expected removed SKILL.md pruned from snapshot, stat err=%v", err)
	}

	// 3b. Included config fragments under config.d/ are published and pruned on removal.
	mustWriteWSFile(t, filepath.Join(ws, "config.d", "repos.yaml"), "repos:\n  sample-service:\n    forge: github\n    owner: acme\n    repo: sample-service\n    default_branch: main\n    allowed_bases: [main]\n")
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: solo
includes:
  - config.d/*.yaml
workspace:
  name: snap-demo
roles:
  default: assistant
agents:
  assistant:
    description: Personal assistant
    soul_file: ./agents/assistant/SOUL.md
`)
	if _, incErr := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target); incErr != nil {
		t.Fatalf("publish with includes failed: %v", incErr)
	}
	if _, statErr := os.Stat(filepath.Join(target, "config.d", "repos.yaml")); statErr != nil {
		t.Fatalf("expected included config.d/repos.yaml published to target: %v", statErr)
	}
	_ = os.Remove(filepath.Join(ws, "config.d", "repos.yaml"))
	if _, incErr2 := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target); incErr2 != nil {
		t.Fatalf("publish after removing include failed: %v", incErr2)
	}
	if _, statErr := os.Stat(filepath.Join(target, "config.d", "repos.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("expected removed config.d/repos.yaml pruned from snapshot, stat err=%v", statErr)
	}

	// 3c. Declarative sync/orchestrator-sync.yaml is published and pruned on removal.
	syncContent := "version: \"1\"\ntarget_plugin: sample-orch\nagents:\n  - role_key: assistant\n"
	mustWriteWSFile(t, filepath.Join(ws, "sync", "orchestrator-sync.yaml"), syncContent)
	if _, syncPubErr := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target); syncPubErr != nil {
		t.Fatalf("publish with orchestrator-sync.yaml failed: %v", syncPubErr)
	}
	pubSyncBytes, syncReadErr := os.ReadFile(filepath.Join(target, "sync", "orchestrator-sync.yaml"))
	if syncReadErr != nil {
		t.Fatalf("expected sync/orchestrator-sync.yaml published to target: %v", syncReadErr)
	}
	if string(pubSyncBytes) != syncContent {
		t.Fatalf("published orchestrator-sync.yaml mismatch: got %q, want %q", string(pubSyncBytes), syncContent)
	}
	_ = os.Remove(filepath.Join(ws, "sync", "orchestrator-sync.yaml"))
	if _, syncPubErr2 := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target); syncPubErr2 != nil {
		t.Fatalf("publish after removing orchestrator-sync.yaml failed: %v", syncPubErr2)
	}
	if _, statErr := os.Stat(filepath.Join(target, "sync", "orchestrator-sync.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("expected removed sync/orchestrator-sync.yaml pruned from snapshot, stat err=%v", statErr)
	}

	// 4. Verify failure must abort publish before mutating target.
	mustWriteWSFile(t, soulSrc, "Broken /Users/bob/secret in workspace.")
	outFail, err := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", target)
	if !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when source fails verify before publish, got err=%v\nout=%s", err, outFail)
	}
	if dstBytes, _ := os.ReadFile(soulDst); string(dstBytes) != "Initial clean SOUL." {
		t.Fatalf("expected target snapshot untouched after failed verify, got %q", string(dstBytes))
	}

	// 5. On darwin, publishing into ~/Documents must be rejected to prevent macOS TCC EX_NOPERM (126).
	if runtime.GOOS == "darwin" {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		tccTarget := filepath.Join(fakeHome, "Documents", "bad-snap")
		_, tccErr := runCLIForTest(t, "workspace", "publish", "--workspace", ws, "--target", tccTarget)
		if !errors.Is(tccErr, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for macOS TCC target %s, got %v", tccTarget, tccErr)
		}
	}
}

func TestServiceStopStatusCLIAndServerURLForwarding(t *testing.T) {
	// 1. CLI `service stop` creates .manually-stopped without uninstalling and `service status` reports it.
	ws := filepath.Join(t.TempDir(), "svc-cli")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}
	stopOut, err := runCLIForTest(t, "service", "stop", "--workspace", ws)
	if err != nil {
		t.Fatalf("service stop failed: %v\nout=%s", err, stopOut)
	}
	var stopObj map[string]any
	if err := json.Unmarshal([]byte(stopOut), &stopObj); err != nil {
		t.Fatalf("invalid service stop JSON: %v", err)
	}
	if stopObj["ok"] != true || stopObj["manually_stopped"] != true {
		t.Fatalf("unexpected service stop payload: %#v", stopObj)
	}
	if _, err := os.Stat(filepath.Join(ws, ".manually-stopped")); err != nil {
		t.Fatalf("expected .manually-stopped created by CLI service stop: %v", err)
	}

	// 2. `--server-url` forwarding sends authenticated JSON requests to remote Web API.
	var (
		gotMethod string
		gotPath   string
		gotQuery  string
		gotAuth   string
		gotReqID  string
		gotBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotReqID = r.Header.Get("X-Request-Id")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"code":0,"gate":{"mode":"ALL_MANUAL","paused":false}}`))
	}))
	defer srv.Close()

	t.Setenv("XTWIN_WEB_TOKEN", "test-remote-token")

	outGet, err := runCLIForTest(t, "--server-url", srv.URL, "--request-id", "req-fwd-1", "gate", "status")
	if err != nil {
		t.Fatalf("remote gate status failed: %v\nout=%s", err, outGet)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/gate" || gotAuth != "Bearer test-remote-token" || gotReqID != "req-fwd-1" {
		t.Fatalf("unexpected forwarded GET request: method=%s path=%s auth=%s reqID=%s", gotMethod, gotPath, gotAuth, gotReqID)
	}
	var fwdObj map[string]any
	if err := json.Unmarshal([]byte(outGet), &fwdObj); err != nil {
		t.Fatalf("invalid forwarded JSON: %v\nout=%s", err, outGet)
	}
	if fwdObj["ok"] != true {
		t.Fatalf("unexpected forwarded JSON payload: %#v", fwdObj)
	}

	outPost, err := runCLIForTest(t, "--server-url", srv.URL, "approval", "list", "--status", "pending", "--limit", "10")
	if err != nil {
		t.Fatalf("remote approval list failed: %v\nout=%s", err, outPost)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/approvals" || !strings.Contains(gotQuery, "status=pending") || !strings.Contains(gotQuery, "limit=10") {
		t.Fatalf("unexpected forwarded approval list: method=%s path=%s query=%s", gotMethod, gotPath, gotQuery)
	}

	_, err = runCLIForTest(t, "--server-url", srv.URL, "gate", "set", "ALL_MANUAL")
	if err != nil {
		t.Fatalf("remote gate set failed: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/gate" || !strings.Contains(gotBody, `"ALL_MANUAL"`) {
		t.Fatalf("unexpected forwarded gate set: method=%s path=%s body=%s", gotMethod, gotPath, gotBody)
	}
}

func TestInitHonorsXTWINWorkspaceEnv(t *testing.T) {
	wsEnv := filepath.Join(t.TempDir(), "ws-from-env")
	t.Setenv("XTWIN_WORKSPACE", wsEnv)

	out, err := runCLIForTest(t, "init", "--preset", "solo")
	if err != nil {
		t.Fatalf("init with XTWIN_WORKSPACE failed: %v\nout=%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(wsEnv, "config.yaml")); statErr != nil {
		t.Fatalf("expected config.yaml in XTWIN_WORKSPACE %s: %v", wsEnv, statErr)
	}

	wsDirFlag := filepath.Join(t.TempDir(), "ws-from-dir")
	if outDir, dirErr := runCLIForTest(t, "init", "--preset", "solo", "--dir", wsDirFlag); dirErr != nil {
		t.Fatalf("init --dir override failed: %v\nout=%s", dirErr, outDir)
	}
	if _, statErr := os.Stat(filepath.Join(wsDirFlag, "config.yaml")); statErr != nil {
		t.Fatalf("expected config.yaml in --dir %s: %v", wsDirFlag, statErr)
	}

	wsFlag := filepath.Join(t.TempDir(), "ws-from-flag")
	if outWS, wsErr := runCLIForTest(t, "init", "--preset", "solo", "-w", wsFlag); wsErr != nil {
		t.Fatalf("init -w override failed: %v\nout=%s", wsErr, outWS)
	}
	if _, statErr := os.Stat(filepath.Join(wsFlag, "config.yaml")); statErr != nil {
		t.Fatalf("expected config.yaml in -w %s: %v", wsFlag, statErr)
	}
}

func mustWriteWSFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

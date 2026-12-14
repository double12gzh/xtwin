package cli

import (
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

	// Drifted SSOT exits non-zero while printing structured report.
	if err := os.WriteFile(filepath.Join(ws, "agents", "triage", "SOUL.md"), []byte("Bad {{UNRESOLVED}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIForTest(t, "sync", "verify-drift", "--workspace", ws); err == nil {
		t.Fatal("expected verify-drift to fail when SSOT has unexpanded placeholder")
	}
}

package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLISkillListInstallStatusUninstall(t *testing.T) {
	outList, err := runCLIForTest(t, "skill", "list")
	if err != nil {
		t.Fatalf("skill list failed: %v\nout=%s", err, outList)
	}
	var listObj map[string]any
	if err := json.Unmarshal([]byte(outList), &listObj); err != nil {
		t.Fatalf("invalid JSON from skill list: %v\nout=%s", err, outList)
	}
	if ok, _ := listObj["ok"].(bool); !ok {
		t.Fatalf("expected ok=true in skill list: %v", listObj)
	}
	if !strings.Contains(outList, "xtwin-setup") || !strings.Contains(outList, "xtwin-ops") {
		t.Fatalf("expected both xtwin-setup and xtwin-ops in skill list, got: %s", outList)
	}

	targetDir := filepath.Join(t.TempDir(), "agent-skills")
	outInst, err := runCLIForTest(t, "skill", "install", "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill install failed: %v\nout=%s", err, outInst)
	}
	if !strings.Contains(outInst, `"installed"`) {
		t.Fatalf("expected installed status in output, got: %s", outInst)
	}

	outStat, err := runCLIForTest(t, "skill", "status", "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill status failed: %v\nout=%s", err, outStat)
	}
	if !strings.Contains(outStat, `"up_to_date"`) {
		t.Fatalf("expected up_to_date in skill status, got: %s", outStat)
	}

	outUninst, err := runCLIForTest(t, "skill", "uninstall", "--dir", targetDir, "--skill", "xtwin-ops")
	if err != nil {
		t.Fatalf("skill uninstall failed: %v\nout=%s", err, outUninst)
	}
	if !strings.Contains(outUninst, `"removed"`) {
		t.Fatalf("expected removed in skill uninstall, got: %s", outUninst)
	}
}

func TestCLISkillSyncCommand(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), "version: \"1\"\npreset: solo\nroles:\n  default: assistant\nagents:\n  assistant:\n    soul_file: ./agents/assistant/SOUL.md\n")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "assistant", "SOUL.md"), "Assistant.")
	mustWriteWSFile(t, filepath.Join(ws, "plugins", "demo-pack", "plugin.yaml"), "api_version: xtwin.io/v1alpha1\nname: demo-pack\nkind: pack\ntransport: declarative\n")
	mustWriteWSFile(t, filepath.Join(ws, "plugins", "demo-pack", "SKILL.md"), "---\nname: demo-pack\ndescription: Demo pack\n---\nHello\n")

	targetDir := filepath.Join(t.TempDir(), "client-skills")
	out, err := runCLIForTest(t, "skill", "sync", "--workspace", ws, "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill sync failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(out, `"pack_count": 1`) {
		t.Fatalf("expected pack_count=1 in output: %s", out)
	}
	verOut, err := runCLIForTest(t, "skill", "sync", "--workspace", ws, "--dir", targetDir, "--verify")
	if err != nil {
		t.Fatalf("skill sync --verify failed: %v\nout=%s", err, verOut)
	}
	if !strings.Contains(verOut, `"drift_count": 0`) {
		t.Fatalf("expected drift_count=0: %s", verOut)
	}
}

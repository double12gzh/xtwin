package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIFleetListUpgradeDryRunAliasAndHubCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	srcDir := filepath.Join(home, "src", "demo")
	rtDir := filepath.Join(home, ".xtwin", "xtwin-workspace-demo")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", srcDir); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	// Publish from source -> non-TCC runtime (also populates source_root in manifest).
	if outPub, err := runCLIForTest(t, "workspace", "publish", "--workspace", srcDir, "--target", rtDir); err != nil {
		t.Fatalf("workspace publish failed: %v\nout=%s", err, outPub)
	}

	// 1. xtwin workspace list finds @demo with source_dir.
	outList, err := runCLIForTest(t, "workspace", "list", "--probe-web=false", "--deep")
	if err != nil {
		t.Fatalf("workspace list failed: %v\nout=%s", err, outList)
	}
	if !strings.Contains(outList, `"count": 1`) || !strings.Contains(outList, srcDir) {
		t.Fatalf("unexpected workspace list output: %s", outList)
	}

	// 2. xtwin -w @demo doctor resolves alias cleanly.
	outDoc, err := runCLIForTest(t, "-w", "@demo", "doctor")
	if err != nil {
		t.Fatalf("doctor via @demo failed: %v\nout=%s", err, outDoc)
	}
	var docObj map[string]any
	if jsonErr := json.Unmarshal([]byte(outDoc), &docObj); jsonErr != nil || docObj["ok"] != true {
		t.Fatalf("expected ok=true doctor output via @demo, got err=%v out=%s", jsonErr, outDoc)
	}

	// 3. xtwin workspace upgrade --all --dry-run succeeds without touching files.
	outUpd, err := runCLIForTest(t, "workspace", "upgrade", "--all", "--dry-run")
	if err != nil {
		t.Fatalf("workspace upgrade --all --dry-run failed: %v\nout=%s", err, outUpd)
	}
	if !strings.Contains(outUpd, `"dry_run": true`) || !strings.Contains(outUpd, `"verify_ok": true`) {
		t.Fatalf("unexpected workspace upgrade dry-run output: %s", outUpd)
	}

	// 4. xtwin service ps lists discovered workspace cleanly.
	outPS, err := runCLIForTest(t, "service", "ps")
	if err != nil {
		t.Fatalf("service ps failed: %v\nout=%s", err, outPS)
	}
	if !strings.Contains(outPS, `"count": 1`) {
		t.Fatalf("unexpected service ps output: %s", outPS)
	}

	// 5. xtwin hub login-url + hub token work cleanly without raw token leak.
	outURL, err := runCLIForTest(t, "hub", "login-url")
	if err != nil {
		t.Fatalf("hub login-url failed: %v\nout=%s", err, outURL)
	}
	if !strings.Contains(outURL, `http://127.0.0.1:8070/hub/login?ticket=`) {
		t.Fatalf("unexpected hub login-url output: %s", outURL)
	}
	outTok, err := runCLIForTest(t, "hub", "token")
	if err != nil {
		t.Fatalf("hub token failed: %v\nout=%s", err, outTok)
	}
	if !strings.Contains(outTok, `"configured": true`) || strings.Contains(outTok, `"token"`) {
		t.Fatalf("unexpected masked hub token output: %s", outTok)
	}
	if _, statErr := os.Stat(filepath.Join(home, ".xtwin", ".hub-token")); statErr != nil {
		t.Fatalf("expected .hub-token persisted, err=%v", statErr)
	}
}

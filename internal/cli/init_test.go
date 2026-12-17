package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestInitDefaultsToDotXTwinAndSupportsNameFlag(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	// 1. Default init without --dir or --name lands in ~/.xtwin/<preset>.
	outSolo, err := runCLIForTest(t, "init", "--preset", "solo")
	if err != nil {
		t.Fatalf("init solo failed: %v\nout=%s", err, outSolo)
	}
	var soloObj map[string]any
	if err := json.Unmarshal([]byte(outSolo), &soloObj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, outSolo)
	}
	wantSolo := filepath.Join(home, ".xtwin", "solo")
	if soloObj["workspace"] != wantSolo {
		t.Fatalf("expected default solo workspace %q, got %#v", wantSolo, soloObj["workspace"])
	}
	if _, statErr := os.Stat(filepath.Join(wantSolo, "config.yaml")); statErr != nil {
		t.Fatalf("expected config.yaml in %s: %v", wantSolo, statErr)
	}

	// 2. --name selects ~/.xtwin/<name> and sets workspace.name.
	outNamed, err := runCLIForTest(t, "init", "--preset", "rd-team", "--name", "acme-rd")
	if err != nil {
		t.Fatalf("init --name failed: %v\nout=%s", err, outNamed)
	}
	var namedObj map[string]any
	if err := json.Unmarshal([]byte(outNamed), &namedObj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, outNamed)
	}
	wantNamed := filepath.Join(home, ".xtwin", "acme-rd")
	if namedObj["workspace"] != wantNamed {
		t.Fatalf("expected named workspace %q, got %#v", wantNamed, namedObj["workspace"])
	}
	cfg, err := config.LoadIsolated(wantNamed, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if cfg.Workspace.Name != "acme-rd" {
		t.Fatalf("expected workspace.name=acme-rd, got %q", cfg.Workspace.Name)
	}

	// 3. Invalid --name with traversal or hidden prefix is rejected.
	for _, badName := range []string{"../escape", "a/b", ".hidden", ".."} {
		if _, err := runCLIForTest(t, "init", "--name", badName); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for --name %q, got %v", badName, err)
		}
	}
}

func TestInitHomeFallbackWhenHomeUnavailable(t *testing.T) {
	target, err := resolveInitTargetDir("", "", "", "solo", false, "")
	if err != nil {
		t.Fatalf("resolveInitTargetDir failed: %v", err)
	}
	if target != "./my-xtwin" {
		t.Fatalf("expected ./my-xtwin fallback when home unavailable, got %q", target)
	}

	namedTarget, err := resolveInitTargetDir("", "", "", "acme", true, "")
	if err != nil {
		t.Fatalf("resolveInitTargetDir with explicit name failed: %v", err)
	}
	if namedTarget != filepath.Join(".", "acme") {
		t.Fatalf("expected ./acme fallback when home unavailable, got %q", namedTarget)
	}
}

func TestInitMacOSTCCGuardAndEscapeHatch(t *testing.T) {
	origGOOS := initGOOS
	origHome := initUserHomeDir
	t.Cleanup(func() {
		initGOOS = origGOOS
		initUserHomeDir = origHome
	})

	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	initUserHomeDir = func() (string, error) { return fakeHome, nil }

	docsDir := filepath.Join(fakeHome, "Documents", "acme-src")

	// 1. On darwin, init into ~/Documents fails closed without --allow-tcc-source.
	initGOOS = "darwin"
	_, err := runCLIForTest(t, "init", "--preset", "team", "--dir", docsDir)
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for darwin TCC init, got %v", err)
	}
	var ec *errcode.ErrCode
	if !errors.As(err, &ec) {
		t.Fatalf("expected *errcode.ErrCode, got %T", err)
	}
	if !strings.Contains(ec.ActionHint, "~/.xtwin/") || !strings.Contains(ec.ActionHint, "--allow-tcc-source") {
		t.Fatalf("expected ~/.xtwin/ and --allow-tcc-source in ActionHint, got %q", ec.ActionHint)
	}
	if _, statErr := os.Stat(filepath.Join(docsDir, "config.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no config.yaml created when TCC guard blocks init, statErr=%v", statErr)
	}

	// 2. Temp dir outside ~/Documents is unaffected on darwin.
	tmpWS := filepath.Join(t.TempDir(), "tmp-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", tmpWS); err != nil {
		t.Fatalf("expected temp dir init on darwin to succeed, got %v\nout=%s", err, out)
	}

	// 3. Explicit --allow-tcc-source permits SSOT source initialization on darwin.
	outAllow, err := runCLIForTest(t, "init", "--preset", "team", "--dir", docsDir, "--allow-tcc-source")
	if err != nil {
		t.Fatalf("expected --allow-tcc-source init to succeed, got %v\nout=%s", err, outAllow)
	}
	var allowObj map[string]any
	if err := json.Unmarshal([]byte(outAllow), &allowObj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, outAllow)
	}
	if allowObj["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", allowObj)
	}
	if warn, _ := allowObj["tcc_warning"].(string); !strings.Contains(warn, "workspace publish") {
		t.Fatalf("expected tcc_warning mentioning workspace publish, got %#v", allowObj)
	}

	// 4. On linux, ~/Documents is unaffected without --allow-tcc-source.
	initGOOS = "linux"
	linuxDocsDir := filepath.Join(fakeHome, "Documents", "linux-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", linuxDocsDir); err != nil {
		t.Fatalf("expected linux init under ~/Documents to succeed, got %v\nout=%s", err, out)
	}
}

func TestServiceInstallCLIMacOSTCCGuardAndAllowFlag(t *testing.T) {
	origGOOS := initGOOS
	origHome := initUserHomeDir
	t.Cleanup(func() {
		initGOOS = origGOOS
		initUserHomeDir = origHome
	})

	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	initGOOS = "darwin"
	initUserHomeDir = func() (string, error) { return fakeHome, nil }

	docsWS := filepath.Join(fakeHome, "Documents", "demo-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", docsWS, "--allow-tcc-source"); err != nil {
		t.Fatalf("init --allow-tcc-source failed: %v\nout=%s", err, out)
	}

	// 1. Without --allow-tcc, darwin service install fails closed.
	_, err := runCLIForTest(t, "service", "install", "--workspace", docsWS, "--os", "darwin", "--dry-run")
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on darwin service install in TCC dir, got %v", err)
	}
	var ec *errcode.ErrCode
	if !errors.As(err, &ec) {
		t.Fatalf("expected *errcode.ErrCode, got %T", err)
	}
	if !strings.Contains(ec.ActionHint, "xtwin workspace publish") || !strings.Contains(ec.ActionHint, "--allow-tcc") {
		t.Fatalf("expected workspace publish and --allow-tcc in ActionHint, got %q", ec.ActionHint)
	}

	// 2. With --allow-tcc, darwin service install --dry-run succeeds and returns tcc_warning.
	outAllow, err := runCLIForTest(t, "service", "install", "--workspace", docsWS, "--os", "darwin", "--dry-run", "--allow-tcc")
	if err != nil {
		t.Fatalf("expected service install --allow-tcc --dry-run to succeed, got %v\nout=%s", err, outAllow)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(outAllow), &obj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, outAllow)
	}
	if obj["ok"] != true || obj["dry_run"] != true {
		t.Fatalf("unexpected service install output: %#v", obj)
	}
	if warn, _ := obj["tcc_warning"].(string); !strings.Contains(warn, "EX_NOPERM") {
		t.Fatalf("expected EX_NOPERM tcc_warning with --allow-tcc, got %#v", obj)
	}
}

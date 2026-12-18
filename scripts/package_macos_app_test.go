package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func packageMacOSScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("package-macos-app.sh")
	if err != nil {
		t.Fatalf("resolve package-macos-app.sh: %v", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat package-macos-app.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("package-macos-app.sh must be executable (mode=%o)", info.Mode())
	}
	return p
}

func TestPackageMacOSAppScriptSyntax(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash syntax test skipped on windows")
	}
	script := packageMacOSScriptPath(t)
	cmd := exec.Command("bash", "-n", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n package-macos-app.sh failed: %v\n%s", err, out)
	}
}

func TestPackageMacOSAppDryRunAdHoc(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash dry-run test skipped on windows")
	}
	script := packageMacOSScriptPath(t)
	outDir := filepath.Join(t.TempDir(), "macos-out")

	cmd := exec.Command(script, "--dry-run", "--version", "v1.2.3", "--out-dir", outDir)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/local/bin",
		"HOME=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("package-macos-app.sh --dry-run failed: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"version:        v1.2.3",
		"bundle_version: 1.2.3",
		"signing:        ad-hoc",
		"notarization:   disabled",
		filepath.Join(outDir, "XTwinMenuBar.app"),
		filepath.Join(outDir, "XTwinMenuBar_1.2.3_darwin_universal.zip"),
		filepath.Join(outDir, "XTwinMenuBar_1.2.3_darwin_universal.dmg"),
		filepath.Join(outDir, "XTwinMenuBar_1.2.3_darwin_universal_checksums.txt"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dry-run output missing %q\ngot:\n%s", want, got)
		}
	}
}

func TestPackageMacOSAppDryRunDeveloperIDAndNotarize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash dry-run test skipped on windows")
	}
	script := packageMacOSScriptPath(t)
	outDir := filepath.Join(t.TempDir(), "macos-out")

	cmd := exec.Command(script, "--dry-run", "--version", "v2.0.0", "--out-dir", outDir)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/local/bin",
		"HOME=" + t.TempDir(),
		"APPLE_SIGN_IDENTITY=Developer ID Application: Example Corp (TEAM123456)",
		"APPLE_NOTARY_KEY_PATH=/tmp/AuthKey_TEST.p8",
		"APPLE_NOTARY_KEY_ID=KEY123456",
		"APPLE_NOTARY_ISSUER_ID=00000000-0000-0000-0000-000000000000",
		"GITHUB_RUN_NUMBER=42",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("package-macos-app.sh --dry-run failed: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"bundle_version: 2.0.0.42",
		"signing:        developer-id",
		"notarization:   enabled (api-key)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dry-run output missing %q\ngot:\n%s", want, got)
		}
	}
}

func TestPackageMacOSAppInvalidFormat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash test skipped on windows")
	}
	script := packageMacOSScriptPath(t)
	cmd := exec.Command(script, "--dry-run", "--formats", "bogus")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for invalid format, got success:\n%s", out)
	}
	if !strings.Contains(string(out), "unsupported format") {
		t.Errorf("expected unsupported format error, got:\n%s", out)
	}
}

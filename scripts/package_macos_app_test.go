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

func TestRenderHomebrewCask(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script, err := filepath.Abs("render-homebrew-cask.sh")
	if err != nil {
		t.Fatalf("resolve render-homebrew-cask.sh: %v", err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("stat render-homebrew-cask.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("render-homebrew-cask.sh must be executable (mode=%o)", info.Mode())
	}
	if out, shErr := exec.Command("sh", "-n", script).CombinedOutput(); shErr != nil {
		t.Fatalf("sh -n render-homebrew-cask.sh failed: %v\n%s", shErr, out)
	}

	outFile := filepath.Join(t.TempDir(), "Casks", "xtwin-menubar.rb")
	upperSHA := strings.Repeat("AB", 32)
	lowerSHA := strings.ToLower(upperSHA)
	if out, runErr := exec.Command(script, "--version", "v1.2.3", "--sha256", upperSHA, "--output", outFile).CombinedOutput(); runErr != nil {
		t.Fatalf("render-homebrew-cask.sh failed: %v\n%s", runErr, out)
	}

	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read rendered cask: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`cask "xtwin-menubar" do`,
		`version "1.2.3"`,
		`sha256 "` + lowerSHA + `"`,
		`url "https://github.com/double12gzh/xtwin/releases/download/v#{version}/XTwinMenuBar_#{version}_darwin_universal.zip"`,
		`depends_on macos: ">= :ventura"`,
		`app "XTwinMenuBar.app"`,
		`~/Library/Preferences/io.xtwin.menubar.plist`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered cask missing %q\ngot:\n%s", want, got)
		}
	}
	if strings.Contains(got, `binary "xtwin"`) {
		t.Errorf("rendered cask must not declare binary \"xtwin\" (conflicts with Casks/xtwin.rb)\ngot:\n%s", got)
	}

	if rubyPath, lookErr := exec.LookPath("ruby"); lookErr == nil {
		if out, rubyErr := exec.Command(rubyPath, "-c", outFile).CombinedOutput(); rubyErr != nil {
			t.Fatalf("ruby -c failed on rendered cask: %v\n%s", rubyErr, out)
		}
	}

	badOut, badErr := exec.Command(script, "--version", "v1.2.3", "--sha256", "not-hex").CombinedOutput()
	if badErr == nil {
		t.Fatalf("expected invalid sha256 error, got success:\n%s", badOut)
	}
}

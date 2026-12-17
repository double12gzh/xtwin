package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runRootCaptureStdout(t *testing.T, args ...string) (string, error) {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe failed: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = oldStdout
	}()

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()
	_ = w.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestGlobalOutputFormatFlagsAndNonTTYDefault(t *testing.T) {
	// Default non-TTY pipe must preserve canonical JSON output.
	jsonOut, err := runRootCaptureStdout(t, "version")
	if err != nil {
		t.Fatalf("version json failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("expected valid JSON on non-TTY stdout, got err=%v\nout=%s", err, jsonOut)
	}
	if parsed["ok"] != true || parsed["binary"] != "xtwin" {
		t.Fatalf("unexpected version JSON payload: %#v", parsed)
	}

	// Explicit -o pretty renders human-readable summary even on non-TTY.
	prettyOut, err := runRootCaptureStdout(t, "version", "-o", "pretty", "--no-color")
	if err != nil {
		t.Fatalf("version pretty failed: %v", err)
	}
	if !strings.Contains(prettyOut, "XTwin Version") || !strings.Contains(prettyOut, "platform:") {
		t.Fatalf("unexpected pretty version output:\n%s", prettyOut)
	}

	// Explicit --detail includes request_id in version pretty view.
	detailOut, err := runRootCaptureStdout(t, "version", "--format", "pretty", "--detail", "--no-color")
	if err != nil {
		t.Fatalf("version pretty --detail failed: %v", err)
	}
	if !strings.Contains(detailOut, "request_id:") {
		t.Fatalf("expected request_id in pretty --detail output:\n%s", detailOut)
	}

	// XTWIN_FORMAT=pretty enables pretty output, and explicit -o json overrides it.
	t.Setenv("XTWIN_FORMAT", "pretty")
	envPrettyOut, err := runRootCaptureStdout(t, "version", "--no-color")
	if err != nil {
		t.Fatalf("XTWIN_FORMAT=pretty failed: %v", err)
	}
	if !strings.Contains(envPrettyOut, "XTwin Version") {
		t.Fatalf("expected pretty output under XTWIN_FORMAT=pretty:\n%s", envPrettyOut)
	}

	overrideJSON, err := runRootCaptureStdout(t, "version", "-o", "json")
	if err != nil {
		t.Fatalf("-o json override failed: %v", err)
	}
	if err := json.Unmarshal([]byte(overrideJSON), &parsed); err != nil {
		t.Fatalf("expected JSON when -o json overrides env: %v\nout=%s", err, overrideJSON)
	}

	// Invalid --format returns an error.
	if _, err := runRootCaptureStdout(t, "version", "-o", "bogus"); err == nil {
		t.Fatalf("expected error for invalid --format bogus")
	}
}

func TestRootBannerAndCommandGroups(t *testing.T) {
	conciseGroups := []string{
		"Core Commands:",
		"Workflow & Knowledge:",
	}
	allGroups := []string{
		"Core Commands:",
		"Workflow & Knowledge:",
		"Channels, Plugins & Tools:",
		"Governance & Diagnostics:",
		"Storage & Recovery:",
	}
	const wordmarkSig = "▀▄▄▀ ▀█▀"

	// Non-TTY bare `xtwin` suppresses the pixel banner and keeps clean concise grouped help.
	nonTTYOut, err := runRootCaptureStdout(t)
	if err != nil {
		t.Fatalf("bare xtwin failed: %v", err)
	}
	if strings.Contains(nonTTYOut, wordmarkSig) || strings.Contains(nonTTYOut, "\x1b[") {
		t.Fatalf("expected no pixel banner or ANSI escapes on non-TTY stdout:\n%s", nonTTYOut)
	}
	for _, group := range conciseGroups {
		if !strings.Contains(nonTTYOut, group) {
			t.Fatalf("expected concise grouped help heading %q in non-TTY root output:\n%s", group, nonTTYOut)
		}
	}
	if !strings.Contains(nonTTYOut, conciseHelpFooter) {
		t.Fatalf("expected concise help footer in non-TTY root output:\n%s", nonTTYOut)
	}

	// Explicit --help-all with -o pretty --no-color renders the welcome banner, tip, and all 5 groups without ANSI escapes.
	prettyOut, err := runRootCaptureStdout(t, "--help-all", "-o", "pretty", "--no-color")
	if err != nil {
		t.Fatalf("xtwin --help-all -o pretty --no-color failed: %v", err)
	}
	if !strings.Contains(prettyOut, wordmarkSig) || !strings.Contains(prettyOut, "Tip:") {
		t.Fatalf("expected welcome banner and Tip in pretty root output:\n%s", prettyOut)
	}
	if strings.Contains(prettyOut, "\x1b[") {
		t.Fatalf("expected no ANSI escapes with --no-color:\n%s", prettyOut)
	}
	for _, group := range allGroups {
		if !strings.Contains(prettyOut, group) {
			t.Fatalf("expected grouped help heading %q in pretty root --help-all output:\n%s", group, prettyOut)
		}
	}

	// Explicit -o json suppresses the banner even on `--help`.
	t.Setenv("XTWIN_FORMAT", "pretty")
	helpJSONOut, err := runRootCaptureStdout(t, "--help", "-o", "json")
	if err != nil {
		t.Fatalf("xtwin --help -o json failed: %v", err)
	}
	if strings.Contains(helpJSONOut, wordmarkSig) {
		t.Fatalf("expected -o json to suppress root welcome banner:\n%s", helpJSONOut)
	}

	// Subcommand `--help` never emits the root welcome banner even in pretty mode.
	subHelpOut, err := runRootCaptureStdout(t, "doctor", "--help", "-o", "pretty", "--no-color")
	if err != nil {
		t.Fatalf("xtwin doctor --help failed: %v", err)
	}
	if strings.Contains(subHelpOut, wordmarkSig) {
		t.Fatalf("did not expect root welcome banner on subcommand --help:\n%s", subHelpOut)
	}
}

func runRootCaptureStdoutAndStderr(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	oldStdout := os.Stdout
	oldStderr := os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stdout failed: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stderr failed: %v", err)
	}
	os.Stdout = outW
	os.Stderr = errW
	defer func() {
		os.Stdout = oldStdout
		os.Stderr = oldStderr
	}()

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()
	_ = outW.Close()
	_ = errW.Close()

	var outBuf, errBuf bytes.Buffer
	_, _ = outBuf.ReadFrom(outR)
	_, _ = errBuf.ReadFrom(errR)
	_ = outR.Close()
	_ = errR.Close()
	return outBuf.String(), errBuf.String(), execErr
}

func TestDoctorJSONPuritySuppressesProgressAndANSI(t *testing.T) {
	ws := t.TempDir()
	cfgPath := filepath.Join(ws, "config.yaml")
	cfgYAML := `workspace:
  name: acme-doctor-json
preset: solo
executor:
  type: echo
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: test assistant
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml failed: %v", err)
	}

	// 1. Default non-TTY invocation emits pure JSON on stdout and zero progress/ANSI on stderr.
	stdoutAuto, stderrAuto, err := runRootCaptureStdoutAndStderr(t, "doctor", "--workspace", ws)
	if err != nil {
		t.Fatalf("xtwin doctor auto failed: %v\nstdout=%s\nstderr=%s", err, stdoutAuto, stderrAuto)
	}
	var parsed map[string]any
	if jsonErr := json.Unmarshal([]byte(stdoutAuto), &parsed); jsonErr != nil {
		t.Fatalf("expected valid JSON from doctor auto mode: %v\nout=%s", jsonErr, stdoutAuto)
	}
	if strings.Contains(stdoutAuto, "\x1b[") || stderrAuto != "" {
		t.Fatalf("expected zero ANSI or stderr progress in non-TTY auto mode: stdout=%q stderr=%q", stdoutAuto, stderrAuto)
	}

	// 2. Explicit -o json also suppresses ANSI and progress even when XTWIN_FORMAT=pretty.
	t.Setenv("XTWIN_FORMAT", "pretty")
	stdoutExplicit, stderrExplicit, err := runRootCaptureStdoutAndStderr(t, "doctor", "--workspace", ws, "-o", "json")
	if err != nil {
		t.Fatalf("xtwin doctor -o json failed: %v\nstdout=%s\nstderr=%s", err, stdoutExplicit, stderrExplicit)
	}
	if jsonErr := json.Unmarshal([]byte(stdoutExplicit), &parsed); jsonErr != nil {
		t.Fatalf("expected valid JSON from doctor -o json: %v\nout=%s", jsonErr, stdoutExplicit)
	}
	if strings.Contains(stdoutExplicit, "\x1b[") || stderrExplicit != "" {
		t.Fatalf("expected zero ANSI or stderr progress with -o json: stdout=%q stderr=%q", stdoutExplicit, stderrExplicit)
	}
}

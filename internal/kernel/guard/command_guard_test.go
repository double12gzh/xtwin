package guard

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
)

func runShimmedCommand(t *testing.T, pathEnv, binary string, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(strings.Split(pathEnv, string(os.PathListSeparator))[0], binary), args...)
	env := []string{
		"PATH=" + pathEnv,
		"HOME=" + t.TempDir(),
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee != nil {
		return ee.ExitCode(), stdout.String(), stderr.String()
	}
	t.Fatalf("unexpected error running %s %v: %v", binary, args, err)
	return -1, "", ""
}

func writeFakeRealBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, name+".invocations.log")
	binPath := filepath.Join(dir, name)
	script := fmt.Sprintf("#!/bin/sh\nset -eu\nprintf 'args=%%s|tok=%%s|keychain=%%s\\n' \"$*\" \"${XTWIN_OUTBOX_AUTH_TOKEN:-}\" \"${DWS_DISABLE_KEYCHAIN:-}\" >> %q\nprintf 'REAL_OK:%%s\\n' \"$*\"\n", logFile)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return logFile
}

func TestCommandGuardShimBlocksUnauthorizedDWSAndAllowsDryRunAndOneTimeToken(t *testing.T) {
	root := t.TempDir()
	workerBin := filepath.Join(root, "worker-bin")
	tokenDir := filepath.Join(root, "worker-tokens")
	realBin := filepath.Join(root, "real-bin")
	logFile := writeFakeRealBinary(t, realBin, "dws")

	mgr, err := NewCommandGuardManager(workerBin, tokenDir, nil)
	if err != nil {
		t.Fatalf("NewCommandGuardManager: %v", err)
	}
	if err := mgr.EnsureShims(); err != nil {
		t.Fatalf("EnsureShims: %v", err)
	}

	shimmedPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + realBin + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"

	// 1. Unauthorized mutating commands must exit 126 with clear stderr and NEVER invoke the real binary.
	blockedCases := [][]string{
		{"chat", "+messages-send", "--chat-id", "cid_1", "--text", "hi"},
		{"chat", "+messages-reply", "--message-id", "m_1", "--text", "hi"},
		{"chat", "+send-to-group", "--chat-id", "cid_1", "--text", "hi"},
		{"chat", "+broadcast", "--text", "hi"},
		{"chat", "message", "send", "--text", "hi"},
		{"chat", "messages", "reply", "--text", "hi"},
		{"--profile", "work", "chat", "+messages-send", "--text", "hi"},
	}
	for _, args := range blockedCases {
		code, stdout, stderr := runShimmedCommand(t, shimmedPath, "dws", nil, args...)
		if code != 126 {
			t.Fatalf("dws %v without auth token: expected exit 126, got %d (stdout=%q stderr=%q)", args, code, stdout, stderr)
		}
		if !strings.Contains(stderr, "BLOCKED") {
			t.Fatalf("dws %v expected BLOCKED stderr message, got %q", args, stderr)
		}
	}
	if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected real dws binary never to be invoked for blocked calls, log exists")
	}

	// 2. Forged / path-traversal tokens must also exit 126.
	for _, badTok := range []string{"1", "forged-token", "../../etc/passwd", strings.Repeat("z", 32)} {
		code, _, stderr := runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + badTok}, "chat", "+messages-send", "--text", "spoof")
		if code != 126 {
			t.Fatalf("expected forged token %q to exit 126, got %d (stderr=%q)", badTok, code, stderr)
		}
	}

	// 3. --dry-run passes through without token.
	code, stdout, stderr := runShimmedCommand(t, shimmedPath, "dws", nil, "chat", "+messages-send", "--dry-run", "--text", "preview")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected --dry-run to pass through, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 4. Read-only commands pass through without token.
	for _, roArgs := range [][]string{
		{"auth", "status", "--readonly"},
		{"chat", "+chat-messages", "--chat-id", "cid_1"},
	} {
		code, stdout, stderr = runShimmedCommand(t, shimmedPath, "dws", nil, roArgs...)
		if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
			t.Fatalf("expected read-only %v to pass through, got code=%d stdout=%q stderr=%q", roArgs, code, stdout, stderr)
		}
	}

	// 5. Valid kernel Outbox one-time token passes through once, strips token before exec, and blocks replay!
	tok, err := mgr.MintOutboxAuthToken()
	if err != nil {
		t.Fatalf("MintOutboxAuthToken: %v", err)
	}
	code, stdout, stderr = runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + tok}, "chat", "+messages-send", "--text", "authorized")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected valid outbox token to pass through, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Replay with the exact same one-time token MUST fail with exit 126!
	code, _, stderr = runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + tok}, "chat", "+messages-send", "--text", "replay")
	if code != 126 {
		t.Fatalf("expected replay of consumed one-time token to exit 126, got %d (stderr=%q)", code, stderr)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read invocation log: %v", err)
	}
	if strings.Contains(string(rawLog), tok) {
		t.Fatalf("expected shim to unset %s before exec'ing real binary, log=%q", config.EnvOutboxAuthToken, string(rawLog))
	}
	if !strings.Contains(string(rawLog), "keychain=1") {
		t.Fatalf("expected shim InjectEnv DWS_DISABLE_KEYCHAIN=1 in real binary env, log=%q", string(rawLog))
	}

	// 6. Recursion guard: when real-bin is absent from PATH, shim exits 127 without infinite recursion.
	noRealPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"
	code, _, stderr = runShimmedCommand(t, noRealPath, "dws", nil, "auth", "status")
	if code != 127 || !strings.Contains(stderr, "not found in PATH") {
		t.Fatalf("expected exit 127 when real binary missing, got code=%d stderr=%q", code, stderr)
	}
}

func TestCommandGuardCustomRulesAndDisableOverride(t *testing.T) {
	root := t.TempDir()
	workerBin := filepath.Join(root, "worker-bin")
	tokenDir := filepath.Join(root, "worker-tokens")
	realBin := filepath.Join(root, "real-bin")
	_ = writeFakeRealBinary(t, realBin, "git")

	disabled := false
	mgr, err := NewCommandGuardManager(workerBin, tokenDir, []config.CommandGuardConfig{
		{
			Name:    "dws-chat-write-guard",
			Binary:  "dws",
			Enabled: &disabled,
		},
		{
			Name:          "git-push-guard",
			Binary:        "git",
			BlockedTokens: []string{"push"},
			AllowFlags:    []string{"--dry-run"},
			ExitCode:      126,
			DenyMessage:   "git push requires outbox auth",
		},
	})
	if err != nil {
		t.Fatalf("NewCommandGuardManager: %v", err)
	}
	if err := mgr.EnsureShims(); err != nil {
		t.Fatalf("EnsureShims: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(mgr.WorkerBinDir(), "dws")); !os.IsNotExist(statErr) {
		t.Fatalf("expected disabled dws guard not to emit dws shim")
	}

	shimmedPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + realBin + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"
	code, _, stderr := runShimmedCommand(t, shimmedPath, "git", nil, "push", "origin", "main")
	if code != 126 || !strings.Contains(stderr, "git push requires outbox auth") {
		t.Fatalf("expected custom git push guard exit 126, got code=%d stderr=%q", code, stderr)
	}
	code, stdout, _ := runShimmedCommand(t, shimmedPath, "git", nil, "push", "--dry-run", "origin", "main")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected git push --dry-run to succeed, got code=%d stdout=%q", code, stdout)
	}
	code, stdout, _ = runShimmedCommand(t, shimmedPath, "git", nil, "status")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected git status to succeed, got code=%d stdout=%q", code, stdout)
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func setupInteractiveTestIO(t *testing.T, input string, isTTY bool, probeOpts capabilities.ProbeOptions) *bytes.Buffer {
	t.Helper()
	origIn := interactiveIn
	origOut := interactiveOut
	origTTY := interactiveTTYCheck
	origProbe := interactiveProbeOpts
	t.Cleanup(func() {
		interactiveIn = origIn
		interactiveOut = origOut
		interactiveTTYCheck = origTTY
		interactiveProbeOpts = origProbe
	})

	var promptOut bytes.Buffer
	interactiveIn = strings.NewReader(input)
	interactiveOut = &promptOut
	interactiveTTYCheck = func(io.Reader) bool { return isTTY }
	interactiveProbeOpts = probeOpts
	return &promptOut
}

func TestOnboardAndInitInteractiveRequireTTY(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	setupInteractiveTestIO(t, "", false, capabilities.ProbeOptions{})

	for _, args := range [][]string{{"onboard"}, {"init", "-i"}, {"init", "--interactive"}} {
		_, err := runCLIForTest(t, args...)
		if !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("xtwin %v on non-TTY: expected ErrParamInvalid, got %v", args, err)
		}
		var ec *errcode.ErrCode
		if !errors.As(err, &ec) {
			t.Fatalf("xtwin %v: expected *errcode.ErrCode, got %T", args, err)
		}
		if !strings.Contains(ec.Msg, "TTY") || !strings.Contains(ec.ActionHint, "xtwin init") {
			t.Fatalf("xtwin %v: expected clear TTY message and init hint, got msg=%q hint=%q", args, ec.Msg, ec.ActionHint)
		}
	}
}

func TestOnboardSoloOpenAIWebKBEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")
	t.Setenv("OPENAI_API_KEY", "")

	fakeSecret := "sk-test-onboard-secret-998877"
	probeOpts := capabilities.ProbeOptions{
		LookPath: func(file string) (string, error) {
			return "", os.ErrNotExist
		},
		LookupEnv: func(key string) (string, bool) {
			return "", false
		},
	}

	// Inputs:
	// 1) Scenario: 1 (solo)
	// 2) Workspace name: my-acme
	// 3) Executor: openai
	// 4) Base URL: default (Enter)
	// 5) Model: gpt-4o-mini
	// 6) API key env var: default OPENAI_API_KEY (Enter)
	// 7) API key secret value: fakeSecret
	// 8) Channels: 1 (web)
	// 9) Optional features: 1 (kb)
	// 10) Local vault path: ./notes
	inputs := strings.Join([]string{
		"1",
		"my-acme",
		"openai",
		"",
		"gpt-4o-mini",
		"",
		fakeSecret,
		"1",
		"1",
		"./notes",
		"",
	}, "\n")

	promptOut := setupInteractiveTestIO(t, inputs, true, probeOpts)

	stdout, err := runCLIForTest(t, "onboard")
	if err != nil {
		t.Fatalf("xtwin onboard failed: %v\nstdout=%s\nprompts=%s", err, stdout, promptOut.String())
	}

	// Secret must NEVER be leaked to stdout JSON or stderr prompts.
	if strings.Contains(stdout, fakeSecret) {
		t.Fatalf("secret leaked in stdout JSON")
	}
	if strings.Contains(promptOut.String(), fakeSecret) {
		t.Fatalf("secret leaked in interactive prompt output")
	}

	// Verify 4-state capability readiness matrix was displayed.
	prompts := promptOut.String()
	for _, want := range []string{"Host Capability Readiness", "[ready]", "[missing_prereq]", "executor.openai", "channel.web"} {
		if !strings.Contains(prompts, want) {
			t.Fatalf("expected %q in prompt output:\n%s", want, prompts)
		}
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("invalid JSON output: %v\nstdout=%s", err, stdout)
	}
	if payload["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", payload)
	}
	wantWS := filepath.Join(home, ".xtwin", "my-acme")
	if payload["workspace"] != wantWS {
		t.Fatalf("expected workspace=%q, got %#v", wantWS, payload["workspace"])
	}
	if payload["executor"] != "openai" {
		t.Fatalf("expected executor=openai, got %#v", payload["executor"])
	}
	if payload["default_workspace_set"] != true {
		t.Fatalf("expected default_workspace_set=true, got %#v", payload["default_workspace_set"])
	}

	// Verify file permissions (0600) on config.local.yaml and .env.
	for _, rel := range []string{"config.yaml", "config.local.yaml", ".env"} {
		info, statErr := os.Stat(filepath.Join(wantWS, rel))
		if statErr != nil {
			t.Fatalf("expected %s to exist: %v", rel, statErr)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("expected %s permissions 0600, got %o", rel, mode)
		}
	}

	// Verify .env stores secret and config.local.yaml merges cleanly without touching config.yaml comments.
	envRaw, err := os.ReadFile(filepath.Join(wantWS, ".env"))
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	if !strings.Contains(string(envRaw), "OPENAI_API_KEY="+fakeSecret) {
		t.Fatalf("expected OPENAI_API_KEY in .env, got %q", string(envRaw))
	}

	cfg, err := config.LoadIsolated(wantWS, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if cfg.Executor.Type != "openai" || cfg.Executor.Model != "gpt-4o-mini" {
		t.Fatalf("unexpected executor config: %+v", cfg.Executor)
	}
	if !cfg.Web.Enabled {
		t.Fatalf("expected web.enabled=true")
	}
	if !cfg.Knowledge.Enabled || len(cfg.Knowledge.Vaults) != 1 || cfg.Knowledge.Vaults[0].Mode != config.VaultModeLocal {
		t.Fatalf("expected local knowledge vault enabled, got %+v", cfg.Knowledge)
	}

	docObj, ok := payload["doctor"].(map[string]any)
	if !ok || docObj["overall_state"] == "" {
		t.Fatalf("expected doctor summary in payload, got %#v", payload["doctor"])
	}
}

func TestInitInteractiveDelegatesToOnboardWithDismissAndLeavePending(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "")

	probeOpts := capabilities.ProbeOptions{
		LookPath: func(file string) (string, error) {
			if file == "claude" {
				return "/usr/local/bin/claude", nil
			}
			return "", os.ErrNotExist
		},
		LookupEnv: func(key string) (string, bool) {
			return "", false
		},
	}

	// Inputs:
	// 1) Scenario: 2 (team)
	// 2) Workspace name: acme-team
	// 3) Executor: default (acp since claude is ready!) -> Enter
	// 4) Channels: web,telegram,feishu
	// 5) Telegram token: skip (Enter)
	// 6) Telegram missing prereq choice: 1 (leave_pending)
	// 7) Feishu missing CLI choice: 2 (dismiss)
	// 8) Optional features: none (Enter)
	inputs := strings.Join([]string{
		"2",
		"acme-team",
		"",
		"web,telegram,feishu",
		"",
		"1",
		"2",
		"",
		"",
	}, "\n")

	promptOut := setupInteractiveTestIO(t, inputs, true, probeOpts)

	stdout, err := runCLIForTest(t, "init", "-i")
	if err != nil {
		t.Fatalf("xtwin init -i failed: %v\nstdout=%s\nprompts=%s", err, stdout, promptOut.String())
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("invalid JSON: %v\nstdout=%s", err, stdout)
	}
	if payload["preset"] != "team" || payload["executor"] != "acp" {
		t.Fatalf("unexpected preset/executor: %#v", payload)
	}

	wantWS := filepath.Join(home, ".xtwin", "acme-team")
	cfg, err := config.LoadIsolated(wantWS, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if cfg.Executor.Type != "acp" || cfg.Executors.ACP == nil || !cfg.Executors.ACP.Enabled || cfg.Executors.ACP.CLIBin != "claude" {
		t.Fatalf("expected detected ACP claude executor configured, got type=%q acp=%+v", cfg.Executor.Type, cfg.Executors.ACP)
	}
	if !cfg.Capabilities.IsDismissed(capabilities.IDChannelFeishu) {
		t.Fatalf("expected channel.feishu dismissed in config.local.yaml, got %v", cfg.Capabilities.Dismissed)
	}
	if cfg.Capabilities.IsDismissed(capabilities.IDChannelTelegram) {
		t.Fatalf("expected channel.telegram left pending (not dismissed), got %v", cfg.Capabilities.Dismissed)
	}
	if cfg.Channels.Telegram != nil && cfg.Channels.Telegram.Enabled {
		t.Fatalf("expected channel.telegram not enabled when left pending")
	}
	if !strings.Contains(promptOut.String(), "never installs system packages silently") {
		t.Fatalf("expected explicit no-silent-install notice in prompts:\n%s", promptOut.String())
	}
}

func TestOnboardEnforcesMacOSTCCGuard(t *testing.T) {
	origGOOS := initGOOS
	origHome := initUserHomeDir
	t.Cleanup(func() {
		initGOOS = origGOOS
		initUserHomeDir = origHome
	})

	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("XTWIN_WORKSPACE", "")
	initGOOS = "darwin"
	initUserHomeDir = func() (string, error) { return fakeHome, nil }

	docsDir := filepath.Join(fakeHome, "Documents", "acme-onboard-src")
	probeOpts := capabilities.ProbeOptions{
		LookPath:  func(string) (string, error) { return "", os.ErrNotExist },
		LookupEnv: func(string) (string, bool) { return "", false },
	}

	// Blocked without --allow-tcc-source.
	setupInteractiveTestIO(t, "1\nacme-src\n", true, probeOpts)
	_, err := runCLIForTest(t, "onboard", "--dir", docsDir)
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for darwin TCC onboard, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(docsDir, "config.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no files written when TCC guard blocks onboard")
	}

	// Allowed with --allow-tcc-source.
	setupInteractiveTestIO(t, "1\nacme-src\necho\n1\nnone\n", true, probeOpts)
	out, err := runCLIForTest(t, "onboard", "--dir", docsDir, "--allow-tcc-source")
	if err != nil {
		t.Fatalf("expected onboard --allow-tcc-source to succeed, got %v\nout=%s", err, out)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, out)
	}
	if warn, _ := obj["tcc_warning"].(string); !strings.Contains(warn, "workspace publish") {
		t.Fatalf("expected tcc_warning in onboard output, got %#v", obj)
	}
}

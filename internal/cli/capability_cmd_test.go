package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestEnableListAndNoArgListsAllCapabilities(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	ws := filepath.Join(home, ".xtwin", "cap-list-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	for _, args := range [][]string{
		{"enable", "--workspace", ws},
		{"enable", "--list", "--workspace", ws},
	} {
		out, err := runCLIForTest(t, args...)
		if err != nil {
			t.Fatalf("xtwin %v failed: %v\nout=%s", args, err, out)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("invalid JSON: %v\nout=%s", err, out)
		}
		if payload["ok"] != true {
			t.Fatalf("expected ok=true, got %#v", payload)
		}
		caps, ok := payload["capabilities"].([]any)
		if !ok || len(caps) != len(capabilities.Catalog()) {
			t.Fatalf("expected %d capabilities, got %#v", len(capabilities.Catalog()), payload["capabilities"])
		}
	}
}

func TestEnableAndDisablePreservesConfigYAMLAndProtectsSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "")

	ws := filepath.Join(home, ".xtwin", "cap-toggle-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	cfgPath := filepath.Join(ws, "config.yaml")
	origConfigBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}

	// 1. Disable channel.telegram first (dismiss it).
	disOut, err := runCLIForTest(t, "disable", capabilities.IDChannelTelegram, "--workspace", ws)
	if err != nil {
		t.Fatalf("disable failed: %v\nout=%s", err, disOut)
	}
	var disObj map[string]any
	if err := json.Unmarshal([]byte(disOut), &disObj); err != nil {
		t.Fatalf("invalid disable JSON: %v\nout=%s", err, disOut)
	}
	if disObj["state"] != string(capabilities.StateExplicitlyDisabled) {
		t.Fatalf("expected explicitly_disabled after disable, got %#v", disObj)
	}

	// Verify config.yaml comments/content are 100% untouched byte-for-byte.
	afterDisableBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml after disable: %v", err)
	}
	if string(afterDisableBytes) != string(origConfigBytes) {
		t.Fatalf("config.yaml was modified by disable; expected byte-for-byte preservation")
	}

	// 2. Enable channel.telegram with --env TELEGRAM_BOT_TOKEN=<secret> (removes dismissal, writes .env 0600).
	secretToken := "123456:fake-telegram-bot-secret-xyz"
	enOut, err := runCLIForTest(t, "enable", capabilities.IDChannelTelegram, "--workspace", ws, "--env", "TELEGRAM_BOT_TOKEN="+secretToken)
	if err != nil {
		t.Fatalf("enable failed: %v\nout=%s", err, enOut)
	}
	if strings.Contains(enOut, secretToken) {
		t.Fatalf("secret token leaked in enable JSON output")
	}

	var enObj map[string]any
	if err := json.Unmarshal([]byte(enOut), &enObj); err != nil {
		t.Fatalf("invalid enable JSON: %v\nout=%s", err, enOut)
	}
	if enObj["ok"] != true || enObj["state"] != string(capabilities.StateEnabled) || enObj["healthy"] != true {
		t.Fatalf("expected enabled+healthy telegram after enable, got %#v", enObj)
	}

	// Check 0600 permissions on config.local.yaml and .env.
	for _, rel := range []string{"config.local.yaml", ".env"} {
		info, statErr := os.Stat(filepath.Join(ws, rel))
		if statErr != nil {
			t.Fatalf("expected %s to exist: %v", rel, statErr)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("expected %s permissions 0600, got %o", rel, mode)
		}
	}

	// Check config.yaml is STILL untouched byte-for-byte.
	afterEnableBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.yaml after enable: %v", err)
	}
	if string(afterEnableBytes) != string(origConfigBytes) {
		t.Fatalf("config.yaml was modified by enable; expected byte-for-byte preservation")
	}

	// Check loaded config reflects enabled telegram and cleared dismissal.
	cfg, err := config.LoadIsolated(ws, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if cfg.Channels.Telegram == nil || !cfg.Channels.Telegram.Enabled {
		t.Fatalf("expected channels.telegram.enabled=true, got %+v", cfg.Channels.Telegram)
	}
	if cfg.Capabilities.IsDismissed(capabilities.IDChannelTelegram) {
		t.Fatalf("expected channel.telegram removed from capabilities.dismissed, got %v", cfg.Capabilities.Dismissed)
	}

	// 3. Unknown capability ID and malformed --env are rejected cleanly.
	if _, err := runCLIForTest(t, "enable", "does.not.exist", "--workspace", ws); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown capability, got %v", err)
	}
	if _, err := runCLIForTest(t, "enable", capabilities.IDChannelWeb, "--workspace", ws, "--env", "NO_EQUALS"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for malformed --env, got %v", err)
	}
	if _, err := runCLIForTest(t, "disable", "does.not.exist", "--workspace", ws); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown disable ID, got %v", err)
	}
}

func TestEnableInteractiveSecretPromptOnTTY(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "")

	ws := filepath.Join(home, ".xtwin", "cap-tty-enable-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	secretToken := "987654:tty-secret-token-abc"
	probeOpts := capabilities.ProbeOptions{
		LookPath:  func(string) (string, error) { return "", os.ErrNotExist },
		LookupEnv: func(string) (string, bool) { return "", false },
	}
	promptOut := setupInteractiveTestIO(t, secretToken+"\n", true, probeOpts)

	out, err := runCLIForTest(t, "enable", capabilities.IDChannelTelegram, "--workspace", ws)
	if err != nil {
		t.Fatalf("enable with TTY prompt failed: %v\nout=%s", err, out)
	}
	if strings.Contains(out, secretToken) || strings.Contains(promptOut.String(), secretToken) {
		t.Fatalf("secret token leaked in stdout or prompt output")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, out)
	}
	if obj["state"] != string(capabilities.StateEnabled) || obj["healthy"] != true {
		t.Fatalf("expected enabled+healthy after interactive secret entry, got %#v", obj)
	}
}

func TestDoctorIncludesCapabilitiesAndFixRequiresTTY(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	ws := filepath.Join(home, ".xtwin", "doc-cap-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	// 1. Standard `xtwin doctor` returns incremental `capabilities` report cleanly.
	docOut, err := runCLIForTest(t, "doctor", "--workspace", ws)
	if err != nil {
		t.Fatalf("doctor failed: %v\nout=%s", err, docOut)
	}
	var docObj map[string]any
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v\nout=%s", err, docOut)
	}
	if docObj["ok"] != true {
		t.Fatalf("expected doctor ok=true, got %#v", docObj)
	}
	if _, hasCaps := docObj["capabilities"]; !hasCaps {
		t.Fatalf("expected capabilities field in doctor JSON output: %s", docOut)
	}

	// 2. Non-TTY `xtwin doctor --fix` fails fast with clear hint instead of hanging.
	setupInteractiveTestIO(t, "", false, capabilities.ProbeOptions{})
	_, fixErr := runCLIForTest(t, "doctor", "--fix", "--workspace", ws)
	if !errors.Is(fixErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on non-TTY doctor --fix, got %v", fixErr)
	}
	var ec *errcode.ErrCode
	if !errors.As(fixErr, &ec) || !strings.Contains(ec.Msg, "TTY") {
		t.Fatalf("expected clear TTY error hint, got %v", fixErr)
	}
}

func TestDoctorFixInteractiveConfigureSkipDismiss(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITCODE_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")

	ws := filepath.Join(home, ".xtwin", "doc-fix-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}
	origCfg, err := os.ReadFile(filepath.Join(ws, "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}

	// Simulate host where all CLIs exist except dws (so missing_prereq items are deterministic):
	// Missing prereq items in catalog order:
	// 1. executor.openai (missing OPENAI_API_KEY) -> choose 1 (configure) + enter secret
	// 2. channel.telegram (missing TELEGRAM_BOT_TOKEN) -> choose 2 (skip)
	// 3. channel.dingtalk (missing dws CLI) -> choose 3 (dismiss)
	// 4. knowledge.embeddings (missing OPENAI_API_KEY) -> choose 2 (skip)
	// 5. integration.forge (missing GITHUB/GITCODE/GITLAB token) -> choose 3 (dismiss)
	probeOpts := capabilities.ProbeOptions{
		LookPath: func(file string) (string, error) {
			if file == "dws" {
				return "", os.ErrNotExist
			}
			return "/usr/local/bin/" + file, nil
		},
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}

	secretKey := "sk-doctor-fix-secret-4242"
	inputs := strings.Join([]string{
		"1",       // executor.openai -> configure now
		secretKey, // OPENAI_API_KEY value
		"2",       // channel.telegram -> skip
		"3",       // channel.dingtalk -> explicitly dismiss
		"2",       // knowledge.embeddings -> skip
		"3",       // integration.forge -> explicitly dismiss
		"",
	}, "\n")

	promptOut := setupInteractiveTestIO(t, inputs, true, probeOpts)

	out, err := runCLIForTest(t, "doctor", "--fix", "--workspace", ws)
	if err != nil {
		t.Fatalf("doctor --fix failed: %v\nout=%s\nprompts=%s", err, out, promptOut.String())
	}
	if strings.Contains(out, secretKey) || strings.Contains(promptOut.String(), secretKey) {
		t.Fatalf("secret leaked in doctor --fix output")
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, out)
	}
	if payload["ok"] != true {
		t.Fatalf("expected ok=true, got %#v", payload)
	}

	// Verify config.yaml stayed untouched.
	afterCfg, err := os.ReadFile(filepath.Join(ws, "config.yaml"))
	if err != nil {
		t.Fatalf("read config.yaml after doctor --fix: %v", err)
	}
	if string(afterCfg) != string(origCfg) {
		t.Fatalf("config.yaml was modified by doctor --fix")
	}

	// Verify config.local.yaml and .env reflect configure / skip / dismiss decisions.
	cfg, err := config.LoadIsolated(ws, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if cfg.Executor.Type != "openai" {
		t.Fatalf("expected executor.type=openai after doctor --fix configure, got %q", cfg.Executor.Type)
	}
	if !cfg.Capabilities.IsDismissed(capabilities.IDChannelDingTalk) || !cfg.Capabilities.IsDismissed(capabilities.IDIntegrationForge) {
		t.Fatalf("expected dingtalk and forge dismissed in config.local.yaml, got %v", cfg.Capabilities.Dismissed)
	}
	if cfg.Capabilities.IsDismissed(capabilities.IDChannelTelegram) {
		t.Fatalf("expected skipped channel.telegram not dismissed, got %v", cfg.Capabilities.Dismissed)
	}
	envBytes, err := os.ReadFile(filepath.Join(ws, ".env"))
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	if !strings.Contains(string(envBytes), "OPENAI_API_KEY="+secretKey) {
		t.Fatalf("expected OPENAI_API_KEY written to .env")
	}
}

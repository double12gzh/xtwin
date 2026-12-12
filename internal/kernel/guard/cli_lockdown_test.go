package guard

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestSanitizeSubprocessEnvStripsDangerousAndRespectsAllowlist(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/dev",
		"LD_PRELOAD=/tmp/evil.so",
		"ld_library_path=/tmp/evil-lib",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib",
		"DYLD_FRAMEWORK_PATH=/tmp/evil-fw",
		"NODE_OPTIONS=--require=/tmp/evil.js",
		"NODE_PATH=/tmp/evil-node",
		"PYTHONPATH=/tmp/evil-py",
		"PYTHONSTARTUP=/tmp/evil_start.py",
		"RUBYOPT=-r/tmp/evil.rb",
		"PERL5OPT=-Mevil",
		"JAVA_TOOL_OPTIONS=-javaagent:/tmp/evil.jar",
		"DOTNET_STARTUP_HOOKS=/tmp/evil.dll",
		"GIT_CONFIG_GLOBAL=/tmp/evil.gitconfig",
		"GIT_CONFIG_PARAMETERS='core.fsmonitor=/tmp/evil'",
		"GIT_SSH_COMMAND=ssh -o ProxyCommand=evil",
		"GIT_EXEC_PATH=/tmp/evil-git-exec",
		"BASH_ENV=/tmp/evil-bash-env",
		"ENV=/tmp/evil-sh-env",
		"ZDOTDIR=/tmp/evil-zsh",
		"BASH_FUNC_evil%%=() { :; }",
		config.EnvOutboxAuthToken + "=ambient-secret-token",
		"XTWIN_CALLER_TOKEN=spoofed-caller-token",
	}

	env, stripped := SanitizeSubprocessEnv(SubprocessEnvSpec{
		BaseEnv: base,
		ExplicitEnv: map[string]string{
			"SAFE_CONFIG_VAR":         "ok",
			"LD_AUDIT":                "/tmp/evil-audit.so",
			config.EnvOutboxAuthToken: "explicit-spoof",
		},
		ExtraEnv: []string{
			"XTWIN_AGENT=dev",
			"XTWIN_CALLER_TOKEN=minted-token",
		},
		EnvAllowlist: []string{"NODE_OPTIONS", "PYTHONPATH", config.EnvOutboxAuthToken},
		StripKeys:    []string{"XTWIN_CALLER_TOKEN"},
	})

	envMap := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("unexpected malformed env entry %q", entry)
		}
		envMap[k] = v
	}

	// Safe & allowlisted entries pass through.
	if envMap["PATH"] != "/usr/bin:/bin" || envMap["HOME"] != "/home/dev" {
		t.Fatalf("expected base safe vars preserved, got %+v", envMap)
	}
	if envMap["SAFE_CONFIG_VAR"] != "ok" {
		t.Fatalf("expected explicit safe var preserved, got %+v", envMap)
	}
	if envMap["NODE_OPTIONS"] != "--require=/tmp/evil.js" {
		t.Fatalf("expected allowlisted NODE_OPTIONS to pass through, got %q", envMap["NODE_OPTIONS"])
	}
	if envMap["PYTHONPATH"] != "/tmp/evil-py" {
		t.Fatalf("expected allowlisted PYTHONPATH to pass through, got %q", envMap["PYTHONPATH"])
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0, got %q", envMap["GIT_TERMINAL_PROMPT"])
	}
	if envMap["XTWIN_CALLER_TOKEN"] != "minted-token" {
		t.Fatalf("expected ExtraEnv minted token to override stripped ambient token, got %q", envMap["XTWIN_CALLER_TOKEN"])
	}

	// Non-allowlisted dangerous vars & internal privilege tokens must be absent.
	for _, blocked := range []string{
		"LD_PRELOAD", "ld_library_path", "LD_AUDIT",
		"DYLD_INSERT_LIBRARIES", "DYLD_FRAMEWORK_PATH",
		"NODE_PATH", "PYTHONSTARTUP", "RUBYOPT", "PERL5OPT",
		"JAVA_TOOL_OPTIONS", "DOTNET_STARTUP_HOOKS",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_PARAMETERS", "GIT_SSH_COMMAND", "GIT_EXEC_PATH",
		"BASH_ENV", "ENV", "ZDOTDIR", "BASH_FUNC_evil%%",
		config.EnvOutboxAuthToken,
	} {
		if _, exists := envMap[blocked]; exists {
			t.Fatalf("expected dangerous/internal env key %q stripped, but found value %q", blocked, envMap[blocked])
		}
	}

	if !slices.Contains(stripped, "LD_PRELOAD") || !slices.Contains(stripped, "BASH_ENV") {
		t.Fatalf("expected stripped keys list to record stripped variables, got %v", stripped)
	}
}

func TestPrepareSubprocessLockdownCWDAndGitConfig(t *testing.T) {
	// 1. Empty CWD when RequireCWD is true -> ErrParamMissing.
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{RequireCWD: true}); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty required CWD, got %v", err)
	}

	// 2. Non-existent CWD -> ErrParamInvalid.
	missingDir := filepath.Join(t.TempDir(), "missing")
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{CWD: missingDir}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for missing CWD, got %v", err)
	}

	// 3. Regular file as CWD -> ErrParamInvalid.
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{CWD: filePath}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for non-dir CWD, got %v", err)
	}

	// 4. AllowedRoots containment & symlink escape rejection -> ErrSecurityHighRisk.
	allowedRoot := t.TempDir()
	insideDir := filepath.Join(allowedRoot, "repo")
	if err := os.MkdirAll(insideDir, 0o750); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	escapeLink := filepath.Join(allowedRoot, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:          insideDir,
		AllowedRoots: []string{allowedRoot},
	}); err != nil {
		t.Fatalf("expected CWD inside allowedRoot to pass, got %v", err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:          outsideDir,
		AllowedRoots: []string{allowedRoot},
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for CWD outside allowedRoot, got %v", err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:          escapeLink,
		AllowedRoots: []string{allowedRoot},
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for symlink escaping allowedRoot, got %v", err)
	}

	// 5. ReadOnlyRoots rejects mutating dispatch unless ReadOnly=true.
	roDir := t.TempDir()
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:           roDir,
		ReadOnlyRoots: []string{roDir},
		ReadOnly:      false,
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for mutating launch inside ReadOnlyRoots, got %v", err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:           roDir,
		ReadOnlyRoots: []string{roDir},
		ReadOnly:      true,
	}); err != nil {
		t.Fatalf("expected ReadOnly=true inside ReadOnlyRoots to pass, got %v", err)
	}

	// 6. Dangerous .git/config rejected pre-launch -> ErrSecurityHighRisk.
	evilRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(evilRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".git", "config"), []byte("[core]\n\tfsmonitor = /tmp/pwn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{CWD: evilRepo}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for dangerous .git/config, got %v", err)
	}
}

func TestPrepareSubprocessLockdownReadOnlyAndToolBoundary(t *testing.T) {
	wsDir := t.TempDir()

	// Read-only dispatch blocks mutating tools and write approval mode.
	for _, mutTools := range [][]string{
		{"read", "write"},
		{"edit"},
		{"bash"},
		{"*"},
		{"repo__delete"},
	} {
		if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
			CWD:            wsDir,
			ReadOnly:       true,
			ToolsAllowlist: mutTools,
		}); !errors.Is(err, errcode.ErrGateBlocked) {
			t.Fatalf("expected ErrGateBlocked for read_only tools %v, got %v", mutTools, err)
		}
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:          wsDir,
		ReadOnly:     true,
		ApprovalMode: "write",
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for read_only with write approval_mode, got %v", err)
	}

	// Read-only dispatch with inspection tools succeeds.
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:            wsDir,
		ReadOnly:       true,
		ToolsAllowlist: []string{"read", "grep", "resource__read_chunk", "kb__search"},
	}); err != nil {
		t.Fatalf("expected read-only inspection tools to pass, got %v", err)
	}

	// ToolBoundary enforces outer allowlist ceiling.
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "kb__search"},
		ToolBoundary:   []string{"read", "kb__*"},
	}); err != nil {
		t.Fatalf("expected tools within ToolBoundary to pass, got %v", err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "bash"},
		ToolBoundary:   []string{"read", "kb__*"},
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for tool outside ToolBoundary, got %v", err)
	}
	if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
		CWD:            wsDir,
		ToolsAllowlist: nil,
		ToolBoundary:   []string{"read"},
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unbounded tools when ToolBoundary is restricted, got %v", err)
	}

	// Malformed / flag-injected tool identifiers rejected with ErrParamInvalid.
	for _, bad := range []string{"--dangerously-skip-permissions", "read;rm -rf /", "a,b"} {
		if _, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
			CWD:            wsDir,
			ToolsAllowlist: []string{bad},
		}); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for malformed tool %q, got %v", bad, err)
		}
	}
}

func TestPrepareSubprocessLockdownConcurrentRace(t *testing.T) {
	wsDir := t.TempDir()
	policy := SubprocessLockdownPolicy{
		AllowedRoots: []string{wsDir},
		ToolBoundary: []string{"read", "grep"},
		EnvAllowlist: []string{"NODE_OPTIONS"},
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cloned := policy.Clone()
			res, err := PrepareSubprocessLockdown(SubprocessLockdownSpec{
				CWD:            wsDir,
				AllowedRoots:   cloned.AllowedRoots,
				ReadOnly:       IsReadOnlyDispatch(map[string]string{MetaKeyReadOnly: MetaFlagTrue}),
				ToolsAllowlist: []string{"read"},
				ToolBoundary:   cloned.ToolBoundary,
				BaseEnv:        []string{"LD_PRELOAD=/evil.so", "NODE_OPTIONS=--max-old-space-size=2048", "SAFE=1"},
				EnvAllowlist:   cloned.EnvAllowlist,
			})
			if err != nil {
				t.Errorf("concurrent PrepareSubprocessLockdown failed: %v", err)
				return
			}
			if !slices.Contains(res.Env, "NODE_OPTIONS=--max-old-space-size=2048") {
				t.Errorf("expected allowlisted NODE_OPTIONS in %v", res.Env)
			}
			if slices.Contains(res.Env, "LD_PRELOAD=/evil.so") {
				t.Errorf("expected LD_PRELOAD stripped in %v", res.Env)
			}
		}()
	}
	wg.Wait()
}

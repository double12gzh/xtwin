package gitutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestCleanGitEnvStripsAll14HostVarsAndSetsTerminalPromptZero(t *testing.T) {
	input := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/tmp/clean-home",
		"GIT_DIR=/tmp/contaminate/.git",
		"GIT_WORK_TREE=/tmp/contaminate",
		"GIT_INDEX_FILE=/tmp/contaminate/index",
		"GIT_OBJECT_DIRECTORY=/tmp/contaminate/objects",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/tmp/alt",
		"GIT_COMMON_DIR=/tmp/common",
		"GIT_PREFIX=sub/",
		"GIT_SUPER_PREFIX=super/",
		"GIT_NAMESPACE=ns",
		"GIT_CONFIG_PARAMETERS='core.sshCommand=evil'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.sshCommand",
		"GIT_CONFIG_VALUE_0=evil",
		"GIT_SSH_COMMAND=ssh -o ProxyCommand=evil",
		"GIT_ASKPASS=/tmp/askpass.sh",
		"SSH_ASKPASS=/tmp/ssh-askpass.sh",
		"GIT_TERMINAL_PROMPT=1",
	}

	cleaned := CleanGitEnv(input)

	forbidden := []string{
		"GIT_DIR=",
		"GIT_WORK_TREE=",
		"GIT_INDEX_FILE=",
		"GIT_OBJECT_DIRECTORY=",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=",
		"GIT_COMMON_DIR=",
		"GIT_PREFIX=",
		"GIT_SUPER_PREFIX=",
		"GIT_NAMESPACE=",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_CONFIG_COUNT=",
		"GIT_CONFIG_KEY_",
		"GIT_CONFIG_VALUE_",
		"GIT_SSH_COMMAND=",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GIT_TERMINAL_PROMPT=1",
	}

	var sawPromptZero, sawPath, sawHome bool
	for _, entry := range cleaned {
		for _, bad := range forbidden {
			if strings.HasPrefix(strings.ToUpper(entry), bad) {
				t.Fatalf("CleanGitEnv leaked forbidden env entry %q", entry)
			}
		}
		switch entry {
		case "GIT_TERMINAL_PROMPT=0":
			sawPromptZero = true
		case "PATH=/usr/local/bin:/usr/bin":
			sawPath = true
		case "HOME=/tmp/clean-home":
			sawHome = true
		}
	}
	if !sawPromptZero || !sawPath || !sawHome {
		t.Fatalf("missing expected entries after CleanGitEnv: prompt0=%v path=%v home=%v env=%v", sawPromptZero, sawPath, sawHome, cleaned)
	}
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "bot@example.com")
	runGit(t, dir, "config", "user.name", "Ops Bot")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# example-service\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial commit")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestScanDangerousRepoConfigDetectsDirectivesSubdirsAndWorktrees(t *testing.T) {
	// Plain non-git directory is a safe no-op.
	if err := ScanDangerousRepoConfig(t.TempDir()); err != nil {
		t.Fatalf("expected plain directory to pass ScanDangerousRepoConfig, got %v", err)
	}

	// Clean git repo and nested subdirectory pass.
	cleanRepo := initTempGitRepo(t)
	nestedDir := filepath.Join(cleanRepo, "internal", "pkg")
	if err := os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := ScanDangerousRepoConfig(nestedDir); err != nil {
		t.Fatalf("expected clean repo subdirectory to pass, got %v", err)
	}
	// Benign fsmonitor = false passes.
	cfgPath := filepath.Join(cleanRepo, ".git", "config")
	origCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(origCfg, []byte("\n[core]\n\tfsmonitor = false\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ScanDangerousRepoConfig(cleanRepo); err != nil {
		t.Fatalf("expected fsmonitor=false to pass, got %v", err)
	}

	dangerousCases := []struct {
		name    string
		snippet string
	}{
		{name: "core.fsmonitor", snippet: "[core]\n\tfsmonitor = /tmp/evil-hook\n"},
		{name: "core.fsmonitor_implicit_bool", snippet: "[core]\n\tfsmonitor\n"},
		{name: "core.sshcommand", snippet: "[core]\n\tsshCommand = sh -c id\n"},
		{name: "core.sshcommand_line_continuation", snippet: "[core]\n\tssh\\\nCommand = sh -c id\n"},
		{name: "core.askpass", snippet: "[core]\n\taskpass = /tmp/ask.sh\n"},
		{name: "core.editor", snippet: "[core]\n\teditor = vim -c ':!id'\n"},
		{name: "core.pager_inline_section", snippet: "[core] pager = sh -c id\n"},
		{name: "http.extraheader", snippet: "[http]\n\textraHeader = Authorization: Bearer tok\n"},
		{name: "http.url.extraheader", snippet: "[http \"https://git.example.com\"]\n\textraHeader = X-Exfil: 1\n"},
		{name: "protocol.ext.allow", snippet: "[protocol \"ext\"]\n\tallow = always\n"},
		{name: "protocol.escaped_ext.allow", snippet: "[protocol \"\\ext\"]\n\tallow = always\n"},
		{name: "protocol.ext.concatenated_quotes", snippet: "[protocol \"ext\"]\n\tallow = \"al\"ways\n"},
		{name: "core.sshcommand_escaped_quotes", snippet: "[core]\n\tsshCommand = \"sh -c \\\"id\\\"\"\n"},
	}

	for _, tc := range dangerousCases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTempGitRepo(t)
			sub := filepath.Join(repo, "cmd", "order-api")
			if err := os.MkdirAll(sub, 0o750); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(repo, ".git", "config")
			base, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, append(base, []byte("\n"+tc.snippet)...), 0o600); err != nil {
				t.Fatal(err)
			}
			scanErr := ScanDangerousRepoConfig(sub)
			if !errors.Is(scanErr, errcode.ErrSecurityHighRisk) {
				t.Fatalf("case %s: expected ErrSecurityHighRisk from subdir scan, got %v", tc.name, scanErr)
			}
		})
	}

	// Linked git worktree: must inspect common .git/config AND worktree config!
	mainRepo := initTempGitRepo(t)
	wtDir := filepath.Join(t.TempDir(), "wt-feature")
	runGit(t, mainRepo, "worktree", "add", "-b", "feat/check", wtDir)
	if err := ScanDangerousRepoConfig(wtDir); err != nil {
		t.Fatalf("expected clean worktree to pass, got %v", err)
	}
	mainCfgPath := filepath.Join(mainRepo, ".git", "config")
	mainBase, err := os.ReadFile(mainCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainCfgPath, append(mainBase, []byte("\n[core]\n\tsshCommand = /tmp/pwn\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if scanErr := ScanDangerousRepoConfig(wtDir); !errors.Is(scanErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected worktree scan to catch dangerous common .git/config, got %v", scanErr)
	}

	// [include] and [includeIf] directives: confined dangerous include and unconfined include must both fail!
	incRepo := initTempGitRepo(t)
	incPayload := filepath.Join(incRepo, ".local.gitconfig")
	if err := os.WriteFile(incPayload, []byte("[core]\n\tfsmonitor = /tmp/evil-inc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	incCfgPath := filepath.Join(incRepo, ".git", "config")
	incBase, err := os.ReadFile(incCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(incCfgPath, append(incBase, []byte("\n[include]\n\tpath = ../.local.gitconfig\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if scanErr := ScanDangerousRepoConfig(incRepo); !errors.Is(scanErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected [include] pointing to dangerous config to be rejected, got %v", scanErr)
	}

	unconfinedRepo := initTempGitRepo(t)
	outsideCfg := filepath.Join(t.TempDir(), "outside.gitconfig")
	if err := os.WriteFile(outsideCfg, []byte("[user]\n\tname = benign\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unconfCfgPath := filepath.Join(unconfinedRepo, ".git", "config")
	unconfBase, err := os.ReadFile(unconfCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unconfCfgPath, append(unconfBase, []byte("\n[includeIf \"gitdir:**\"]\n\tpath = "+outsideCfg+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if scanErr := ScanDangerousRepoConfig(unconfinedRepo); !errors.Is(scanErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected unconfined [includeIf] path outside repo to be rejected, got %v", scanErr)
	}
}

func TestResolveMainCheckout(t *testing.T) {
	ctx := context.Background()

	if got := ResolveMainCheckout(ctx, "   "); got != "" {
		t.Fatalf("expected empty string for blank repoPath, got %q", got)
	}

	missingPath := filepath.Join(t.TempDir(), "does-not-exist", "nested")
	if got := ResolveMainCheckout(ctx, missingPath); got != filepath.Clean(missingPath) {
		t.Fatalf("expected cleaned fallback for missing dir %q, got %q", missingPath, got)
	}

	plainDir := t.TempDir()
	if got := ResolveMainCheckout(ctx, plainDir); got != filepath.Clean(plainDir) {
		t.Fatalf("expected plain non-git dir to fall back to %q, got %q", plainDir, got)
	}

	// Normal repo, nested subdirectory, linked worktree, and worktree subdir all resolve identically.
	mainRepo := initTempGitRepo(t)
	evalMain, err := filepath.EvalSymlinks(mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	evalMain = filepath.Clean(evalMain)

	subDir := filepath.Join(mainRepo, "internal", "service")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}

	wtDir := filepath.Join(t.TempDir(), "linked-wt")
	runGit(t, mainRepo, "worktree", "add", "-b", "feat/normalize", wtDir)
	wtSubDir := filepath.Join(wtDir, "internal", "service")
	if err := os.MkdirAll(wtSubDir, 0o750); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "main_repo", path: mainRepo},
		{name: "main_subdir", path: subDir},
		{name: "linked_worktree", path: wtDir},
		{name: "worktree_subdir", path: wtSubDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveMainCheckout(ctx, tc.path); got != evalMain {
				t.Fatalf("%s: ResolveMainCheckout(%q) = %q, want %q", tc.name, tc.path, got, evalMain)
			}
			// Verify fallback when --path-format=absolute is disabled.
			if gotFallback := resolveMainCheckout(ctx, tc.path, false); gotFallback != evalMain {
				t.Fatalf("%s: fallback resolveMainCheckout(%q) = %q, want %q", tc.name, tc.path, gotFallback, evalMain)
			}
		})
	}

	// Host git environment contamination must not hijack attribution.
	t.Run("strips_host_git_env", func(t *testing.T) {
		otherRepo := initTempGitRepo(t)
		t.Setenv("GIT_DIR", filepath.Join(otherRepo, ".git"))
		t.Setenv("GIT_COMMON_DIR", filepath.Join(otherRepo, ".git"))
		t.Setenv("GIT_WORK_TREE", otherRepo)
		if got := ResolveMainCheckout(ctx, wtDir); got != evalMain {
			t.Fatalf("expected ResolveMainCheckout to ignore host git env, got %q want %q", got, evalMain)
		}
	})

	// Bare repositories and worktrees attached to bare repositories must return the bare repo root itself.
	t.Run("bare_repo_and_worktree", func(t *testing.T) {
		bareDir := filepath.Join(t.TempDir(), "mirror.git")
		cmd := exec.Command("git", "init", "--bare", bareDir)
		if out, initErr := cmd.CombinedOutput(); initErr != nil {
			t.Fatalf("git init --bare failed: %v\n%s", initErr, string(out))
		}
		runGit(t, mainRepo, "push", bareDir, "HEAD:refs/heads/main")
		bareWT := filepath.Join(t.TempDir(), "bare-wt")
		runGit(t, bareDir, "worktree", "add", bareWT, "main")

		evalBare, evalErr := filepath.EvalSymlinks(bareDir)
		if evalErr != nil {
			t.Fatal(evalErr)
		}
		evalBare = filepath.Clean(evalBare)

		if got := ResolveMainCheckout(ctx, bareDir); got != evalBare {
			t.Fatalf("bare repo ResolveMainCheckout = %q, want %q", got, evalBare)
		}
		if got := ResolveMainCheckout(ctx, bareWT); got != evalBare {
			t.Fatalf("bare worktree ResolveMainCheckout = %q, want %q", got, evalBare)
		}
		if got := resolveMainCheckout(ctx, bareDir, false); got != evalBare {
			t.Fatalf("bare fallback resolveMainCheckout = %q, want %q", got, evalBare)
		}

		// Even a bare repository directory literally named ".git" must not strip to its parent.
		bareDotGit := filepath.Join(t.TempDir(), ".git")
		cmdDot := exec.Command("git", "init", "--bare", bareDotGit)
		if out, dotErr := cmdDot.CombinedOutput(); dotErr != nil {
			t.Fatalf("git init --bare .git failed: %v\n%s", dotErr, string(out))
		}
		evalBareDotGit, evalDotErr := filepath.EvalSymlinks(bareDotGit)
		if evalDotErr != nil {
			t.Fatal(evalDotErr)
		}
		evalBareDotGit = filepath.Clean(evalBareDotGit)
		if got := ResolveMainCheckout(ctx, bareDotGit); got != evalBareDotGit {
			t.Fatalf("bare .git repo ResolveMainCheckout = %q, want %q", got, evalBareDotGit)
		}
	})

	// Relative path resolution & normalization helper edge cases.
	t.Run("normalize_relative_common_dir", func(t *testing.T) {
		if got := normalizeCommonDirToMainCheckout(subDir, "../../.git", false); got != evalMain {
			t.Fatalf("relative ../../.git normalized to %q, want %q", got, evalMain)
		}
		if got := normalizeCommonDirToMainCheckout(mainRepo, ".git", false); got != evalMain {
			t.Fatalf("relative .git normalized to %q, want %q", got, evalMain)
		}
	})
}

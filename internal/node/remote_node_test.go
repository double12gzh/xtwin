package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
)

func TestHelperProcessNodeStdio(t *testing.T) {
	if os.Getenv("XTWIN_TEST_NODE_HELPER") != "1" {
		return
	}
	root := os.Getenv("XTWIN_TEST_NODE_ROOT")
	ro := os.Getenv("XTWIN_TEST_NODE_READONLY") == "1"
	if err := ServeStdio(context.Background(), os.Stdin, os.Stdout, ServerOptions{
		AllowedRoot: root,
		Readonly:    ro,
	}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func initNodeTestGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=NodeTest",
			"GIT_AUTHOR_EMAIL=node@example.com",
			"GIT_COMMITTER_NAME=NodeTest",
			"GIT_COMMITTER_EMAIL=node@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "first commit")

	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("line1\nline2-updated\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "second commit")
}

func helperSubprocessConfig(t *testing.T, allowedRoot string, readonly bool) config.RemoteNodeConfig {
	t.Helper()
	roVal := "0"
	if readonly {
		roVal = "1"
	}
	return config.RemoteNodeConfig{
		AllowedRoot: allowedRoot,
		Readonly:    readonly,
		Command: []string{
			"/usr/bin/env",
			"XTWIN_TEST_NODE_HELPER=1",
			"XTWIN_TEST_NODE_ROOT=" + allowedRoot,
			"XTWIN_TEST_NODE_READONLY=" + roVal,
			os.Args[0],
			"-test.run=^TestHelperProcessNodeStdio$",
		},
	}
}

func TestRemoteNodeStdioServerAndClientConfinementReadonlyAndGit(t *testing.T) {
	ctx := context.Background()
	outerDir := t.TempDir()
	allowedRoot := filepath.Join(outerDir, "allowed")
	secretOutside := filepath.Join(outerDir, "outside-secret.txt")
	if err := os.WriteFile(secretOutside, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(allowedRoot, "order-api")
	initNodeTestGitRepo(t, repoDir)

	// Create a symlink inside allowedRoot pointing outside allowedRoot.
	escapeLink := filepath.Join(allowedRoot, "escape-link.txt")
	if err := os.Symlink(secretOutside, escapeLink); err != nil {
		t.Fatal(err)
	}

	// 1. Readonly client: ping, fs.read, fs.list, git.status/diff/log succeed; symlink escape & git.SwitchOrWorktree blocked!
	roClient, err := NewClient("prod-ro", helperSubprocessConfig(t, allowedRoot, true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roClient.Close() }()

	pingRes, err := roClient.Ping(ctx)
	if err != nil || !pingRes.OK || !pingRes.Readonly {
		t.Fatalf("Ping failed: res=%+v err=%v", pingRes, err)
	}

	readRes, err := roClient.ReadFile(ctx, "order-api/README.md", 6, 13)
	if err != nil || readRes.Content != "line2-updated" {
		t.Fatalf("ReadFile bounded slice failed: res=%+v err=%v", readRes, err)
	}

	// Symlink escape and .. traversal MUST be rejected!
	if _, symErr := roClient.ReadFile(ctx, "escape-link.txt", 0, 64); symErr == nil {
		t.Fatal("expected symlink escaping allowed-root to be rejected")
	}
	if _, travErr := roClient.ReadFile(ctx, "../outside-secret.txt", 0, 64); travErr == nil {
		t.Fatal("expected .. path traversal outside allowed-root to be rejected")
	}

	entries, err := roClient.ListDir(ctx, ".")
	if err != nil || len(entries) == 0 {
		t.Fatalf("ListDir failed: entries=%+v err=%v", entries, err)
	}

	statusOut, err := roClient.GitStatus(ctx, "order-api")
	if err != nil || !strings.Contains(statusOut, "## main") {
		t.Fatalf("GitStatus failed: out=%q err=%v", statusOut, err)
	}

	diffOut, err := roClient.GitDiff(ctx, "order-api", "HEAD~1", "README.md")
	if err != nil || !strings.Contains(diffOut, "+line2-updated") {
		t.Fatalf("GitDiff failed: out=%q err=%v", diffOut, err)
	}

	// Flag injection in base ref (`--output=...`) MUST be rejected!
	if _, flagErr := roClient.GitDiff(ctx, "order-api", "--output=/tmp/evil", ""); flagErr == nil {
		t.Fatal("expected leading-dash git ref flag injection to be rejected")
	}

	logOut, err := roClient.GitLog(ctx, "order-api", 2)
	if err != nil || !strings.Contains(logOut, "second commit") || !strings.Contains(logOut, "first commit") {
		t.Fatalf("GitLog failed: out=%q err=%v", logOut, err)
	}

	// git.SwitchOrWorktree MUST be blocked when --readonly is set!
	if _, roMutErr := roClient.GitSwitchOrWorktree(ctx, SwitchOrWorktreeParams{
		Repo:     "order-api",
		Branch:   "feat/blocked",
		Worktree: "wt/blocked",
	}); roMutErr == nil || !strings.Contains(strings.ToLower(roMutErr.Error()), "readonly") {
		t.Fatalf("expected git.SwitchOrWorktree blocked in readonly mode, got %v", roMutErr)
	}

	// 2. Writable client (Readonly=false): git.SwitchOrWorktree creates confined worktree inside allowedRoot!
	rwClient, err := NewClient("staging-rw", helperSubprocessConfig(t, allowedRoot, false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rwClient.Close() }()

	wtOut, err := rwClient.GitSwitchOrWorktree(ctx, SwitchOrWorktreeParams{
		Repo:     "order-api",
		Branch:   "xtwin/task-13",
		Worktree: "worktrees/task-13",
	})
	if err != nil || !strings.HasSuffix(wtOut.WorktreePath, filepath.Join("worktrees", "task-13")) {
		t.Fatalf("GitSwitchOrWorktree writable failed: out=%+v err=%v", wtOut, err)
	}
	if _, statErr := os.Stat(filepath.Join(allowedRoot, "worktrees", "task-13", "README.md")); statErr != nil {
		t.Fatalf("expected worktree README.md checked out: %v", statErr)
	}
}

func TestBuildSSHArgsAndNodeToolProvider(t *testing.T) {
	ctx := context.Background()

	args, err := BuildSSHArgs(config.RemoteNodeConfig{
		Host:         "node-01.example.internal",
		User:         "deploy",
		Port:         2222,
		IdentityFile: "/home/ops/.ssh/id_ed25519",
		AllowedRoot:  "/srv/workspaces",
		Readonly:     true,
	})
	if err != nil {
		t.Fatalf("BuildSSHArgs failed: %v", err)
	}
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60s", "BatchMode=yes", "-p", "2222", "--", "deploy@node-01.example.internal"} {
		if !slices.Contains(args, want) {
			t.Fatalf("expected %q in ssh args: %v", want, args)
		}
	}
	remoteCmd := args[len(args)-1]
	if !strings.Contains(remoteCmd, "node --stdio") || !strings.Contains(remoteCmd, "--allowed-root /srv/workspaces") || !strings.Contains(remoteCmd, "--readonly") {
		t.Fatalf("unexpected remote command: %q", remoteCmd)
	}

	// Reject malicious SSH option injection in Host or AllowedRoot.
	if _, badErr := BuildSSHArgs(config.RemoteNodeConfig{Host: "-oProxyCommand=evil", AllowedRoot: "/srv"}); badErr == nil {
		t.Fatal("expected leading-dash SSH host rejected")
	}
	if _, badErr := BuildSSHArgs(config.RemoteNodeConfig{Host: "node1", AllowedRoot: "/srv; rm -rf /"}); badErr == nil {
		t.Fatal("expected unsafe shell metacharacters in AllowedRoot rejected")
	}

	// Verify MCP-compatible sdk.ToolProvider wrapper (`node__read_file`, `node__git_status`, `node__git_diff`, `node__git_log`).
	allowedRoot := t.TempDir()
	initNodeTestGitRepo(t, filepath.Join(allowedRoot, "payment-worker"))
	tp := NewToolProvider(map[string]config.RemoteNodeConfig{
		"edge-1": helperSubprocessConfig(t, allowedRoot, true),
	})
	defer func() { _ = tp.Close() }()

	tools, err := tp.ListTools(ctx)
	if err != nil || len(tools) != 4 {
		t.Fatalf("expected 4 node__* tools, got %+v err=%v", tools, err)
	}
	resRead, err := tp.CallTool(ctx, "node__read_file", `{"node":"edge-1","path":"payment-worker/README.md","offset":0,"limit":5}`)
	if err != nil || !strings.Contains(resRead.Content, "line1") {
		t.Fatalf("node__read_file failed: res=%+v err=%v", resRead, err)
	}
	resLog, err := tp.CallTool(ctx, "node__git_log", `{"path":"payment-worker","limit":2}`)
	if err != nil || !strings.Contains(resLog.Content, "second commit") {
		t.Fatalf("node__git_log failed: res=%+v err=%v", resLog, err)
	}

	// Security boundary: if a parent directory OUTSIDE allowedRoot is a git repo while allowedRoot/subdir has NO .git,
	// git.* MUST NOT walk upward and leak parent repository history/diffs!
	parentRepo := t.TempDir()
	initNodeTestGitRepo(t, parentRepo)
	subAllowed := filepath.Join(parentRepo, "tenant-subdir")
	if err := os.MkdirAll(subAllowed, 0o750); err != nil {
		t.Fatal(err)
	}
	subCli, err := NewClient("sub-ro", helperSubprocessConfig(t, subAllowed, true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subCli.Close() }()
	if _, escapeErr := subCli.GitLog(ctx, ".", 5); escapeErr == nil {
		t.Fatal("git.log escaped --allowed-root into parent directory's .git repository!")
	}

	// Security boundary 2: a crafted `.git` pointer file (`gitdir: ...`) inside allowedRoot pointing outside MUST be rejected!
	evilGitFileRepo := filepath.Join(subAllowed, "pointer-escape")
	if err := os.MkdirAll(evilGitFileRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilGitFileRepo, ".git"), []byte("gitdir: "+filepath.Join(parentRepo, ".git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ptrErr := subCli.GitStatus(ctx, "pointer-escape"); ptrErr == nil {
		t.Fatal("git.status followed .git gitdir pointer outside --allowed-root!")
	}
}

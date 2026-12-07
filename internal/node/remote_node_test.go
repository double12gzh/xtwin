package node

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestHelperProcessNodeStdio(t *testing.T) {
	if os.Getenv("XTWIN_TEST_NODE_HELPER") != "1" {
		return
	}
	root := os.Getenv("XTWIN_TEST_NODE_ROOT")
	var repoRoots, wtRoots []string
	if raw := strings.TrimSpace(os.Getenv("XTWIN_TEST_NODE_REPO_ROOTS")); raw != "" {
		repoRoots = filepath.SplitList(raw)
	}
	if raw := strings.TrimSpace(os.Getenv("XTWIN_TEST_NODE_WORKTREE_ROOTS")); raw != "" {
		wtRoots = filepath.SplitList(raw)
	}
	ro := os.Getenv("XTWIN_TEST_NODE_READONLY") == "1"

	// Optional fault-injection hook: if sentinel file doesn't exist yet, read one RPC line,
	// create the sentinel file, and exit(1) immediately (simulating mid-RPC SSH EOF).
	if dropSentinel := strings.TrimSpace(os.Getenv("XTWIN_TEST_DROP_ONCE_FILE")); dropSentinel != "" {
		if _, statErr := os.Stat(dropSentinel); os.IsNotExist(statErr) {
			reader := bufio.NewReader(os.Stdin)
			_, _ = reader.ReadString('\n')
			_ = os.WriteFile(dropSentinel, []byte("dropped\n"), 0o600)
			os.Exit(1)
		}
	}

	if err := ServeStdio(context.Background(), os.Stdin, os.Stdout, ServerOptions{
		AllowedRoot:          root,
		AllowedRepoRoots:     repoRoots,
		AllowedWorktreeRoots: wtRoots,
		Readonly:             ro,
	}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
		"GIT_AUTHOR_NAME=NodeTest",
		"GIT_AUTHOR_EMAIL=node@example.com",
		"GIT_COMMITTER_NAME=NodeTest",
		"GIT_COMMITTER_EMAIL=node@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initNodeTestGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "README.md")
	runTestGit(t, repoDir, "commit", "-m", "first commit")

	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("line1\nline2-updated\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoDir, "add", "README.md")
	runTestGit(t, repoDir, "commit", "-m", "second commit")
}

func initRepoWithBareOrigin(t *testing.T, bareDir, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(bareDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bareDir, "init", "--bare", "-b", "main")
	initNodeTestGitRepo(t, repoDir)
	runTestGit(t, repoDir, "remote", "add", "origin", bareDir)
	runTestGit(t, repoDir, "push", "-u", "origin", "main")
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

func helperDualRootConfig(t *testing.T, repoRoots, wtRoots []string, readonly bool, extraEnv ...string) config.RemoteNodeConfig {
	t.Helper()
	roVal := "0"
	if readonly {
		roVal = "1"
	}
	cmd := []string{
		"/usr/bin/env",
		"XTWIN_TEST_NODE_HELPER=1",
		"XTWIN_TEST_NODE_REPO_ROOTS=" + strings.Join(repoRoots, string(filepath.ListSeparator)),
		"XTWIN_TEST_NODE_WORKTREE_ROOTS=" + strings.Join(wtRoots, string(filepath.ListSeparator)),
		"XTWIN_TEST_NODE_READONLY=" + roVal,
	}
	cmd = append(cmd, extraEnv...)
	cmd = append(cmd, os.Args[0], "-test.run=^TestHelperProcessNodeStdio$")
	return config.RemoteNodeConfig{
		AllowedRepoRoots:     repoRoots,
		AllowedWorktreeRoots: wtRoots,
		Readonly:             readonly,
		Command:              cmd,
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
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60s", "ControlPath=~/.xtwin/ssh-ctl/%C", "BatchMode=yes", "-p", "2222", "--", "deploy@node-01.example.internal"} {
		if !slices.Contains(args, want) {
			t.Fatalf("expected %q in ssh args: %v", want, args)
		}
	}
	// Remote shell invocation MUST be wrapped explicitly as ["sh", "-c", quoted].
	if len(args) < 4 || args[len(args)-3] != "sh" || args[len(args)-2] != "-c" {
		t.Fatalf("expected trailing [sh -c <quoted>] in ssh args, got %v", args)
	}
	remoteCmd := args[len(args)-1]
	if !strings.Contains(remoteCmd, "node --stdio") || !strings.Contains(remoteCmd, "--allowed-root /srv/workspaces") || !strings.Contains(remoteCmd, "--readonly") {
		t.Fatalf("unexpected remote command: %q", remoteCmd)
	}

	// Dual-root SSH args for read-only vs read-write sessions.
	dualCfg := config.RemoteNodeConfig{
		Host:                 "build-02.example.internal",
		User:                 "ops",
		AllowedRepoRoots:     []string{"/srv/repos"},
		AllowedWorktreeRoots: []string{"/srv/worktrees"},
	}
	roArgs, err := BuildSSHArgsForMode(dualCfg, true)
	if err != nil {
		t.Fatalf("BuildSSHArgsForMode(true) failed: %v", err)
	}
	rwArgs, err := BuildSSHArgsForMode(dualCfg, false)
	if err != nil {
		t.Fatalf("BuildSSHArgsForMode(false) failed: %v", err)
	}
	if !strings.Contains(roArgs[len(roArgs)-1], "--allowed-repo-roots /srv/repos") ||
		!strings.Contains(roArgs[len(roArgs)-1], "--allowed-worktree-roots /srv/worktrees") ||
		!strings.Contains(roArgs[len(roArgs)-1], "--readonly") {
		t.Fatalf("unexpected dual-root readonly ssh remote cmd: %q", roArgs[len(roArgs)-1])
	}
	if strings.Contains(rwArgs[len(rwArgs)-1], "--readonly") {
		t.Fatalf("write session ssh cmd must NOT include --readonly: %q", rwArgs[len(rwArgs)-1])
	}

	// Reject malicious SSH option injection in Host, AllowedRoot, or oversized ControlPath (>103 bytes).
	if _, badErr := BuildSSHArgs(config.RemoteNodeConfig{Host: "-oProxyCommand=evil", AllowedRoot: "/srv"}); badErr == nil {
		t.Fatal("expected leading-dash SSH host rejected")
	}
	if _, badErr := BuildSSHArgs(config.RemoteNodeConfig{Host: "node1", AllowedRoot: "/srv; rm -rf /"}); badErr == nil {
		t.Fatal("expected unsafe shell metacharacters in AllowedRoot rejected")
	}
	if _, badErr := BuildSSHArgs(config.RemoteNodeConfig{
		Host:        "node1",
		AllowedRoot: "/srv",
		ControlPath: "/var/tmp/" + strings.Repeat("a", 80) + "/%C",
	}); badErr == nil {
		t.Fatal("expected ControlPath exceeding macOS 104-byte Unix socket limit to be rejected")
	}

	// Verify MCP-compatible sdk.ToolProvider wrapper for readonly node (5 tools including node__list_dir).
	allowedRoot := t.TempDir()
	initNodeTestGitRepo(t, filepath.Join(allowedRoot, "payment-worker"))
	tpRO := NewToolProvider(map[string]config.RemoteNodeConfig{
		"edge-1": helperSubprocessConfig(t, allowedRoot, true),
	})
	defer func() { _ = tpRO.Close() }()

	toolsRO, err := tpRO.ListTools(ctx)
	if err != nil || len(toolsRO) != 5 {
		t.Fatalf("expected 5 readonly node__* tools, got %+v err=%v", toolsRO, err)
	}
	resList, err := tpRO.CallTool(ctx, ToolNodeListDir, `{"node":"edge-1","path":"."}`)
	if err != nil || !strings.Contains(resList.Content, "payment-worker") {
		t.Fatalf("node__list_dir failed: res=%+v err=%v", resList, err)
	}
	resRead, err := tpRO.CallTool(ctx, ToolNodeReadFile, `{"node":"edge-1","path":"payment-worker/README.md","offset":0,"limit":5}`)
	if err != nil || !strings.Contains(resRead.Content, "line1") {
		t.Fatalf("node__read_file failed: res=%+v err=%v", resRead, err)
	}
	resLog, err := tpRO.CallTool(ctx, ToolNodeGitLog, `{"path":"payment-worker","limit":2}`)
	if err != nil || !strings.Contains(resLog.Content, "second commit") {
		t.Fatalf("node__git_log failed: res=%+v err=%v", resLog, err)
	}
	if _, roErr := tpRO.CallTool(ctx, ToolNodeSwitchOrWorktree, `{"repo":"payment-worker","branch":"feat/x"}`); !errors.Is(roErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized calling node__switch_or_worktree on readonly node, got %v", roErr)
	}
	if _, roErr := tpRO.CallTool(ctx, ToolNodeGitFetch, `{"repo":"payment-worker"}`); !errors.Is(roErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized calling node__git_fetch on readonly node, got %v", roErr)
	}

	// Verify non-readonly ToolProvider exposes all 7 tools including node__git_fetch & node__switch_or_worktree.
	baseDir := t.TempDir()
	bareDir := filepath.Join(baseDir, "origin.git")
	repoRoots := []string{filepath.Join(baseDir, "repos")}
	wtRoots := []string{filepath.Join(baseDir, "worktrees")}
	if err := os.MkdirAll(repoRoots[0], 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRoots[0], 0o750); err != nil {
		t.Fatal(err)
	}
	initRepoWithBareOrigin(t, bareDir, filepath.Join(repoRoots[0], "svc"))

	tpRW := NewToolProvider(map[string]config.RemoteNodeConfig{
		"edge-rw": helperDualRootConfig(t, repoRoots, wtRoots, false),
	})
	defer func() { _ = tpRW.Close() }()

	toolsRW, err := tpRW.ListTools(ctx)
	if err != nil || len(toolsRW) != 7 {
		t.Fatalf("expected 7 non-readonly node__* tools, got %+v err=%v", toolsRW, err)
	}
	fetchRes, err := tpRW.CallTool(ctx, ToolNodeGitFetch, `{"repo":"svc","remote":"origin","prune":true}`)
	if err != nil || !strings.Contains(fetchRes.Content, `"remote":"origin"`) {
		t.Fatalf("node__git_fetch failed: res=%+v err=%v", fetchRes, err)
	}
	wtToolRes, err := tpRW.CallTool(ctx, ToolNodeSwitchOrWorktree, `{"repo":"svc","branch":"agent/feat/tool-wt","worktree":"tool-wt-1"}`)
	if err != nil || !strings.Contains(wtToolRes.Content, "tool-wt-1") {
		t.Fatalf("node__switch_or_worktree failed: res=%+v err=%v", wtToolRes, err)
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

func TestDualRootOutOfBoundsRejectionAndConfigValidation(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repoRoot := filepath.Join(base, "ro-repos")
	wtRoot := filepath.Join(base, "rw-worktrees")
	if err := os.MkdirAll(repoRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(repoRoot, "billing-api")
	initNodeTestGitRepo(t, repoDir)

	// Verify config.Validate accepts dual-root RemoteNodeConfig without legacy allowed_root.
	cfg := &config.Config{
		Version: "1",
		Preset:  "team",
		Workspace: config.WorkspaceConfig{
			Name:         "dual-root-ws",
			TaskIDPrefix: "T",
			DataDir:      filepath.Join(base, "data"),
			LogDir:       filepath.Join(base, "logs"),
			PluginsDir:   filepath.Join(base, "plugins"),
		},
		Gate:  config.GateConfig{Mode: config.GateAuto},
		Roles: config.RolesConfig{Default: "dev"},
		Agents: map[string]config.AgentConfig{
			"dev": {RoutePrefix: "/dev"},
		},
		Executor: config.ExecutorConfig{Type: "echo"},
		RemoteNodes: map[string]config.RemoteNodeConfig{
			"build-1": {
				Host:                 "build-1.internal",
				AllowedRepoRoots:     []string{repoRoot},
				AllowedWorktreeRoots: []string{wtRoot},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected dual-root RemoteNodeConfig to pass Validate(), got %v", err)
	}
	if len(cfg.RemoteNodes["build-1"].EffectiveWorktreeRoots()) != 1 || cfg.RemoteNodes["build-1"].EffectiveWorktreeRoots()[0] != wtRoot {
		t.Fatalf("unexpected EffectiveWorktreeRoots: %v", cfg.RemoteNodes["build-1"].EffectiveWorktreeRoots())
	}

	cli, err := NewClient("dual", helperDualRootConfig(t, []string{repoRoot}, []string{wtRoot}, false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	// 1. Read-only inspection works inside repoRoot.
	ping, err := cli.Ping(ctx)
	if err != nil || !ping.OK || len(ping.AllowedRepoRoots) != 1 || len(ping.AllowedWorktreeRoots) != 1 {
		t.Fatalf("unexpected dual-root ping result: %+v err=%v", ping, err)
	}
	if _, err := cli.ReadFile(ctx, filepath.Join(repoDir, "README.md"), 0, 64); err != nil {
		t.Fatalf("expected read inside allowed_repo_roots to succeed, got %v", err)
	}

	// 2. Write attempt (`git.worktree_add`) targeting read-only repoRoot MUST be denied!
	badWT := filepath.Join(repoRoot, "wt-forbidden")
	_, addErr := cli.GitWorktreeAdd(ctx, WorktreeAddParams{
		Repo:     repoDir,
		Worktree: badWT,
		Branch:   "agent/fix/forbidden",
	})
	if !errors.Is(addErr, errcode.ErrSecurityHighRisk) || !errors.Is(addErr, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrSecurityHighRisk/ErrEffectRejected writing worktree into read-only repo root, got %v", addErr)
	}
	if errors.Is(addErr, errcode.ErrEffectUncertain) {
		t.Fatalf("deterministic out-of-bounds rejection must NOT be ErrEffectUncertain: %v", addErr)
	}

	// 3. `git.SwitchOrWorktree` in-place on read-only repoRoot (without worktree path) MUST be denied!
	if _, swErr := cli.GitSwitchOrWorktree(ctx, SwitchOrWorktreeParams{
		Repo:   repoDir,
		Branch: "agent/fix/inplace-forbidden",
		Create: true,
	}); !errors.Is(swErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected in-place git switch on read-only repo root denied, got %v", swErr)
	}

	// 4. `git.worktree_cleanup` targeting a path inside read-only repoRoot MUST be denied!
	if _, clErr := cli.GitWorktreeCleanup(ctx, WorktreeCleanupParams{
		Repos:      []string{repoDir},
		ExactPaths: []string{filepath.Join(repoRoot, "billing-api")},
	}); !errors.Is(clErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected worktree_cleanup inside read-only repo root denied, got %v", clErr)
	}

	// 5. Symlink inside wtRoot pointing to repoRoot MUST be rejected on worktree_add!
	symWT := filepath.Join(wtRoot, "sym-escape")
	if err := os.Symlink(repoRoot, symWT); err != nil {
		t.Fatal(err)
	}
	if _, symErr := cli.GitWorktreeAdd(ctx, WorktreeAddParams{
		Repo:     repoDir,
		Worktree: symWT,
		Branch:   "agent/fix/sym",
	}); !errors.Is(symErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected symlink target in worktree_add rejected, got %v", symErr)
	}

	// 6. Node with ONLY allowed_repo_roots (zero writable allowed_worktree_roots) rejects all worktree writes!
	roOnlyWTCli, err := NewClient("no-wt-roots", helperDualRootConfig(t, []string{repoRoot}, nil, false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roOnlyWTCli.Close() }()
	if _, err := roOnlyWTCli.GitWorktreeAdd(ctx, WorktreeAddParams{
		Repo:     repoDir,
		Worktree: filepath.Join(wtRoot, "wt-denied"),
		Branch:   "agent/fix/no-wt-root",
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected worktree_add rejected when allowed_worktree_roots is empty, got %v", err)
	}
}

func TestSplitSessionReconnectAndWriteEOFReturnsErrEffectUncertain(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repoRoot := filepath.Join(base, "repos")
	wtRoot := filepath.Join(base, "worktrees")
	if err := os.MkdirAll(repoRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(repoRoot, "svc")
	initNodeTestGitRepo(t, repoDir)

	// 1. Read-only session: drop once on first RPC, client MUST transparently reconnect and succeed!
	roDropFile := filepath.Join(base, "ro-drop.sentinel")
	roCfg := helperDualRootConfig(t, []string{repoRoot}, []string{wtRoot}, false, "XTWIN_TEST_DROP_ONCE_FILE="+roDropFile)
	roClient, err := NewClient("reconnect-ro", roCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roClient.Close() }()

	ping, err := roClient.Ping(ctx)
	if err != nil || !ping.OK {
		t.Fatalf("expected read-only RPC to transparently reconnect after SSH EOF, got res=%+v err=%v", ping, err)
	}
	if _, statErr := os.Stat(roDropFile); statErr != nil {
		t.Fatalf("expected fault-injection drop sentinel to have been triggered: %v", statErr)
	}

	// 2. Write session: drop once on write RPC -> MUST return ErrEffectUncertain and NEVER silently retry!
	rwDropFile := filepath.Join(base, "rw-drop.sentinel")
	rwCfg := helperDualRootConfig(t, []string{repoRoot}, []string{wtRoot}, false, "XTWIN_TEST_DROP_ONCE_FILE="+rwDropFile)
	rwClient, err := NewClient("uncertain-rw", rwCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rwClient.Close() }()

	// Warm up read-only session first so we verify rwSession is completely independent of roSession!
	// Clear drop file expectation by removing it? No, wait: roSession triggers dropFile once;
	// let's use a separate client where ONLY write is called first, so rwSession hits the EOF!
	wtTarget := filepath.Join(wtRoot, "wt-uncertain")
	_, writeErr := rwClient.GitWorktreeAdd(ctx, WorktreeAddParams{
		Repo:     repoDir,
		Worktree: wtTarget,
		Branch:   "agent/feat/uncertain",
	})
	if !errors.Is(writeErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain on write-session SSH EOF, got %v", writeErr)
	}
	// Verify no silent retry occurred (worktree was NOT created on a second attempt).
	if _, statErr := os.Stat(wtTarget); !os.IsNotExist(statErr) {
		t.Fatalf("write RPC must NOT silently retry after EOF; stat=%v", statErr)
	}
}

func TestRemoteGitLifecyclePushVerificationAndRepoInventory(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	bareDir := filepath.Join(base, "bare", "order-api.git")
	repoRoot := filepath.Join(base, "repos")
	wtRoot := filepath.Join(base, "worktrees")
	if err := os.MkdirAll(repoRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(repoRoot, "order-api")
	initRepoWithBareOrigin(t, bareDir, repoDir)

	// Add a second repo for repo.inventory testing.
	billingDir := filepath.Join(repoRoot, "billing-api")
	initNodeTestGitRepo(t, billingDir)
	if err := os.WriteFile(filepath.Join(billingDir, "config.yaml"), []byte("billing_retry_budget: 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, billingDir, "add", "config.yaml")
	runTestGit(t, billingDir, "commit", "-m", "add config key")

	cli, err := NewClient("lifecycle", helperDualRootConfig(t, []string{repoRoot}, []string{wtRoot}, false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	// 1. repo.inventory across both repos in repoRoot.
	inv, err := cli.RepoInventory(ctx, RepoInventoryParams{
		Targets: []RepoInventoryTarget{
			{Project: "core", RepoPath: repoDir},
			{Project: "core", RepoPath: billingDir},
		},
		ConfigKeysByProject: map[string][]string{
			"core": {"billing_retry_budget", "missing_key_xyz"},
		},
	})
	if err != nil {
		t.Fatalf("RepoInventory failed: %v", err)
	}
	coreInv, ok := inv.Projects["core"]
	if !ok {
		t.Fatalf("expected 'core' project in inventory, got %+v", inv)
	}
	if !slices.Contains(coreInv.Files, "order-api/README.md") || !slices.Contains(coreInv.Files, "billing-api/config.yaml") {
		t.Fatalf("unexpected inventory files: %v", coreInv.Files)
	}
	if !slices.Equal(coreInv.ConfigKeysFound, []string{"billing_retry_budget"}) {
		t.Fatalf("unexpected config_keys_found: %v", coreInv.ConfigKeysFound)
	}

	// 2. git.worktree_add in wtRoot.
	wtPath := filepath.Join(wtRoot, "order-api-T42")
	wtRes, err := cli.GitWorktreeAdd(ctx, WorktreeAddParams{
		Repo:     repoDir,
		Worktree: wtPath,
		Branch:   "agent/fix/T-42-retry",
		BaseRef:  "main",
	})
	if err != nil {
		t.Fatalf("GitWorktreeAdd failed: %v", err)
	}
	if wtRes.Branch != "agent/fix/T-42-retry" || wtRes.HeadSHA == "" {
		t.Fatalf("unexpected WorktreeAddResult: %+v", wtRes)
	}

	// Commit a change inside the isolated worktree.
	if err := os.WriteFile(filepath.Join(wtRes.WorktreePath, "fix.go"), []byte("package fix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtRes.WorktreePath, "add", "fix.go")
	runTestGit(t, wtRes.WorktreePath, "commit", "-m", "fix: handle retry")
	commitSHA := runTestGit(t, wtRes.WorktreePath, "rev-parse", "HEAD")

	// 3. review_sha-verified git.push --force-with-lease.
	// 3a. Empty review_sha MUST be rejected deterministically.
	if _, pushErr := cli.GitPush(ctx, GitPushParams{
		Repo:   wtRes.WorktreePath,
		Branch: "agent/fix/T-42-retry",
	}); !errors.Is(pushErr, errcode.ErrGateBlocked) || !errors.Is(pushErr, errcode.ErrEffectRejected) {
		t.Fatalf("expected missing review_sha rejected with ErrGateBlocked/ErrEffectRejected, got %v", pushErr)
	}
	// 3b. Stale/mismatched review_sha MUST be rejected deterministically.
	if _, pushErr := cli.GitPush(ctx, GitPushParams{
		Repo:      wtRes.WorktreePath,
		Branch:    "agent/fix/T-42-retry",
		ReviewSHA: strings.Repeat("a", 40),
	}); !errors.Is(pushErr, errcode.ErrGateBlocked) || !errors.Is(pushErr, errcode.ErrEffectRejected) {
		t.Fatalf("expected mismatched review_sha rejected with ErrGateBlocked/ErrEffectRejected, got %v", pushErr)
	}
	// 3c. Exact matching review_sha pushes cleanly via --force-with-lease!
	pushRes, err := cli.GitPush(ctx, GitPushParams{
		Repo:      wtRes.WorktreePath,
		Branch:    "agent/fix/T-42-retry",
		ReviewSHA: commitSHA,
	})
	if err != nil || pushRes.PushedSHA != commitSHA {
		t.Fatalf("GitPush with matching review_sha failed: res=%+v err=%v", pushRes, err)
	}
	remoteHead := runTestGit(t, bareDir, "rev-parse", "refs/heads/agent/fix/T-42-retry")
	if remoteHead != commitSHA {
		t.Fatalf("expected bare origin branch HEAD=%s, got %s", commitSHA, remoteHead)
	}

	// Amend commit and verify --force-with-lease succeeds with new review_sha.
	runTestGit(t, wtRes.WorktreePath, "commit", "--amend", "-m", "fix: handle retry v2")
	amendedSHA := runTestGit(t, wtRes.WorktreePath, "rev-parse", "HEAD")
	if _, err := cli.GitPush(ctx, GitPushParams{
		Repo:          wtRes.WorktreePath,
		Branch:        "agent/fix/T-42-retry",
		ReviewSHA:     amendedSHA,
		ExpectedLease: commitSHA,
	}); err != nil {
		t.Fatalf("GitPush --force-with-lease after amend failed: %v", err)
	}

	// 4. git.check_commits before & after merge into origin/main.
	chkBefore, err := cli.GitCheckCommits(ctx, CheckCommitsParams{
		Repo:   repoDir,
		Remote: "origin",
		Checks: []CommitCheckItem{{SHA: amendedSHA, TargetRef: "main"}},
	})
	if err != nil || len(chkBefore.Results) != 1 || chkBefore.Results[0].InTarget {
		t.Fatalf("expected InTarget=false before merge, got %+v err=%v", chkBefore, err)
	}

	// Merge into main and push to bare origin, then check with Fetch=true.
	runTestGit(t, repoDir, "merge", "--no-ff", "agent/fix/T-42-retry", "-m", "merge fix")
	mrSHA := runTestGit(t, repoDir, "rev-parse", "HEAD")
	runTestGit(t, repoDir, "push", "origin", "main")

	chkAfter, err := cli.GitCheckCommits(ctx, CheckCommitsParams{
		Repo:   repoDir,
		Remote: "origin",
		Fetch:  true,
		Checks: []CommitCheckItem{{SHA: amendedSHA, TargetRef: "main", MRSHA: mrSHA}},
	})
	if err != nil || !chkAfter.FetchOK || len(chkAfter.Results) != 1 {
		t.Fatalf("GitCheckCommits after merge failed: %+v err=%v", chkAfter, err)
	}
	r0 := chkAfter.Results[0]
	if !r0.MRSHAExists || !r0.SHAInMRSHA || !r0.InTarget {
		t.Fatalf("expected MRSHAExists=true, SHAInMRSHA=true, InTarget=true, got %+v", r0)
	}

	// 5. git.worktree_cleanup lifecycle:
	// 5a. Create an unregistered dir matching the managed pattern -> must be skipped, never deleted!
	unregisteredDir := filepath.Join(wtRoot, "order-api-T42-r99")
	if err := os.MkdirAll(unregisteredDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// 5b. Dirty the registered worktree -> cleanup with Force=false must return Dirty=true and NOT delete!
	if err := os.WriteFile(filepath.Join(wtRes.WorktreePath, "dirty.tmp"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirtyRes, err := cli.GitWorktreeCleanup(ctx, WorktreeCleanupParams{
		Repos:            []string{repoDir},
		Slug:             "T42",
		AllowedRepoNames: []string{"order-api"},
		ManagedRoots:     []string{wtRoot},
	})
	if err != nil || !dirtyRes.Dirty || dirtyRes.OK || len(dirtyRes.DirtyPaths) != 1 || len(dirtyRes.SkippedUnregistered) != 1 {
		t.Fatalf("expected Dirty=true cleanup abort with 1 skipped unregistered, got %+v err=%v", dirtyRes, err)
	}
	if _, statErr := os.Stat(wtRes.WorktreePath); statErr != nil {
		t.Fatalf("dirty worktree must not be deleted when Force=false: %v", statErr)
	}

	// 5c. Remove dirty file, cleanup cleanly -> worktree removed, unregistered skipped, repo pruned!
	if err := os.Remove(filepath.Join(wtRes.WorktreePath, "dirty.tmp")); err != nil {
		t.Fatal(err)
	}
	cleanRes, err := cli.GitWorktreeCleanup(ctx, WorktreeCleanupParams{
		Repos:      []string{repoDir},
		ExactPaths: []string{wtRes.WorktreePath, unregisteredDir},
	})
	if err != nil || !cleanRes.OK || cleanRes.Dirty || len(cleanRes.RemovedPaths) != 1 || len(cleanRes.SkippedUnregistered) != 1 || len(cleanRes.PrunedRepos) != 1 {
		t.Fatalf("unexpected clean WorktreeCleanupResult: %+v err=%v", cleanRes, err)
	}
	if _, statErr := os.Stat(wtRes.WorktreePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected cleaned worktree to be removed, stat=%v", statErr)
	}
	if _, statErr := os.Stat(unregisteredDir); statErr != nil {
		t.Fatalf("expected unregistered directory to remain untouched: %v", statErr)
	}
}

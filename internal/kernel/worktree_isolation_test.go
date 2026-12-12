package kernel

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type wtCaptureExecutor struct {
	mu    sync.Mutex
	cwds  []string
	metas []map[string]string
}

func (w *wtCaptureExecutor) Name() string { return "wt-exec" }

func (w *wtCaptureExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "wt-exec", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (w *wtCaptureExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	clonedMeta := make(map[string]string, len(req.Metadata))
	for k, v := range req.Metadata {
		clonedMeta[k] = v
	}
	w.mu.Lock()
	w.cwds = append(w.cwds, req.CWD)
	w.metas = append(w.metas, clonedMeta)
	w.mu.Unlock()
	return sdk.DispatchResult{Executor: "wt-exec", AgentName: req.AgentName, Output: "cwd=" + req.CWD}, nil
}

func initCleanGitRepoForTest(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "initial commit")
}

func TestAgentIsolateWorktreeCreatesConfinedBranchRecordsTaskAndSanitizesGit(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "repos", "order-api")
	initCleanGitRepoForTest(t, repoDir)

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:     "/dev",
				Executor:        "wt-exec",
				CWD:             repoDir,
				IsolateWorktree: true,
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-1",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev fix retry jitter",
	})
	if err != nil {
		t.Fatalf("HandleEvent #1 with IsolateWorktree failed: %v", err)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected 1 executor call, got %d", len(wtExec.cwds))
	}
	wt1 := wtExec.cwds[0]
	wantPrefix := filepath.Join(wsRoot, ".worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(wt1, wantPrefix) || wt1 == repoDir {
		t.Fatalf("expected isolated worktree under %s, got %q (reply=%q)", wantPrefix, wt1, res1.Reply)
	}
	if _, statErr := os.Stat(filepath.Join(wt1, "main.go")); statErr != nil {
		t.Fatalf("expected isolated worktree to contain checked-out main.go: %v", statErr)
	}
	branchCmd := exec.Command("git", "-C", wt1, "rev-parse", "--abbrev-ref", "HEAD")
	branchCmd.Env = gitutil.CleanGitEnv(os.Environ())
	branchOut, branchErr := branchCmd.CombinedOutput()
	if branchErr != nil {
		t.Fatalf("git rev-parse branch failed: %v (%s)", branchErr, string(branchOut))
	}
	wtBranch := strings.TrimSpace(string(branchOut))
	if strings.HasPrefix(wtBranch, "xtwin/") || len(strings.Split(wtBranch, "/")) != 3 {
		t.Fatalf("expected compliant 3-segment branch name (never xtwin/<seg>), got %q", wtBranch)
	}

	// Verify store.Task recorded the isolated Worktree path AND SlotStore lock was released cleanly.
	tasks, err := st.ListTasks(ctx, 10)
	if err != nil || len(tasks) != 1 || tasks[0].Worktree != wt1 {
		t.Fatalf("expected store.Task to record Worktree=%q, got tasks=%+v err=%v", wt1, tasks, err)
	}

	// Second dispatch must succeed cleanly (proving SlotStore lock was released) and receive its own distinct worktree!
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-2",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev add unit test",
	}); err != nil {
		t.Fatalf("HandleEvent #2 failed: %v", err)
	}
	if len(wtExec.cwds) != 2 || wtExec.cwds[1] == wt1 {
		t.Fatalf("expected second dispatch to receive distinct isolated worktree, got %v", wtExec.cwds)
	}

	// Poison repo .git/config with core.fsmonitor -> MUST be rejected with ErrSecurityHighRisk before git runs!
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[core]\n\tfsmonitor = evil-cmd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, poisonErr := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-poison",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev check poison",
	})
	if !errors.Is(poisonErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on poisoned .git/config, got %v", poisonErr)
	}
}

func TestAgentIsolateWorktreeRejectsSymlinkAndReusesPreExistingBranch(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "repos", "payment-worker")
	initCleanGitRepoForTest(t, repoDir)

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:     "/dev",
				Executor:        "wt-exec",
				CWD:             repoDir,
				IsolateWorktree: true,
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	// 1. Pre-existing symlink at .worktrees/<task_id> MUST be rejected with ErrSecurityHighRisk!
	taskSym, err := st.CreateTask(ctx, "Symlink attack", "dev-bot", store.TaskStatusPending, "cli", "", "req-sym")
	if err != nil {
		t.Fatal(err)
	}
	wtBase := filepath.Join(wsRoot, ".worktrees")
	if err := os.MkdirAll(wtBase, 0o750); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(wtBase, taskSym.ID)); err != nil {
		t.Fatal(err)
	}
	_, symErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-wt-sym",
		Channel:  "cli",
		ActorID:  "u_dev",
		Text:     "/dev run on symlink",
		Metadata: map[string]string{"task_id": taskSym.ID},
	})
	if !errors.Is(symErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on symlinked .worktrees/%s, got %v", taskSym.ID, symErr)
	}

	// 2. Pre-existing 3-segment branch (e.g. from a crashed prior attempt whose directory was cleaned)
	// MUST recover cleanly instead of failing with `branch already exists`!
	taskRecover, err := st.CreateTask(ctx, "Recover branch", "dev-bot", store.TaskStatusPending, "cli", "", "req-rec")
	if err != nil {
		t.Fatal(err)
	}
	recoverBranch := BuildWorktreeBranchName(config.RepoConfig{DefaultBranch: "main", BranchPrefix: "agent"}, taskRecover.ID, "retry task after crash")
	branchCmd := exec.Command("git", "-C", repoDir, "branch", recoverBranch, "HEAD")
	branchCmd.Env = gitutil.CleanGitEnv(os.Environ())
	if out, bErr := branchCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("git branch setup failed: %v (%s)", bErr, string(out))
	}
	if _, recErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-wt-recover",
		Channel:  "cli",
		ActorID:  "u_dev",
		Text:     "/dev retry task after crash",
		Metadata: map[string]string{"task_id": taskRecover.ID},
	}); recErr != nil {
		t.Fatalf("expected pre-existing branch %s to recover cleanly, got %v", recoverBranch, recErr)
	}
}

func TestAgentIsolateWorktreeFailsClosedOnDirtyBaseRepo(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "repos", "dirty-service")
	initCleanGitRepoForTest(t, repoDir)

	// Make the base repository dirty with an uncommitted modification.
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// dirty edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:     "/dev",
				Executor:        "wt-exec",
				CWD:             repoDir,
				IsolateWorktree: true,
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	_, dirtyErr := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-dirty",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev fix bug on dirty repo",
	})
	if !errors.Is(dirtyErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked fail-closed on dirty base repo, got %v", dirtyErr)
	}
	if len(wtExec.cwds) != 0 {
		t.Fatalf("expected executor NOT to run or fall back to dirty main repo, got cwds=%v", wtExec.cwds)
	}
}

func TestAgentIsolateWorktreeBranchesFromConfiguredDefaultBranchAnd3Segments(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "repos", "billing-api")
	initCleanGitRepoForTest(t, repoDir)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	// Create `develop` branch ahead of `main`, then keep base repo HEAD on `main`.
	runGit("checkout", "-b", "develop")
	if err := os.WriteFile(filepath.Join(repoDir, "develop_only.txt"), []byte("from develop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "develop_only.txt")
	runGit("commit", "-m", "feat: develop base commit")
	runGit("checkout", "main")

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Repos: map[string]config.RepoConfig{
			"billing": {
				Path:          repoDir,
				DefaultBranch: "develop",
				BranchPrefix:  "bot",
				IssuePrefix:   "XT",
			},
		},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:     "/dev",
				Executor:        "wt-exec",
				CWD:             repoDir,
				IsolateWorktree: true,
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-devbranch",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev fix retry jitter",
	}); err != nil {
		t.Fatalf("HandleEvent with default_branch=develop failed: %v", err)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected 1 isolated worktree execution, got %v", wtExec.cwds)
	}
	wtDir := wtExec.cwds[0]
	if _, statErr := os.Stat(filepath.Join(wtDir, "develop_only.txt")); statErr != nil {
		t.Fatalf("expected worktree to branch from configured default_branch 'develop', got statErr=%v", statErr)
	}
	bCmd := exec.Command("git", "-C", wtDir, "rev-parse", "--abbrev-ref", "HEAD")
	bCmd.Env = gitutil.CleanGitEnv(os.Environ())
	bOut, bErr := bCmd.CombinedOutput()
	if bErr != nil {
		t.Fatalf("git rev-parse failed: %v (%s)", bErr, string(bOut))
	}
	branchName := strings.TrimSpace(string(bOut))
	parts := strings.Split(branchName, "/")
	if len(parts) != 3 || parts[0] != "bot" || parts[1] != "fix" || !strings.HasPrefix(parts[2], "XT-") {
		t.Fatalf("expected compliant 3-segment branch bot/fix/XT-..., got %q", branchName)
	}

	// Missing configured default_branch must fail closed rather than falling back to HEAD or dirty repo.
	cfg.Repos["billing"] = config.RepoConfig{
		Path:          repoDir,
		DefaultBranch: "nonexistent-branch",
		BranchPrefix:  "bot",
	}
	_, missingErr := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-missing-default",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev test missing default branch",
	})
	if !errors.Is(missingErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when configured default_branch is missing, got %v", missingErr)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected executor not to run when default_branch missing, got %v", wtExec.cwds)
	}
}

func TestHelperProcessKernelNodeStdio(t *testing.T) {
	if os.Getenv("XTWIN_KERNEL_TEST_NODE_HELPER") != "1" {
		return
	}
	repoRoots := filepath.SplitList(os.Getenv("XTWIN_KERNEL_TEST_REPO_ROOTS"))
	wtRoots := filepath.SplitList(os.Getenv("XTWIN_KERNEL_TEST_WT_ROOTS"))
	ro := os.Getenv("XTWIN_KERNEL_TEST_READONLY") == "1"
	if err := node.ServeStdio(context.Background(), os.Stdin, os.Stdout, node.ServerOptions{
		AllowedRepoRoots:     repoRoots,
		AllowedWorktreeRoots: wtRoots,
		Readonly:             ro,
	}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestAgentIsolateWorktreeRemoteNodeDualRootHooks(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	remoteRepoRoot := filepath.Join(wsRoot, "remote-repos")
	remoteWTRoot := filepath.Join(wsRoot, "remote-worktrees")
	if err := os.MkdirAll(remoteRepoRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(remoteWTRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(remoteRepoRoot, "gateway-svc")
	initCleanGitRepoForTest(t, repoDir)

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Repos: map[string]config.RepoConfig{
			"gateway": {
				Path:          repoDir,
				DefaultBranch: "main",
				BranchPrefix:  "agent",
				IssuePrefix:   "XT",
			},
		},
		RemoteNodes: map[string]config.RemoteNodeConfig{
			"build-1": {
				AllowedRepoRoots:     []string{remoteRepoRoot},
				AllowedWorktreeRoots: []string{remoteWTRoot},
				Command: []string{
					"/usr/bin/env",
					"XTWIN_KERNEL_TEST_NODE_HELPER=1",
					"XTWIN_KERNEL_TEST_REPO_ROOTS=" + remoteRepoRoot,
					"XTWIN_KERNEL_TEST_WT_ROOTS=" + remoteWTRoot,
					"XTWIN_KERNEL_TEST_READONLY=0",
					os.Args[0],
					"-test.run=^TestHelperProcessKernelNodeStdio$",
				},
			},
		},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:        "/dev",
				Executor:           "wt-exec",
				CWD:                repoDir,
				IsolateWorktree:    true,
				OrchestratorTarget: map[string]string{"remote_node": "build-1"},
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	// 1. Dispatch creates remote isolated worktree inside allowed_worktree_roots (never in remoteRepoRoot).
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-rwt-1",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev fix remote retry",
	}); err != nil {
		t.Fatalf("HandleEvent with remote worktree isolation failed: %v", err)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected 1 executor call, got %v", wtExec.cwds)
	}
	evalWTRoot, err := filepath.EvalSymlinks(remoteWTRoot)
	if err != nil {
		t.Fatal(err)
	}
	wt1 := wtExec.cwds[0]
	if !strings.HasPrefix(wt1, evalWTRoot+string(filepath.Separator)) {
		t.Fatalf("expected remote worktree inside %q, got %q", evalWTRoot, wt1)
	}
	if _, statErr := os.Stat(filepath.Join(wt1, "main.go")); statErr != nil {
		t.Fatalf("expected main.go checked out in remote worktree: %v", statErr)
	}

	// 2. CleanupRemoteIsolatedWorktree removes the clean remote worktree and prunes base repo.
	cleanRes, err := CleanupRemoteIsolatedWorktree(ctx, cfg, "build-1", node.WorktreeCleanupParams{
		Repos:      []string{repoDir},
		ExactPaths: []string{wt1},
	})
	if err != nil || !cleanRes.OK || len(cleanRes.RemovedPaths) != 1 {
		t.Fatalf("CleanupRemoteIsolatedWorktree failed: res=%+v err=%v", cleanRes, err)
	}

	// 3. Dirty remote base repository must fail closed before creating worktree.
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// dirty remote\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, dirtyErr := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-rwt-dirty",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev dirty remote check",
	})
	if !errors.Is(dirtyErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on dirty remote base repo, got %v", dirtyErr)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected executor NOT to run on dirty remote repo, got %v", wtExec.cwds)
	}
}

func TestAgentIsolateWorktreeNormalizesMainCheckoutAcrossWorktrees(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()
	mainRepo := filepath.Join(wsRoot, "repos", "billing-api")
	initCleanGitRepoForTest(t, mainRepo)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", mainRepo}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("checkout", "-b", "develop")
	if err := os.WriteFile(filepath.Join(mainRepo, "develop_only.txt"), []byte("from develop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "develop_only.txt")
	runGit("commit", "-m", "feat: develop base commit")
	runGit("checkout", "main")

	linkedWT := filepath.Join(t.TempDir(), "existing-linked-wt")
	runGit("worktree", "add", "-b", "feat/base-wt", linkedWT, "main")

	wantMainCheckout := gitutil.ResolveMainCheckout(ctx, mainRepo)
	if gotWT := gitutil.ResolveMainCheckout(ctx, linkedWT); gotWT != wantMainCheckout {
		t.Fatalf("expected linked worktree %q to resolve to %q, got %q", linkedWT, wantMainCheckout, gotWT)
	}

	dataDir := filepath.Join(wsRoot, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "wt-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	wtExec := &wtCaptureExecutor{}
	cfg := &config.Config{
		WorkspaceRoot: wsRoot,
		Workspace:     config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto},
		Roles:         config.RolesConfig{Default: "dev-bot"},
		Repos: map[string]config.RepoConfig{
			"billing": {
				Path:          mainRepo,
				DefaultBranch: "develop",
				BranchPrefix:  "bot",
				IssuePrefix:   "XT",
			},
		},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:     "/dev",
				Executor:        "wt-exec",
				CWD:             linkedWT,
				IsolateWorktree: true,
			},
			"direct-wt": {
				RoutePrefix:     "/direct",
				Executor:        "wt-exec",
				CWD:             linkedWT,
				IsolateWorktree: false,
			},
		},
		Executor: config.ExecutorConfig{Type: "wt-exec", RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: wtExec})

	// 1. Isolated dispatch from a linked worktree must preserve isolated runtime CWD,
	// match Repos["billing"] via mainCheckout, and stamp MetaKeyMainCheckout.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-norm-1",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/dev fix retry jitter",
	}); err != nil {
		t.Fatalf("HandleEvent with IsolateWorktree on linked worktree failed: %v", err)
	}
	if len(wtExec.cwds) != 1 {
		t.Fatalf("expected 1 execution, got %v", wtExec.cwds)
	}
	isolatedWT := wtExec.cwds[0]
	if !strings.HasPrefix(isolatedWT, filepath.Join(wsRoot, ".worktrees")+string(filepath.Separator)) {
		t.Fatalf("expected isolated runtime CWD under .worktrees, got %q", isolatedWT)
	}
	if _, statErr := os.Stat(filepath.Join(isolatedWT, "develop_only.txt")); statErr != nil {
		t.Fatalf("expected repo config matched via mainCheckout (branching from develop), got statErr=%v", statErr)
	}
	if gotMC := wtExec.metas[0][sdk.MetaKeyMainCheckout]; gotMC != wantMainCheckout {
		t.Fatalf("expected MetaKeyMainCheckout=%q, got %q", wantMainCheckout, gotMC)
	}

	// 2. Non-isolated dispatch pointing to a linked worktree keeps runtime CWD=linkedWT
	// while still attributing MetaKeyMainCheckout to mainRepo.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-wt-norm-2",
		Channel: "cli",
		ActorID: "u_dev",
		Text:    "/direct inspect status",
	}); err != nil {
		t.Fatalf("HandleEvent without IsolateWorktree failed: %v", err)
	}
	if len(wtExec.cwds) != 2 || wtExec.cwds[1] != linkedWT {
		t.Fatalf("expected runtime CWD preserved as %q, got %v", linkedWT, wtExec.cwds)
	}
	if gotMC := wtExec.metas[1][sdk.MetaKeyMainCheckout]; gotMC != wantMainCheckout {
		t.Fatalf("expected MetaKeyMainCheckout=%q for direct-wt, got %q", wantMainCheckout, gotMC)
	}
}

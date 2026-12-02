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
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type wtCaptureExecutor struct {
	mu   sync.Mutex
	cwds []string
}

func (w *wtCaptureExecutor) Name() string { return "wt-exec" }

func (w *wtCaptureExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "wt-exec", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (w *wtCaptureExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	w.mu.Lock()
	w.cwds = append(w.cwds, req.CWD)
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

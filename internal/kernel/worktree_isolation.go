package kernel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func inspectGitMarker(absRepo string) (bool, error) {
	fi, err := os.Lstat(filepath.Join(absRepo, ".git"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, errcode.ErrInternal.WithMsg("failed inspecting repository .git marker").Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, errcode.ErrSecurityHighRisk.WithMsg("repository .git entry must not be a symlink")
	}
	return true, nil
}

func (e *Engine) prepareAgentIsolatedWorktree(
	ctx context.Context,
	agentName string,
	agentCfg config.AgentConfig,
	title, channel, reqID string,
	meta map[string]string,
) (string, func(), error) {
	noop := func() {}
	baseCWD := strings.TrimSpace(agentCfg.CWD)
	if !agentCfg.IsolateWorktree || baseCWD == "" {
		return baseCWD, noop, nil
	}

	absRepo, err := filepath.Abs(baseCWD)
	if err != nil {
		return baseCWD, noop, errcode.ErrParamInvalid.WithMsg("failed resolving agent cwd").Wrap(err)
	}
	absRepo = filepath.Clean(absRepo)

	if err := gitutil.ScanDangerousRepoConfig(absRepo); err != nil {
		return "", noop, err
	}

	isGitRepo, err := inspectGitMarker(absRepo)
	if err != nil {
		return "", noop, err
	}
	if !isGitRepo {
		return absRepo, noop, nil
	}

	wsRoot := ""
	if e.cfg != nil {
		wsRoot = strings.TrimSpace(e.cfg.WorkspaceRoot)
		if wsRoot == "" && strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
			wsRoot = filepath.Dir(e.cfg.Workspace.DataDir)
		}
	}
	if wsRoot == "" {
		wsRoot = filepath.Dir(absRepo)
	}

	wtBaseDir := filepath.Join(wsRoot, ".worktrees")
	if fi, lErr := os.Lstat(wtBaseDir); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", noop, errcode.ErrSecurityHighRisk.WithMsg("workspace .worktrees directory must not be a symlink")
	}
	if mkErr := os.MkdirAll(wtBaseDir, 0o750); mkErr != nil {
		return "", noop, errcode.ErrInternal.WithMsg("failed creating workspace .worktrees directory").Wrap(mkErr)
	}
	evalBaseDir, evalBaseErr := filepath.EvalSymlinks(wtBaseDir)
	if evalBaseErr != nil {
		return "", noop, errcode.ErrSecurityHighRisk.WithMsg("failed resolving workspace .worktrees directory").Wrap(evalBaseErr)
	}
	evalBaseDir = filepath.Clean(evalBaseDir)

	holder := nonEmpty(strings.TrimSpace(reqID), logger.NewRequestID("wt"))
	var slotter store.SlotStore
	if e.store != nil {
		if sl, ok := e.store.(store.SlotStore); ok && !store.IsNil(sl) {
			slotter = sl
		}
	}

	initSlotKey := "repo-wt-init:" + absRepo
	if slotter != nil {
		if acqErr := slotter.AcquireSlot(ctx, initSlotKey, holder, agentName, "worktree_init"); acqErr != nil {
			return "", noop, acqErr
		}
	}
	releaseInitSlot := func() {
		if slotter != nil {
			_ = slotter.ReleaseSlot(context.WithoutCancel(ctx), initSlotKey, holder)
		}
	}

	cleanEnv := gitutil.CleanGitEnv(os.Environ())
	statusOut, statusErr := runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", absRepo, "status", "--porcelain")
	if statusErr != nil {
		releaseInitSlot()
		logger.Warn(ctx, "skipping isolate_worktree; git status check failed",
			zap.String("repo", absRepo),
			zap.String("error", logger.RedactSecrets(statusErr.Error())),
		)
		return absRepo, noop, nil
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		releaseInitSlot()
		logger.Warn(ctx, "skipping isolate_worktree; base repository has uncommitted changes",
			zap.String("repo", absRepo),
		)
		return absRepo, noop, nil
	}

	taskID := ""
	if meta != nil {
		taskID = strings.TrimSpace(meta["task_id"])
	}
	if taskID == "" && e.store != nil {
		taskTitle := truncateRunes(nonEmpty(title, "Isolated worktree task"), 96)
		created, cErr := e.store.CreateTask(ctx, taskTitle, agentName, store.TaskStatusInProgress, nonEmpty(channel, "cli"), "", holder)
		if cErr == nil {
			taskID = created.ID
		}
	}

	seg := sanitizeWorktreeSegment(nonEmpty(taskID, holder))
	wtPath := filepath.Join(wtBaseDir, seg)
	if filepath.Dir(wtPath) != filepath.Clean(wtBaseDir) {
		releaseInitSlot()
		return "", noop, errcode.ErrSecurityHighRisk.WithMsg("confined worktree path escaped .worktrees")
	}

	fi, existsErr := os.Lstat(wtPath)
	switch {
	case existsErr == nil:
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			releaseInitSlot()
			return "", noop, errcode.ErrSecurityHighRisk.WithMsg("confined worktree entry must be a non-symlink directory")
		}
		evalWT, evalErr := filepath.EvalSymlinks(wtPath)
		if evalErr != nil || filepath.Dir(filepath.Clean(evalWT)) != evalBaseDir {
			releaseInitSlot()
			return "", noop, errcode.ErrSecurityHighRisk.WithMsg("confined worktree directory escaped .worktrees")
		}
	case os.IsNotExist(existsErr):
		branchName := "xtwin/" + seg
		_, _ = runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", absRepo, "worktree", "prune")

		var addArgs []string
		if _, refErr := runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", absRepo, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName); refErr == nil {
			addArgs = []string{"-C", absRepo, "worktree", "add", wtPath, branchName}
		} else {
			addArgs = []string{"-C", absRepo, "worktree", "add", "-b", branchName, wtPath, "HEAD"}
		}
		if out, addErr := runIsolatedWorktreeGit(ctx, cleanEnv, true, addArgs...); addErr != nil {
			releaseInitSlot()
			return "", noop, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("failed creating isolated git worktree: %s", logger.RedactSecrets(strings.TrimSpace(string(out))))).
				Wrap(addErr)
		}
	default:
		releaseInitSlot()
		return "", noop, errcode.ErrInternal.WithMsg("failed inspecting confined worktree path").Wrap(existsErr)
	}
	releaseInitSlot()

	if taskID != "" && e.store != nil {
		_, _ = e.store.UpdateTask(ctx, taskID, store.TaskPatch{Worktree: wtPath})
	}
	if meta != nil {
		meta["worktree"] = wtPath
		if taskID != "" && meta["task_id"] == "" {
			meta["task_id"] = taskID
		}
	}

	wtSlotKey := "worktree:" + wtPath
	if slotter != nil {
		if acqErr := slotter.AcquireSlot(ctx, wtSlotKey, holder, agentName, "execute"); acqErr != nil {
			return "", noop, acqErr
		}
	}
	cleanup := func() {
		if slotter != nil {
			_ = slotter.ReleaseSlot(context.WithoutCancel(ctx), wtSlotKey, holder)
		}
	}
	return wtPath, cleanup, nil
}

func sanitizeWorktreeSegment(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "task"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func runIsolatedWorktreeGit(ctx context.Context, cleanEnv []string, combined bool, args ...string) ([]byte, error) {
	release, err := sdk.AcquireSubprocess(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- validated local repository and confined worktree arguments
	cmd.Env = cleanEnv
	if combined {
		return cmd.CombinedOutput()
	}
	return cmd.Output()
}

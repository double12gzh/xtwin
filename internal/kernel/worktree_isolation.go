package kernel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/node"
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
	if !agentCfg.IsolateWorktree {
		if baseCWD != "" && meta != nil && strings.TrimSpace(meta[sdk.MetaKeyMainCheckout]) == "" {
			if mainCheckout := gitutil.ResolveMainCheckout(ctx, baseCWD); mainCheckout != "" {
				meta[sdk.MetaKeyMainCheckout] = mainCheckout
			}
		}
		return baseCWD, noop, nil
	}
	if remoteNodeName := resolveRemoteNodeTarget(agentCfg, meta); remoteNodeName != "" {
		return e.prepareRemoteIsolatedWorktree(ctx, agentName, agentCfg, remoteNodeName, title, channel, reqID, meta)
	}
	if baseCWD == "" {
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
		if meta != nil && strings.TrimSpace(meta[sdk.MetaKeyMainCheckout]) == "" {
			meta[sdk.MetaKeyMainCheckout] = absRepo
		}
		return absRepo, noop, nil
	}

	mainCheckout := gitutil.ResolveMainCheckout(ctx, absRepo)
	if mainCheckout == "" {
		mainCheckout = absRepo
	}

	wsRoot := ""
	cfg := e.currentConfig()
	if cfg != nil {
		wsRoot = strings.TrimSpace(cfg.WorkspaceRoot)
		if wsRoot == "" && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
			wsRoot = filepath.Dir(cfg.Workspace.DataDir)
		}
	}
	if wsRoot == "" {
		wsRoot = filepath.Dir(mainCheckout)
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

	holder := guard.NonEmpty(strings.TrimSpace(reqID), logger.NewRequestID("wt"))
	var slotter store.SlotStore
	if e.store != nil {
		if sl, ok := e.store.(store.SlotStore); ok && !store.IsNil(sl) {
			slotter = sl
		}
	}

	initSlotKey := "repo-wt-init:" + mainCheckout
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
		logger.Warn(ctx, "aborting isolate_worktree; git status check failed",
			zap.String("repo", absRepo),
			zap.String("error", logger.RedactSecrets(statusErr.Error())),
		)
		return "", noop, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("isolated worktree aborted: git status check failed for %q: %s", absRepo, logger.RedactSecrets(statusErr.Error()))).
			Wrap(statusErr)
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		releaseInitSlot()
		logger.Warn(ctx, "aborting isolate_worktree; base repository has uncommitted changes",
			zap.String("repo", absRepo),
		)
		return "", noop, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("isolated worktree aborted: base repository %q has uncommitted changes", absRepo)).
			WithHint("commit, stash, or clean uncommitted changes in the base repository before running isolated worktree tasks").
			Wrap(errcode.ErrEffectRejected)
	}

	taskID := ""
	if meta != nil {
		taskID = strings.TrimSpace(meta[sdk.MetaKeyTaskID])
	}
	if taskID == "" && e.store != nil {
		taskTitle := guard.TruncateRunes(guard.NonEmpty(title, "Isolated worktree task"), 96)
		created, cErr := e.store.CreateTask(ctx, taskTitle, agentName, store.TaskStatusInProgress, guard.NonEmpty(channel, "cli"), "", holder)
		if cErr == nil {
			taskID = created.ID
		}
	}

	seg := sanitizeWorktreeSegment(guard.NonEmpty(taskID, holder))
	wtPath := filepath.Join(wtBaseDir, seg)
	if filepath.Dir(wtPath) != filepath.Clean(wtBaseDir) {
		releaseInitSlot()
		return "", noop, errcode.ErrSecurityHighRisk.WithMsg("confined worktree path escaped .worktrees")
	}

	fi, existsErr := os.Lstat(wtPath)
	var branchName string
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
		repoCfg := resolveRepoConfigForWorktree(e.currentConfig(), absRepo, mainCheckout, meta)
		baseRef, baseErr := resolveWorktreeBaseRef(ctx, cleanEnv, mainCheckout, repoCfg.DefaultBranch)
		if baseErr != nil {
			releaseInitSlot()
			return "", noop, baseErr
		}
		branchName = BuildWorktreeBranchName(repoCfg, guard.NonEmpty(taskID, holder), title)
		_, _ = runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", mainCheckout, "worktree", "prune")

		var addArgs []string
		if _, refErr := runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", mainCheckout, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName); refErr == nil {
			addArgs = []string{"-C", mainCheckout, "worktree", "add", wtPath, branchName}
		} else {
			addArgs = []string{"-C", mainCheckout, "worktree", "add", "-b", branchName, wtPath, baseRef}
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
		meta[sdk.MetaKeyMainCheckout] = mainCheckout
		if branchName != "" {
			meta["worktree_branch"] = branchName
		}
		if taskID != "" && meta[sdk.MetaKeyTaskID] == "" {
			meta[sdk.MetaKeyTaskID] = taskID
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

const (
	defaultWorktreeBranchPrefix = "agent"
	defaultWorktreeBaseBranch   = "main"
)

var reDigits = regexp.MustCompile(`\d+`)

// BuildWorktreeBranchName builds a compliant 3-segment `<prefix>/<type>/<slug>` branch name
// matching forge branch naming conventions.
func BuildWorktreeBranchName(repoCfg config.RepoConfig, taskRef, title string) string {
	pfx := sanitizeBranchSlug(strings.Trim(strings.TrimSpace(repoCfg.BranchPrefix), "/"), 24)
	if pfx == "" {
		pfx = defaultWorktreeBranchPrefix
	}
	changeType := inferWorktreeBranchType(title)
	titleSlug := sanitizeBranchSlug(title, 32)
	refSlug := sanitizeBranchSlug(taskRef, 24)
	if refSlug == "" {
		refSlug = "work"
	}

	var leaf string
	ipfx := strings.ToUpper(strings.TrimSpace(repoCfg.IssuePrefix))
	if ipfx != "" {
		num := extractIssueDigits(taskRef, ipfx)
		tail := guard.NonEmpty(titleSlug, refSlug)
		if strings.EqualFold(tail, ipfx+"-"+num) || tail == "" {
			tail = "work"
		}
		leaf = fmt.Sprintf("%s-%s-%s", ipfx, num, tail)
	} else {
		if titleSlug != "" && titleSlug != refSlug {
			leaf = refSlug + "-" + titleSlug
		} else {
			leaf = refSlug + "-work"
		}
	}
	if len(leaf) > 64 {
		leaf = strings.TrimRight(leaf[:64], "-")
	}
	return pfx + "/" + changeType + "/" + leaf
}

func resolveRepoConfigForWorktree(cfg *config.Config, absRepo, mainCheckout string, meta map[string]string) config.RepoConfig {
	if cfg == nil {
		return config.RepoConfig{DefaultBranch: defaultWorktreeBaseBranch, BranchPrefix: defaultWorktreeBranchPrefix}
	}
	if meta != nil {
		for _, key := range []string{"repo", "target_repo", "target_repo_hint"} {
			if needle := strings.TrimSpace(meta[key]); needle != "" {
				if _, rc, ok := cfg.ResolveRepo(needle); ok {
					return rc
				}
			}
		}
	}
	evalAbs := absRepo
	if resolved, err := filepath.EvalSymlinks(absRepo); err == nil {
		evalAbs = filepath.Clean(resolved)
	}
	cleanMain := filepath.Clean(guard.NonEmpty(strings.TrimSpace(mainCheckout), absRepo))
	evalMain := cleanMain
	if resolved, err := filepath.EvalSymlinks(cleanMain); err == nil {
		evalMain = filepath.Clean(resolved)
	}
	names := make([]string, 0, len(cfg.Repos))
	for name := range cfg.Repos {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rc := cfg.Repos[name]
		rawPath := strings.TrimSpace(rc.Path)
		if rawPath == "" {
			continue
		}
		candAbs, err := filepath.Abs(rawPath)
		if err != nil {
			continue
		}
		candAbs = filepath.Clean(candAbs)
		if candAbs == absRepo || candAbs == evalAbs || candAbs == cleanMain || candAbs == evalMain {
			return rc
		}
		if candEval, evalErr := filepath.EvalSymlinks(candAbs); evalErr == nil {
			cleanCandEval := filepath.Clean(candEval)
			if cleanCandEval == evalAbs || cleanCandEval == evalMain {
				return rc
			}
		}
	}
	return config.RepoConfig{DefaultBranch: defaultWorktreeBaseBranch, BranchPrefix: defaultWorktreeBranchPrefix}
}

func resolveWorktreeBaseRef(ctx context.Context, cleanEnv []string, absRepo, configuredBranch string) (string, error) {
	baseBranch := strings.TrimSpace(configuredBranch)
	if baseBranch == "" {
		baseBranch = defaultWorktreeBaseBranch
	}
	if strings.HasPrefix(baseBranch, "-") || strings.Contains(baseBranch, "..") || strings.ContainsAny(baseBranch, " \t\r\n\x00") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid configured default_branch %q", configuredBranch))
	}
	if _, err := runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", absRepo, "show-ref", "--verify", "--quiet", "refs/heads/"+baseBranch); err == nil {
		return baseBranch, nil
	}
	remoteRef := "origin/" + baseBranch
	if _, err := runIsolatedWorktreeGit(ctx, cleanEnv, false, "-C", absRepo, "show-ref", "--verify", "--quiet", "refs/remotes/"+remoteRef); err == nil {
		return remoteRef, nil
	}
	return "", errcode.ErrGateBlocked.
		WithMsg(fmt.Sprintf("isolated worktree aborted: configured default_branch %q not found in %q", baseBranch, absRepo)).
		WithHint("verify repos.<name>.default_branch in config.yaml and ensure the branch exists locally or on origin").
		Wrap(errcode.ErrEffectRejected)
}

func inferWorktreeBranchType(title string) string {
	lower := strings.ToLower(strings.TrimSpace(title))
	switch {
	case strings.Contains(lower, "hotfix"):
		return "hotfix"
	case strings.Contains(lower, "fix") || strings.Contains(lower, "bug"):
		return "fix"
	case strings.Contains(lower, "refactor"):
		return "refactor"
	case strings.Contains(lower, "docs") || strings.Contains(lower, "readme"):
		return "docs"
	case strings.Contains(lower, "test"):
		return "test"
	case strings.Contains(lower, "perf"):
		return "perf"
	case strings.Contains(lower, "chore"):
		return "chore"
	default:
		return "feat"
	}
}

func extractIssueDigits(taskRef, issuePrefix string) string {
	upper := strings.ToUpper(strings.TrimSpace(taskRef))
	if after, ok := strings.CutPrefix(upper, issuePrefix+"-"); ok {
		if m := reDigits.FindString(after); m != "" {
			return m
		}
	}
	if m := reDigits.FindString(upper); m != "" {
		return m
	}
	return "0"
}

func sanitizeBranchSlug(raw string, maxLen int) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if maxLen > 0 && len(out) > maxLen {
		out = strings.TrimRight(out[:maxLen], "-")
	}
	return out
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

func resolveRemoteNodeTarget(agentCfg config.AgentConfig, meta map[string]string) string {
	if meta != nil {
		for _, k := range []string{
			sdk.MetaKeyRemoteNode,
			"node",
			sdk.MetaKeyOrchestratorTargetPrefix + sdk.MetaKeyRemoteNode,
			sdk.MetaKeyOrchestratorTargetPrefix + "node",
		} {
			if v := strings.TrimSpace(meta[k]); v != "" {
				return v
			}
		}
	}
	if agentCfg.OrchestratorTarget != nil {
		for _, k := range []string{sdk.MetaKeyRemoteNode, "node"} {
			if v := strings.TrimSpace(agentCfg.OrchestratorTarget[k]); v != "" {
				return v
			}
		}
	}
	return ""
}

func resolveRemoteRepoPath(agentCfg config.AgentConfig, meta map[string]string) string {
	if meta != nil {
		for _, k := range []string{
			"remote_repo",
			"repo_path",
			sdk.MetaKeyOrchestratorTargetPrefix + "repo_path",
		} {
			if v := strings.TrimSpace(meta[k]); v != "" {
				return v
			}
		}
	}
	if agentCfg.OrchestratorTarget != nil {
		if v := strings.TrimSpace(agentCfg.OrchestratorTarget["repo_path"]); v != "" {
			return v
		}
	}
	return strings.TrimSpace(agentCfg.CWD)
}

func hasDirtyPorcelainStatus(statusOutput string) bool {
	for _, rawLine := range strings.Split(statusOutput, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			continue
		}
		return true
	}
	return false
}

func (e *Engine) prepareRemoteIsolatedWorktree(
	ctx context.Context,
	agentName string,
	agentCfg config.AgentConfig,
	remoteNodeName, title, channel, reqID string,
	meta map[string]string,
) (string, func(), error) {
	noop := func() {}
	cfg := e.currentConfig()
	if cfg == nil {
		return "", noop, errcode.ErrConfigInvalid.WithMsg("remote node worktree isolation requires workspace config")
	}
	rnCfg, ok := cfg.RemoteNodes[remoteNodeName]
	if !ok {
		return "", noop, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unknown remote node %q for worktree isolation", remoteNodeName))
	}
	if rnCfg.Readonly {
		return "", noop, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("remote worktree isolation aborted: node %q is configured as readonly", remoteNodeName)).
			Wrap(errcode.ErrEffectRejected)
	}
	wtRoots := rnCfg.EffectiveWorktreeRoots()
	if len(wtRoots) == 0 {
		return "", noop, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("remote worktree isolation aborted: node %q has no writable allowed_worktree_roots", remoteNodeName)).
			Wrap(errcode.ErrEffectRejected)
	}

	remoteRepo := resolveRemoteRepoPath(agentCfg, meta)
	if remoteRepo == "" {
		return "", noop, errcode.ErrParamMissing.WithMsg("remote worktree isolation requires agent cwd or remote_repo")
	}

	cli, err := node.NewClient(remoteNodeName, rnCfg)
	if err != nil {
		return "", noop, err
	}
	defer func() { _ = cli.Close() }()

	holder := guard.NonEmpty(strings.TrimSpace(reqID), logger.NewRequestID("rwt"))
	var slotter store.SlotStore
	if e.store != nil {
		if sl, slOK := e.store.(store.SlotStore); slOK && !store.IsNil(sl) {
			slotter = sl
		}
	}

	initSlotKey := "remote-repo-wt-init:" + remoteNodeName + ":" + remoteRepo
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

	statusOut, statusErr := cli.GitStatus(ctx, remoteRepo)
	if statusErr != nil {
		releaseInitSlot()
		logger.Warn(ctx, "aborting remote isolate_worktree; git status check failed",
			zap.String("node", remoteNodeName),
			zap.String("repo", remoteRepo),
			zap.String("error", logger.RedactSecrets(statusErr.Error())),
		)
		return "", noop, statusErr
	}
	if hasDirtyPorcelainStatus(statusOut) {
		releaseInitSlot()
		logger.Warn(ctx, "aborting remote isolate_worktree; base repository has uncommitted changes",
			zap.String("node", remoteNodeName),
			zap.String("repo", remoteRepo),
		)
		return "", noop, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("remote isolated worktree aborted: base repository %q on node %q has uncommitted changes", remoteRepo, remoteNodeName)).
			WithHint("commit, stash, or clean uncommitted changes in the remote base repository before running isolated worktree tasks").
			Wrap(errcode.ErrEffectRejected)
	}

	taskID := ""
	if meta != nil {
		taskID = strings.TrimSpace(meta[sdk.MetaKeyTaskID])
	}
	if taskID == "" && e.store != nil {
		taskTitle := guard.TruncateRunes(guard.NonEmpty(title, "Remote isolated worktree task"), 96)
		created, cErr := e.store.CreateTask(ctx, taskTitle, agentName, store.TaskStatusInProgress, guard.NonEmpty(channel, "cli"), "", holder)
		if cErr == nil {
			taskID = created.ID
		}
	}

	repoCfg := resolveRepoConfigForWorktree(cfg, remoteRepo, remoteRepo, meta)
	branchName := BuildWorktreeBranchName(repoCfg, guard.NonEmpty(taskID, holder), title)
	baseRef := strings.TrimSpace(repoCfg.DefaultBranch)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	seg := sanitizeWorktreeSegment(guard.NonEmpty(taskID, holder))
	wtTarget := path.Join(wtRoots[0], seg)

	wtRes, wtErr := cli.GitWorktreeAdd(ctx, node.WorktreeAddParams{
		Repo:     remoteRepo,
		Worktree: wtTarget,
		Branch:   branchName,
		BaseRef:  baseRef,
		Reuse:    true,
	})
	releaseInitSlot()
	if wtErr != nil {
		return "", noop, wtErr
	}

	if taskID != "" && e.store != nil {
		_, _ = e.store.UpdateTask(ctx, taskID, store.TaskPatch{Worktree: wtRes.WorktreePath})
	}
	if meta != nil {
		meta["worktree"] = wtRes.WorktreePath
		meta["worktree_branch"] = wtRes.Branch
		meta[sdk.MetaKeyRemoteNode] = remoteNodeName
		if remoteRepo != "" {
			meta[sdk.MetaKeyMainCheckout] = remoteRepo
		}
		if taskID != "" && meta[sdk.MetaKeyTaskID] == "" {
			meta[sdk.MetaKeyTaskID] = taskID
		}
	}

	wtSlotKey := "remote-worktree:" + remoteNodeName + ":" + wtRes.WorktreePath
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
	return wtRes.WorktreePath, cleanup, nil
}

// CleanupRemoteIsolatedWorktree delegates worktree cleanup to the configured remote node's write session.
func CleanupRemoteIsolatedWorktree(ctx context.Context, cfg *config.Config, remoteNodeName string, params node.WorktreeCleanupParams) (node.WorktreeCleanupResult, error) {
	if cfg == nil {
		return node.WorktreeCleanupResult{}, errcode.ErrConfigInvalid.WithMsg("workspace config is required")
	}
	rnCfg, ok := cfg.RemoteNodes[strings.TrimSpace(remoteNodeName)]
	if !ok {
		return node.WorktreeCleanupResult{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unknown remote node %q", remoteNodeName))
	}
	cli, err := node.NewClient(remoteNodeName, rnCfg)
	if err != nil {
		return node.WorktreeCleanupResult{}, err
	}
	defer func() { _ = cli.Close() }()
	return cli.GitWorktreeCleanup(ctx, params)
}

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (s *stdioServer) resolveSafeGitRepo(repoRel string, roots []string) (string, string, error) {
	resolved, containingRoot, err := s.resolveConfinedExisting(repoRel, roots)
	if err != nil {
		return "", "", err
	}
	if err := s.verifyConfinedDotGit(resolved, containingRoot); err != nil {
		return "", "", err
	}
	if err := gitutil.ScanDangerousRepoConfig(resolved); err != nil {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg(err.Error()).Wrap(errcode.ErrEffectRejected)
	}
	return resolved, containingRoot, nil
}

func (s *stdioServer) verifyConfinedDotGit(startDir, dirRoot string) error {
	cur := filepath.Clean(startDir)
	var repoRoot, dotGitPath string
	var fi os.FileInfo
	for isWithinRoot(dirRoot, cur) {
		cand := filepath.Join(cur, ".git")
		info, lErr := os.Lstat(cand)
		if lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry must not be a symlink").Wrap(errcode.ErrEffectRejected)
			}
			repoRoot = cur
			dotGitPath = cand
			fi = info
			break
		}
		if cur == dirRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if dotGitPath == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("git repository root not found within allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	if fi.IsDir() {
		evalGit, err := filepath.EvalSymlinks(dotGitPath)
		if err != nil {
			return errcode.ErrSecurityHighRisk.WithMsg("repository .git directory cannot be resolved").Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := findContainingRoot(s.combinedRoots, filepath.Clean(evalGit)); !ok {
			return errcode.ErrSecurityHighRisk.WithMsg("repository .git directory escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry has unsupported file mode").Wrap(errcode.ErrEffectRejected)
	}
	raw, err := os.ReadFile(dotGitPath) // #nosec G304 -- Lstat-verified regular .git pointer inside confined roots
	if err != nil {
		return err
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	firstLine = strings.TrimSpace(strings.TrimSuffix(firstLine, "\r"))
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") {
		return errcode.ErrSecurityHighRisk.WithMsg("invalid .git worktree pointer file").Wrap(errcode.ErrEffectRejected)
	}
	gitDirRef := strings.TrimSpace(firstLine[len("gitdir:"):])
	if gitDirRef == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("empty gitdir target in .git file").Wrap(errcode.ErrEffectRejected)
	}
	gitDir := gitDirRef
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	evalGitDir, err := filepath.EvalSymlinks(filepath.Clean(gitDir))
	if err != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	cleanGitDir := filepath.Clean(evalGitDir)
	if _, ok := findContainingRoot(s.combinedRoots, cleanGitDir); !ok {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	commonFile := filepath.Join(cleanGitDir, "commondir")
	if cfi, cErr := os.Lstat(commonFile); cErr == nil {
		if cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir must be a regular non-symlink file").Wrap(errcode.ErrEffectRejected)
		}
		cRaw, rErr := os.ReadFile(commonFile) // #nosec G304 -- Lstat-verified regular commondir file inside confined roots
		if rErr != nil {
			return rErr
		}
		if cRef := strings.TrimSpace(string(cRaw)); cRef != "" {
			cDir := cRef
			if !filepath.IsAbs(cDir) {
				cDir = filepath.Join(cleanGitDir, cDir)
			}
			evalCommon, ecErr := filepath.EvalSymlinks(filepath.Clean(cDir))
			if ecErr != nil {
				return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			if _, ok := findContainingRoot(s.combinedRoots, filepath.Clean(evalCommon)); !ok {
				return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
		}
	}
	return nil
}

func (s *stdioServer) runGitParameterized(ctx context.Context, repoDir, ceilingRoot string, args ...string) (string, error) {
	out, _, err := s.runGitExitCode(ctx, repoDir, ceilingRoot, args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

func (s *stdioServer) runGitExitCode(ctx context.Context, repoDir, ceilingRoot string, args ...string) (string, int, error) {
	gitArgs := make([]string, 0, len(args)+6)
	gitArgs = append(gitArgs, "-C", repoDir, "-c", "core.hooksPath=/dev/null", "-c", "advice.detachedHead=false")
	gitArgs = append(gitArgs, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...) // #nosec G204 -- strictly parameterized git invocation without shell
	env := gitutil.CleanGitEnv(os.Environ())
	if ceilingRoot != "" {
		if ceiling := filepath.Dir(ceilingRoot); ceiling != "" && ceiling != ceilingRoot {
			env = append(env, "GIT_CEILING_DIRECTORIES="+ceiling)
		}
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		exitCode := 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = err.Error()
		}
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		return outBuf.String(), exitCode, fmt.Errorf("git %s failed: %s", sub, detail)
	}
	return outBuf.String(), 0, nil
}

func (s *stdioServer) handleGitStatus(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo string `json:"repo"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return textOutputResult{}, err
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, "status", "--porcelain=v1", "-b")
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitDiff(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo string `json:"repo"`
		Base string `json:"base"`
		Path string `json:"path"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return textOutputResult{}, err
	}
	args := []string{"diff"}
	if base := strings.TrimSpace(p.Base); base != "" {
		if err := validateGitRefArg(base); err != nil {
			return textOutputResult{}, err
		}
		args = append(args, base)
	}
	if subPath := strings.TrimSpace(p.Path); subPath != "" {
		if strings.HasPrefix(subPath, "-") || strings.HasPrefix(subPath, ":") || filepath.IsAbs(subPath) || strings.Contains(subPath, "..") {
			return textOutputResult{}, errcode.ErrParamInvalid.WithMsg("invalid diff path parameter")
		}
		args = append(args, "--", subPath)
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, args...)
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitLog(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo  string `json:"repo"`
		Limit int    `json:"limit"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return textOutputResult{}, err
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultGitLogLimit
	}
	if limit > maxGitLogLimit {
		limit = maxGitLogLimit
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, "log", "-n", strconv.Itoa(limit), "--oneline", "--no-decorate")
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitFetch(ctx context.Context, rawParams json.RawMessage) (GitFetchResult, error) {
	if s.readonly {
		return GitFetchResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.fetch is prohibited")
	}
	var p GitFetchParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return GitFetchResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return GitFetchResult{}, err
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return GitFetchResult{}, err
	}
	args := []string{"fetch", remote}
	if p.Prune {
		args = append(args, "--prune")
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, args...)
	if err != nil {
		return GitFetchResult{}, err
	}
	return GitFetchResult{
		Repo:   repoDir,
		Remote: remote,
		Output: out,
	}, nil
}

func (s *stdioServer) handleGitSwitchOrWorktree(ctx context.Context, rawParams json.RawMessage) (SwitchOrWorktreeResult, error) {
	if s.readonly {
		return SwitchOrWorktreeResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.SwitchOrWorktree is prohibited")
	}
	var p SwitchOrWorktreeParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return SwitchOrWorktreeResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	branch := strings.TrimSpace(p.Branch)
	if err := validateGitRefArg(branch); err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	if wt := strings.TrimSpace(p.Worktree); wt != "" {
		repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
		if err != nil {
			return SwitchOrWorktreeResult{}, err
		}
		wtPath, _, wtErr := s.resolveConfinedWorktreeTarget(wt, true, true, true)
		if wtErr != nil {
			return SwitchOrWorktreeResult{}, wtErr
		}
		if _, err := s.runGitParameterized(ctx, repoDir, root, "worktree", "add", "-b", branch, wtPath, "HEAD"); err != nil {
			return SwitchOrWorktreeResult{}, err
		}
		return SwitchOrWorktreeResult{Branch: branch, WorktreePath: wtPath}, nil
	}

	// In-place `git switch` mutates the working tree, so target repo MUST live in writable worktreeRoots.
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.worktreeRoots)
	if err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	args := []string{"switch"}
	if p.Create {
		args = append(args, "-c")
	}
	args = append(args, branch)
	if _, err := s.runGitParameterized(ctx, repoDir, root, args...); err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	return SwitchOrWorktreeResult{Branch: branch}, nil
}

func (s *stdioServer) handleGitWorktreeAdd(ctx context.Context, rawParams json.RawMessage) (WorktreeAddResult, error) {
	if s.readonly {
		return WorktreeAddResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.worktree_add is prohibited")
	}
	var p WorktreeAddParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return WorktreeAddResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	branch := strings.TrimSpace(p.Branch)
	if err := validateGitRefArg(branch); err != nil {
		return WorktreeAddResult{}, err
	}
	baseRef := strings.TrimSpace(p.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	if err := validateGitRefArg(baseRef); err != nil {
		return WorktreeAddResult{}, err
	}
	repoDir, repoRoot, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return WorktreeAddResult{}, err
	}
	wtPath, wtRoot, err := s.resolveConfinedWorktreeTarget(p.Worktree, true, true, true)
	if err != nil {
		return WorktreeAddResult{}, err
	}

	_, _, _ = s.runGitExitCode(ctx, repoDir, repoRoot, "worktree", "prune")

	var addArgs []string
	if p.Reuse {
		if _, code, _ := s.runGitExitCode(ctx, repoDir, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); code == 0 {
			addArgs = []string{"worktree", "add", wtPath, branch}
		}
	}
	if len(addArgs) == 0 {
		addArgs = []string{"worktree", "add", "-b", branch, wtPath, baseRef}
	}
	if _, addErr := s.runGitParameterized(ctx, repoDir, repoRoot, addArgs...); addErr != nil {
		return WorktreeAddResult{}, addErr
	}
	headOut, headErr := s.runGitParameterized(ctx, wtPath, wtRoot, "rev-parse", "HEAD")
	headSHA := ""
	if headErr == nil {
		headSHA = strings.TrimSpace(headOut)
	}
	return WorktreeAddResult{
		Repo:         repoDir,
		WorktreePath: wtPath,
		Branch:       branch,
		BaseRef:      baseRef,
		HeadSHA:      headSHA,
	}, nil
}

func (s *stdioServer) handleGitWorktreeCleanup(ctx context.Context, rawParams json.RawMessage) (WorktreeCleanupResult, error) {
	if s.readonly {
		return WorktreeCleanupResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.worktree_cleanup is prohibited")
	}
	var p WorktreeCleanupParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	if len(p.Repos) == 0 {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg("repos must be a non-empty list")
	}
	if len(s.worktreeRoots) == 0 {
		return WorktreeCleanupResult{}, errcode.ErrSecurityHighRisk.WithMsg("no writable allowed-worktree-roots configured").Wrap(errcode.ErrEffectRejected)
	}

	repos := make([]string, 0, len(p.Repos))
	repoCeilings := make(map[string]string, len(p.Repos))
	for _, rawRepo := range p.Repos {
		repoDir, ceiling, err := s.resolveSafeGitRepo(rawRepo, s.combinedRoots)
		if err != nil {
			return WorktreeCleanupResult{}, err
		}
		repos = append(repos, repoDir)
		repoCeilings[repoDir] = ceiling
	}

	slug := strings.TrimSpace(p.Slug)
	if len(p.ExactPaths) == 0 {
		if slug == "" || !reSafeSlug.MatchString(slug) {
			return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid worktree slug %q", p.Slug))
		}
	} else if slug != "" && !reSafeSlug.MatchString(slug) {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid worktree slug %q", p.Slug))
	}

	managedRoots, err := s.resolveCleanupManagedRoots(p.ManagedRoots)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}
	candidates, err := s.collectCleanupCandidates(p.ExactPaths, managedRoots, slug)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}

	registered := s.registeredWorktreesAcrossRepos(ctx, repos, repoCeilings)
	toDelete, skippedUnregistered, dirtyPaths, err := s.evaluateCleanupCandidates(ctx, candidates, managedRoots, p.AllowedRepoNames, slug, p.Force, registered)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}

	if len(dirtyPaths) > 0 {
		return WorktreeCleanupResult{
			OK:                  false,
			Dirty:               true,
			DirtyPaths:          dirtyPaths,
			SkippedUnregistered: skippedUnregistered,
		}, nil
	}

	removed := make([]string, 0, len(toDelete))
	for _, cand := range toDelete {
		if rmErr := os.RemoveAll(cand); rmErr != nil {
			return WorktreeCleanupResult{}, rmErr
		}
		removed = append(removed, cand)
	}

	pruned := make([]string, 0, len(repos))
	for _, rpath := range repos {
		if info, sErr := os.Stat(rpath); sErr == nil && info.IsDir() {
			_, _, _ = s.runGitExitCode(ctx, rpath, repoCeilings[rpath], "worktree", "prune")
			pruned = append(pruned, rpath)
		}
	}

	return WorktreeCleanupResult{
		OK:                  true,
		Dirty:               false,
		RemovedPaths:        removed,
		SkippedUnregistered: skippedUnregistered,
		PrunedRepos:         pruned,
	}, nil
}

func (s *stdioServer) resolveCleanupManagedRoots(rawRoots []string) ([]string, error) {
	if len(rawRoots) == 0 {
		return slicesClone(s.worktreeRoots), nil
	}
	out := make([]string, 0, len(rawRoots))
	for _, raw := range rawRoots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if hasDotDotSegment(trimmed) || strings.ContainsAny(trimmed, "\x00\r\n") {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("managed_root escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
		var cand string
		if filepath.IsAbs(trimmed) {
			cand = filepath.Clean(trimmed)
		} else {
			cand = filepath.Clean(filepath.Join(s.worktreeRoots[0], trimmed))
		}
		eval, err := evalPathAllowMissing(cand)
		if err != nil {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("failed resolving managed_root").Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := findContainingRoot(s.worktreeRoots, eval); !ok {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("managed_root is outside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
		out = append(out, eval)
	}
	return mergeUniqueStrings(out), nil
}

func (s *stdioServer) collectCleanupCandidates(exactPaths, managedRoots []string, slug string) ([]string, error) {
	seen := make(map[string]struct{})
	var candidates []string
	addCand := func(p string) {
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		candidates = append(candidates, p)
	}

	if len(exactPaths) > 0 {
		for _, raw := range exactPaths {
			cand, _, err := s.resolveConfinedWorktreeTarget(raw, true, true, false)
			if err != nil {
				return nil, err
			}
			addCand(cand)
		}
		return candidates, nil
	}

	for _, mroot := range managedRoots {
		patterns := []string{
			filepath.Join(mroot, slug),
			filepath.Join(mroot, "*-"+slug),
			filepath.Join(mroot, "*-"+slug+"-r*"),
		}
		for _, pat := range patterns {
			hits, gErr := filepath.Glob(pat)
			if gErr != nil {
				continue
			}
			sort.Strings(hits)
			for _, hit := range hits {
				addCand(filepath.Clean(hit))
			}
		}
	}
	return candidates, nil
}

func (s *stdioServer) registeredWorktreesAcrossRepos(ctx context.Context, repos []string, ceilings map[string]string) map[string]struct{} {
	registered := make(map[string]struct{})
	for _, rpath := range repos {
		out, code, _ := s.runGitExitCode(ctx, rpath, ceilings[rpath], "worktree", "list", "--porcelain")
		if code != 0 {
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			if !strings.HasPrefix(line, "worktree ") {
				continue
			}
			wt := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if wt == "" {
				continue
			}
			cleanWT := filepath.Clean(wt)
			registered[cleanWT] = struct{}{}
			if evalWT, err := filepath.EvalSymlinks(cleanWT); err == nil {
				registered[filepath.Clean(evalWT)] = struct{}{}
			}
		}
	}
	return registered
}

func (s *stdioServer) evaluateCleanupCandidates(
	ctx context.Context,
	candidates, managedRoots, allowedRepoNames []string,
	slug string,
	force bool,
	registered map[string]struct{},
) (toDelete, skippedUnregistered, dirtyPaths []string, err error) {
	for _, cand := range candidates {
		lfi, lErr := os.Lstat(cand)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				continue
			}
			return nil, nil, nil, lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return nil, nil, nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("worktree cleanup rejected symlink %q", cand)).Wrap(errcode.ErrEffectRejected)
		}
		if !lfi.IsDir() {
			continue
		}
		resolved, wtRoot, wErr := s.resolveConfinedWorktreeTarget(cand, false, true, false)
		if wErr != nil {
			return nil, nil, nil, wErr
		}
		if !matchesCleanupOwner(resolved, allowedRepoNames, managedRoots, slug) {
			return nil, nil, nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("unmanaged worktree path %q", resolved)).Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := registered[resolved]; !ok {
			if _, okRaw := registered[cand]; !okRaw {
				skippedUnregistered = append(skippedUnregistered, resolved)
				continue
			}
		}
		if !force {
			stOut, code, stErr := s.runGitExitCode(ctx, resolved, wtRoot, "status", "--porcelain")
			if code != 0 || stErr != nil {
				return nil, nil, nil, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("worktree status check failed for %q", resolved)).Wrap(errcode.ErrEffectRejected)
			}
			if strings.TrimSpace(stOut) != "" {
				dirtyPaths = append(dirtyPaths, resolved)
			}
		}
		toDelete = append(toDelete, resolved)
	}
	return toDelete, skippedUnregistered, dirtyPaths, nil
}

func matchesCleanupOwner(candidate string, allowedRepoNames, managedRoots []string, slug string) bool {
	if len(allowedRepoNames) == 0 {
		return true
	}
	parent := filepath.Dir(candidate)
	base := filepath.Base(candidate)
	rootSet := make(map[string]struct{}, len(managedRoots))
	for _, r := range managedRoots {
		rootSet[filepath.Clean(r)] = struct{}{}
	}
	if _, ok := rootSet[filepath.Clean(parent)]; !ok {
		return false
	}
	for _, rawName := range allowedRepoNames {
		rname := strings.TrimSpace(rawName)
		if rname == "" {
			continue
		}
		if base == "wt-"+rname+"-"+slug || base == rname+"-"+slug || strings.HasPrefix(base, rname+"-"+slug+"-r") {
			return true
		}
	}
	return false
}

func (s *stdioServer) handleGitCheckCommits(ctx context.Context, rawParams json.RawMessage) (CheckCommitsResult, error) {
	var p CheckCommitsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return CheckCommitsResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return CheckCommitsResult{}, err
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return CheckCommitsResult{}, err
	}

	res := CheckCommitsResult{
		Repo:    repoDir,
		Remote:  remote,
		Fetched: p.Fetch,
		FetchOK: true,
		Results: make([]CommitCheckResultItem, 0, len(p.Checks)),
	}
	if p.Fetch {
		if _, code, fErr := s.runGitExitCode(ctx, repoDir, root, "fetch", remote, "--prune"); code != 0 || fErr != nil {
			res.FetchOK = false
			if fErr != nil {
				res.FetchError = fErr.Error()
			}
		}
	}

	for _, item := range p.Checks {
		sha := strings.TrimSpace(item.SHA)
		targetRef := strings.TrimSpace(item.TargetRef)
		if err := validateGitRefArg(sha); err != nil {
			return CheckCommitsResult{}, err
		}
		if err := validateGitRefArg(targetRef); err != nil {
			return CheckCommitsResult{}, err
		}

		entry := CommitCheckResultItem{
			SHA:       sha,
			TargetRef: targetRef,
			MRSHA:     strings.TrimSpace(item.MRSHA),
		}
		cand := sha
		if entry.MRSHA != "" {
			if err := validateGitRefArg(entry.MRSHA); err != nil {
				return CheckCommitsResult{}, err
			}
			_, catCode, _ := s.runGitExitCode(ctx, repoDir, root, "cat-file", "-e", entry.MRSHA+"^{commit}")
			entry.MRSHAExists = catCode == 0
			if entry.MRSHAExists {
				_, ancCode, _ := s.runGitExitCode(ctx, repoDir, root, "merge-base", "--is-ancestor", sha, entry.MRSHA)
				entry.SHAInMRSHA = ancCode == 0
				if entry.SHAInMRSHA {
					cand = entry.MRSHA
				}
			}
		}

		fullTarget := s.resolveCheckTargetRef(ctx, repoDir, root, remote, p.Remote == "", targetRef)
		_, mbCode, mbErr := s.runGitExitCode(ctx, repoDir, root, "merge-base", "--is-ancestor", cand, fullTarget)
		entry.InTarget = mbCode == 0
		if mbCode != 0 && mbCode != 1 && mbErr != nil {
			entry.Error = mbErr.Error()
		}
		res.Results = append(res.Results, entry)
	}
	return res, nil
}

func (s *stdioServer) resolveCheckTargetRef(ctx context.Context, repoDir, root, remote string, defaultRemote bool, targetRef string) string {
	if strings.HasPrefix(targetRef, "refs/") || strings.HasPrefix(targetRef, remote+"/") {
		return targetRef
	}
	remoteCandidate := remote + "/" + targetRef
	if _, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteCandidate); code == 0 {
		return remoteCandidate
	}
	if defaultRemote {
		if _, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+targetRef); code == 0 {
			return targetRef
		}
	}
	return remoteCandidate
}

func (s *stdioServer) handleGitPush(ctx context.Context, rawParams json.RawMessage) (GitPushResult, error) {
	if s.readonly {
		return GitPushResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.push is prohibited")
	}
	var p GitPushParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return GitPushResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return GitPushResult{}, err
	}
	branch := strings.TrimSpace(p.Branch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if err := validateGitPushBranch(branch); err != nil {
		return GitPushResult{}, err
	}
	reviewSHA := strings.TrimSpace(p.ReviewSHA)
	if reviewSHA == "" {
		return GitPushResult{}, errcode.ErrGateBlocked.
			WithMsg("git.push requires non-empty review_sha").
			Wrap(errcode.ErrEffectRejected)
	}
	if !reSafeGitSHA.MatchString(reviewSHA) {
		return GitPushResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid review_sha %q", p.ReviewSHA))
	}

	leaseArg := "--force-with-lease"
	if lease := strings.TrimSpace(p.ExpectedLease); lease != "" {
		if !reSafeGitSHA.MatchString(lease) {
			return GitPushResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid expected_lease %q", p.ExpectedLease))
		}
		leaseArg = fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, lease)
	}

	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return GitPushResult{}, err
	}

	headOut, headErr := s.runGitParameterized(ctx, repoDir, root, "rev-parse", "HEAD")
	if headErr != nil {
		return GitPushResult{}, headErr
	}
	headSHA := strings.TrimSpace(headOut)
	if !strings.EqualFold(reviewSHA, headSHA) {
		return GitPushResult{}, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("review_sha %q does not match current HEAD %q", reviewSHA, headSHA)).
			Wrap(errcode.ErrEffectRejected)
	}

	refspec := headSHA + ":refs/heads/" + branch
	out, pushErr := s.runGitParameterized(ctx, repoDir, root, "push", leaseArg, remote, refspec)
	if pushErr != nil {
		return GitPushResult{}, pushErr
	}
	return GitPushResult{
		Repo:      repoDir,
		Remote:    remote,
		Branch:    branch,
		PushedSHA: headSHA,
		Output:    out,
	}, nil
}

func (s *stdioServer) handleRepoInventory(ctx context.Context, rawParams json.RawMessage) (RepoInventoryResult, error) {
	var p RepoInventoryParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return RepoInventoryResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	prefRefs := make([]string, 0, len(p.PreferredRefs)+1)
	if len(p.PreferredRefs) == 0 {
		prefRefs = append(prefRefs, defaultPreferredInventoryRefs...)
	} else {
		for _, rawRef := range p.PreferredRefs {
			ref := strings.TrimSpace(rawRef)
			if ref == "" {
				continue
			}
			if err := validateGitRefArg(ref); err != nil {
				return RepoInventoryResult{}, err
			}
			prefRefs = append(prefRefs, ref)
		}
		if len(prefRefs) == 0 {
			prefRefs = append(prefRefs, defaultPreferredInventoryRefs...)
		}
	}
	if !containsString(prefRefs, "HEAD") {
		prefRefs = append(prefRefs, "HEAD")
	}

	ckNorm := make(map[string][]string, len(p.ConfigKeysByProject))
	for k, vals := range p.ConfigKeysByProject {
		projKey := strings.ToLower(strings.TrimSpace(k))
		if projKey == "" {
			continue
		}
		ckNorm[projKey] = mergeUniqueStrings(ckNorm[projKey], trimNonEmptySlice(vals))
	}

	invRoots := s.repoRoots
	if len(invRoots) == 0 {
		invRoots = s.combinedRoots
	}

	projects := make(map[string]ProjectInventory)
	for _, tgt := range p.Targets {
		proj := strings.TrimSpace(tgt.Project)
		if proj == "" {
			continue
		}
		repoDir, root, err := s.resolveSafeGitRepo(tgt.RepoPath, invRoots)
		if err != nil {
			return RepoInventoryResult{}, err
		}
		repoBase := filepath.Base(repoDir)
		validRefs := s.collectUniqueValidRefs(ctx, repoDir, root, prefRefs)
		fileSet := make(map[string]struct{})
		for _, ref := range validRefs {
			out, code, _ := s.runGitExitCode(ctx, repoDir, root, "ls-tree", "-r", "--name-only", ref)
			if code != 0 {
				continue
			}
			for _, ln := range strings.Split(out, "\n") {
				rel := strings.TrimSpace(ln)
				if rel == "" {
					continue
				}
				fileSet[path.Join(repoBase, filepath.ToSlash(rel))] = struct{}{}
			}
		}

		ckFoundSet := make(map[string]struct{})
		for _, ck := range ckNorm[strings.ToLower(proj)] {
			for _, ref := range validRefs {
				_, code, _ := s.runGitExitCode(ctx, repoDir, root, "grep", "-IFq", "--", ck, ref)
				if code == 0 {
					ckFoundSet[ck] = struct{}{}
					break
				}
			}
		}

		if len(fileSet) > 0 || len(ckFoundSet) > 0 {
			slot := projects[proj]
			if !containsString(slot.Repos, repoBase) {
				slot.Repos = append(slot.Repos, repoBase)
			}
			for f := range fileSet {
				slot.Files = append(slot.Files, f)
			}
			for ck := range ckFoundSet {
				slot.ConfigKeysFound = append(slot.ConfigKeysFound, ck)
			}
			slot.Files = mergeUniqueStrings(slot.Files)
			slot.ConfigKeysFound = mergeUniqueStrings(slot.ConfigKeysFound)
			sort.Strings(slot.Repos)
			sort.Strings(slot.Files)
			sort.Strings(slot.ConfigKeysFound)
			projects[proj] = slot
		}
	}

	return RepoInventoryResult{Projects: projects}, nil
}

func (s *stdioServer) collectUniqueValidRefs(ctx context.Context, repoDir, root string, refs []string) []string {
	seenSHAs := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		shaOut, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", ref)
		if code != 0 {
			continue
		}
		sha := strings.TrimSpace(shaOut)
		if sha != "" {
			if _, dup := seenSHAs[sha]; dup {
				continue
			}
			seenSHAs[sha] = struct{}{}
		}
		out = append(out, ref)
	}
	return out
}

func trimNonEmptySlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, item := range in {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func containsString(items []string, needle string) bool {
	for _, item := range items {
		if item == needle {
			return true
		}
	}
	return false
}

func validateGitRefArg(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || !reSafeGitRef.MatchString(ref) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref %q", ref))
	}
	return nil
}

func validateGitPushBranch(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "+") || strings.Contains(branch, ":") {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git push branch %q", branch))
	}
	return validateGitRefArg(branch)
}

func validateGitRemoteArg(raw string) (string, error) {
	remote := strings.TrimSpace(raw)
	if remote == "" {
		remote = defaultRemoteName
	}
	if strings.HasPrefix(remote, "-") || !reSafeRemote.MatchString(remote) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git remote %q", raw))
	}
	return remote, nil
}

package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	forgeDiffMainBranch       = "main"
	forgeDiffStatusSame       = "same"
	forgeDiffStatusChanged    = "changed"
	forgeDiffStatusRollback   = "rollback"
	forgeDiffStatusUnknownOld = "unknown_old"
	forgeDiffSchemeHTTP       = "http"
	forgeDiffSchemeHTTPS      = "https"
)

var (
	reForgeDiffHexSHA      = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)
	reForgeDiffSemverTag   = regexp.MustCompile(`^v?\d+\.\d+`)
	reForgeDiffSlugBad     = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	reForgeDiffRevert      = regexp.MustCompile(`^Revert\s+"(.+)"$`)
	reForgeDiffConv        = regexp.MustCompile(`(?i)^(?:feat|feature|fix|bugfix|hotfix|chore|refactor|perf|docs|style|test|build|ci)(?:\(([^)]+)\))?\s*[:：]\s*(.+)$`)
	reForgeDiffBranchPref  = regexp.MustCompile(`(?i)^(?:feat|feature|fix|bugfix|hotfix|chore)/(?:[a-z0-9_-]+/)?(.+)$`)
	reForgeDiffBracketPref = regexp.MustCompile(`^【[^】]+】\s*`)
	reForgeDiffPRTrail     = regexp.MustCompile(`\s*[（(]#\d+(?:\s+#\d+)*[)）]\s*$`)
	reForgeDiffFixPrefix   = regexp.MustCompile(`(?i)^(?:fix|bugfix|hotfix)(?:\(|/|:|\s)`)
	reForgeDiffFeatPrefix  = regexp.MustCompile(`(?i)^(?:feat|feature|perf)(?:\(|/|:|\s)`)
	reForgeDiffNoiseSubj   = regexp.MustCompile(`(?i)^(?:merge\s+(?:branch|pull request|remote-tracking branch)\b|wip\b|temp\b)`)
)

type forgeDiffCommit struct {
	SHA      string `json:"sha"`
	FullSHA  string `json:"full_sha,omitempty"`
	Subject  string `json:"subject"`
	Author   string `json:"author"`
	TS       int64  `json:"ts,omitempty"`
	Category string `json:"category,omitempty"`
	Clean    string `json:"clean,omitempty"`
}

type forgeDiffCategories struct {
	Feat  []string `json:"feat"`
	Fix   []string `json:"fix"`
	Other []string `json:"other"`
}

type forgeDiffOptions struct {
	Repo          string
	RepoDir       string
	FromRefs      []string
	ToRef         string
	OldBranches   []string
	FallbackTS    string
	ResolveTSOnly bool
	CacheDir      string
	MaxCommits    int
	SkipFetch     bool
	AuthURL       string
	WebURL        string
	Summarize     bool
	NoisePatterns []string
}

func (a *app) newForgeDiffCmd() *cobra.Command {
	var opts forgeDiffOptions
	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Compare git refs via locked bare cache, classify commits, and build cross-forge compare URL",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			resolved, err := a.resolveForgeDiffTarget(ctx, opts)
			if err != nil {
				return err
			}
			res, err := executeForgeDiff(ctx, resolved)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	cmd.Flags().StringVar(&opts.Repo, "repo", "", "Configured workspace repo key/alias or remote git URL/path")
	cmd.Flags().StringVar(&opts.RepoDir, "repo-dir", "", "Existing local/bare repository directory (skips bare cache init)")
	cmd.Flags().StringSliceVar(&opts.FromRefs, "from", nil, "Old commit SHA(s) or ref(s) to compare from")
	cmd.Flags().StringVar(&opts.ToRef, "to", forgeDiffMainBranch, "Target branch, tag, or commit SHA")
	cmd.Flags().StringSliceVar(&opts.OldBranches, "old-branch", nil, "Additional old branch/tag names to fetch or inspect")
	cmd.Flags().StringVar(&opts.FallbackTS, "fallback-ts", "", "Optional 14-digit timestamp (YYYYMMDDHHMMSS) to resolve commit when --from is empty")
	cmd.Flags().BoolVar(&opts.ResolveTSOnly, "resolve-ts-only", false, "Only resolve --fallback-ts against cached --to ref without full diff")
	cmd.Flags().StringVar(&opts.CacheDir, "cache-dir", "", "Bare git cache directory (defaults to <workspace>/data/git-cache)")
	cmd.Flags().IntVar(&opts.MaxCommits, "max-commits", 50, "Maximum commits to include in diff output")
	cmd.Flags().BoolVar(&opts.SkipFetch, "skip-fetch", false, "Skip remote git fetch and inspect existing cache/local repo only")
	cmd.Flags().StringVar(&opts.AuthURL, "auth-url", "", "Optional authenticated git fetch URL (never persisted or printed)")
	cmd.Flags().StringVar(&opts.WebURL, "web-url", "", "Optional override for HTTP(S) compare base URL")
	cmd.Flags().BoolVar(&opts.Summarize, "summarize", false, "Include structured commit summary block grouped by conventional category")
	cmd.Flags().StringArrayVar(&opts.NoisePatterns, "noise-pattern", nil, "Optional repeatable regex pattern(s) to exclude noisy commit subjects")
	return cmd
}

func (a *app) resolveForgeDiffTarget(ctx context.Context, opts forgeDiffOptions) (forgeDiffOptions, error) {
	out := opts
	out.Repo = strings.TrimSpace(opts.Repo)
	out.RepoDir = strings.TrimSpace(opts.RepoDir)
	out.ToRef = strings.TrimSpace(opts.ToRef)
	if out.ToRef == "" {
		out.ToRef = forgeDiffMainBranch
	}
	if out.MaxCommits <= 0 {
		out.MaxCommits = 50
	}

	var loadedCfg *config.Config
	if cfg, err := config.Load(a.workspaceDir, a.configPath); err == nil && cfg != nil {
		loadedCfg = cfg
	}

	if out.CacheDir == "" {
		switch {
		case loadedCfg != nil && strings.TrimSpace(loadedCfg.Workspace.DataDir) != "":
			out.CacheDir = filepath.Join(loadedCfg.Workspace.DataDir, "git-cache")
		case strings.TrimSpace(a.workspaceDir) != "":
			out.CacheDir = filepath.Join(a.workspaceDir, "data", "git-cache")
		default:
			out.CacheDir = filepath.Join(os.TempDir(), "xtwin-git-cache")
		}
	}

	if out.Repo == "" && out.RepoDir == "" {
		return out, errcode.ErrParamMissing.WithMsg("--repo or --repo-dir is required")
	}

	if out.Repo != "" && loadedCfg != nil {
		if _, repoCfg, ok := loadedCfg.ResolveRepo(out.Repo); ok {
			if out.ToRef == forgeDiffMainBranch && strings.TrimSpace(repoCfg.DefaultBranch) != "" && opts.ToRef == "" {
				out.ToRef = strings.TrimSpace(repoCfg.DefaultBranch)
			}
			derivedURL := deriveRepoRemoteURL(ctx, repoCfg)
			if derivedURL != "" {
				out.Repo = derivedURL
			} else if out.RepoDir == "" && strings.TrimSpace(repoCfg.Path) != "" {
				out.RepoDir = strings.TrimSpace(repoCfg.Path)
			}
		}
	}

	if out.WebURL == "" && out.Repo != "" {
		out.WebURL = normalizeForgeWebURL(out.Repo)
	}
	if out.WebURL == "" && out.RepoDir != "" {
		if origin, err := runForgeGit(ctx, out.RepoDir, 5*time.Second, "remote", "get-url", "origin"); err == nil {
			out.WebURL = normalizeForgeWebURL(strings.TrimSpace(origin))
		}
	}
	return out, nil
}

func deriveRepoRemoteURL(ctx context.Context, repoCfg config.RepoConfig) string {
	owner := strings.Trim(strings.TrimSpace(repoCfg.Owner), "/")
	repo := strings.TrimSuffix(strings.Trim(strings.TrimSpace(repoCfg.Repo), "/"), ".git")
	if base := strings.TrimSpace(repoCfg.APIBase); base != "" && owner != "" && repo != "" {
		if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
			host := u.Host
			if strings.EqualFold(host, "api.github.com") {
				host = "github.com"
			}
			return fmt.Sprintf("%s://%s/%s/%s.git", u.Scheme, host, owner, repo)
		}
	}
	if owner != "" && repo != "" {
		switch strings.ToLower(strings.TrimSpace(repoCfg.Forge)) {
		case "github":
			return fmt.Sprintf("https://github.com/%s/%s.git", owner, repo)
		case "gitcode":
			return fmt.Sprintf("https://gitcode.com/%s/%s.git", owner, repo)
		}
	}
	if strings.TrimSpace(repoCfg.Path) != "" {
		if origin, err := runForgeGit(ctx, repoCfg.Path, 5*time.Second, "remote", "get-url", "origin"); err == nil {
			return strings.TrimSpace(origin)
		}
	}
	return ""
}

func executeForgeDiff(ctx context.Context, opts forgeDiffOptions) (map[string]any, error) {
	repoLabel := forgeRepoDisplayName(opts.Repo)
	if repoLabel == "" && opts.RepoDir != "" {
		repoLabel = filepath.Base(opts.RepoDir)
	}

	cacheRepo := opts.RepoDir
	var lockTarget string
	if cacheRepo == "" {
		slug := forgeRepoSlug(opts.Repo)
		if err := os.MkdirAll(opts.CacheDir, 0o750); err != nil {
			return nil, errcode.ErrInternal.Wrap(err)
		}
		cacheRepo = filepath.Join(opts.CacheDir, slug+".git")
		lockTarget = filepath.Join(opts.CacheDir, slug+".git.lock")
	} else {
		lockTarget = filepath.Join(os.TempDir(), "xtwin-git-diff-"+forgeRepoSlug(cacheRepo)+".lock")
	}

	release, err := acquireForgeDiffLock(lockTarget, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()

	if opts.ResolveTSOnly {
		sha := resolveCommitBeforeTS(ctx, cacheRepo, opts.FallbackTS, opts.ToRef)
		return map[string]any{
			"repo":       repoLabel,
			"target_ref": opts.ToRef,
			"sha":        sha,
			"found":      sha != "",
		}, nil
	}

	if opts.RepoDir == "" {
		if _, statErr := os.Stat(filepath.Join(cacheRepo, "HEAD")); statErr != nil {
			if opts.SkipFetch {
				return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("bare git cache not initialized at %s (omit --skip-fetch to fetch)", cacheRepo))
			}
			if _, initErr := runForgeGit(ctx, "", 15*time.Second, "init", "--bare", "--quiet", cacheRepo); initErr != nil {
				return nil, errcode.ErrExecutorFailed.WithMsg("git init --bare failed: " + logger.RedactSecrets(initErr.Error())).Wrap(initErr)
			}
		}
	}

	fetchURL := strings.TrimSpace(opts.AuthURL)
	if fetchURL == "" {
		fetchURL = opts.Repo
	}
	isTargetSHA := reForgeDiffHexSHA.MatchString(opts.ToRef) && len(opts.ToRef) >= 7
	var primarySpecs []string
	if !opts.SkipFetch && fetchURL != "" {
		primarySpecs, err = fetchForgeComparisonRefs(ctx, cacheRepo, fetchURL, opts.ToRef, isTargetSHA, opts.OldBranches)
		if err != nil {
			return nil, err
		}
	}

	targetRev := opts.ToRef
	if !isTargetSHA && opts.RepoDir == "" {
		targetRev = "refs/remotes/origin/" + opts.ToRef
	} else if !isTargetSHA && opts.RepoDir != "" {
		if _, revErr := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "--quiet", "refs/heads/"+opts.ToRef); revErr == nil {
			targetRev = "refs/heads/" + opts.ToRef
		} else if _, revErr := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+opts.ToRef); revErr == nil {
			targetRev = "refs/remotes/origin/" + opts.ToRef
		}
	}

	newFull, newShort, headSubject, headAuthor, err := resolveForgeTargetHead(ctx, cacheRepo, targetRev, opts.ToRef)
	if err != nil {
		return nil, err
	}

	validOlds, branchSHAs := collectOldCommitCandidates(ctx, cacheRepo, opts.FromRefs, opts.OldBranches, opts.ToRef, opts.FallbackTS)
	if len(validOlds) == 0 {
		return buildUnknownOldResult(repoLabel, opts.WebURL, opts.ToRef, "", newShort, headSubject, headAuthor, branchSHAs), nil
	}

	resolvedOlds := ensureForgeCommitsPresent(ctx, cacheRepo, fetchURL, validOlds, primarySpecs, opts.SkipFetch)
	if len(resolvedOlds) == 0 {
		return buildUnknownOldResult(repoLabel, opts.WebURL, opts.ToRef, shortSHA(validOlds[0]), newShort, headSubject, headAuthor, branchSHAs), nil
	}

	candidates := appendMainBaselineIfNeeded(ctx, cacheRepo, resolvedOlds, newFull, opts.ToRef, isTargetSHA)
	bestOldFull, commits, status := selectBestForgeDiff(ctx, cacheRepo, candidates, newFull, opts.MaxCommits)
	if len(commits) > opts.MaxCommits {
		commits = commits[:opts.MaxCommits]
	}

	extraNoise, err := compileNoisePatterns(opts.NoisePatterns)
	if err != nil {
		return nil, err
	}
	meaningful := filterAndDedupForgeCommitsWithNoise(commits, extraNoise)
	categories := classifyForgeCommits(meaningful)
	oldShort := shortSHA(bestOldFull)
	compareURL := buildForgeCompareURL(opts.WebURL, oldShort, newShort, status)
	md := renderForgeDiffMarkdown(repoLabel, opts.ToRef, status, oldShort, newShort, compareURL, categories)

	allOldShorts := make([]string, 0, len(resolvedOlds))
	for _, c := range resolvedOlds {
		allOldShorts = append(allOldShorts, shortSHA(c))
	}

	out := map[string]any{
		"repo":               repoLabel,
		"repo_web_url":       opts.WebURL,
		"target_ref":         opts.ToRef,
		"old_sha":            oldShort,
		"all_old_shas":       allOldShorts,
		"branch_shas":        branchSHAs,
		"new_sha":            newShort,
		"head_subject":       headSubject,
		"head_author":        headAuthor,
		"status":             status,
		"compare_url":        compareURL,
		"commit_count":       len(commits),
		"commits":            commits,
		"meaningful_commits": meaningful,
		"categories":         categories,
		"markdown":           md,
	}
	if opts.Summarize {
		out["summary"] = map[string]any{
			"total_commits":    len(commits),
			"meaningful_count": len(meaningful),
			"filtered_noise":   len(commits) - len(meaningful),
			"feat_count":       len(categories.Feat),
			"fix_count":        len(categories.Fix),
			"other_count":      len(categories.Other),
			"categories":       categories,
			"markdown":         md,
		}
	}
	return out, nil
}

func buildUnknownOldResult(repoLabel, webURL, ref, oldShort, newShort, headSubject, headAuthor string, branchSHAs map[string]string) map[string]any {
	if branchSHAs == nil {
		branchSHAs = map[string]string{}
	}
	return map[string]any{
		"repo":               repoLabel,
		"repo_web_url":       webURL,
		"target_ref":         ref,
		"old_sha":            oldShort,
		"all_old_shas":       []string{},
		"branch_shas":        branchSHAs,
		"new_sha":            newShort,
		"head_subject":       headSubject,
		"head_author":        headAuthor,
		"status":             forgeDiffStatusUnknownOld,
		"compare_url":        "",
		"commit_count":       0,
		"commits":            []forgeDiffCommit{},
		"meaningful_commits": []forgeDiffCommit{},
		"categories":         forgeDiffCategories{Feat: []string{}, Fix: []string{}, Other: []string{}},
		"markdown":           "",
	}
}

func acquireForgeDiffLock(lockPath string, timeout time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if fi, statErr := os.Stat(lockPath); statErr == nil && time.Since(fi.ModTime()) > 2*time.Minute {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("timed out waiting for git cache lock %s", lockPath))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runForgeGit(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	if strings.TrimSpace(dir) != "" {
		fullArgs = append(fullArgs, "-C", dir)
	}
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(runCtx, "git", fullArgs...)
	cmd.Env = gitutil.CleanGitEnv(os.Environ())
	outBytes, err := cmd.CombinedOutput()
	out := strings.TrimSpace(string(outBytes))
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, logger.RedactSecrets(out))
	}
	return out, nil
}

func fetchForgeComparisonRefs(ctx context.Context, cacheRepo, fetchURL, ref string, isTargetSHA bool, oldBranches []string) ([]string, error) {
	var primarySpecs []string
	if !isTargetSHA {
		branchSpec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", ref, ref)
		primarySpecs = append(primarySpecs, branchSpec)
		_, err := runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=100", fetchURL, branchSpec)
		if err != nil {
			tagSpec := fmt.Sprintf("+refs/tags/%s:refs/remotes/origin/%s", ref, ref)
			_, tagErr := runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=100", fetchURL, tagSpec)
			if tagErr != nil {
				low1 := strings.ToLower(err.Error())
				low2 := strings.ToLower(tagErr.Error())
				if strings.Contains(low1, "couldn't find remote ref") && strings.Contains(low2, "couldn't find remote ref") {
					return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("remote ref %q not found (checked heads and tags)", ref))
				}
				return nil, errcode.ErrExecutorFailed.WithMsg("git fetch failed: " + logger.RedactSecrets(err.Error())).Wrap(err)
			}
		}
		if isFeatureBranch(ref, isTargetSHA) {
			_, _ = runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=100", fetchURL, "+refs/heads/main:refs/remotes/origin/main")
		}
	}
	for _, rawB := range oldBranches {
		b := strings.TrimSpace(rawB)
		if b == "" || b == ref || reForgeDiffHexSHA.MatchString(b) {
			continue
		}
		spec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", b, b)
		if _, err := runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=100", fetchURL, spec); err == nil {
			primarySpecs = append(primarySpecs, spec)
		} else {
			tagSpec := fmt.Sprintf("+refs/tags/%s:refs/remotes/origin/%s", b, b)
			_, _ = runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=100", fetchURL, tagSpec)
		}
	}
	return primarySpecs, nil
}

func resolveForgeTargetHead(ctx context.Context, cacheRepo, targetRev, refLabel string) (full, short, subject, author string, err error) {
	out, gErr := runForgeGit(ctx, cacheRepo, 10*time.Second, "log", "-1", "--pretty=format:%H\t%s\t%an", targetRev)
	if gErr != nil || out == "" {
		return "", "", "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("cannot resolve target git ref %q", refLabel)).Wrap(gErr)
	}
	parts := strings.SplitN(out, "\t", 3)
	full = strings.TrimSpace(parts[0])
	short = shortSHA(full)
	if len(parts) > 1 {
		subject = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		author = strings.TrimSpace(parts[2])
	}
	return full, short, subject, author, nil
}

func resolveCommitBeforeTS(ctx context.Context, cacheRepo, ts, branch string) string {
	cleanTS := strings.TrimSpace(ts)
	if len(cleanTS) < 14 {
		return ""
	}
	for i := 0; i < 14; i++ {
		if cleanTS[i] < '0' || cleanTS[i] > '9' {
			return ""
		}
	}
	b := strings.TrimSpace(branch)
	if b == "" {
		b = forgeDiffMainBranch
	}
	rev := "refs/remotes/origin/" + b
	if _, err := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "--quiet", rev); err != nil {
		if _, hErr := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); hErr == nil {
			rev = "refs/heads/" + b
		} else {
			return ""
		}
	}
	dtStr := fmt.Sprintf("%s-%s-%s %s:%s:%s +0800", cleanTS[0:4], cleanTS[4:6], cleanTS[6:8], cleanTS[8:10], cleanTS[10:12], cleanTS[12:14])
	out, err := runForgeGit(ctx, cacheRepo, 10*time.Second, "rev-list", "-n", "1", "--before="+dtStr, rev)
	if err != nil || out == "" {
		return ""
	}
	return shortSHA(out)
}

func collectOldCommitCandidates(ctx context.Context, cacheRepo string, fromRefs, oldBranches []string, targetRef, fallbackTS string) ([]string, map[string]string) {
	seen := make(map[string]struct{})
	candidates := make([]string, 0, len(fromRefs))
	for _, raw := range fromRefs {
		c := strings.TrimSpace(raw)
		if c == "" || !reForgeDiffHexSHA.MatchString(c) {
			continue
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			candidates = append(candidates, c)
		}
	}
	branchSHAs := make(map[string]string)
	for _, rawB := range oldBranches {
		b := strings.TrimSpace(rawB)
		if b == "" || !reForgeDiffSemverTag.MatchString(b) {
			continue
		}
		out, err := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "refs/remotes/origin/"+b+"^{commit}")
		if err != nil || out == "" {
			continue
		}
		sha7 := shortSHA(out)
		branchSHAs[b] = sha7
		if _, ok := seen[sha7]; !ok {
			seen[sha7] = struct{}{}
			candidates = append(candidates, sha7)
		}
	}
	if len(candidates) == 0 && strings.TrimSpace(fallbackTS) != "" {
		b := targetRef
		if len(oldBranches) > 0 && strings.TrimSpace(oldBranches[0]) != "" {
			b = strings.TrimSpace(oldBranches[0])
		}
		if tsSHA := resolveCommitBeforeTS(ctx, cacheRepo, fallbackTS, b); tsSHA != "" {
			candidates = append(candidates, tsSHA)
		}
	}
	return candidates, branchSHAs
}

func ensureForgeCommitsPresent(ctx context.Context, cacheRepo, fetchURL string, candidates, primarySpecs []string, skipFetch bool) []string {
	seen := make(map[string]struct{})
	resolved := make([]string, 0, len(candidates))
	for _, oc := range candidates {
		full, err := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", oc+"^{commit}")
		if err != nil && !skipFetch && fetchURL != "" {
			if len(primarySpecs) > 0 {
				args := append([]string{"fetch", "--quiet", "--filter=blob:none", "--deepen=250", fetchURL}, primarySpecs...)
				_, _ = runForgeGit(ctx, cacheRepo, 25*time.Second, args...)
				full, err = runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", oc+"^{commit}")
			}
			if err != nil {
				_, _ = runForgeGit(ctx, cacheRepo, 25*time.Second, "fetch", "--quiet", "--filter=blob:none", "--depth=50", fetchURL, oc)
				full, err = runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", oc+"^{commit}")
			}
		}
		if err == nil && full != "" {
			if _, ok := seen[full]; !ok {
				seen[full] = struct{}{}
				resolved = append(resolved, full)
			}
		}
	}
	return resolved
}

func appendMainBaselineIfNeeded(ctx context.Context, cacheRepo string, resolvedOlds []string, newFull, ref string, isTargetSHA bool) []string {
	out := append([]string(nil), resolvedOlds...)
	if !isFeatureBranch(ref, isTargetSHA) {
		return out
	}
	for _, oc := range out {
		if oc == newFull {
			return out
		}
	}
	mainFull, err := runForgeGit(ctx, cacheRepo, 5*time.Second, "rev-parse", "--verify", "refs/remotes/origin/main^{commit}")
	if err == nil && mainFull != "" && mainFull != newFull {
		exists := false
		for _, oc := range out {
			if oc == mainFull {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, mainFull)
		}
	}
	return out
}

func selectBestForgeDiff(ctx context.Context, cacheRepo string, candidates []string, newFull string, maxCommits int) (string, []forgeDiffCommit, string) {
	bestOld := candidates[0]
	var bestCommits []forgeDiffCommit
	bestStatus := forgeDiffStatusSame
	logLimit := maxCommits
	if logLimit <= 0 {
		logLimit = 50
	}

	for _, fullOC := range candidates {
		if fullOC == newFull {
			continue
		}
		out, err := runForgeGit(ctx, cacheRepo, 15*time.Second, "log", "--no-merges", fmt.Sprintf("-n%d", logLimit), "--pretty=format:%H\t%s\t%an\t%ct", fullOC+".."+newFull)
		if err == nil && out != "" {
			commits := parseForgeGitLog(out, true)
			if bestStatus != forgeDiffStatusChanged || len(commits) < len(bestCommits) {
				bestCommits = commits
				bestOld = fullOC
				bestStatus = forgeDiffStatusChanged
			}
			continue
		}
		if bestStatus != forgeDiffStatusSame {
			continue
		}
		revOut, revErr := runForgeGit(ctx, cacheRepo, 15*time.Second, "log", "--no-merges", fmt.Sprintf("-n%d", logLimit), "--pretty=format:%H\t%s\t%an\t%ct", newFull+".."+fullOC)
		if revErr == nil && revOut != "" {
			bestCommits = parseForgeGitLog(revOut, false)
			bestOld = fullOC
			bestStatus = forgeDiffStatusRollback
		}
	}
	if bestCommits == nil {
		bestCommits = []forgeDiffCommit{}
	}
	return bestOld, bestCommits, bestStatus
}

func parseForgeGitLog(stdout string, includeTS bool) []forgeDiffCommit {
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	out := make([]forgeDiffCommit, 0, len(lines))
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		parts := strings.SplitN(ln, "\t", 4)
		if len(parts) < 3 {
			continue
		}
		fullSHA := strings.TrimSpace(parts[0])
		subj := strings.TrimSpace(parts[1])
		item := forgeDiffCommit{
			SHA:      shortSHA(fullSHA),
			FullSHA:  fullSHA,
			Subject:  subj,
			Author:   strings.TrimSpace(parts[2]),
			Category: classifyCommitSubject(subj),
			Clean:    cleanCommitPhrase(subj),
		}
		if includeTS && len(parts) > 3 {
			if ts, err := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64); err == nil {
				item.TS = ts
			}
		}
		out = append(out, item)
	}
	return out
}

func compileNoisePatterns(patterns []string) ([]*regexp.Regexp, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, raw := range patterns {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile(trimmed)
		if err != nil {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --noise-pattern %q: %v", trimmed, err))
		}
		out = append(out, re)
	}
	return out, nil
}

func matchesAnyNoisePattern(subj string, extra []*regexp.Regexp) bool {
	if reForgeDiffNoiseSubj.MatchString(subj) {
		return true
	}
	for _, re := range extra {
		if re.MatchString(subj) {
			return true
		}
	}
	return false
}

func filterAndDedupForgeCommitsWithNoise(commits []forgeDiffCommit, extraNoise []*regexp.Regexp) []forgeDiffCommit {
	reverted := make(map[string]struct{})
	for _, c := range commits {
		if m := reForgeDiffRevert.FindStringSubmatch(strings.TrimSpace(c.Subject)); len(m) == 2 {
			reverted[strings.TrimSpace(m[1])] = struct{}{}
		}
	}
	meaningful := make([]forgeDiffCommit, 0, len(commits))
	seen := make(map[string]struct{}, len(commits))
	for _, c := range commits {
		subj := strings.TrimSpace(c.Subject)
		if _, wasReverted := reverted[subj]; wasReverted {
			continue
		}
		if m := reForgeDiffRevert.FindStringSubmatch(subj); len(m) == 2 {
			if _, wasReverted := reverted[strings.TrimSpace(m[1])]; wasReverted {
				continue
			}
		}
		low := strings.ToLower(subj)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		if matchesAnyNoisePattern(subj, extraNoise) {
			continue
		}
		meaningful = append(meaningful, c)
	}
	if len(meaningful) == 0 && len(commits) > 0 {
		rawSeen := make(map[string]struct{}, len(commits))
		for _, c := range commits {
			if _, dup := rawSeen[c.Subject]; !dup {
				rawSeen[c.Subject] = struct{}{}
				meaningful = append(meaningful, c)
			}
		}
	}
	return meaningful
}

func classifyForgeCommits(commits []forgeDiffCommit) forgeDiffCategories {
	cats := forgeDiffCategories{
		Feat:  []string{},
		Fix:   []string{},
		Other: []string{},
	}
	for _, c := range commits {
		clean := c.Clean
		if clean == "" {
			clean = cleanCommitPhrase(c.Subject)
		}
		if clean == "" {
			continue
		}
		switch classifyCommitSubject(c.Subject) {
		case "fix":
			cats.Fix = append(cats.Fix, clean)
		case "feat":
			cats.Feat = append(cats.Feat, clean)
		default:
			cats.Other = append(cats.Other, clean)
		}
	}
	return cats
}

func classifyCommitSubject(subject string) string {
	low := strings.ToLower(strings.TrimSpace(subject))
	if reForgeDiffFixPrefix.MatchString(low) || containsAnyLower(low, "bug", "error", "crash", "fail", "panic", "fix ", "hotfix", "修复", "修正", "解决", "异常", "失败") {
		return "fix"
	}
	if reForgeDiffFeatPrefix.MatchString(low) || containsAnyLower(low, "add ", "new ", "support ", "implement ", "optimize ", "upgrade ", "新增", "支持", "添加", "优化", "升级") {
		return "feat"
	}
	return "other"
}

func cleanCommitPhrase(subject string) string {
	s := strings.TrimSpace(subject)
	if m := reForgeDiffConv.FindStringSubmatch(s); len(m) == 3 {
		scope := strings.TrimSpace(m[1])
		desc := strings.TrimSpace(m[2])
		if scope != "" && !strings.Contains(strings.ToLower(desc), strings.ToLower(scope)) {
			s = "[" + scope + "] " + desc
		} else {
			s = desc
		}
	} else if m := reForgeDiffBranchPref.FindStringSubmatch(s); len(m) == 2 {
		s = strings.TrimSpace(m[1])
	}
	s = reForgeDiffBracketPref.ReplaceAllString(s, "")
	s = reForgeDiffPRTrail.ReplaceAllString(s, "")
	return strings.TrimRight(s, "。.；;")
}

func containsAnyLower(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func isFeatureBranch(ref string, isTargetSHA bool) bool {
	if isTargetSHA || ref == forgeDiffMainBranch || ref == "master" {
		return false
	}
	return !reForgeDiffSemverTag.MatchString(ref)
}

func shortSHA(full string) string {
	s := strings.TrimSpace(full)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func forgeRepoDisplayName(repoURL string) string {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		return ""
	}
	web := normalizeForgeWebURL(raw)
	if web != "" {
		if u, err := url.Parse(web); err == nil {
			p := strings.Trim(u.Path, "/")
			if p != "" {
				return p
			}
		}
	}
	return filepath.Base(strings.TrimSuffix(raw, ".git"))
}

func forgeRepoSlug(repoURL string) string {
	p := forgeRepoDisplayName(repoURL)
	if p == "" {
		p = "repo"
	}
	slug := reForgeDiffSlugBad.ReplaceAllString(p, "__")
	if slug == "" {
		return "repo"
	}
	return slug
}

func normalizeForgeWebURL(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		if atSplit := strings.SplitN(raw, ":", 2); len(atSplit) == 2 && strings.Contains(atSplit[0], "@") && !filepath.IsAbs(raw) {
			hostPart := strings.SplitN(atSplit[0], "@", 2)[1]
			pathPart := strings.TrimSuffix(strings.TrimLeft(atSplit[1], "/"), ".git")
			if hostPart != "" && pathPart != "" {
				return fmt.Sprintf("https://%s/%s", hostPart, pathPart)
			}
		}
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case forgeDiffSchemeHTTP, forgeDiffSchemeHTTPS:
	case "ssh":
		scheme = forgeDiffSchemeHTTPS
	default:
		return ""
	}
	u.User = nil
	p := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	return fmt.Sprintf("%s://%s%s", scheme, u.Host, p)
}

func buildForgeCompareURL(webURL, oldSHA, newSHA, status string) string {
	if webURL == "" || status == forgeDiffStatusSame || status == forgeDiffStatusUnknownOld {
		return ""
	}
	if !reForgeDiffHexSHA.MatchString(oldSHA) || !reForgeDiffHexSHA.MatchString(newSHA) || oldSHA == newSHA {
		return ""
	}
	u, err := url.Parse(webURL)
	if err != nil || u.Host == "" {
		return ""
	}
	seg := "-/compare"
	if strings.Contains(strings.ToLower(u.Host), "github.com") {
		seg = "compare"
	}
	left, right := oldSHA, newSHA
	if status == forgeDiffStatusRollback {
		left, right = newSHA, oldSHA
	}
	return fmt.Sprintf("%s/%s/%s...%s", strings.TrimRight(webURL, "/"), seg, left, right)
}

func renderForgeDiffMarkdown(repoLabel, ref, status, oldShort, newShort, compareURL string, cats forgeDiffCategories) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s (`%s` · %s)\n", repoLabel, ref, status)
	if oldShort != "" && newShort != "" {
		if compareURL != "" {
			fmt.Fprintf(&b, "- Range: [`%s..%s`](%s)\n", oldShort, newShort, compareURL)
		} else {
			fmt.Fprintf(&b, "- Range: `%s..%s`\n", oldShort, newShort)
		}
	}
	if len(cats.Feat) > 0 {
		fmt.Fprintf(&b, "- Features (%d):\n", len(cats.Feat))
		for _, item := range cats.Feat {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	if len(cats.Fix) > 0 {
		fmt.Fprintf(&b, "- Fixes (%d):\n", len(cats.Fix))
		for _, item := range cats.Fix {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	if len(cats.Other) > 0 {
		fmt.Fprintf(&b, "- Other (%d):\n", len(cats.Other))
		for _, item := range cats.Other {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

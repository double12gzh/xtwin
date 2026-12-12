package execrt

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultBareGitMaxPatchBytes = 256 * 1024

// BareGitDiffReview holds the output of a zero-checkout bare-Git `git log` / `git show <base>..<sha>` review.
type BareGitDiffReview struct {
	RepoPath     string               `json:"repo_path"`
	BaseRef      string               `json:"base_ref"`
	HeadRef      string               `json:"head_ref"`
	Commits      []string             `json:"commits"`
	ChangedFiles []string             `json:"changed_files"`
	DiffPatch    string               `json:"diff_patch"`
	Truncated    bool                 `json:"truncated,omitempty"`
	Risk         ReviewRiskAssessment `json:"risk"`
}

// InspectBareGitDiffReview runs zero-checkout `git log`, `git diff --name-only`, and `git show <base>..<sha>`
// against repoPath (bare or normal repository) without checking out any branch or mutating working-tree files.
func InspectBareGitDiffReview(ctx context.Context, repoPath, baseRef, headRef string, maxPatchBytes int) (BareGitDiffReview, error) {
	trimmedRepo := strings.TrimSpace(repoPath)
	if trimmedRepo == "" {
		return BareGitDiffReview{}, errcode.ErrParamMissing.WithMsg("repository path is required")
	}
	base, err := validateGitReviewRef(baseRef, "base_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	head, err := validateGitReviewRef(headRef, "head_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	absRepo, err := filepath.Abs(trimmedRepo)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrParamInvalid.WithMsg("failed resolving repository path").Wrap(err)
	}
	absRepo = filepath.Clean(absRepo)

	if err := gitutil.ScanDangerousRepoConfig(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}
	if err := scanBareRepoConfigIfPresent(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}

	if maxPatchBytes <= 0 {
		maxPatchBytes = defaultBareGitMaxPatchBytes
	}
	cleanEnv := gitutil.CleanGitEnv(os.Environ())
	revRange := base + ".." + head

	logOut, err := runReviewGit(ctx, cleanEnv, absRepo, "log", "--oneline", "--no-decorate", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git log failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(logOut))))).
			Wrap(err)
	}
	filesOut, err := runReviewGit(ctx, cleanEnv, absRepo, "diff", "--name-only", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git diff --name-only failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(filesOut))))).
			Wrap(err)
	}
	showOut, err := runReviewGit(ctx, cleanEnv, absRepo, "show", "--no-color", revRange)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git show failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(showOut))))).
			Wrap(err)
	}

	commits := splitNonEmptyLines(string(logOut))
	changedFiles := splitNonEmptyLines(string(filesOut))
	patch := string(showOut)
	truncated := false
	if len(patch) > maxPatchBytes {
		patch = patch[:maxPatchBytes]
		truncated = true
	}

	return BareGitDiffReview{
		RepoPath:     absRepo,
		BaseRef:      base,
		HeadRef:      head,
		Commits:      commits,
		ChangedFiles: changedFiles,
		DiffPatch:    patch,
		Truncated:    truncated,
		Risk:         ClassifyReviewRiskTier(changedFiles),
	}, nil
}

func validateGitReviewRef(raw, field string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errcode.ErrParamMissing.WithMsg(fmt.Sprintf("%s is required", field))
	}
	if strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref for %s: %q", field, raw))
	}
	return ref, nil
}

func scanBareRepoConfigIfPresent(absRepo string) error {
	if _, err := os.Lstat(filepath.Join(absRepo, ".git")); err == nil {
		return nil
	}
	cfgPath := filepath.Join(absRepo, "config")
	fi, err := os.Lstat(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errcode.ErrSecurityHighRisk.WithMsg("failed inspecting bare repository config").Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("bare repository config must be a regular non-symlink file")
	}
	raw, readErr := os.ReadFile(cfgPath) // #nosec G304 -- Lstat-verified local repository config file
	if readErr != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("failed reading bare repository config").Wrap(readErr)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
			continue
		}
		key, val, hasEq := strings.Cut(trimmed, "=")
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.ToLower(strings.TrimSpace(val))
		switch k {
		case "fsmonitor":
			if !hasEq || (v != "" && v != "false" && v != "0" && v != "no" && v != "off") {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: core.fsmonitor")
			}
		case "sshcommand", "askpass", "editor", "pager", "extraheader":
			if !hasEq || v != "" {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("dangerous bare repository config directive rejected: %s", k))
			}
		case "allow":
			if !hasEq || v == "always" {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: protocol.ext.allow=always")
			}
		}
	}
	return nil
}

func runReviewGit(ctx context.Context, cleanEnv []string, absRepo string, args ...string) ([]byte, error) {
	release, err := sdk.AcquireSubprocess(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	fullArgs := append([]string{"-C", absRepo}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) // #nosec G204 -- validated local repository and safe ref range arguments
	cmd.Env = cleanEnv
	return cmd.CombinedOutput()
}

func splitNonEmptyLines(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

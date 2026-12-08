package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type validatedGitMutation struct {
	kind        string
	cleanRel    string
	cleanNew    string
	content     []byte
	hasContent  bool
	noOverwrite bool
	reason      string
	author      string
}

// ApplyMutations validates muts, rejects readonly vaults, and executes writeback through Outbox EffectExecutor
// inside an isolated temporary git worktree (never using --force, -f, or + refspecs).
func (v *GitVault) ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error) {
	if err := ctx.Err(); err != nil {
		return WritebackResult{}, err
	}
	if len(muts) == 0 {
		return WritebackResult{Mode: v.writeStrategy}, nil
	}
	if v.writeStrategy == config.GitWriteReadonly {
		return WritebackResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("git vault %q is configured as readonly", v.id))
	}

	validated, err := validateGitMutations(muts)
	if err != nil {
		return WritebackResult{}, err
	}
	if v.outbox == nil {
		return WritebackResult{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q requires an EffectExecutor outbox for mutations", v.id))
	}
	if hasNoOverwriteMutation(validated) {
		if preErr := v.preflightNoOverwrite(ctx, validated); preErr != nil {
			return WritebackResult{}, preErr
		}
	}

	idemKey := computeGitMutationIdempotencyKey(v.id, v.defaultBranch, v.writeStrategy, validated)
	payload := buildGitPublishPayload(v.id, v.sanitizedRemoteURL, v.defaultBranch, v.writeStrategy, validated)

	resJSON, cached, err := v.outbox.RunEffect(ctx, gitPublishEffectKind, idemKey, payload, func(runCtx context.Context) (string, error) {
		unlock, lockErr := v.lockRoot(runCtx)
		if lockErr != nil {
			return "", lockErr
		}
		defer unlock()

		if err := v.ensureClonedLocked(runCtx); err != nil {
			return "", err
		}

		wb, execErr := v.executeWritebackLocked(runCtx, idemKey, validated)
		if execErr != nil {
			return "", execErr
		}
		raw, mErr := json.Marshal(wb)
		if mErr != nil {
			return "", errcode.ErrInternal.Wrap(mErr)
		}
		return string(raw), nil
	})
	if err != nil {
		return WritebackResult{}, err
	}

	var wb WritebackResult
	if strings.TrimSpace(resJSON) != "" {
		if uErr := json.Unmarshal([]byte(resJSON), &wb); uErr != nil {
			return WritebackResult{}, errcode.ErrInternal.WithMsg("failed to decode git writeback result").Wrap(uErr)
		}
	}
	if cached && wb.Mode == config.GitWritePRBranch {
		if unlock, lockErr := v.lockRoot(ctx); lockErr == nil {
			_ = v.mirrorLocalPRBranchStateLocked(ctx, validated)
			unlock()
		}
	}
	return wb, nil
}

func (v *GitVault) preflightNoOverwrite(ctx context.Context, muts []validatedGitMutation) error {
	unlock, err := v.lockRoot(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	if err := v.ensureClonedLocked(ctx); err != nil {
		return err
	}
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return err
	}
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	return v.checkNoOverwriteAgainstRefLocked(ctx, remoteRef, muts)
}

// CheckTargetAvailable verifies that relPath does not already exist on origin/<defaultBranch>.
func (v *GitVault) CheckTargetAvailable(ctx context.Context, relPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normRel, err := NormalizeRelPath(relPath)
	if err != nil {
		return err
	}
	return v.preflightNoOverwrite(ctx, []validatedGitMutation{{
		kind:        MutationWrite,
		cleanRel:    normRel,
		noOverwrite: true,
	}})
}

func hasNoOverwriteMutation(muts []validatedGitMutation) bool {
	for _, m := range muts {
		if m.noOverwrite {
			return true
		}
	}
	return false
}

func (v *GitVault) checkNoOverwriteAgainstRefLocked(ctx context.Context, remoteRef string, muts []validatedGitMutation) error {
	seen := make(map[string]struct{}, len(muts))
	paths := make([]string, 0, len(muts))
	for _, m := range muts {
		if !m.noOverwrite {
			continue
		}
		var target string
		switch m.kind {
		case MutationWrite:
			target = m.cleanRel
		case MutationRename:
			if m.cleanRel != m.cleanNew {
				target = m.cleanNew
			}
		}
		if target == "" {
			continue
		}
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			paths = append(paths, target)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	args := make([]string, 0, 5+len(paths))
	args = append(args, "ls-tree", "-z", "--name-only", remoteRef, "--")
	args = append(args, paths...)
	out, err := v.runGit(ctx, v.absRoot, args...)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists on %s", entry, remoteRef))
	}
	return nil
}

func (v *GitVault) executeWritebackLocked(ctx context.Context, idemKey string, muts []validatedGitMutation) (WritebackResult, error) {
	if err := ctx.Err(); err != nil {
		return WritebackResult{}, err
	}
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return WritebackResult{}, err
	}
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	if hasNoOverwriteMutation(muts) {
		if err := v.checkNoOverwriteAgainstRefLocked(ctx, remoteRef, muts); err != nil {
			return WritebackResult{}, err
		}
	}

	if v.writeStrategy == config.GitWriteDirectPush {
		midFlightOverwrite := false
		for attempt := 0; attempt < gitDirectPushAttempts; attempt++ {
			if attempt > 0 {
				if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
					return WritebackResult{}, err
				}
			}
			res, pushed, fallbackToPR, err := v.tryDirectPushAttemptLocked(ctx, muts, attempt)
			if err != nil {
				return WritebackResult{}, err
			}
			if pushed {
				return res, nil
			}
			if fallbackToPR {
				midFlightOverwrite = true
				break
			}
		}
		if !midFlightOverwrite {
			logger.Warn(ctx, "git vault direct_push conflicted after max retries; falling back to pr_branch",
				zap.String("vault_id", v.id),
				zap.String("branch", v.defaultBranch),
				zap.Int("attempts", gitDirectPushAttempts),
			)
		}
		if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
			return WritebackResult{}, err
		}
	}

	return v.executePRBranchLocked(ctx, idemKey, muts)
}

func (v *GitVault) tryDirectPushAttemptLocked(ctx context.Context, muts []validatedGitMutation, attempt int) (WritebackResult, bool, bool, error) {
	var (
		commitSHA string
		pushed    bool
	)
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	err := v.withTempWorktreeLocked(ctx, remoteRef, func(wtDir string) error {
		sha, hasChanges, err := v.applyAndCommitInWorktreeLocked(ctx, wtDir, muts, true)
		if err != nil {
			return err
		}
		commitSHA = sha
		if !hasChanges {
			pushed = true
			return nil
		}
		pushTarget := "HEAD:refs/heads/" + v.defaultBranch
		if _, pushErr := v.runGit(ctx, wtDir, gitSubcmdPush, gitRemoteOrigin, pushTarget); pushErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isGitPushConflictError(pushErr) {
				logger.Warn(ctx, "git direct_push rejected due to remote conflict",
					zap.String("vault_id", v.id),
					zap.String("branch", v.defaultBranch),
					zap.String("error", v.redactText(pushErr.Error())),
				)
				pushed = false
				return nil
			}
			return pushErr
		}
		pushed = true
		return nil
	})
	if err != nil {
		if errors.Is(err, errGitOverwriteConflict) {
			if attempt == 0 {
				return WritebackResult{}, false, false, errcode.ErrEffectRejected.WithMsg("target note already exists on remote default branch")
			}
			logger.Warn(ctx, "git vault direct_push detected mid-flight overwrite conflict; falling back to pr_branch",
				zap.String("vault_id", v.id),
				zap.String("branch", v.defaultBranch),
				zap.Int("attempt", attempt+1),
			)
			return WritebackResult{}, false, true, nil
		}
		return WritebackResult{}, false, false, err
	}
	if !pushed {
		return WritebackResult{}, false, false, nil
	}

	if _, fetchErr := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); fetchErr == nil {
		_ = v.syncWorkingTreeLocked(ctx, remoteRef)
	}
	_ = v.cleanupLocalOldPathsLocked(ctx, muts)

	return WritebackResult{
		Ref:    commitSHA,
		Mode:   config.GitWriteDirectPush,
		Branch: v.defaultBranch,
	}, true, false, nil
}

func (v *GitVault) executePRBranchLocked(ctx context.Context, idemKey string, muts []validatedGitMutation) (WritebackResult, error) {
	branchName := buildGitPRBranchName(muts, idemKey)
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	var (
		commitSHA  string
		hasChanges bool
	)

	err := v.withTempWorktreeLocked(ctx, remoteRef, func(wtDir string) error {
		sha, changed, err := v.applyAndCommitInWorktreeLocked(ctx, wtDir, muts, false)
		if err != nil {
			return err
		}
		commitSHA = sha
		hasChanges = changed
		if !changed {
			return nil
		}
		pushTarget := "HEAD:refs/heads/" + branchName
		if _, pushErr := v.runGit(ctx, wtDir, gitSubcmdPush, gitRemoteOrigin, pushTarget); pushErr != nil {
			return pushErr
		}
		return nil
	})
	if err != nil {
		return WritebackResult{}, err
	}

	if err := v.mirrorLocalPRBranchStateLocked(ctx, muts); err != nil {
		return WritebackResult{}, err
	}

	if !hasChanges {
		return WritebackResult{
			Ref:    commitSHA,
			Mode:   config.GitWritePRBranch,
			Branch: v.defaultBranch,
		}, nil
	}

	ref := commitSHA
	if v.forge != nil {
		pr, prErr := v.createOrReusePR(ctx, branchName, commitSHA, muts)
		if prErr != nil {
			return WritebackResult{}, prErr
		}
		if strings.TrimSpace(pr.HTMLURL) != "" {
			ref = pr.HTMLURL
		}
	}

	return WritebackResult{
		Ref:    ref,
		Mode:   config.GitWritePRBranch,
		Branch: branchName,
	}, nil
}

func (v *GitVault) withTempWorktreeLocked(ctx context.Context, baseRef string, fn func(wtDir string) error) error {
	wtParent, err := os.MkdirTemp("", "xtwin-kb-wt-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	wtDir := filepath.Join(wtParent, "wt")
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = v.runGit(cleanCtx, v.absRoot, gitSubcmdWorktree, "remove", gitForceFlag, wtDir)
		_ = os.RemoveAll(wtParent)
		_, _ = v.runGit(cleanCtx, v.absRoot, gitSubcmdWorktree, "prune")
	}()

	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdWorktree, "add", "--detach", wtDir, baseRef); err != nil {
		return err
	}
	return fn(wtDir)
}

func (v *GitVault) applyAndCommitInWorktreeLocked(ctx context.Context, wtDir string, muts []validatedGitMutation, checkNoOverwrite bool) (string, bool, error) {
	wtLocal, err := NewLocalVault(config.VaultConfig{
		ID:       v.id,
		Mode:     config.VaultModeLocal,
		RootPath: wtDir,
	})
	if err != nil {
		return "", false, err
	}
	wtRootReal, err := wtLocal.resolveRootReal()
	if err != nil {
		return "", false, err
	}

	for _, m := range muts {
		switch m.kind {
		case MutationWrite:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanRel)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if checkNoOverwrite && m.noOverwrite {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return "", false, errGitOverwriteConflict
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return "", false, errcode.ErrInternal.Wrap(statErr)
				}
			}
			if err := atomicWriteFile(dstAbs, m.content); err != nil {
				return "", false, err
			}
		case MutationRename:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanNew)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if checkNoOverwrite && m.noOverwrite && m.cleanRel != m.cleanNew {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return "", false, errGitOverwriteConflict
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return "", false, errcode.ErrInternal.Wrap(statErr)
				}
			}
			srcCandidate := filepath.Join(wtRootReal, filepath.FromSlash(m.cleanRel))
			if m.hasContent {
				if err := atomicWriteFile(dstAbs, m.content); err != nil {
					return "", false, err
				}
				if m.cleanRel != m.cleanNew {
					if remErr := os.Remove(srcCandidate); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
						return "", false, errcode.ErrInternal.Wrap(remErr)
					}
				}
			} else {
				_, srcAbs, err := wtLocal.resolveExistingForRead(m.cleanRel)
				if err != nil {
					return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
				}
				if err := os.MkdirAll(filepath.Dir(dstAbs), 0o750); err != nil {
					return "", false, errcode.ErrInternal.Wrap(err)
				}
				if err := os.Rename(srcAbs, dstAbs); err != nil {
					return "", false, errcode.ErrInternal.Wrap(err)
				}
			}
		case MutationDelete:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanRel)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if remErr := os.Remove(dstAbs); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return "", false, errcode.ErrInternal.Wrap(remErr)
			}
		}
	}

	statusOut, err := v.runGit(ctx, wtDir, "status", "--porcelain")
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(statusOut) == "" {
		revOut, revErr := v.runGit(ctx, wtDir, gitSubcmdRevParse, "HEAD")
		if revErr != nil {
			return "", false, revErr
		}
		return strings.TrimSpace(revOut), false, nil
	}

	if _, err := v.runGit(ctx, wtDir, "add", "-A"); err != nil {
		return "", false, err
	}

	authorName, authorEmail := resolveGitAuthor(muts)
	commitMsg := buildGitCommitMessage(v.id, muts)
	if _, err := v.runGit(
		ctx,
		wtDir,
		"-c", "commit.gpgsign=false",
		"-c", "user.name="+authorName,
		"-c", "user.email="+authorEmail,
		"commit", "-m", commitMsg,
	); err != nil {
		return "", false, err
	}

	revOut, err := v.runGit(ctx, wtDir, gitSubcmdRevParse, "HEAD")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(revOut), true, nil
}

func (v *GitVault) mirrorLocalPRBranchStateLocked(ctx context.Context, muts []validatedGitMutation) error {
	if v.local == nil {
		return nil
	}
	localMuts := make([]VaultMutation, 0, len(muts))
	for _, m := range muts {
		switch m.kind {
		case MutationWrite:
			if isPathInsideDir(m.cleanRel, v.draftsDir) {
				localMuts = append(localMuts, VaultMutation{
					Kind:    MutationWrite,
					RelPath: m.cleanRel,
					Content: m.content,
					Reason:  m.reason,
					Author:  m.author,
				})
			}
		case MutationRename, MutationDelete:
			localMuts = append(localMuts, VaultMutation{
				Kind:    MutationDelete,
				RelPath: m.cleanRel,
				Reason:  m.reason,
				Author:  m.author,
			})
		}
	}
	if len(localMuts) == 0 {
		return nil
	}
	_, err := v.local.ApplyMutations(ctx, localMuts)
	return err
}

func (v *GitVault) cleanupLocalOldPathsLocked(ctx context.Context, muts []validatedGitMutation) error {
	if v.local == nil {
		return nil
	}
	localMuts := make([]VaultMutation, 0, len(muts))
	for _, m := range muts {
		if m.kind == MutationRename || m.kind == MutationDelete {
			localMuts = append(localMuts, VaultMutation{
				Kind:    MutationDelete,
				RelPath: m.cleanRel,
				Reason:  m.reason,
				Author:  m.author,
			})
		}
	}
	if len(localMuts) == 0 {
		return nil
	}
	_, err := v.local.ApplyMutations(ctx, localMuts)
	return err
}

func (v *GitVault) createOrReusePR(ctx context.Context, branchName, commitSHA string, muts []validatedGitMutation) (sdk.PRSummary, error) {
	owner := strings.TrimSpace(v.forgeOwner)
	repo := strings.TrimSpace(v.forgeRepo)
	if owner == "" || repo == "" {
		return sdk.PRSummary{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q forge requires owner and repo coordinates", v.id))
	}

	if existing, err := v.forge.ListPRs(ctx, owner, repo, gitForgeStateOpen, 50); err == nil {
		for _, pr := range existing {
			if pr.Head == branchName && pr.Base == v.defaultBranch {
				return pr, nil
			}
		}
	}

	title, body := buildGitPRTitleAndBody(v.id, branchName, v.defaultBranch, commitSHA, muts)
	pr, err := v.forge.CreatePR(ctx, sdk.CreatePRRequest{
		Owner: owner,
		Repo:  repo,
		Head:  branchName,
		Base:  v.defaultBranch,
		Title: title,
		Body:  body,
	})
	if err != nil {
		return sdk.PRSummary{}, errcode.ErrExecutorFailed.WithMsg(v.redactText(err.Error())).Wrap(err)
	}
	return pr, nil
}

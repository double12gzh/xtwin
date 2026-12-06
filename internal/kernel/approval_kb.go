package kernel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildKBPromoteRequest(apr store.Approval, payload ApprovalPayload, actorID string, allowOverwrite bool) KBPromoteRequest {
	return KBPromoteRequest{
		ApprovalID:        apr.ID,
		TargetFingerprint: apr.TargetFingerprint,
		ActorID:           strings.TrimSpace(actorID),
		VaultID:           nonEmpty(payload.Metadata[store.ApprovalMetaVaultID], nonEmpty(payload.Repo, apr.TargetAgent)),
		DraftID:           nonEmpty(payload.Metadata[store.ApprovalMetaDraftID], payload.TaskID),
		DraftRelPath:      strings.TrimSpace(payload.Metadata[store.ApprovalMetaDraftRelPath]),
		TargetRelPath:     strings.TrimSpace(payload.Metadata[store.ApprovalMetaTargetRelPath]),
		DraftSHA256:       strings.TrimSpace(payload.Metadata[store.ApprovalMetaDraftSHA256]),
		Prompt:            payload.Prompt,
		AllowOverwrite:    allowOverwrite,
	}
}

func (e *Engine) executeKBPromote(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	promoter := e.getKBPromoter()
	if promoter == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrConfigInvalid.WithMsg("knowledge engine is disabled or kb_promote handler is not configured")
	}

	allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
	req := buildKBPromoteRequest(apr, payload, act.ActorID, allowOverwrite)

	var promoteRes KBPromoteResult
	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID:           apr.ID,
			"kind":                          apr.Kind,
			store.ApprovalMetaVaultID:       req.VaultID,
			store.ApprovalMetaDraftID:       req.DraftID,
			store.ApprovalMetaDraftRelPath:  req.DraftRelPath,
			store.ApprovalMetaTargetRelPath: req.TargetRelPath,
			"target_fingerprint":            apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.kb_promote", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := promoter.Promote(runCtx, req)
			if callErr != nil {
				return "", callErr
			}
			promoteRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{
				"draft_id":        res.DraftID,
				"target_rel_path": res.TargetRelPath,
			})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.kb_promote", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &promoteRes); decodeErr != nil {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
				)
			}
		}
	} else {
		var execErr error
		promoteRes, execErr = promoter.Promote(ctx, req)
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, "")
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.kb_promote", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
	}

	e.recordAudit(
		ctx,
		act.ActorID,
		"approval.approve",
		apr.ID,
		"ok",
		fmt.Sprintf("promoted draft %s to %s (%d links rewritten)", nonEmpty(promoteRes.DraftID, req.DraftID), nonEmpty(promoteRes.TargetRelPath, req.TargetRelPath), promoteRes.RewrittenFiles),
		time.Since(start).Milliseconds(),
	)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("KB Draft Promoted | %s", apr.ID),
		Theme:      "green",
		Body: fmt.Sprintf(
			"KB draft **%s** (`%s`) promoted to `%s` in vault `%s` by `%s` (%d file(s) wikilinks updated).",
			nonEmpty(promoteRes.DraftID, req.DraftID),
			nonEmpty(promoteRes.DraftRelPath, req.DraftRelPath),
			nonEmpty(promoteRes.TargetRelPath, req.TargetRelPath),
			nonEmpty(promoteRes.VaultID, req.VaultID),
			act.ActorID,
			promoteRes.RewrittenFiles,
		),
	}, nil
}

func (e *Engine) buildKBGraduateRequest(apr store.Approval, payload ApprovalPayload, actorID string, allowOverwrite bool) KBGraduateRequest {
	pluginsDir := ""
	if e != nil && e.cfg != nil {
		pluginsDir = strings.TrimSpace(e.cfg.Workspace.PluginsDir)
	}
	return KBGraduateRequest{
		ApprovalID:     apr.ID,
		ActorID:        strings.TrimSpace(actorID),
		VaultID:        nonEmpty(payload.Metadata[store.ApprovalMetaVaultID], nonEmpty(payload.Repo, apr.TargetAgent)),
		NoteID:         strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteID]),
		RelPath:        strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteRelPath]),
		NoteSHA256:     strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteSHA256]),
		PackSlug:       strings.TrimSpace(payload.Metadata[store.ApprovalMetaPackSlug]),
		PluginsDir:     pluginsDir,
		Prompt:         payload.Prompt,
		AllowOverwrite: allowOverwrite,
	}
}

func (e *Engine) verifyKBGraduate(ctx context.Context, req KBGraduateRequest) error {
	if g := e.getKBGraduator(); g != nil {
		return g.VerifyGraduation(ctx, req)
	}
	_, err := validateKernelPackDir(req.PluginsDir, req.PackSlug, req.AllowOverwrite, false)
	if err != nil {
		return err
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return errcode.ErrParamMissing.WithMsg("kb_graduate approval payload is missing note content")
	}
	if req.NoteSHA256 != "" {
		sum := sha256.Sum256([]byte(req.Prompt))
		actual := hex.EncodeToString(sum[:])
		if !constantTimeEqualHex(req.NoteSHA256, actual) {
			return errcode.ErrFingerprintMismatch.WithMsg("kb_graduate payload content sha256 mismatch")
		}
	}
	return nil
}

func (e *Engine) executeKBGraduate(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
	req := e.buildKBGraduateRequest(apr, payload, act.ActorID, allowOverwrite)

	runGrad := func(runCtx context.Context) (KBGraduateResult, error) {
		if g := e.getKBGraduator(); g != nil {
			return g.Graduate(runCtx, req)
		}
		return writeFallbackGraduatedPack(req, apr.Subject)
	}

	var gradRes KBGraduateResult
	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID:         apr.ID,
			"kind":                        apr.Kind,
			store.ApprovalMetaVaultID:     req.VaultID,
			store.ApprovalMetaNoteID:      req.NoteID,
			store.ApprovalMetaNoteRelPath: req.RelPath,
			store.ApprovalMetaPackSlug:    req.PackSlug,
			"target_fingerprint":          apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.kb_graduate", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := runGrad(runCtx)
			if callErr != nil {
				return "", callErr
			}
			gradRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{"pack_slug": res.PackSlug, "pack_dir": res.PackDir})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &gradRes); decodeErr != nil {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
				)
			}
		}
	} else {
		var execErr error
		gradRes, execErr = runGrad(ctx)
		if execErr != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
	}

	summary := fmt.Sprintf("graduated note %s to L1 skill pack %s", nonEmpty(gradRes.RelPath, req.NoteID), nonEmpty(gradRes.PackSlug, req.PackSlug))
	e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, "ok", summary, time.Since(start).Milliseconds())
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("KB Skill Graduated | %s", apr.ID),
		Theme:      "green",
		Body: fmt.Sprintf(
			"Knowledge note `%s` graduated to L1 declarative pack `%s` (`%s`) by `%s`.",
			nonEmpty(gradRes.RelPath, req.NoteID),
			nonEmpty(gradRes.PackSlug, req.PackSlug),
			gradRes.PackDir,
			act.ActorID,
		),
	}, nil
}

func validateKernelPackDir(pluginsDir, packSlug string, allowOverwrite, createDirs bool) (string, error) {
	slug := strings.TrimSpace(packSlug)
	if !reKernelPackSlug.MatchString(slug) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid L1 skill pack slug %q", slug))
	}
	rawPlugins := strings.TrimSpace(pluginsDir)
	if rawPlugins == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is required for L1 skill graduation")
	}
	absPlugins, err := filepath.Abs(rawPlugins)
	if err != nil {
		return "", errcode.ErrConfigInvalid.Wrap(err)
	}
	if info, lstatErr := os.Lstat(absPlugins); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir must be a real directory, not a symlink")
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if pInfo, pErr := os.Lstat(filepath.Dir(absPlugins)); pErr == nil && pInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir parent must not be a symlink")
		}
		if createDirs {
			if mkErr := os.MkdirAll(absPlugins, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	packDir := filepath.Clean(filepath.Join(absPlugins, slug))
	rel, relErr := filepath.Rel(absPlugins, packDir)
	if relErr != nil || rel != slug || strings.Contains(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack_slug %q escapes plugins_dir", slug))
	}
	if pInfo, lstatErr := os.Lstat(packDir); lstatErr == nil {
		if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack directory %q must not be a symlink", slug))
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if createDirs {
			if mkErr := os.Mkdir(packDir, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	for _, fileName := range []string{"plugin.yaml", "SKILL.md"} {
		fp := filepath.Join(packDir, fileName)
		if fInfo, fErr := os.Lstat(fp); fErr == nil {
			if fInfo.Mode()&os.ModeSymlink != 0 || fInfo.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack file %q must be a regular file", fileName))
			}
			if !allowOverwrite {
				return "", errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("L1 skill pack %q already exists (%s)", slug, fileName))
			}
		} else if !errors.Is(fErr, os.ErrNotExist) {
			return "", errcode.ErrInternal.Wrap(fErr)
		}
	}
	return packDir, nil
}

func writeFallbackGraduatedPack(req KBGraduateRequest, fallbackTitle string) (KBGraduateResult, error) {
	if req.NoteSHA256 != "" {
		sum := sha256.Sum256([]byte(req.Prompt))
		if !constantTimeEqualHex(req.NoteSHA256, hex.EncodeToString(sum[:])) {
			return KBGraduateResult{}, errcode.ErrFingerprintMismatch.WithMsg("kb_graduate payload content sha256 mismatch")
		}
	}
	packDir, err := validateKernelPackDir(req.PluginsDir, req.PackSlug, req.AllowOverwrite, true)
	if err != nil {
		return KBGraduateResult{}, err
	}
	manifest := sdk.PluginManifest{
		APIVersion:  "xtwin.io/v1alpha1",
		Name:        req.PackSlug,
		Version:     "0.1.0",
		Kind:        sdk.PluginKindPack,
		Transport:   sdk.TransportDeclarative,
		Description: logger.RedactSecrets(nonEmpty(fallbackTitle, fmt.Sprintf("Graduated skill pack %s", req.PackSlug))),
		SkillFiles:  []string{"SKILL.md"},
		AttachTo:    []string{"*"},
	}
	var mfBuf bytes.Buffer
	enc := yaml.NewEncoder(&mfBuf)
	enc.SetIndent(2)
	if encErr := enc.Encode(manifest); encErr != nil {
		_ = enc.Close()
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(encErr)
	}
	_ = enc.Close()

	manifestPath := filepath.Join(packDir, "plugin.yaml")
	skillPath := filepath.Join(packDir, "SKILL.md")
	skillContent := strings.TrimSpace(logger.RedactSecrets(req.Prompt)) + "\n"
	if err := os.WriteFile(manifestPath, mfBuf.Bytes(), 0o600); err != nil {
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}
	if err := os.WriteFile(skillPath, []byte(skillContent), 0o600); err != nil {
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}
	return KBGraduateResult{
		VaultID:      req.VaultID,
		NoteID:       req.NoteID,
		RelPath:      req.RelPath,
		PackSlug:     req.PackSlug,
		PackDir:      packDir,
		ManifestPath: manifestPath,
		SkillPath:    skillPath,
	}, nil
}

package knowledge

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// VerifyDraft verifies draft existence, status, target confinement, and disk SHA-256 before approval state transition.
func (g *Governor) VerifyDraft(ctx context.Context, req PromoteRequest) error {
	if g == nil {
		return errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}

	vaultID := strings.TrimSpace(req.VaultID)
	draftRelPath := strings.TrimSpace(req.DraftRelPath)
	targetRelPath := strings.TrimSpace(req.TargetRelPath)

	if g.store != nil && strings.TrimSpace(req.DraftID) != "" {
		draft, err := g.loadPendingDraft(ctx, req.DraftID)
		if err != nil {
			return err
		}
		vaultID = nonEmptyStr(vaultID, draft.VaultID)
		draftRelPath = nonEmptyStr(draftRelPath, draft.DraftRelPath)
		targetRelPath = nonEmptyStr(targetRelPath, draft.TargetRelPath)
	}

	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, publishedDir, allowedPublishedDirs, err := resolveVaultDirs(vCfg)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	mode, modeOK := ResolveArchiveOption(req.SelectedOption, req.ArchiveMode)
	if !modeOK {
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("unsupported archival option %q", nonEmptyStr(req.SelectedOption, req.ArchiveMode)))
	}

	cleanDraft, err := NormalizeRelPath(draftRelPath)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if valErr := validateReadableRelPath(cleanDraft, false); valErr != nil {
		return errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
	}

	vf, err := vault.ReadFile(ctx, cleanDraft)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft file %q is missing or unreadable", cleanDraft)).Wrap(err)
	}
	if err := verifyDraftDiskIntegrity(cleanDraft, vf.Content, req, true); err != nil {
		return err
	}

	if mode == ArchiveModeSkillReference {
		pluginsDir := nonEmptyStr(req.PluginsDir, g.pluginsDir)
		doc, _ := ParseDocument(vf.Content)
		targetSkill := strings.TrimSpace(req.TargetSkill)
		refFile := normalizeSkillRefTopic(req.TargetRefFile, cleanDraft, doc.Frontmatter.Title, req.DraftID)
		return ValidateExistingSkillReferenceTarget(pluginsDir, targetSkill, refFile)
	}

	resolvedTarget, err := g.resolvePromoteVaultTarget(mode, cleanDraft, targetRelPath, draftsDir, publishedDir, allowedPublishedDirs, vf.Content, req)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	if !req.AllowOverwrite {
		if _, statErr := vault.ReadFile(ctx, resolvedTarget); statErr == nil {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists in published_dir", resolvedTarget))
		} else if !errors.Is(statErr, errcode.ErrTaskNotFound) {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("failed inspecting target path %q", resolvedTarget)).Wrap(statErr)
		}
		if checker, ok := vault.(interface {
			CheckTargetAvailable(context.Context, string) error
		}); ok {
			if chkErr := checker.CheckTargetAvailable(ctx, resolvedTarget); chkErr != nil {
				return chkErr
			}
		}
	}
	return nil
}

// ArchiveNote losslessly updates a note's frontmatter status to archived through VaultProvider and refreshes the index.
func (g *Governor) ArchiveNote(ctx context.Context, vaultID, relPath, actor string) (ArchiveResult, error) {
	if g == nil {
		return ArchiveResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	cleanRel, err := NormalizeRelPath(relPath)
	if err != nil {
		return ArchiveResult{}, err
	}
	if valErr := validateReadableRelPath(cleanRel, false); valErr != nil {
		return ArchiveResult{}, valErr
	}

	vault, _, err := g.resolveVault(vaultID)
	if err != nil {
		return ArchiveResult{}, err
	}
	vf, err := vault.ReadFile(ctx, cleanRel)
	if err != nil {
		return ArchiveResult{}, err
	}

	updatedBytes, err := UpdateFrontmatter(vf.Content, map[string]any{
		FMKeyStatus: store.KBStatusArchived,
	})
	if err != nil {
		return ArchiveResult{}, err
	}

	effActor := nonEmptyStr(actor, defaultActorOperator)
	wb, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: vf.RelPath,
			Content: updatedBytes,
			Reason:  "kb.archive",
			Author:  effActor,
		},
	})
	if err != nil {
		return ArchiveResult{}, err
	}

	if g.syncer != nil {
		if _, syncErr := g.syncer.SyncVault(ctx, vault, false); syncErr != nil {
			logger.Warn(ctx, "fail-open kb index refresh failed after archive",
				zap.String("vault_id", vault.ID()),
				zap.String("rel_path", vf.RelPath),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}

	return ArchiveResult{
		VaultID:   vault.ID(),
		RelPath:   vf.RelPath,
		Status:    store.KBStatusArchived,
		Ref:       wb.Ref,
		Mode:      wb.Mode,
		DeepLink:  vault.DeepLink(vf.RelPath),
		Writeback: wb,
	}, nil
}

// SupersedeNote marks oldRelPath as superseded by newRelPath, rewrites [[old]] wikilinks in active vault notes to [[new]],
// and refreshes the vault search index.
func (g *Governor) SupersedeNote(ctx context.Context, vaultID, oldRelPath, newRelPath, actor string) (SupersedeResult, error) {
	if g == nil {
		return SupersedeResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	cleanOld, err := NormalizeRelPath(oldRelPath)
	if err != nil {
		return SupersedeResult{}, err
	}
	if valErr := validateReadableRelPath(cleanOld, false); valErr != nil {
		return SupersedeResult{}, valErr
	}
	cleanNew, err := NormalizeRelPath(newRelPath)
	if err != nil {
		return SupersedeResult{}, err
	}
	if valErr := validateReadableRelPath(cleanNew, false); valErr != nil {
		return SupersedeResult{}, valErr
	}
	if cleanOld == cleanNew {
		return SupersedeResult{}, errcode.ErrParamInvalid.WithMsg("old_rel_path and new_rel_path must differ")
	}

	vault, _, err := g.resolveVault(vaultID)
	if err != nil {
		return SupersedeResult{}, err
	}
	oldFile, err := vault.ReadFile(ctx, cleanOld)
	if err != nil {
		return SupersedeResult{}, err
	}
	if _, err := vault.ReadFile(ctx, cleanNew); err != nil {
		return SupersedeResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("replacement note %q not found in vault %q", cleanNew, vault.ID())).Wrap(err)
	}

	updatedOldBytes, err := UpdateFrontmatter(oldFile.Content, map[string]any{
		FMKeyStatus:       store.KBStatusSuperseded,
		FMKeyCurationTier: store.KBTierSuperseded,
		FMKeySupersededBy: cleanNew,
	})
	if err != nil {
		return SupersedeResult{}, err
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return SupersedeResult{}, err
	}

	oldRelStem := trimMarkdownExtension(cleanOld)
	newRelStem := trimMarkdownExtension(cleanNew)
	oldBaseStem := path.Base(oldRelStem)
	newBaseStem := path.Base(newRelStem)

	oldDoc, _ := ParseDocument(oldFile.Content)
	oldTitle := strings.TrimSpace(oldDoc.Frontmatter.Title)
	uniqueOldStem := hasUniqueFilenameStem(files, oldBaseStem)

	effActor := nonEmptyStr(actor, defaultActorOperator)
	muts := []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: cleanOld,
			Content: updatedOldBytes,
			Reason:  "kb.supersede",
			Author:  effActor,
		},
	}

	rewrittenFiles := 0
	for _, f := range files {
		if f.RelPath == cleanOld || f.RelPath == cleanNew || IsCatalogIndexPath(f.RelPath) {
			continue
		}
		other, readErr := vault.ReadFile(ctx, f.RelPath)
		if readErr != nil {
			continue
		}
		if doc, parseErr := ParseDocument(other.Content); parseErr == nil {
			if doc.Frontmatter.Status == store.KBStatusArchived || doc.Frontmatter.Status == store.KBStatusSuperseded {
				continue
			}
		}
		rewritten, changed := rewriteWikiLinksForMove(string(other.Content), oldRelStem, oldBaseStem, newRelStem, newBaseStem, oldTitle, uniqueOldStem)
		if changed {
			muts = append(muts, VaultMutation{
				Kind:    MutationWrite,
				RelPath: f.RelPath,
				Content: []byte(rewritten),
				Reason:  "kb.supersede.rewrite_wikilinks",
				Author:  effActor,
			})
			rewrittenFiles++
		}
	}

	wb, err := vault.ApplyMutations(ctx, muts)
	if err != nil {
		return SupersedeResult{}, err
	}

	if g.syncer != nil {
		if _, syncErr := g.syncer.SyncVault(ctx, vault, false); syncErr != nil {
			logger.Warn(ctx, "fail-open kb index refresh failed after supersede",
				zap.String("vault_id", vault.ID()),
				zap.String("old_rel_path", cleanOld),
				zap.String("new_rel_path", cleanNew),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}

	if g.store != nil {
		_ = g.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     effActor,
			Action:    "kb.supersede",
			Target:    cleanOld,
			Status:    "ok",
			Summary:   fmt.Sprintf("superseded %s by %s (rewritten=%d)", cleanOld, cleanNew, rewrittenFiles),
		})
	}

	return SupersedeResult{
		VaultID:        vault.ID(),
		OldRelPath:     cleanOld,
		NewRelPath:     cleanNew,
		Status:         store.KBStatusSuperseded,
		SupersededBy:   cleanNew,
		RewrittenFiles: rewrittenFiles,
		Ref:            wb.Ref,
		Mode:           wb.Mode,
		DeepLink:       vault.DeepLink(cleanNew),
		Writeback:      wb,
	}, nil
}

func (g *Governor) loadPendingDraft(ctx context.Context, draftID string) (store.KBDraft, error) {
	loaded, err := g.store.GetKBDraft(ctx, draftID)
	if err != nil {
		if errors.Is(err, errcode.ErrTaskNotFound) {
			return store.KBDraft{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
		return store.KBDraft{}, err
	}
	if loaded.Status != store.KBDraftStatusPendingReview {
		return store.KBDraft{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft %s has status %q and cannot be promoted", loaded.ID, loaded.Status))
	}
	return loaded, nil
}

func (g *Governor) resolvePromoteVaultTarget(
	mode, draftRelPath, targetRaw, draftsDir, publishedDir string,
	allowedPublishedDirs []string,
	content []byte,
	req PromoteRequest,
) (string, error) {
	switch mode {
	case ArchiveModeKB:
		kbDir := nonEmptyStr(req.KBDir, g.effectiveKBDir())
		doc, _ := ParseDocument(content)
		fileName := deriveMarkdownFilename(draftRelPath, doc.Frontmatter.Title, req.DraftID)
		return validateArchivalVaultTargetRelPath(path.Join(kbDir, fileName), draftsDir)
	case ArchiveModeRunbook:
		rbDir := nonEmptyStr(req.RunbooksDir, g.effectiveRunbooksDir())
		doc, _ := ParseDocument(content)
		fileName := deriveMarkdownFilename(draftRelPath, doc.Frontmatter.Title, req.DraftID)
		return validateArchivalVaultTargetRelPath(path.Join(rbDir, fileName), draftsDir)
	default:
		effectiveTarget := nonEmptyStr(targetRaw, path.Join(publishedDir, path.Base(draftRelPath)))
		return validatePromoteTargetRelPath(effectiveTarget, draftsDir, allowedPublishedDirs)
	}
}

func buildPromotedDraftContent(ctx context.Context, mode string, rawContent []byte, llm RunbookLLMCompleter) ([]byte, error) {
	contentForPublish := rawContent
	if mode == ArchiveModeRunbook {
		parsedDoc, parseErr := ParseDocument(rawContent)
		if parseErr != nil {
			parsedDoc = Document{Body: string(rawContent)}
		}
		distilled := DistillSRE5SectionRunbook(ctx, DistillRunbookRequest{
			Title:         parsedDoc.Frontmatter.Title,
			ReportText:    parsedDoc.Body,
			IncludeBanner: false,
		}, llm)
		parsedDoc.Body = "\n" + strings.TrimSpace(distilled.MarkdownBody) + "\n"
		fmUpdates := map[string]any{
			FMKeyTitle:        distilled.Title,
			FMKeyStatus:       store.KBStatusPublished,
			FMKeyCurationTier: store.KBTierPublished,
		}
		if distilled.Summary != "" {
			fmUpdates[FMKeySummary] = distilled.Summary
		}
		if len(distilled.CodeRefs) > 0 {
			fmUpdates[FMKeyCodeRefs] = distilled.CodeRefs
		}
		if setErr := parsedDoc.SetFields(fmUpdates); setErr != nil {
			return nil, errcode.ErrEffectRejected.WithMsg("failed building runbook frontmatter").Wrap(setErr)
		}
		rendered, rErr := parsedDoc.Render()
		if rErr != nil {
			return nil, errcode.ErrEffectRejected.WithMsg("failed rendering runbook markdown").Wrap(rErr)
		}
		contentForPublish = rendered
	}

	updatedDraftBytes, err := UpdateFrontmatter(contentForPublish, map[string]any{
		FMKeyStatus:       store.KBStatusPublished,
		FMKeyCurationTier: store.KBTierPublished,
	})
	if err != nil {
		return nil, errcode.ErrEffectRejected.WithMsg("invalid draft YAML frontmatter").Wrap(err)
	}
	return updatedDraftBytes, nil
}

func collectPromoteWikiLinkMutations(
	ctx context.Context,
	vault VaultProvider,
	files []VaultFile,
	draftRelPath, targetRelPath, actor string,
	updatedDraftBytes []byte,
	allowOverwrite bool,
) ([]VaultMutation, int) {
	oldRelStem := trimMarkdownExtension(draftRelPath)
	newRelStem := trimMarkdownExtension(targetRelPath)
	oldBaseStem := path.Base(oldRelStem)
	newBaseStem := path.Base(newRelStem)
	uniqueOldStem := hasUniqueFilenameStem(files, oldBaseStem)

	if selfContent, selfChanged := rewriteWikiLinksForMove(string(updatedDraftBytes), oldRelStem, oldBaseStem, newRelStem, newBaseStem, "", uniqueOldStem); selfChanged {
		updatedDraftBytes = []byte(selfContent)
	}

	muts := []VaultMutation{
		{
			Kind:        MutationRename,
			RelPath:     draftRelPath,
			NewRelPath:  targetRelPath,
			Content:     updatedDraftBytes,
			Reason:      "kb.promote",
			Author:      actor,
			NoOverwrite: !allowOverwrite,
		},
	}

	rewrittenFiles := 0
	for _, f := range files {
		if f.RelPath == draftRelPath || f.RelPath == targetRelPath {
			continue
		}
		other, readErr := vault.ReadFile(ctx, f.RelPath)
		if readErr != nil {
			logger.Warn(ctx, "skipping unreadable note during wikilink rewrite",
				zap.String("vault_id", vault.ID()),
				zap.String("rel_path", f.RelPath),
				zap.String("error", logger.RedactSecrets(readErr.Error())),
			)
			continue
		}
		rewritten, changed := rewriteWikiLinksForMove(string(other.Content), oldRelStem, oldBaseStem, newRelStem, newBaseStem, "", uniqueOldStem)
		if changed {
			muts = append(muts, VaultMutation{
				Kind:    MutationWrite,
				RelPath: f.RelPath,
				Content: []byte(rewritten),
				Reason:  "kb.promote.rewrite_wikilinks",
				Author:  actor,
			})
			rewrittenFiles++
		}
	}
	return muts, rewrittenFiles
}

func hasUniqueFilenameStem(files []VaultFile, baseStem string) bool {
	stemMatches := 0
	for _, f := range files {
		if strings.EqualFold(filenameStem(f.RelPath), baseStem) {
			stemMatches++
		}
	}
	return stemMatches <= 1
}

func rewriteWikiLinksForMove(
	content, oldRelStem, oldBaseStem, newRelStem, newBaseStem, oldTitle string,
	uniqueOldStem bool,
) (string, bool) {
	rewritten, ch1 := RewriteWikiLinks(content, oldRelStem, newRelStem)
	ch2 := false
	if uniqueOldStem && !strings.EqualFold(oldBaseStem, newBaseStem) {
		rewritten, ch2 = RewriteWikiLinks(rewritten, oldBaseStem, newRelStem)
	}
	ch3 := false
	if oldTitle != "" && !strings.EqualFold(oldTitle, newBaseStem) && !strings.EqualFold(oldTitle, newRelStem) {
		rewritten, ch3 = RewriteWikiLinks(rewritten, oldTitle, newRelStem)
	}
	return rewritten, ch1 || ch2 || ch3
}

func (g *Governor) promoteDraftToSkillReference(
	ctx context.Context,
	vault VaultProvider,
	draft store.KBDraft,
	draftRelPath string,
	vf VaultFile,
	req PromoteRequest,
) (PromoteResult, error) {
	pluginsDir := nonEmptyStr(req.PluginsDir, g.pluginsDir)
	doc, parseErr := ParseDocument(vf.Content)
	if parseErr != nil {
		doc = Document{Body: string(vf.Content)}
	}
	title := nonEmptyStr(strings.TrimSpace(doc.Frontmatter.Title), extractFirstMarkdownHeading(doc.Body))
	if title == "" {
		title = filenameStem(draftRelPath)
	}
	targetSkill := strings.TrimSpace(req.TargetSkill)
	refFile := normalizeSkillRefTopic(req.TargetRefFile, draftRelPath, title, req.DraftID)

	if err := ValidateExistingSkillReferenceTarget(pluginsDir, targetSkill, refFile); err != nil {
		return PromoteResult{}, err
	}
	body := strings.TrimSpace(doc.Body)
	if body == "" {
		body = strings.TrimSpace(string(vf.Content))
	}
	packDir, refPath, err := UpsertConfinedSkillReference(
		pluginsDir,
		targetSkill,
		refFile,
		title,
		vault.ID(),
		draftRelPath,
		nonEmptyStr(draft.ID, req.DraftID),
		ComputeSHA256Hex(vf.Content),
		body,
	)
	if err != nil {
		return PromoteResult{}, err
	}
	_ = packDir
	relSkillTarget := path.Join(targetSkill, "references", refFile)

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	wb, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationDelete,
			RelPath: draftRelPath,
			Reason:  "kb.promote.skill_reference",
			Author:  actor,
		},
	})
	if err != nil {
		return PromoteResult{}, err
	}
	if draft.ID != "" {
		if _, updErr := g.store.UpdateKBDraft(ctx, draft.ID, store.KBDraftStatusPromoted, relSkillTarget, req.ApprovalID, actor); updErr != nil {
			return PromoteResult{}, updErr
		}
	}
	if g.syncer != nil {
		_, _ = g.syncer.SyncVault(ctx, vault, false)
	}

	return PromoteResult{
		DraftID:       draft.ID,
		ApprovalID:    nonEmptyStr(req.ApprovalID, draft.ApprovalID),
		VaultID:       vault.ID(),
		DraftRelPath:  draftRelPath,
		TargetRelPath: relSkillTarget,
		Status:        store.KBDraftStatusPromoted,
		ArchiveMode:   ArchiveModeSkillReference,
		TargetSkill:   targetSkill,
		SkillRefPath:  refPath,
		Ref:           wb.Ref,
		Mode:          wb.Mode,
		Writeback:     wb,
	}, nil
}

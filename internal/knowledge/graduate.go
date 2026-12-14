package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// SkillDraftRequest configures a direct L1 skill draft proposal bypassing the Rule-of-Three threshold.
type SkillDraftRequest struct {
	SkillName     string
	Title         string
	Body          string
	ReferenceFile string
	Actor         string
	SourceTaskID  string
	SourceRef     string
}

// SkillDraftResult describes the queued ApprovalKindKBGraduate record for a direct skill draft.
type SkillDraftResult struct {
	ApprovalID        string              `json:"approval_id"`
	TargetPath        string              `json:"target_path"`
	ArchiveMode       string              `json:"archive_mode"`
	TargetSkill       string              `json:"target_skill"`
	TargetRefFile     string              `json:"target_ref_file,omitempty"`
	TargetFingerprint string              `json:"target_fingerprint"`
	AlreadyPending    bool                `json:"already_pending,omitempty"`
	SkillOverlap      []SkillOverlapMatch `json:"skill_overlap,omitempty"`
}

const approvalMetaSkillDraft = "skill_draft"

// DefaultGraduateMinHits is the Rule-of-Three threshold of distinct request_id hits before graduating a note to L1 SKILL.md.
const DefaultGraduateMinHits = 3

// GraduateRequest configures Rule-of-Three candidate discovery or explicit note graduation queueing.
type GraduateRequest struct {
	VaultID     string
	NoteRelPath string
	MinHits     int
	PluginsDir  string
	ActorID     string
}

// GraduateCandidate describes one published note queued (or eligible) for L1 SKILL.md or 3-way archival graduation.
type GraduateCandidate struct {
	VaultID           string              `json:"vault_id"`
	NoteID            string              `json:"note_id"`
	RelPath           string              `json:"rel_path"`
	Title             string              `json:"title"`
	ContentSHA256     string              `json:"content_sha256"`
	PackSlug          string              `json:"pack_slug"`
	DistinctHits      int64               `json:"distinct_hits"`
	ApprovalID        string              `json:"approval_id,omitempty"`
	TargetFingerprint string              `json:"target_fingerprint,omitempty"`
	AlreadyPending    bool                `json:"already_pending,omitempty"`
	SuggestedAction   string              `json:"suggested_action,omitempty"`
	TargetSkill       string              `json:"target_skill,omitempty"`
	TargetRefFile     string              `json:"target_ref_file,omitempty"`
	SkillOverlap      []SkillOverlapMatch `json:"skill_overlap,omitempty"`
}

// GraduatePlan summarizes the graduation candidates queued for human approval.
type GraduatePlan struct {
	VaultID string              `json:"vault_id,omitempty"`
	MinHits int                 `json:"min_hits"`
	Queued  []GraduateCandidate `json:"queued"`
}

// ExecuteGraduateRequest carries verified approval parameters for writing a graduated L1 skill pack or 3-way archival target.
type ExecuteGraduateRequest struct {
	ApprovalID     string
	VaultID        string
	NoteID         string
	RelPath        string
	NoteSHA256     string
	PackSlug       string
	PluginsDir     string
	PromptFallback string
	ActorID        string
	AllowOverwrite bool
	SelectedOption string
	ArchiveMode    string
	KBDir          string
	RunbooksDir    string
	TargetSkill    string
	TargetRefFile  string
}

// ExecuteGraduateResult captures the generated L1 declarative skill pack or 3-way archival target paths.
type ExecuteGraduateResult struct {
	VaultID      string `json:"vault_id,omitempty"`
	NoteID       string `json:"note_id"`
	RelPath      string `json:"rel_path,omitempty"`
	ArchiveMode  string `json:"archive_mode,omitempty"`
	PackSlug     string `json:"pack_slug,omitempty"`
	PackDir      string `json:"pack_dir,omitempty"`
	ManifestPath string `json:"manifest_path,omitempty"`
	SkillPath    string `json:"skill_path,omitempty"`
	TargetPath   string `json:"target_path,omitempty"`
	DeepLink     string `json:"deep_link,omitempty"`
}

// QueueGraduations identifies published notes meeting the Rule-of-Three distinct request_id hit threshold
// (or an explicitly targeted --note) and queues human-in-the-loop ApprovalKindKBGraduate approvals.
func (g *Governor) QueueGraduations(ctx context.Context, req GraduateRequest) (GraduatePlan, error) {
	if g == nil || g.store == nil {
		return GraduatePlan{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}
	ks := g.resolveKnowledgeStore()
	if ks == nil {
		return GraduatePlan{}, errcode.ErrConfigInvalid.WithMsg("knowledge store is required for skill graduation")
	}

	minHits := req.MinHits
	if minHits <= 0 {
		minHits = DefaultGraduateMinHits
	}

	var selectedVaults []VaultProvider
	trimmedVault := strings.TrimSpace(req.VaultID)
	if trimmedVault != "" || strings.TrimSpace(req.NoteRelPath) != "" {
		v, _, err := g.resolveVault(trimmedVault)
		if err != nil {
			return GraduatePlan{}, err
		}
		selectedVaults = []VaultProvider{v}
		trimmedVault = v.ID()
	} else {
		for _, id := range g.vaultOrder {
			if v := g.vaults[id]; v != nil {
				selectedVaults = append(selectedVaults, v)
			}
		}
	}

	existingPending, _ := g.store.ListApprovals(ctx, store.ApprovalPending, 200)
	pendingByFP := make(map[string]store.Approval, len(existingPending))
	for _, apr := range existingPending {
		if strings.EqualFold(apr.Kind, store.ApprovalKindKBGraduate) && apr.TargetFingerprint != "" {
			pendingByFP[apr.TargetFingerprint] = apr
		}
	}

	plan := GraduatePlan{
		VaultID: trimmedVault,
		MinHits: minHits,
		Queued:  []GraduateCandidate{},
	}
	explicitNote := strings.TrimSpace(req.NoteRelPath)
	if explicitNote != "" {
		normRel, err := NormalizeRelPath(explicitNote)
		if err != nil {
			return GraduatePlan{}, err
		}
		explicitNote = normRel
	}

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	reqID := logger.RequestIDFromContext(ctx)
	pluginsDir := nonEmptyStr(req.PluginsDir, g.pluginsDir)
	var skillsIdx *SkillsFTSIndex
	if pluginsDir != "" {
		var idxErr error
		skillsIdx, idxErr = BuildSkillsFTSIndex(pluginsDir)
		if idxErr != nil {
			logger.Warn(ctx, "fail-open skills_fts build skipped during QueueGraduations",
				zap.String("error", logger.RedactSecrets(idxErr.Error())),
			)
		}
	}

	for _, vault := range selectedVaults {
		if g.syncer != nil {
			_, _ = g.syncer.SyncVault(ctx, vault, false)
		}
		hitMap, err := ks.ListKBNoteDistinctRequestHits(ctx, vault.ID())
		if err != nil {
			return GraduatePlan{}, err
		}

		var notes []store.KBNote
		if explicitNote != "" {
			note, found, getErr := ks.GetKBNote(ctx, vault.ID(), explicitNote)
			if getErr != nil {
				return GraduatePlan{}, getErr
			}
			if !found {
				return GraduatePlan{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("knowledge note %q not found in vault %q", explicitNote, vault.ID()))
			}
			if note.Status != store.KBStatusPublished {
				return GraduatePlan{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("only published notes can graduate to L1 skills (status=%q)", note.Status))
			}
			notes = []store.KBNote{note}
		} else {
			allNotes, listErr := ks.ListKBNotes(ctx, vault.ID())
			if listErr != nil {
				return GraduatePlan{}, listErr
			}
			for _, n := range allNotes {
				if n.Status != store.KBStatusPublished || IsCatalogIndexPath(n.RelPath) {
					continue
				}
				if hitMap[n.ID] >= int64(minHits) {
					notes = append(notes, n)
				}
			}
			sort.Slice(notes, func(i, j int) bool {
				hi, hj := hitMap[notes[i].ID], hitMap[notes[j].ID]
				if hi != hj {
					return hi > hj
				}
				return notes[i].RelPath < notes[j].RelPath
			})
		}

		for _, n := range notes {
			vf, readErr := vault.ReadFile(ctx, n.RelPath)
			if readErr != nil {
				if explicitNote != "" {
					return GraduatePlan{}, readErr
				}
				continue
			}
			sha := ComputeSHA256Hex(vf.Content)
			packSlug := DeriveSkillPackSlug(n.RelPath, n.ID)

			var skillOverlaps []SkillOverlapMatch
			if skillsIdx != nil {
				overlapQ := strings.TrimSpace(n.Title + " " + n.Summary + " " + truncateRunes(string(vf.Content), overlapBodySnippetRunes))
				skillOverlaps = skillsIdx.Search(overlapQ, overlapTopK)
			}
			targetSkill, targetRefFile := resolveSkillTargetFromOverlaps(skillOverlaps, "", n.Title, n.RelPath)
			suggestedAction := ArchiveModeKB
			if len(skillOverlaps) > 0 && (skillOverlaps[0].Suggestion == skillOverlapSuggestUpdate || skillOverlaps[0].Suggestion == skillOverlapSuggestNewRef) {
				suggestedAction = ArchiveModeSkillReference
			}

			kbDir := g.effectiveKBDir()
			rbDir := g.effectiveRunbooksDir()
			payloadMeta := map[string]string{
				store.ApprovalMetaVaultID:     vault.ID(),
				store.ApprovalMetaNoteID:      n.ID,
				store.ApprovalMetaNoteRelPath: n.RelPath,
				store.ApprovalMetaNoteSHA256:  sha,
				store.ApprovalMetaPackSlug:    packSlug,
				ApprovalMetaArchiveKBDir:      kbDir,
				ApprovalMetaArchiveRunbookDir: rbDir,
				ApprovalMetaTargetRefFile:     targetRefFile,
			}
			if targetSkill != "" {
				payloadMeta[ApprovalMetaTargetSkill] = targetSkill
			}
			if len(skillOverlaps) > 0 {
				if rawSkills, sErr := json.Marshal(skillOverlaps); sErr == nil {
					payloadMeta[ApprovalMetaSkillOverlapJSON] = string(rawSkills)
				}
			}

			payload := store.ApprovalPayload{
				Repo:     vault.ID(),
				Prompt:   string(vf.Content),
				Question: "Choose archival destination for this high-value knowledge note:",
				Options:  Build3WayArchivalOptions(kbDir, rbDir, targetSkill, targetRefFile),
				Metadata: payloadMeta,
			}
			fp := store.ComputeApprovalTargetFingerprint(store.ApprovalKindKBGraduate, vault.ID(), payload)
			if existing, dup := pendingByFP[fp]; dup {
				plan.Queued = append(plan.Queued, GraduateCandidate{
					VaultID:           vault.ID(),
					NoteID:            n.ID,
					RelPath:           n.RelPath,
					Title:             n.Title,
					ContentSHA256:     sha,
					PackSlug:          packSlug,
					DistinctHits:      hitMap[n.ID],
					ApprovalID:        existing.ID,
					TargetFingerprint: fp,
					AlreadyPending:    true,
					SuggestedAction:   suggestedAction,
					TargetSkill:       targetSkill,
					TargetRefFile:     targetRefFile,
					SkillOverlap:      skillOverlaps,
				})
				continue
			}

			rawPayload, mErr := json.Marshal(payload)
			if mErr != nil {
				return GraduatePlan{}, errcode.ErrInternal.Wrap(mErr)
			}
			subject := fmt.Sprintf("Graduate KB note %s -> L1 skill pack %s", n.RelPath, packSlug)
			apr, createErr := g.store.CreateApproval(ctx, store.Approval{
				Kind:              store.ApprovalKindKBGraduate,
				TargetAgent:       vault.ID(),
				Subject:           subject,
				PayloadJSON:       string(rawPayload),
				TargetFingerprint: fp,
				RequestID:         reqID,
			})
			if createErr != nil {
				return GraduatePlan{}, createErr
			}
			_ = g.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: reqID,
				Actor:     actor,
				Action:    "approval.request",
				Target:    apr.ID,
				Status:    store.ApprovalPending,
				Summary:   subject,
			})
			plan.Queued = append(plan.Queued, GraduateCandidate{
				VaultID:           vault.ID(),
				NoteID:            n.ID,
				RelPath:           n.RelPath,
				Title:             n.Title,
				ContentSHA256:     sha,
				PackSlug:          packSlug,
				DistinctHits:      hitMap[n.ID],
				ApprovalID:        apr.ID,
				TargetFingerprint: fp,
				SuggestedAction:   suggestedAction,
				TargetSkill:       targetSkill,
				TargetRefFile:     targetRefFile,
				SkillOverlap:      skillOverlaps,
			})
		}
	}
	return plan, nil
}

// VerifyGraduation validates the source note's on-disk SHA-256 and target confinement before approval transition.
func (g *Governor) VerifyGraduation(ctx context.Context, req ExecuteGraduateRequest) error {
	mode, ok := ResolveArchiveOption(req.SelectedOption, req.ArchiveMode)
	if !ok {
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("unsupported graduation option %q", nonEmptyStr(req.SelectedOption, req.ArchiveMode)))
	}
	_, doc, err := g.prepareGraduationContent(ctx, req, mode)
	if err != nil {
		return err
	}
	pluginsDir := nonEmptyStr(req.PluginsDir, g.pluginsDir)
	switch mode {
	case ArchiveModeKB:
		kbDir := nonEmptyStr(req.KBDir, g.effectiveKBDir())
		return g.verifyGraduationVaultTarget(ctx, req, doc, kbDir)
	case ArchiveModeRunbook:
		rbDir := nonEmptyStr(req.RunbooksDir, g.effectiveRunbooksDir())
		return g.verifyGraduationVaultTarget(ctx, req, doc, rbDir)
	case ArchiveModeSkillReference:
		targetSkill := nonEmptyStr(req.TargetSkill, req.PackSlug)
		refFile := normalizeSkillRefTopic(req.TargetRefFile, req.RelPath, doc.Frontmatter.Title, req.NoteID)
		return ValidateExistingSkillReferenceTarget(pluginsDir, targetSkill, refFile)
	default:
		_, err = ValidateConfinedSkillPackTarget(pluginsDir, req.PackSlug, req.AllowOverwrite, false)
		return err
	}
}

// ExecuteGraduation verifies source integrity and executes either legacy L1 skill pack creation
// or one of the 3-way archival options (KB, 5-section SRE Runbook, or existing L1 plugin references/<topic>.md).
func (g *Governor) ExecuteGraduation(ctx context.Context, req ExecuteGraduateRequest) (ExecuteGraduateResult, error) {
	mode, ok := ResolveArchiveOption(req.SelectedOption, req.ArchiveMode)
	if !ok {
		return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("unsupported graduation option %q", nonEmptyStr(req.SelectedOption, req.ArchiveMode)))
	}
	rawContent, doc, err := g.prepareGraduationContent(ctx, req, mode)
	if err != nil {
		return ExecuteGraduateResult{}, err
	}
	title := strings.TrimSpace(doc.Frontmatter.Title)
	if title == "" {
		title = extractFirstMarkdownHeading(doc.Body)
	}
	if title == "" {
		title = nonEmptyStr(filenameStem(req.RelPath), req.PackSlug)
	}
	summary := firstSentence(doc.Frontmatter.Summary, 160)
	if summary == "" {
		summary = fmt.Sprintf("Graduated L1 operational skill from knowledge note %s.", nonEmptyStr(req.RelPath, req.NoteID))
	}
	skillBody := strings.TrimSpace(doc.Body)
	if skillBody == "" {
		skillBody = strings.TrimSpace(string(rawContent))
	}
	pluginsDir := nonEmptyStr(req.PluginsDir, g.pluginsDir)

	switch mode {
	case ArchiveModeKB:
		kbDir := nonEmptyStr(req.KBDir, g.effectiveKBDir())
		return g.executeGraduationToVaultDir(ctx, req, doc, rawContent, title, summary, kbDir, ArchiveModeKB)
	case ArchiveModeRunbook:
		rbDir := nonEmptyStr(req.RunbooksDir, g.effectiveRunbooksDir())
		return g.executeGraduationToVaultDir(ctx, req, doc, rawContent, title, summary, rbDir, ArchiveModeRunbook)
	case ArchiveModeSkillReference:
		targetSkill := nonEmptyStr(req.TargetSkill, req.PackSlug)
		refFile := normalizeSkillRefTopic(req.TargetRefFile, req.RelPath, title, req.NoteID)
		packDir, refPath, upErr := UpsertConfinedSkillReference(
			pluginsDir,
			targetSkill,
			refFile,
			title,
			req.VaultID,
			req.RelPath,
			req.NoteID,
			ComputeSHA256Hex(rawContent),
			skillBody,
		)
		if upErr != nil {
			return ExecuteGraduateResult{}, upErr
		}
		return ExecuteGraduateResult{
			VaultID:     strings.TrimSpace(req.VaultID),
			NoteID:      strings.TrimSpace(req.NoteID),
			RelPath:     path.Join(targetSkill, "references", refFile),
			ArchiveMode: ArchiveModeSkillReference,
			PackSlug:    targetSkill,
			PackDir:     packDir,
			SkillPath:   refPath,
			TargetPath:  refPath,
		}, nil
	default:
		packDir, manifestPath, skillPath, err := WriteConfinedSkillPack(
			pluginsDir,
			req.PackSlug,
			title,
			summary,
			req.VaultID,
			req.RelPath,
			skillBody,
			req.AllowOverwrite,
		)
		if err != nil {
			return ExecuteGraduateResult{}, err
		}
		return ExecuteGraduateResult{
			VaultID:      strings.TrimSpace(req.VaultID),
			NoteID:       strings.TrimSpace(req.NoteID),
			RelPath:      strings.TrimSpace(req.RelPath),
			ArchiveMode:  ArchiveModeSkillPack,
			PackSlug:     strings.TrimSpace(req.PackSlug),
			PackDir:      packDir,
			ManifestPath: manifestPath,
			SkillPath:    skillPath,
		}, nil
	}
}

func (g *Governor) verifyGraduationVaultTarget(ctx context.Context, req ExecuteGraduateRequest, doc Document, targetDir string) error {
	vault, vCfg, err := g.resolveVault(req.VaultID)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, _, _, err := resolveVaultDirs(vCfg)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	fileName := deriveMarkdownFilename(req.RelPath, doc.Frontmatter.Title, req.NoteID)
	targetRel, err := validateArchivalVaultTargetRelPath(path.Join(targetDir, fileName), draftsDir)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if !req.AllowOverwrite {
		if _, statErr := vault.ReadFile(ctx, targetRel); statErr == nil {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("archival target %q already exists in vault", targetRel))
		} else if !errors.Is(statErr, errcode.ErrTaskNotFound) {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("failed inspecting archival target %q", targetRel)).Wrap(statErr)
		}
	}
	return nil
}

func (g *Governor) executeGraduationToVaultDir(
	ctx context.Context,
	req ExecuteGraduateRequest,
	doc Document,
	rawContent []byte,
	title, summary, targetDir, mode string,
) (ExecuteGraduateResult, error) {
	vault, vCfg, err := g.resolveVault(req.VaultID)
	if err != nil {
		return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, _, _, err := resolveVaultDirs(vCfg)
	if err != nil {
		return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	fileName := deriveMarkdownFilename(req.RelPath, title, req.NoteID)
	targetRel, err := validateArchivalVaultTargetRelPath(path.Join(targetDir, fileName), draftsDir)
	if err != nil {
		return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if !req.AllowOverwrite {
		if _, statErr := vault.ReadFile(ctx, targetRel); statErr == nil {
			return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("archival target %q already exists in vault", targetRel))
		} else if !errors.Is(statErr, errcode.ErrTaskNotFound) {
			return ExecuteGraduateResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("failed inspecting archival target %q", targetRel)).Wrap(statErr)
		}
	}

	outDoc := doc
	outDoc.LineEnding = defaultLineEnding
	updates := map[string]any{
		FMKeyTitle:        title,
		FMKeyStatus:       store.KBStatusPublished,
		FMKeyCurationTier: store.KBTierPublished,
	}
	if summary != "" {
		updates[FMKeySummary] = summary
	}

	if mode == ArchiveModeRunbook {
		srcBody := strings.TrimSpace(doc.Body)
		if srcBody == "" {
			srcBody = strings.TrimSpace(string(rawContent))
		}
		distilled := DistillSRE5SectionRunbook(ctx, DistillRunbookRequest{
			Title:         title,
			ReportText:    srcBody,
			IncludeBanner: false,
		}, g.runbookLLM)
		outDoc.Body = "\n" + strings.TrimSpace(distilled.MarkdownBody) + "\n"
		if distilled.Summary != "" {
			updates[FMKeySummary] = distilled.Summary
		}
		if len(distilled.CodeRefs) > 0 {
			updates[FMKeyCodeRefs] = distilled.CodeRefs
		}
		tags := dedupeStrings(append(append([]string(nil), doc.Frontmatter.Tags...), "runbook"))
		if len(tags) > 0 {
			updates[FMKeyTags] = tags
		}
	} else {
		cleanBody := strings.TrimSpace(sanitizeDraftText(doc.Body))
		if cleanBody == "" {
			cleanBody = strings.TrimSpace(sanitizeDraftText(string(rawContent)))
		}
		outDoc.Body = "\n" + cleanBody + "\n"
	}

	if req.RelPath != "" {
		srcRefs := dedupeStrings(append(append([]string(nil), doc.Frontmatter.SourceRefs...), req.RelPath))
		updates[FMKeySourceRefs] = srcRefs
	}
	if err := outDoc.SetFields(updates); err != nil {
		return ExecuteGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}
	rendered, err := outDoc.Render()
	if err != nil {
		return ExecuteGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	if _, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:        MutationWrite,
			RelPath:     targetRel,
			Content:     rendered,
			Reason:      "kb.graduate." + mode,
			Author:      actor,
			NoOverwrite: !req.AllowOverwrite,
		},
	}); err != nil {
		return ExecuteGraduateResult{}, err
	}
	if g.syncer != nil {
		_, _ = g.syncer.SyncVault(ctx, vault, false)
	}
	return ExecuteGraduateResult{
		VaultID:     vault.ID(),
		NoteID:      strings.TrimSpace(req.NoteID),
		RelPath:     targetRel,
		ArchiveMode: mode,
		TargetPath:  targetRel,
		DeepLink:    vault.DeepLink(targetRel),
	}, nil
}

func (g *Governor) prepareGraduationContent(ctx context.Context, req ExecuteGraduateRequest, mode string) ([]byte, Document, error) {
	if g == nil {
		return nil, Document{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	if mode == "" || mode == ArchiveModeSkillPack {
		packSlug := strings.TrimSpace(req.PackSlug)
		if !IsValidSkillPackSlug(packSlug) {
			return nil, Document{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid skill pack slug %q", packSlug))
		}
	}

	var rawContent []byte
	switch {
	case strings.TrimSpace(req.RelPath) != "":
		vault, _, err := g.resolveVault(req.VaultID)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
		cleanRel, err := NormalizeRelPath(req.RelPath)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
		vf, err := vault.ReadFile(ctx, cleanRel)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("source note %q is missing or unreadable", cleanRel)).Wrap(err)
		}
		rawContent = vf.Content
	case strings.TrimSpace(req.PromptFallback) != "":
		rawContent = []byte(req.PromptFallback)
	default:
		return nil, Document{}, errcode.ErrParamMissing.WithMsg("note rel_path or content is required for graduation")
	}

	if expectedSHA := strings.TrimSpace(req.NoteSHA256); expectedSHA != "" {
		actualSHA := ComputeSHA256Hex(rawContent)
		if !strings.EqualFold(expectedSHA, actualSHA) {
			return nil, Document{}, errcode.ErrFingerprintMismatch.WithMsg(
				fmt.Sprintf("source note %q changed on disk after approval was queued (expected sha256 %s, got %s)", req.RelPath, expectedSHA, actualSHA),
			)
		}
	}

	doc, err := ParseDocument(rawContent)
	if err != nil {
		doc = Document{Body: string(rawContent)}
	}
	return rawContent, doc, nil
}

// ProposeSkillDraft validates, deduplicates, and queues a direct skill draft as an ApprovalKindKBGraduate record.
func (g *Governor) ProposeSkillDraft(ctx context.Context, req SkillDraftRequest) (SkillDraftResult, error) {
	if g == nil || store.IsNil(g.store) {
		return SkillDraftResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor store is not configured")
	}
	ctx, reqID := logger.EnsureRequestID(ctx, "skdraft")
	actor := nonEmptyStr(strings.TrimSpace(req.Actor), "skill-draft")

	cleanBody := strings.TrimSpace(logger.RedactSecrets(sanitizeDraftText(req.Body)))
	if cleanBody == "" {
		return SkillDraftResult{}, errcode.ErrParamMissing.WithMsg("skill draft body is required")
	}
	cleanTitle := strings.TrimSpace(logger.RedactSecrets(sanitizeDraftText(req.Title)))
	if cleanTitle == "" {
		cleanTitle = extractFirstMarkdownHeading(cleanBody)
	}

	skillSlug := strings.TrimSpace(req.SkillName)
	if skillSlug == "" {
		skillSlug = DeriveSkillPackSlug(req.SourceRef, nonEmptyStr(req.SourceTaskID, cleanTitle))
	}
	if !IsValidSkillPackSlug(skillSlug) {
		return SkillDraftResult{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid skill pack slug %q", skillSlug))
	}
	if cleanTitle == "" {
		cleanTitle = skillSlug
	}

	rawRef := strings.TrimSpace(req.ReferenceFile)
	archiveMode := ArchiveModeSkillPack
	targetRefFile := ""
	targetPath := path.Join(skillSlug, "SKILL.md")
	options := []string{fmt.Sprintf("Create L1 Skill Pack (%s)", skillSlug)}
	if rawRef != "" {
		archiveMode = ArchiveModeSkillReference
		targetRefFile = normalizeSkillRefTopic(rawRef, "", cleanTitle, skillSlug)
		targetPath = path.Join(skillSlug, "references", targetRefFile)
		options = []string{fmt.Sprintf("Update L1 Skill Reference (%s/references/%s)", skillSlug, targetRefFile)}
	} else {
		candidateFM := cleanBody
		if !strings.HasPrefix(cleanBody, "---") {
			candidateFM = fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s\n", skillSlug, firstSentence(cleanTitle, 160), cleanBody)
		}
		if _, fmErr := skills.ValidateSkillFrontmatter([]byte(candidateFM)); fmErr != nil {
			return SkillDraftResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid SKILL.md frontmatter: %v", fmErr)).Wrap(fmErr)
		}
		cleanBody = candidateFM
	}

	overlaps := g.DetectSkillOverlaps(ctx, g.pluginsDir, cleanTitle, cleanTitle, cleanBody)
	noteSHA := ComputeSHA256Hex([]byte(cleanBody))
	payloadMeta := map[string]string{
		approvalMetaSkillDraft:        "true",
		store.ApprovalMetaPackSlug:    skillSlug,
		store.ApprovalMetaNoteSHA256:  noteSHA,
		ApprovalMetaTargetSkill:       skillSlug,
		store.ApprovalMetaNoteRelPath: "",
	}
	if targetRefFile != "" {
		payloadMeta[ApprovalMetaTargetRefFile] = targetRefFile
	}
	if strings.TrimSpace(req.SourceRef) != "" {
		payloadMeta["source_ref"] = strings.TrimSpace(req.SourceRef)
	}
	if len(overlaps) > 0 {
		if rawOverlaps, mErr := json.Marshal(overlaps); mErr == nil {
			payloadMeta[ApprovalMetaSkillOverlapJSON] = string(rawOverlaps)
		}
	}

	payload := store.ApprovalPayload{
		TaskID:   strings.TrimSpace(req.SourceTaskID),
		Repo:     skillSlug,
		Prompt:   cleanBody,
		Question: fmt.Sprintf("Approve skill draft %q (%s):", cleanTitle, targetPath),
		Options:  options,
		Metadata: payloadMeta,
	}
	fp := store.ComputeApprovalTargetFingerprint(store.ApprovalKindKBGraduate, skillSlug, payload)
	if pending, err := g.store.ListApprovals(ctx, store.ApprovalPending, 200); err == nil {
		for _, apr := range pending {
			if strings.EqualFold(apr.Kind, store.ApprovalKindKBGraduate) && apr.TargetFingerprint == fp {
				return SkillDraftResult{
					ApprovalID:        apr.ID,
					TargetPath:        targetPath,
					ArchiveMode:       archiveMode,
					TargetSkill:       skillSlug,
					TargetRefFile:     targetRefFile,
					TargetFingerprint: fp,
					AlreadyPending:    true,
					SkillOverlap:      overlaps,
				}, nil
			}
		}
	}

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return SkillDraftResult{}, errcode.ErrInternal.Wrap(err)
	}
	subject := fmt.Sprintf("Skill draft: %s -> %s", cleanTitle, targetPath)
	apr, err := g.store.CreateApproval(ctx, store.Approval{
		Kind:              store.ApprovalKindKBGraduate,
		TargetAgent:       skillSlug,
		Subject:           subject,
		PayloadJSON:       string(rawPayload),
		TargetFingerprint: fp,
		RequestID:         reqID,
	})
	if err != nil {
		return SkillDraftResult{}, err
	}
	_ = g.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: reqID,
		Actor:     actor,
		Action:    "kb.skill_draft.propose",
		Target:    apr.ID,
		Status:    store.ApprovalPending,
		Summary:   subject,
	})
	return SkillDraftResult{
		ApprovalID:        apr.ID,
		TargetPath:        targetPath,
		ArchiveMode:       archiveMode,
		TargetSkill:       skillSlug,
		TargetRefFile:     targetRefFile,
		TargetFingerprint: fp,
		SkillOverlap:      overlaps,
	}, nil
}

func (g *Governor) resolveKnowledgeStore() store.KnowledgeStore {
	if g == nil {
		return nil
	}
	if ks, ok := g.store.(store.KnowledgeStore); ok && !store.IsNil(ks) {
		return ks
	}
	if g.searcher != nil && !store.IsNil(g.searcher.store) {
		return g.searcher.store
	}
	return nil
}

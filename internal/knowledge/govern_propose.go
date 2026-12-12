package knowledge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	overlapUpdateThreshold  = 0.45
	overlapTopK             = 5
	overlapBodySnippetRunes = 400
	defaultOverlapJSON      = "[]"
	overlapSuggestUpdate    = "update_existing"
	overlapSuggestRelated   = "related"
)

// OverlapCandidate describes an existing vault note that lexically overlaps a proposed draft.
type OverlapCandidate struct {
	VaultID      string  `json:"vault_id"`
	RelPath      string  `json:"rel_path"`
	Title        string  `json:"title"`
	Status       string  `json:"status"`
	Score        float64 `json:"score"`
	OverlapRatio float64 `json:"overlap_ratio"`
	Suggestion   string  `json:"suggestion"`
}

type draftProposeOptions struct {
	Question      string
	Options       []string
	ExtraMetadata map[string]string
	SkillOverlaps []SkillOverlapMatch
}

// ProposeDraft redacts secrets, checks lexical overlap without polluting telemetry, writes only to drafts_dir,
// persists a kb_drafts row, and creates a pending kb_promote approval with deterministic target_fingerprint.
func (g *Governor) ProposeDraft(ctx context.Context, req DraftProposeRequest) (DraftProposeResult, error) {
	return g.proposeDraftWithOptions(ctx, req, draftProposeOptions{})
}

func (g *Governor) proposeDraftWithOptions(ctx context.Context, req DraftProposeRequest, opts draftProposeOptions) (DraftProposeResult, error) {
	if g == nil || g.store == nil {
		return DraftProposeResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}
	if strings.TrimSpace(req.Title) == "" {
		return DraftProposeResult{}, errcode.ErrParamMissing.WithMsg("title is required")
	}
	if strings.TrimSpace(req.MarkdownBody) == "" {
		return DraftProposeResult{}, errcode.ErrParamMissing.WithMsg("markdown_body is required")
	}

	vault, vCfg, err := g.resolveVault(req.VaultID)
	if err != nil {
		return DraftProposeResult{}, err
	}
	createdBy := nonEmptyStr(req.CreatedBy, toolNameKBProposeDraft)

	draftsDir, publishedDir, allowedPublishedDirs, err := resolveVaultDirs(vCfg)
	if err != nil {
		return DraftProposeResult{}, err
	}

	redactedTitle := strings.TrimSpace(sanitizeDraftText(req.Title))
	if redactedTitle == "" {
		return DraftProposeResult{}, errcode.ErrParamMissing.WithMsg("title is required")
	}
	redactedSummary := strings.TrimSpace(sanitizeDraftText(req.Summary))
	redactedBody := strings.TrimRight(sanitizeDraftText(req.MarkdownBody), "\r\n") + "\n"
	redactedTags := make([]string, 0, len(req.Tags))
	for _, tag := range req.Tags {
		cleaned := strings.TrimSpace(sanitizeDraftText(tag))
		if cleaned != "" {
			redactedTags = append(redactedTags, cleaned)
		}
	}

	slug := slugifyFilename(redactedTitle)
	draftRelPath := path.Join(draftsDir, fmt.Sprintf("%s-%s.md", slug, shortRandomHex(4)))
	if _, normErr := NormalizeRelPath(draftRelPath); normErr != nil {
		return DraftProposeResult{}, normErr
	}
	if valErr := validateReadableRelPath(draftRelPath, true); valErr != nil {
		return DraftProposeResult{}, valErr
	}

	targetRelPath, err := resolveDraftTargetRelPath(req.TargetRelPath, draftRelPath, draftsDir, publishedDir, allowedPublishedDirs)
	if err != nil {
		return DraftProposeResult{}, err
	}

	overlaps, overlapJSON := g.detectOverlaps(ctx, vault.ID(), redactedTitle, redactedSummary, redactedBody)

	doc := Document{
		Body:       "\n" + redactedBody,
		LineEnding: defaultLineEnding,
	}
	updates := map[string]any{
		FMKeyTitle:        redactedTitle,
		FMKeyStatus:       store.KBStatusDraft,
		FMKeyCurationTier: store.KBTierRawCandidate,
	}
	if len(redactedTags) > 0 {
		updates[FMKeyTags] = redactedTags
	}
	if redactedSummary != "" {
		updates[FMKeySummary] = redactedSummary
	}
	if err := doc.SetFields(updates); err != nil {
		return DraftProposeResult{}, err
	}
	rawBytes, err := doc.Render()
	if err != nil {
		return DraftProposeResult{}, err
	}
	draftSHA256 := ComputeSHA256Hex(rawBytes)

	if _, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: draftRelPath,
			Content: rawBytes,
			Reason:  "kb.propose_draft",
			Author:  createdBy,
		},
	}); err != nil {
		return DraftProposeResult{}, err
	}

	draft, err := g.store.InsertKBDraft(ctx, store.KBDraft{
		VaultID:       vault.ID(),
		DraftRelPath:  draftRelPath,
		TargetRelPath: targetRelPath,
		Status:        store.KBDraftStatusPendingReview,
		OverlapJSON:   overlapJSON,
		CreatedBy:     createdBy,
	})
	if err != nil {
		return DraftProposeResult{}, err
	}

	payloadMeta := map[string]string{
		store.ApprovalMetaDraftID:       draft.ID,
		store.ApprovalMetaVaultID:       vault.ID(),
		store.ApprovalMetaDraftRelPath:  draftRelPath,
		store.ApprovalMetaTargetRelPath: targetRelPath,
		store.ApprovalMetaDraftSHA256:   draftSHA256,
	}
	for k, v := range opts.ExtraMetadata {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			if _, exists := payloadMeta[k]; !exists {
				payloadMeta[k] = v
			}
		}
	}
	skillOverlaps := opts.SkillOverlaps
	if len(skillOverlaps) == 0 && strings.TrimSpace(g.pluginsDir) != "" {
		skillOverlaps = g.DetectSkillOverlaps(ctx, g.pluginsDir, redactedTitle, redactedSummary, redactedBody)
	}
	if len(skillOverlaps) > 0 {
		if rawSkills, mErr := json.Marshal(skillOverlaps); mErr == nil {
			payloadMeta[ApprovalMetaSkillOverlapJSON] = string(rawSkills)
		}
		if payloadMeta[ApprovalMetaTargetSkill] == "" && skillOverlaps[0].PackSlug != "" {
			payloadMeta[ApprovalMetaTargetSkill] = skillOverlaps[0].PackSlug
		}
	}
	payload := store.ApprovalPayload{
		TaskID:   draft.ID,
		Repo:     vault.ID(),
		Prompt:   string(rawBytes),
		Question: strings.TrimSpace(opts.Question),
		Options:  append([]string(nil), opts.Options...),
		Metadata: payloadMeta,
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return DraftProposeResult{}, errcode.ErrInternal.Wrap(err)
	}
	fp := store.ComputeApprovalTargetFingerprint(approvalKindKBPromote, vault.ID(), payload)
	reqID := logger.RequestIDFromContext(ctx)
	apr, err := g.store.CreateApproval(ctx, store.Approval{
		Kind:              approvalKindKBPromote,
		TargetAgent:       vault.ID(),
		Subject:           fmt.Sprintf("Promote KB draft %s -> %s", draft.ID, targetRelPath),
		PayloadJSON:       string(rawPayload),
		TargetFingerprint: fp,
		RequestID:         reqID,
	})
	if err != nil {
		return DraftProposeResult{}, err
	}

	updatedDraft, err := g.store.UpdateKBDraft(ctx, draft.ID, "", "", apr.ID, "")
	if err != nil {
		return DraftProposeResult{}, err
	}

	if auditErr := g.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: reqID,
		Actor:     createdBy,
		Action:    "approval.request",
		Target:    apr.ID,
		Status:    store.ApprovalPending,
		Summary:   apr.Subject,
	}); auditErr != nil {
		logger.Warn(ctx, "failed recording approval.request audit for kb draft",
			zap.String("approval_id", apr.ID),
			zap.String("draft_id", updatedDraft.ID),
			zap.String("error", logger.RedactSecrets(auditErr.Error())),
		)
	}

	return DraftProposeResult{
		DraftID:       updatedDraft.ID,
		VaultID:       vault.ID(),
		DraftRelPath:  draftRelPath,
		TargetRelPath: targetRelPath,
		ApprovalID:    apr.ID,
		Status:        updatedDraft.Status,
		Overlap:       overlaps,
	}, nil
}

// CurateFromResolvedTask creates a secret-redacted Data-Only 5-section SRE Runbook candidate draft
// in drafts_dir from a resolved task without auto-publishing, carrying 3-way archival options and skill overlap metadata.
func (g *Governor) CurateFromResolvedTask(ctx context.Context, task store.Task, resolutionSummary string) (DraftProposeResult, error) {
	if g == nil || g.store == nil {
		return DraftProposeResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}

	skillOverlaps := g.DetectSkillOverlaps(ctx, g.pluginsDir, task.Title, resolutionSummary, resolutionSummary)
	distilled := DistillSRE5SectionRunbook(ctx, DistillRunbookRequest{
		Title:         task.Title,
		Task:          &task,
		ReportText:    resolutionSummary,
		MatchedSkills: skillOverlaps,
		IncludeBanner: true,
	}, g.runbookLLM)

	var tags []string
	if ag := strings.TrimSpace(sanitizeDraftText(task.AgentName)); ag != "" {
		tags = append(tags, ag)
	}
	if repo := strings.TrimSpace(sanitizeDraftText(task.Repo)); repo != "" {
		tags = append(tags, repo)
	}
	tags = append(tags, "auto-curated", "runbook")

	targetSkill, targetRefFile := resolveSkillTargetFromOverlaps(skillOverlaps, "", distilled.Title, task.ID)
	extraMeta := map[string]string{
		ApprovalMetaArchiveKBDir:      g.effectiveKBDir(),
		ApprovalMetaArchiveRunbookDir: g.effectiveRunbooksDir(),
		ApprovalMetaTargetRefFile:     targetRefFile,
	}
	if targetSkill != "" {
		extraMeta[ApprovalMetaTargetSkill] = targetSkill
	}

	return g.proposeDraftWithOptions(ctx, DraftProposeRequest{
		Title:        distilled.Title,
		Summary:      distilled.Summary,
		Tags:         tags,
		MarkdownBody: distilled.MarkdownBody,
		CreatedBy:    "task-curator",
	}, draftProposeOptions{
		Question:      "Choose archival destination for this curated task runbook:",
		Options:       Build3WayArchivalOptions(g.effectiveKBDir(), g.effectiveRunbooksDir(), targetSkill, targetRefFile),
		ExtraMetadata: extraMeta,
		SkillOverlaps: skillOverlaps,
	})
}

// DetectSkillOverlaps queries the installed L1 plugin skills_fts index for overlapping SKILL.md / references/*.md.
func (g *Governor) DetectSkillOverlaps(ctx context.Context, pluginsDir, title, summary, body string) []SkillOverlapMatch {
	effDir := nonEmptyStr(pluginsDir, g.pluginsDir)
	if effDir == "" {
		return nil
	}
	idx, err := BuildSkillsFTSIndex(effDir)
	if err != nil {
		logger.Warn(ctx, "fail-open skills_fts overlap scan failed",
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return nil
	}
	queryParts := []string{strings.TrimSpace(title), strings.TrimSpace(summary)}
	if snippet := strings.TrimSpace(truncateRunes(body, overlapBodySnippetRunes)); snippet != "" {
		queryParts = append(queryParts, snippet)
	}
	query := strings.TrimSpace(strings.Join(queryParts, " "))
	if query == "" || !hasLetterOrDigit(query) {
		return nil
	}
	return idx.Search(query, overlapTopK)
}

func (g *Governor) detectOverlaps(ctx context.Context, vaultID, title, summary, body string) ([]OverlapCandidate, string) {
	if g.searcher == nil {
		return nil, defaultOverlapJSON
	}
	queryParts := []string{title}
	if summary != "" {
		queryParts = append(queryParts, summary)
	} else if snippet := strings.TrimSpace(truncateRunes(body, overlapBodySnippetRunes)); snippet != "" {
		queryParts = append(queryParts, snippet)
	}
	overlapQuery := strings.TrimSpace(strings.Join(queryParts, " "))
	if overlapQuery == "" || !hasLetterOrDigit(overlapQuery) {
		return nil, defaultOverlapJSON
	}

	res, err := g.searcher.Search(ctx, SearchRequest{
		Query:         overlapQuery,
		VaultID:       vaultID,
		TopK:          overlapTopK,
		IncludeDrafts: true,
		SkipTelemetry: true,
	})
	if err != nil {
		logger.Warn(ctx, "fail-open kb draft overlap search failed",
			zap.String("vault_id", vaultID),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return nil, defaultOverlapJSON
	}
	if len(res.Hits) == 0 {
		return nil, defaultOverlapJSON
	}

	candText := strings.TrimSpace(title + " " + summary + " " + truncateRunes(body, overlapBodySnippetRunes))
	candTokens := tokenSet(TokenizeQuery(candText))
	candidates := make([]OverlapCandidate, 0, len(res.Hits))
	for _, h := range res.Hits {
		hitText := strings.TrimSpace(h.Title + " " + h.Summary + " " + h.Snippet + " " + strings.Join(h.Tags, " "))
		hitTokens := tokenSet(TokenizeQuery(hitText))
		ratio := overlapCoefficient(candTokens, hitTokens)
		suggestion := overlapSuggestRelated
		if ratio >= overlapUpdateThreshold {
			suggestion = overlapSuggestUpdate
		}
		candidates = append(candidates, OverlapCandidate{
			VaultID:      h.VaultID,
			RelPath:      h.RelPath,
			Title:        h.Title,
			Status:       h.Status,
			Score:        h.Score,
			OverlapRatio: ratio,
			Suggestion:   suggestion,
		})
	}
	raw, mErr := json.Marshal(candidates)
	if mErr != nil || len(raw) == 0 {
		return candidates, defaultOverlapJSON
	}
	return candidates, string(raw)
}

func resolveDraftTargetRelPath(rawTarget, draftRelPath, draftsDir, publishedDir string, allowedPublishedDirs []string) (string, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return path.Join(publishedDir, path.Base(draftRelPath)), nil
	}
	norm, err := NormalizeRelPath(trimmed)
	if err != nil {
		return "", err
	}
	if !strings.Contains(norm, "/") {
		norm = path.Join(publishedDir, norm)
	}
	return validatePromoteTargetRelPath(norm, draftsDir, allowedPublishedDirs)
}

func validatePromoteTargetRelPath(rawTarget, draftsDir string, allowedPublishedDirs []string) (string, error) {
	norm, err := NormalizeRelPath(rawTarget)
	if err != nil {
		return "", err
	}
	if valErr := validateReadableRelPath(norm, true); valErr != nil {
		return "", valErr
	}
	if !strings.EqualFold(path.Ext(norm), markdownExtension) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q must use %s extension", norm, markdownExtension))
	}
	if !isPathInsideAnyDir(norm, allowedPublishedDirs) {
		if len(allowedPublishedDirs) == 1 {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q must be inside published_dir %q", norm, allowedPublishedDirs[0]))
		}
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q must be inside one of published_dirs %v", norm, allowedPublishedDirs))
	}
	if draftsDir != allowedPublishedDirs[0] && isPathInsideDir(norm, draftsDir) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q cannot point inside drafts_dir %q", norm, draftsDir))
	}
	return norm, nil
}

func sanitizeDraftText(raw string) string {
	if raw == "" {
		return ""
	}
	out := raw
	if !utf8.ValidString(out) {
		out = strings.ToValidUTF8(out, "")
	}
	out = guard.SanitizeInvisibleUnicode(out)
	out = logger.RedactSecrets(out)
	out = strings.ReplaceAll(out, guard.CompactFenceClose, strings.TrimSuffix(guard.CompactFenceClose, ">>>")+"_ESCAPED>>>")
	out = strings.ReplaceAll(out, guard.CompactFenceOpen, guard.CompactFenceOpen+"_ESCAPED")
	return out
}

func tokenSet(tokens []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		if t != "" {
			set[t] = struct{}{}
		}
	}
	return set
}

func overlapCoefficient(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	denom := len(a)
	if len(b) < denom {
		denom = len(b)
	}
	if denom == 0 {
		return 0
	}
	return float64(inter) / float64(denom)
}

func verifyDraftDiskIntegrity(cleanDraft string, diskContent []byte, req PromoteRequest, requireIntegrity bool) error {
	diskSHA := ComputeSHA256Hex(diskContent)
	if expectedSHA := strings.TrimSpace(req.DraftSHA256); expectedSHA != "" {
		if !constantTimeEqualHex(diskSHA, expectedSHA) {
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("draft %q content on disk modified after approval request", cleanDraft))
		}
		if req.Prompt != "" && !constantTimeEqualHex(diskSHA, ComputeSHA256Hex([]byte(req.Prompt))) {
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("draft %q content on disk does not match approved prompt", cleanDraft))
		}
		return nil
	}
	if !requireIntegrity && req.Prompt == "" {
		return nil
	}
	if req.Prompt == "" {
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("draft %q approval is missing draft_sha256 and prompt digest", cleanDraft))
	}
	if !constantTimeEqualHex(diskSHA, ComputeSHA256Hex([]byte(req.Prompt))) {
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("draft %q content on disk does not match approved prompt", cleanDraft))
	}
	return nil
}

func constantTimeEqualHex(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if len(ta) != len(tb) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ta), []byte(tb)) == 1
}

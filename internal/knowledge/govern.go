package knowledge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	approvalKindKBPromote   = store.ApprovalKindKBPromote
	overlapUpdateThreshold  = 0.45
	overlapTopK             = 5
	overlapBodySnippetRunes = 400
	defaultOverlapJSON      = "[]"
	overlapSuggestUpdate    = "update_existing"
	overlapSuggestRelated   = "related"
	defaultActorOperator    = "cli-operator"
	compactFenceOpenMarker  = "<<<XTWIN_UNTRUSTED_DATA"
	compactFenceCloseMarker = "XTWIN_UNTRUSTED_DATA>>>"
)

var (
	rePEMPrivateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reGitLabPAT          = regexp.MustCompile(`glpat-[A-Za-z0-9_-]{8,}`)
	reURLUserInfoSecret  = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]*):([^/\s@]+)@`)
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

// PromoteRequest carries parameters for verifying or promoting a governed draft note.
type PromoteRequest struct {
	ApprovalID        string
	TargetFingerprint string
	ActorID           string
	VaultID           string
	DraftID           string
	DraftRelPath      string
	TargetRelPath     string
	DraftSHA256       string
	Prompt            string
	AllowOverwrite    bool
}

// PromoteResult captures the outcome of promoting a draft note to published_dir.
type PromoteResult struct {
	DraftID        string          `json:"draft_id"`
	ApprovalID     string          `json:"approval_id,omitempty"`
	VaultID        string          `json:"vault_id"`
	DraftRelPath   string          `json:"draft_rel_path"`
	TargetRelPath  string          `json:"target_rel_path"`
	Status         string          `json:"status"`
	RewrittenFiles int             `json:"rewritten_files"`
	Ref            string          `json:"ref,omitempty"`
	Mode           string          `json:"mode,omitempty"`
	DeepLink       string          `json:"deep_link,omitempty"`
	Writeback      WritebackResult `json:"writeback"`
}

// ArchiveResult captures the outcome of marking a knowledge note archived.
type ArchiveResult struct {
	VaultID   string          `json:"vault_id"`
	RelPath   string          `json:"rel_path"`
	Status    string          `json:"status"`
	Ref       string          `json:"ref,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	DeepLink  string          `json:"deep_link,omitempty"`
	Writeback WritebackResult `json:"writeback"`
}

// SupersedeResult captures the outcome of superseding an old note with a replacement note.
type SupersedeResult struct {
	VaultID        string          `json:"vault_id"`
	OldRelPath     string          `json:"old_rel_path"`
	NewRelPath     string          `json:"new_rel_path"`
	Status         string          `json:"status"`
	SupersededBy   string          `json:"superseded_by"`
	RewrittenFiles int             `json:"rewritten_files"`
	Ref            string          `json:"ref,omitempty"`
	Mode           string          `json:"mode,omitempty"`
	DeepLink       string          `json:"deep_link,omitempty"`
	Writeback      WritebackResult `json:"writeback"`
}

// IndexResult summarizes compact _index.md catalog generation for a vault.
type IndexResult struct {
	VaultID      string          `json:"vault_id"`
	IndexRelPath string          `json:"index_rel_path"`
	EntryCount   int             `json:"entry_count"`
	Ref          string          `json:"ref,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	Writeback    WritebackResult `json:"writeback"`
}

// GovernStore defines the persistence contract required by Governor for draft lifecycle,
// approval gate creation, and audit logging.
type GovernStore interface {
	store.KBDraftStore
	store.ApprovalStore
	store.AuditStore
}

// Governor implements governed draft capture, approval-gated promotion, global WikiLink rewriting, and archival.
type Governor struct {
	cfg          config.KnowledgeConfig
	store        GovernStore
	searcher     *Searcher
	syncer       *Syncer
	vaults       map[string]VaultProvider
	vaultConfigs map[string]config.VaultConfig
	vaultOrder   []string
}

// NewGovernor constructs a Governor wired with store, searcher, syncer, and configured vaults.
func NewGovernor(cfg config.KnowledgeConfig, st GovernStore, searcher *Searcher, syncer *Syncer, vaults ...VaultProvider) *Governor {
	if store.IsNil(st) {
		st = nil
	}
	vaultMap := make(map[string]VaultProvider, len(vaults))
	order := make([]string, 0, len(vaults))
	for _, v := range vaults {
		if v == nil {
			continue
		}
		id := strings.TrimSpace(v.ID())
		if id == "" {
			continue
		}
		if _, exists := vaultMap[id]; !exists {
			order = append(order, id)
		}
		vaultMap[id] = v
	}
	cfgMap := make(map[string]config.VaultConfig, len(cfg.Vaults))
	for _, vc := range cfg.Vaults {
		nvc := normalizeVaultConfig(vc)
		if nvc.ID != "" {
			cfgMap[nvc.ID] = nvc
		}
	}
	return &Governor{
		cfg:          cfg,
		store:        st,
		searcher:     searcher,
		syncer:       syncer,
		vaults:       vaultMap,
		vaultConfigs: cfgMap,
		vaultOrder:   order,
	}
}

// ProposeDraft redacts secrets, checks lexical overlap without polluting telemetry, writes only to drafts_dir,
// persists a kb_drafts row, and creates a pending kb_promote approval with deterministic target_fingerprint.
func (g *Governor) ProposeDraft(ctx context.Context, req DraftProposeRequest) (DraftProposeResult, error) {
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

	draftsDir, publishedDir, err := resolveVaultDirs(vCfg)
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

	targetRelPath, err := resolveDraftTargetRelPath(req.TargetRelPath, draftRelPath, draftsDir, publishedDir)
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

	payload := store.ApprovalPayload{
		TaskID: draft.ID,
		Repo:   vault.ID(),
		Prompt: string(rawBytes),
		Metadata: map[string]string{
			store.ApprovalMetaDraftID:       draft.ID,
			store.ApprovalMetaVaultID:       vault.ID(),
			store.ApprovalMetaDraftRelPath:  draftRelPath,
			store.ApprovalMetaTargetRelPath: targetRelPath,
			store.ApprovalMetaDraftSHA256:   draftSHA256,
		},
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

// VerifyDraft verifies draft existence, status, target confinement, and disk SHA-256 before approval state transition.
func (g *Governor) VerifyDraft(ctx context.Context, req PromoteRequest) error {
	if g == nil {
		return errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}

	vaultID := strings.TrimSpace(req.VaultID)
	draftRelPath := strings.TrimSpace(req.DraftRelPath)
	targetRelPath := strings.TrimSpace(req.TargetRelPath)

	if g.store != nil && strings.TrimSpace(req.DraftID) != "" {
		draft, err := g.store.GetKBDraft(ctx, req.DraftID)
		if err != nil {
			if errors.Is(err, errcode.ErrTaskNotFound) {
				return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			return err
		}
		if draft.Status != store.KBDraftStatusPendingReview {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft %s has status %q and cannot be promoted", draft.ID, draft.Status))
		}
		vaultID = nonEmptyStr(vaultID, draft.VaultID)
		draftRelPath = nonEmptyStr(draftRelPath, draft.DraftRelPath)
		targetRelPath = nonEmptyStr(targetRelPath, draft.TargetRelPath)
	}

	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, publishedDir, err := resolveVaultDirs(vCfg)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	cleanDraft, err := NormalizeRelPath(draftRelPath)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if valErr := validateReadableRelPath(cleanDraft, false); valErr != nil {
		return errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
	}
	effectiveTarget := nonEmptyStr(targetRelPath, path.Join(publishedDir, path.Base(cleanDraft)))
	resolvedTarget, valErr := validatePromoteTargetRelPath(effectiveTarget, draftsDir, publishedDir)
	if valErr != nil {
		return errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
	}

	vf, err := vault.ReadFile(ctx, cleanDraft)
	if err != nil {
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft file %q is missing or unreadable", cleanDraft)).Wrap(err)
	}

	if err := verifyDraftDiskIntegrity(cleanDraft, vf.Content, req, true); err != nil {
		return err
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

// PromoteDraft atomically promotes a pending draft from drafts_dir to published_dir, updates frontmatter losslessly,
// rewrites affected [[wikilink]] references outside fenced code blocks and inline code, updates kb_drafts, and refreshes the index.
func (g *Governor) PromoteDraft(ctx context.Context, req PromoteRequest) (PromoteResult, error) {
	if g == nil || g.store == nil {
		return PromoteResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}

	var draft store.KBDraft
	if strings.TrimSpace(req.DraftID) != "" {
		loaded, err := g.store.GetKBDraft(ctx, req.DraftID)
		if err != nil {
			if errors.Is(err, errcode.ErrTaskNotFound) {
				return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			return PromoteResult{}, err
		}
		draft = loaded
		if draft.Status != store.KBDraftStatusPendingReview {
			return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft %s has status %q and cannot be promoted", draft.ID, draft.Status))
		}
	}

	vaultID := nonEmptyStr(req.VaultID, draft.VaultID)
	draftRelRaw := nonEmptyStr(req.DraftRelPath, draft.DraftRelPath)
	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, publishedDir, err := resolveVaultDirs(vCfg)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	draftRelPath, err := NormalizeRelPath(draftRelRaw)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if valErr := validateReadableRelPath(draftRelPath, false); valErr != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
	}

	targetRaw := nonEmptyStr(req.TargetRelPath, draft.TargetRelPath)
	if targetRaw == "" {
		targetRaw = path.Join(publishedDir, path.Base(draftRelPath))
	}
	targetRelPath, err := validatePromoteTargetRelPath(targetRaw, draftsDir, publishedDir)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	if _, statErr := vault.ReadFile(ctx, targetRelPath); statErr == nil && !req.AllowOverwrite {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists in published_dir", targetRelPath))
	} else if statErr != nil && !errors.Is(statErr, errcode.ErrTaskNotFound) {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("failed inspecting target path %q", targetRelPath)).Wrap(statErr)
	}

	vf, err := vault.ReadFile(ctx, draftRelPath)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft file %q not found", draftRelPath)).Wrap(err)
	}
	requireIntegrity := strings.TrimSpace(req.ApprovalID) != "" || strings.TrimSpace(draft.ApprovalID) != ""
	if err := verifyDraftDiskIntegrity(draftRelPath, vf.Content, req, requireIntegrity); err != nil {
		return PromoteResult{}, err
	}

	updatedDraftBytes, err := UpdateFrontmatter(vf.Content, map[string]any{
		FMKeyStatus:       store.KBStatusPublished,
		FMKeyCurationTier: store.KBTierPublished,
	})
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg("invalid draft YAML frontmatter").Wrap(err)
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return PromoteResult{}, err
	}

	oldRelStem := trimMarkdownExtension(draftRelPath)
	newRelStem := trimMarkdownExtension(targetRelPath)
	oldBaseStem := path.Base(oldRelStem)
	newBaseStem := path.Base(newRelStem)

	stemMatches := 0
	for _, f := range files {
		if strings.EqualFold(filenameStem(f.RelPath), oldBaseStem) {
			stemMatches++
		}
	}
	uniqueOldStem := stemMatches <= 1

	selfContent, selfChanged := RewriteWikiLinks(string(updatedDraftBytes), oldRelStem, newRelStem)
	selfStemChanged := false
	if uniqueOldStem && !strings.EqualFold(oldBaseStem, newBaseStem) {
		selfContent, selfStemChanged = RewriteWikiLinks(selfContent, oldBaseStem, newRelStem)
	}
	if selfChanged || selfStemChanged {
		updatedDraftBytes = []byte(selfContent)
	}

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	muts := []VaultMutation{
		{
			Kind:        MutationRename,
			RelPath:     draftRelPath,
			NewRelPath:  targetRelPath,
			Content:     updatedDraftBytes,
			Reason:      "kb.promote",
			Author:      actor,
			NoOverwrite: !req.AllowOverwrite,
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
		rewritten, ch1 := RewriteWikiLinks(string(other.Content), oldRelStem, newRelStem)
		ch2 := false
		if uniqueOldStem && !strings.EqualFold(oldBaseStem, newBaseStem) {
			rewritten, ch2 = RewriteWikiLinks(rewritten, oldBaseStem, newRelStem)
		}
		if ch1 || ch2 {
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

	wb, err := vault.ApplyMutations(ctx, muts)
	if err != nil {
		return PromoteResult{}, err
	}

	if draft.ID != "" {
		if _, updErr := g.store.UpdateKBDraft(ctx, draft.ID, store.KBDraftStatusPromoted, targetRelPath, req.ApprovalID, actor); updErr != nil {
			return PromoteResult{}, updErr
		}
	}

	if g.syncer != nil {
		if _, syncErr := g.syncer.SyncVault(ctx, vault, false); syncErr != nil {
			logger.Warn(ctx, "fail-open kb index refresh failed after promote",
				zap.String("vault_id", vault.ID()),
				zap.String("target_rel_path", targetRelPath),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}

	return PromoteResult{
		DraftID:        draft.ID,
		ApprovalID:     nonEmptyStr(req.ApprovalID, draft.ApprovalID),
		VaultID:        vault.ID(),
		DraftRelPath:   draftRelPath,
		TargetRelPath:  targetRelPath,
		Status:         store.KBDraftStatusPromoted,
		RewrittenFiles: rewrittenFiles,
		Ref:            wb.Ref,
		Mode:           wb.Mode,
		DeepLink:       vault.DeepLink(targetRelPath),
		Writeback:      wb,
	}, nil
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

	stemMatches := 0
	for _, f := range files {
		if strings.EqualFold(filenameStem(f.RelPath), oldBaseStem) {
			stemMatches++
		}
	}
	uniqueOldStem := stemMatches <= 1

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
		rewritten, ch1 := RewriteWikiLinks(string(other.Content), oldRelStem, newRelStem)
		ch2 := false
		if uniqueOldStem && !strings.EqualFold(oldBaseStem, newBaseStem) {
			rewritten, ch2 = RewriteWikiLinks(rewritten, oldBaseStem, newRelStem)
		}
		ch3 := false
		if oldTitle != "" && !strings.EqualFold(oldTitle, newBaseStem) && !strings.EqualFold(oldTitle, newRelStem) {
			rewritten, ch3 = RewriteWikiLinks(rewritten, oldTitle, newRelStem)
		}
		if ch1 || ch2 || ch3 {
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

// CurateFromResolvedTask creates a secret-redacted candidate knowledge draft in drafts_dir from a resolved task
// without auto-publishing.
func (g *Governor) CurateFromResolvedTask(ctx context.Context, task store.Task, resolutionSummary string) (DraftProposeResult, error) {
	if g == nil || g.store == nil {
		return DraftProposeResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}
	cleanTitle := strings.TrimSpace(sanitizeDraftText(task.Title))
	if cleanTitle == "" {
		cleanTitle = fmt.Sprintf("Task Resolution %s", strings.TrimSpace(task.ID))
	}
	cleanSummary := strings.TrimSpace(sanitizeDraftText(resolutionSummary))
	shortSummary := firstSentence(cleanSummary, 140)
	if shortSummary == "" {
		shortSummary = fmt.Sprintf("Candidate runbook note captured from resolved task %s.", strings.TrimSpace(task.ID))
	}

	var tags []string
	if ag := strings.TrimSpace(sanitizeDraftText(task.AgentName)); ag != "" {
		tags = append(tags, ag)
	}
	if repo := strings.TrimSpace(sanitizeDraftText(task.Repo)); repo != "" {
		tags = append(tags, repo)
	}
	tags = append(tags, "auto-curated")

	var body strings.Builder
	body.WriteString("## Source Task\n\n")
	if strings.TrimSpace(task.ID) != "" {
		fmt.Fprintf(&body, "- **Task ID**: `%s`\n", sanitizeDraftText(task.ID))
	}
	if strings.TrimSpace(task.AgentName) != "" {
		fmt.Fprintf(&body, "- **Agent**: `%s`\n", sanitizeDraftText(task.AgentName))
	}
	if strings.TrimSpace(task.Repo) != "" {
		fmt.Fprintf(&body, "- **Repository**: `%s`\n", sanitizeDraftText(task.Repo))
	}
	if strings.TrimSpace(task.PRURL) != "" {
		fmt.Fprintf(&body, "- **PR**: %s\n", sanitizeDraftText(task.PRURL))
	}
	body.WriteString("\n## Resolution Summary\n\n")
	if cleanSummary != "" {
		body.WriteString(cleanSummary)
		body.WriteByte('\n')
	} else {
		body.WriteString("Task resolved; review and enrich concrete root-cause details before promoting.\n")
	}

	return g.ProposeDraft(ctx, DraftProposeRequest{
		Title:        cleanTitle,
		Summary:      shortSummary,
		Tags:         tags,
		MarkdownBody: body.String(),
		CreatedBy:    "task-curator",
	})
}

func (g *Governor) resolveVault(rawVaultID string) (VaultProvider, config.VaultConfig, error) {
	id := strings.TrimSpace(rawVaultID)
	if id == "" {
		if len(g.vaultOrder) == 1 {
			id = g.vaultOrder[0]
		} else if _, ok := g.vaults[defaultVaultID]; ok {
			id = defaultVaultID
		} else {
			return nil, config.VaultConfig{}, errcode.ErrParamInvalid.WithMsg("vault_id is required when multiple vaults are configured")
		}
	}
	v, ok := g.vaults[id]
	if !ok || v == nil {
		return nil, config.VaultConfig{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown knowledge vault %q", id))
	}
	vCfg, ok := g.vaultConfigs[id]
	if !ok {
		vCfg = normalizeVaultConfig(config.VaultConfig{ID: id})
	}
	return v, vCfg, nil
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

func resolveVaultDirs(vCfg config.VaultConfig) (draftsDir, publishedDir string, err error) {
	draftsDir, err = NormalizeRelPath(nonEmptyStr(vCfg.DraftsDir, defaultDraftsDir))
	if err != nil || hasHiddenDotSegment(draftsDir, true) {
		return "", "", errcode.ErrConfigInvalid.WithMsg("invalid vault drafts_dir")
	}
	publishedDir, err = NormalizeRelPath(nonEmptyStr(vCfg.PublishedDir, defaultPublishedDir))
	if err != nil || hasHiddenDotSegment(publishedDir, true) {
		return "", "", errcode.ErrConfigInvalid.WithMsg("invalid vault published_dir")
	}
	return draftsDir, publishedDir, nil
}

func resolveDraftTargetRelPath(rawTarget, draftRelPath, draftsDir, publishedDir string) (string, error) {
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
	return validatePromoteTargetRelPath(norm, draftsDir, publishedDir)
}

func validatePromoteTargetRelPath(rawTarget, draftsDir, publishedDir string) (string, error) {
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
	if !isPathInsideDir(norm, publishedDir) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q must be inside published_dir %q", norm, publishedDir))
	}
	if draftsDir != publishedDir && isPathInsideDir(norm, draftsDir) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %q cannot point inside drafts_dir %q", norm, draftsDir))
	}
	return norm, nil
}

func isPathInsideDir(cleanRel, cleanDir string) bool {
	if cleanDir == "" || cleanDir == "." {
		return true
	}
	return cleanRel == cleanDir || strings.HasPrefix(cleanRel, cleanDir+"/")
}

func sanitizeDraftText(raw string) string {
	if raw == "" {
		return ""
	}
	out := logger.RedactSecrets(raw)
	out = rePEMPrivateKeyBlock.ReplaceAllString(out, "[REDACTED_PRIVATE_KEY]")
	out = reGitLabPAT.ReplaceAllString(out, "glpat-***")
	out = reURLUserInfoSecret.ReplaceAllString(out, "${1}:***@")
	out = strings.ReplaceAll(out, compactFenceCloseMarker, "XTWIN_UNTRUSTED_DATA_ESCAPED>>>")
	out = strings.ReplaceAll(out, compactFenceOpenMarker, "<<<XTWIN_UNTRUSTED_DATA_ESCAPED")
	if !utf8.ValidString(out) {
		out = strings.ToValidUTF8(out, "")
	}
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

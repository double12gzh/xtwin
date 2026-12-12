package knowledge

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	approvalKindKBPromote = store.ApprovalKindKBPromote
	defaultActorOperator  = "cli-operator"
)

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
	SelectedOption    string
	ArchiveMode       string
	KBDir             string
	RunbooksDir       string
	PluginsDir        string
	TargetSkill       string
	TargetRefFile     string
}

// PromoteResult captures the outcome of promoting a draft note to published_dir or an archival target.
type PromoteResult struct {
	DraftID        string          `json:"draft_id"`
	ApprovalID     string          `json:"approval_id,omitempty"`
	VaultID        string          `json:"vault_id"`
	DraftRelPath   string          `json:"draft_rel_path"`
	TargetRelPath  string          `json:"target_rel_path"`
	Status         string          `json:"status"`
	ArchiveMode    string          `json:"archive_mode,omitempty"`
	TargetSkill    string          `json:"target_skill,omitempty"`
	SkillRefPath   string          `json:"skill_ref_path,omitempty"`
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
	pluginsDir   string
	kbDir        string
	runbooksDir  string
	runbookLLM   RunbookLLMCompleter
}

// SetPluginsDir configures the workspace L1 plugins directory used for skills_fts overlap detection
// and incremental references/<topic>.md archival updates.
func (g *Governor) SetPluginsDir(dir string) {
	if g == nil {
		return
	}
	g.pluginsDir = strings.TrimSpace(dir)
}

// SetArchiveDirs overrides the default 3-way archival vault directories ("01-Project-Knowledge" and "02-Runbooks").
func (g *Governor) SetArchiveDirs(kbDir, runbooksDir string) {
	if g == nil {
		return
	}
	if s := strings.TrimSpace(kbDir); s != "" {
		g.kbDir = s
	}
	if s := strings.TrimSpace(runbooksDir); s != "" {
		g.runbooksDir = s
	}
}

// SetRunbookCompleter attaches an optional Data-Only LLM completer for 5-section SRE Runbook distillation.
func (g *Governor) SetRunbookCompleter(fn RunbookLLMCompleter) {
	if g == nil {
		return
	}
	g.runbookLLM = fn
}

func (g *Governor) effectiveKBDir() string {
	if g != nil && strings.TrimSpace(g.kbDir) != "" {
		return strings.TrimSpace(g.kbDir)
	}
	return DefaultArchiveKBDir
}

func (g *Governor) effectiveRunbooksDir() string {
	if g != nil && strings.TrimSpace(g.runbooksDir) != "" {
		return strings.TrimSpace(g.runbooksDir)
	}
	return DefaultArchiveRunbooksDir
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

// PromoteDraft atomically promotes a pending draft from drafts_dir to published_dir, updates frontmatter losslessly,
// rewrites affected [[wikilink]] references outside fenced code blocks and inline code, updates kb_drafts, and refreshes the index.
func (g *Governor) PromoteDraft(ctx context.Context, req PromoteRequest) (PromoteResult, error) {
	if g == nil || g.store == nil {
		return PromoteResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}

	var draft store.KBDraft
	if strings.TrimSpace(req.DraftID) != "" {
		loaded, err := g.loadPendingDraft(ctx, req.DraftID)
		if err != nil {
			return PromoteResult{}, err
		}
		draft = loaded
	}

	vaultID := nonEmptyStr(req.VaultID, draft.VaultID)
	draftRelRaw := nonEmptyStr(req.DraftRelPath, draft.DraftRelPath)
	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	draftsDir, publishedDir, allowedPublishedDirs, err := resolveVaultDirs(vCfg)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	mode, modeOK := ResolveArchiveOption(req.SelectedOption, req.ArchiveMode)
	if !modeOK {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("unsupported archival option %q", nonEmptyStr(req.SelectedOption, req.ArchiveMode)))
	}

	draftRelPath, err := NormalizeRelPath(draftRelRaw)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}
	if valErr := validateReadableRelPath(draftRelPath, false); valErr != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
	}

	targetRaw := nonEmptyStr(req.TargetRelPath, draft.TargetRelPath)
	if mode == "" {
		effective := nonEmptyStr(targetRaw, path.Join(publishedDir, path.Base(draftRelPath)))
		if _, valErr := validatePromoteTargetRelPath(effective, draftsDir, allowedPublishedDirs); valErr != nil {
			return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
		}
	}

	vf, err := vault.ReadFile(ctx, draftRelPath)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("draft file %q not found", draftRelPath)).Wrap(err)
	}
	requireIntegrity := strings.TrimSpace(req.ApprovalID) != "" || strings.TrimSpace(draft.ApprovalID) != ""
	if err := verifyDraftDiskIntegrity(draftRelPath, vf.Content, req, requireIntegrity); err != nil {
		return PromoteResult{}, err
	}

	if mode == ArchiveModeSkillReference {
		return g.promoteDraftToSkillReference(ctx, vault, draft, draftRelPath, vf, req)
	}

	targetRelPath, err := g.resolvePromoteVaultTarget(mode, draftRelPath, targetRaw, draftsDir, publishedDir, allowedPublishedDirs, vf.Content, req)
	if err != nil {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
	}

	if _, statErr := vault.ReadFile(ctx, targetRelPath); statErr == nil && !req.AllowOverwrite {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists in vault", targetRelPath))
	} else if statErr != nil && !errors.Is(statErr, errcode.ErrTaskNotFound) {
		return PromoteResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("failed inspecting target path %q", targetRelPath)).Wrap(statErr)
	}

	updatedDraftBytes, err := buildPromotedDraftContent(ctx, mode, vf.Content, g.runbookLLM)
	if err != nil {
		return PromoteResult{}, err
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return PromoteResult{}, err
	}

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	muts, rewrittenFiles := collectPromoteWikiLinkMutations(ctx, vault, files, draftRelPath, targetRelPath, actor, updatedDraftBytes, req.AllowOverwrite)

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
		ArchiveMode:    mode,
		RewrittenFiles: rewrittenFiles,
		Ref:            wb.Ref,
		Mode:           wb.Mode,
		DeepLink:       vault.DeepLink(targetRelPath),
		Writeback:      wb,
	}, nil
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

func resolveVaultDirs(vCfg config.VaultConfig) (draftsDir, publishedDir string, allowedPublishedDirs []string, err error) {
	draftsDir, err = NormalizeRelPath(nonEmptyStr(vCfg.DraftsDir, defaultDraftsDir))
	if err != nil || hasHiddenDotSegment(draftsDir, true) {
		return "", "", nil, errcode.ErrConfigInvalid.WithMsg("invalid vault drafts_dir")
	}
	publishedDir, err = NormalizeRelPath(nonEmptyStr(vCfg.PublishedDir, defaultPublishedDir))
	if err != nil || hasHiddenDotSegment(publishedDir, true) {
		return "", "", nil, errcode.ErrConfigInvalid.WithMsg("invalid vault published_dir")
	}
	allowedPublishedDirs = []string{publishedDir}
	seen := map[string]struct{}{publishedDir: {}}
	for _, rawDir := range vCfg.PublishedDirs {
		if strings.TrimSpace(rawDir) == "" {
			continue
		}
		normDir, normErr := NormalizeRelPath(rawDir)
		if normErr != nil || hasHiddenDotSegment(normDir, true) {
			return "", "", nil, errcode.ErrConfigInvalid.WithMsg("invalid vault published_dirs")
		}
		if _, dup := seen[normDir]; dup {
			continue
		}
		seen[normDir] = struct{}{}
		allowedPublishedDirs = append(allowedPublishedDirs, normDir)
	}
	return draftsDir, publishedDir, allowedPublishedDirs, nil
}

func isPathInsideAnyDir(cleanRel string, dirs []string) bool {
	for _, dir := range dirs {
		if isPathInsideDir(cleanRel, dir) {
			return true
		}
	}
	return false
}

func isPathInsideDir(cleanRel, cleanDir string) bool {
	if cleanDir == "" || cleanDir == "." {
		return true
	}
	return cleanRel == cleanDir || strings.HasPrefix(cleanRel, cleanDir+"/")
}

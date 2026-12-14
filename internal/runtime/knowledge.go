package runtime

import (
	"context"
	"net/url"
	"strings"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const errMsgKnowledgeGovernorMissing = "knowledge governor is not configured"

type kernelKBPromoterAdapter struct {
	gov        *knowledge.Governor
	pluginsDir string
}

func (a *kernelKBPromoterAdapter) toKnowledgePromoteRequest(req kernel.KBPromoteRequest) knowledge.PromoteRequest {
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" && a != nil {
		pluginsDir = a.pluginsDir
	}
	return knowledge.PromoteRequest{
		ApprovalID:        req.ApprovalID,
		TargetFingerprint: req.TargetFingerprint,
		ActorID:           req.ActorID,
		VaultID:           req.VaultID,
		DraftID:           req.DraftID,
		DraftRelPath:      req.DraftRelPath,
		TargetRelPath:     req.TargetRelPath,
		DraftSHA256:       req.DraftSHA256,
		Prompt:            req.Prompt,
		AllowOverwrite:    req.AllowOverwrite,
		SelectedOption:    req.SelectedOption,
		ArchiveMode:       req.ArchiveMode,
		KBDir:             req.KBDir,
		RunbooksDir:       req.RunbooksDir,
		PluginsDir:        pluginsDir,
		TargetSkill:       req.TargetSkill,
		TargetRefFile:     req.TargetRefFile,
	}
}

func (a *kernelKBPromoterAdapter) VerifyDraft(ctx context.Context, req kernel.KBPromoteRequest) error {
	if a == nil || a.gov == nil {
		return errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	return a.gov.VerifyDraft(ctx, a.toKnowledgePromoteRequest(req))
}

func (a *kernelKBPromoterAdapter) Promote(ctx context.Context, req kernel.KBPromoteRequest) (kernel.KBPromoteResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBPromoteResult{}, errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	res, err := a.gov.PromoteDraft(ctx, a.toKnowledgePromoteRequest(req))
	if err != nil {
		return kernel.KBPromoteResult{}, err
	}
	return kernel.KBPromoteResult{
		DraftID:        res.DraftID,
		VaultID:        res.VaultID,
		DraftRelPath:   res.DraftRelPath,
		TargetRelPath:  res.TargetRelPath,
		Status:         res.Status,
		ArchiveMode:    res.ArchiveMode,
		TargetSkill:    res.TargetSkill,
		SkillRefPath:   res.SkillRefPath,
		RewrittenFiles: res.RewrittenFiles,
		Ref:            res.Ref,
		Mode:           res.Mode,
		DeepLink:       res.DeepLink,
	}, nil
}

type kernelKBDraftProposerAdapter struct {
	gov *knowledge.Governor
}

func (a *kernelKBDraftProposerAdapter) ProposeDraft(ctx context.Context, req kernel.KBDraftProposeRequest) (kernel.KBDraftProposeResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBDraftProposeResult{}, errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	res, err := a.gov.ProposeDraft(ctx, knowledge.DraftProposeRequest{
		Title:        req.Title,
		MarkdownBody: req.MarkdownBody,
		Tags:         req.Tags,
		CreatedBy:    req.CreatedBy,
	})
	if err != nil {
		return kernel.KBDraftProposeResult{}, err
	}
	return kernel.KBDraftProposeResult{
		DraftID:       res.DraftID,
		VaultID:       res.VaultID,
		DraftRelPath:  res.DraftRelPath,
		TargetRelPath: res.TargetRelPath,
		ApprovalID:    res.ApprovalID,
		Status:        res.Status,
		OverlapCount:  len(res.Overlap),
	}, nil
}

func (a *kernelKBDraftProposerAdapter) ProposeSkillDraft(ctx context.Context, req kernel.KBSkillDraftRequest) (kernel.KBSkillDraftResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBSkillDraftResult{}, errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	res, err := a.gov.ProposeSkillDraft(ctx, knowledge.SkillDraftRequest{
		SkillName:     req.SkillName,
		Title:         req.Title,
		Body:          req.Body,
		ReferenceFile: req.ReferenceFile,
		Actor:         req.Actor,
		SourceTaskID:  req.SourceTaskID,
		SourceRef:     req.SourceRef,
	})
	if err != nil {
		return kernel.KBSkillDraftResult{}, err
	}
	return kernel.KBSkillDraftResult{
		ApprovalID: res.ApprovalID,
		TargetPath: res.TargetPath,
	}, nil
}

type kernelKBGraduatorAdapter struct {
	gov        *knowledge.Governor
	pluginsDir string
}

func (a *kernelKBGraduatorAdapter) toKnowledgeGraduateRequest(req kernel.KBGraduateRequest) knowledge.ExecuteGraduateRequest {
	pluginsDir := strings.TrimSpace(req.PluginsDir)
	if pluginsDir == "" && a != nil {
		pluginsDir = a.pluginsDir
	}
	return knowledge.ExecuteGraduateRequest{
		ApprovalID:     req.ApprovalID,
		VaultID:        req.VaultID,
		NoteID:         req.NoteID,
		RelPath:        req.RelPath,
		NoteSHA256:     req.NoteSHA256,
		PackSlug:       req.PackSlug,
		PluginsDir:     pluginsDir,
		PromptFallback: req.Prompt,
		ActorID:        req.ActorID,
		AllowOverwrite: req.AllowOverwrite,
		SelectedOption: req.SelectedOption,
		ArchiveMode:    req.ArchiveMode,
		KBDir:          req.KBDir,
		RunbooksDir:    req.RunbooksDir,
		TargetSkill:    req.TargetSkill,
		TargetRefFile:  req.TargetRefFile,
	}
}

func (a *kernelKBGraduatorAdapter) VerifyGraduation(ctx context.Context, req kernel.KBGraduateRequest) error {
	if a == nil || a.gov == nil {
		return errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	return a.gov.VerifyGraduation(ctx, a.toKnowledgeGraduateRequest(req))
}

func (a *kernelKBGraduatorAdapter) Graduate(ctx context.Context, req kernel.KBGraduateRequest) (kernel.KBGraduateResult, error) {
	if a == nil || a.gov == nil {
		return kernel.KBGraduateResult{}, errcode.ErrConfigInvalid.WithMsg(errMsgKnowledgeGovernorMissing)
	}
	res, err := a.gov.ExecuteGraduation(ctx, a.toKnowledgeGraduateRequest(req))
	if err != nil {
		return kernel.KBGraduateResult{}, err
	}
	return kernel.KBGraduateResult{
		VaultID:      res.VaultID,
		NoteID:       res.NoteID,
		RelPath:      res.RelPath,
		ArchiveMode:  res.ArchiveMode,
		PackSlug:     res.PackSlug,
		PackDir:      res.PackDir,
		ManifestPath: res.ManifestPath,
		SkillPath:    res.SkillPath,
		TargetPath:   res.TargetPath,
		DeepLink:     res.DeepLink,
	}, nil
}

type kernelEffectExecutor struct {
	runner *execrt.EffectRunner
}

func (e *kernelEffectExecutor) RunEffect(
	ctx context.Context,
	kind, idempotencyKey string,
	payload any,
	fn func(context.Context) (string, error),
) (string, bool, error) {
	out, err := e.runner.Run(ctx, kind, idempotencyKey, payload, fn)
	return out.ResultJSON, out.Cached, err
}

// BuildGitVaultOptions constructs knowledge GitVaultOptions wired with Outbox idempotency and Forge resolution.
func BuildGitVaultOptions(cfg *config.Config, st store.Repository) []knowledge.GitVaultOption {
	var opts []knowledge.GitVaultOption
	if !store.IsNil(st) {
		opts = append(opts,
			knowledge.WithGitStore(st),
			knowledge.WithGitEffectExecutor(&kernelEffectExecutor{runner: execrt.NewEffectRunner(st)}),
		)
	}
	if cfg != nil {
		if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
			opts = append(opts, knowledge.WithGitDataDir(dataDir))
		}
		opts = append(opts, knowledge.WithGitForgeResolver(func(vCfg config.VaultConfig) (sdk.Forge, string, string, error) {
			repoCfg, ok := resolveVaultRepoConfig(cfg, vCfg)
			if !ok {
				return nil, "", "", nil
			}
			fg, err := forge.ForRepo(repoCfg)
			if err != nil {
				return nil, "", "", err
			}
			return fg, repoCfg.Owner, repoCfg.Repo, nil
		}))
	}
	return opts
}

func resolveVaultRepoConfig(cfg *config.Config, vCfg config.VaultConfig) (config.RepoConfig, bool) {
	if cfg == nil || len(cfg.Repos) == 0 {
		return config.RepoConfig{}, false
	}
	if _, repoCfg, ok := cfg.ResolveRepo(vCfg.ID); ok {
		return repoCfg, true
	}
	owner, repo := parseGitRemoteOwnerRepo(vCfg.GitRemoteURL)
	if owner == "" || repo == "" {
		return config.RepoConfig{}, false
	}
	for _, r := range cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(r.Owner), owner) && strings.EqualFold(strings.TrimSpace(r.Repo), repo) {
			return r, true
		}
	}
	if _, repoCfg, ok := cfg.ResolveRepo(repo); ok {
		return repoCfg, true
	}
	return config.RepoConfig{}, false
}

func parseGitRemoteOwnerRepo(rawURL string) (owner, repo string) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", ""
	}
	var cleanPath string
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		if strings.EqualFold(u.Scheme, "file") || u.Host == "" {
			return "", ""
		}
		cleanPath = u.Path
	} else if atIdx := strings.IndexByte(trimmed, '@'); atIdx >= 0 {
		if colonIdx := strings.IndexByte(trimmed[atIdx+1:], ':'); colonIdx >= 0 {
			cleanPath = trimmed[atIdx+1+colonIdx+1:]
		}
	}
	cleanPath = strings.Trim(strings.TrimSuffix(strings.TrimSpace(cleanPath), ".git"), "/")
	if cleanPath == "" {
		return "", ""
	}
	slashIdx := strings.LastIndexByte(cleanPath, '/')
	if slashIdx <= 0 || slashIdx == len(cleanPath)-1 {
		return "", ""
	}
	return cleanPath[:slashIdx], cleanPath[slashIdx+1:]
}

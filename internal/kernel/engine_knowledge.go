package kernel

import "context"

// KnowledgeRetriever retrieves bounded, formatted knowledge context for Pre-Dispatch prompt injection.
type KnowledgeRetriever interface {
	RetrieveForDispatch(ctx context.Context, query string, topK, maxChars int, includeCuratedDrafts bool) (string, error)
}

// KBPromoteRequest captures the verified approval target parameters for promoting a knowledge draft.
type KBPromoteRequest struct {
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

// KBPromoteResult summarizes the outcome of promoting a governed knowledge draft.
type KBPromoteResult struct {
	DraftID        string `json:"draft_id"`
	VaultID        string `json:"vault_id"`
	DraftRelPath   string `json:"draft_rel_path"`
	TargetRelPath  string `json:"target_rel_path"`
	Status         string `json:"status"`
	ArchiveMode    string `json:"archive_mode,omitempty"`
	TargetSkill    string `json:"target_skill,omitempty"`
	SkillRefPath   string `json:"skill_ref_path,omitempty"`
	RewrittenFiles int    `json:"rewritten_files"`
	Ref            string `json:"ref,omitempty"`
	Mode           string `json:"mode,omitempty"`
	DeepLink       string `json:"deep_link,omitempty"`
}

// KBPromoter verifies and executes kb_promote approvals without importing internal/knowledge.
type KBPromoter interface {
	VerifyDraft(ctx context.Context, req KBPromoteRequest) error
	Promote(ctx context.Context, req KBPromoteRequest) (KBPromoteResult, error)
}

// KBDraftProposeRequest carries parameters for deterministic zero-token knowledge draft capture (e.g. /remember).
type KBDraftProposeRequest struct {
	Title        string
	MarkdownBody string
	CreatedBy    string
	Tags         []string
}

// KBDraftProposeResult summarizes a newly proposed knowledge draft awaiting kb_promote approval.
type KBDraftProposeResult struct {
	DraftID       string `json:"draft_id"`
	VaultID       string `json:"vault_id"`
	DraftRelPath  string `json:"draft_rel_path"`
	TargetRelPath string `json:"target_rel_path,omitempty"`
	ApprovalID    string `json:"approval_id,omitempty"`
	Status        string `json:"status"`
	OverlapCount  int    `json:"overlap_count,omitempty"`
}

// KBDraftProposer creates governed knowledge drafts without importing internal/knowledge.
type KBDraftProposer interface {
	ProposeDraft(ctx context.Context, req KBDraftProposeRequest) (KBDraftProposeResult, error)
}

// KBSkillDraftRequest captures parameters for queuing a direct skill draft approval.
type KBSkillDraftRequest struct {
	SkillName     string
	Title         string
	Body          string
	ReferenceFile string
	Actor         string
	SourceTaskID  string
	SourceRef     string
}

// KBSkillDraftResult summarizes a queued direct skill draft approval.
type KBSkillDraftResult struct {
	ApprovalID string `json:"approval_id"`
	TargetPath string `json:"target_path"`
}

// KBSkillDraftProposer optionally supports direct skill draft proposals on task close.
type KBSkillDraftProposer interface {
	ProposeSkillDraft(ctx context.Context, req KBSkillDraftRequest) (KBSkillDraftResult, error)
}

// KBGraduateRequest carries verified approval target parameters for graduating a knowledge note to an L1 SKILL.md pack or 3-way archival destination.
type KBGraduateRequest struct {
	ApprovalID     string
	ActorID        string
	VaultID        string
	NoteID         string
	RelPath        string
	NoteSHA256     string
	PackSlug       string
	PluginsDir     string
	Prompt         string
	AllowOverwrite bool
	SelectedOption string
	ArchiveMode    string
	KBDir          string
	RunbooksDir    string
	TargetSkill    string
	TargetRefFile  string
}

// KBGraduateResult summarizes the L1 declarative plugin pack or 3-way archival destination created by a kb_graduate approval.
type KBGraduateResult struct {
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

// KBGraduator verifies and executes kb_graduate approvals without importing internal/knowledge.
type KBGraduator interface {
	VerifyGraduation(ctx context.Context, req KBGraduateRequest) error
	Graduate(ctx context.Context, req KBGraduateRequest) (KBGraduateResult, error)
}

// SetKBDraftProposer attaches an optional governed knowledge draft proposer to Engine (for /remember).
func (e *Engine) SetKBDraftProposer(p KBDraftProposer) {
	if e == nil {
		return
	}
	e.knowledge.mu.Lock()
	e.knowledge.proposer = p
	e.knowledge.mu.Unlock()
}

// SetKBGraduator attaches an optional governed knowledge L1 skill graduator to Engine.
func (e *Engine) SetKBGraduator(g KBGraduator) {
	if e == nil {
		return
	}
	e.knowledge.mu.Lock()
	e.knowledge.graduator = g
	e.knowledge.mu.Unlock()
}

// SetKBPromoter attaches an optional governed knowledge draft promoter to Engine.
func (e *Engine) SetKBPromoter(p KBPromoter) {
	if e == nil {
		return
	}
	e.knowledge.mu.Lock()
	e.knowledge.promoter = p
	e.knowledge.mu.Unlock()
}

// SetKnowledgeRetriever attaches an optional Pre-Dispatch knowledge retriever to Engine.
func (e *Engine) SetKnowledgeRetriever(kr KnowledgeRetriever) {
	if e == nil {
		return
	}
	e.knowledge.mu.Lock()
	e.knowledge.retriever = kr
	e.knowledge.mu.Unlock()
}

func (e *Engine) getKBDraftProposer() KBDraftProposer {
	if e == nil {
		return nil
	}
	e.knowledge.mu.RLock()
	p := e.knowledge.proposer
	e.knowledge.mu.RUnlock()
	return p
}

func (e *Engine) getKBGraduator() KBGraduator {
	if e == nil {
		return nil
	}
	e.knowledge.mu.RLock()
	g := e.knowledge.graduator
	e.knowledge.mu.RUnlock()
	return g
}

func (e *Engine) getKBPromoter() KBPromoter {
	if e == nil {
		return nil
	}
	e.knowledge.mu.RLock()
	p := e.knowledge.promoter
	e.knowledge.mu.RUnlock()
	return p
}

func (e *Engine) knowledgeRetriever() KnowledgeRetriever {
	if e == nil {
		return nil
	}
	e.knowledge.mu.RLock()
	kr := e.knowledge.retriever
	e.knowledge.mu.RUnlock()
	return kr
}

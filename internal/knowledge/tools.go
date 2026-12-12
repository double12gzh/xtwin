package knowledge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	toolServerKB           = "kb"
	toolNameKBSearch       = "kb__search"
	toolNameKBRead         = "kb__read"
	toolNameKBProposeDraft = "kb__propose_draft"

	defaultVaultID          = "default"
	defaultDraftsDir        = "00-Drafts"
	defaultPublishedDir     = "01-Notes"
	defaultReadLimitLines   = 200
	maxReadLimitLines       = 500
	maxReadOutputRunes      = 14000
	defaultInjectMaxChars   = 2400
	schemaTypeObject        = "object"
	schemaTypeString        = "string"
	schemaTypeInteger       = "integer"
	schemaTypeBoolean       = "boolean"
	schemaTypeArray         = "array"
	errMsgKnowledgeDisabled = "knowledge tools are disabled"
)

// DraftProposeRequest captures arguments for creating a governed knowledge draft via kb__propose_draft.
type DraftProposeRequest struct {
	VaultID       string   `json:"vault_id,omitempty"`
	Title         string   `json:"title"`
	Tags          []string `json:"tags,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	MarkdownBody  string   `json:"markdown_body"`
	TargetRelPath string   `json:"target_rel_path,omitempty"`
	CreatedBy     string   `json:"created_by,omitempty"`
}

// DraftProposeResult captures the draft metadata returned by kb__propose_draft.
type DraftProposeResult struct {
	DraftID       string             `json:"draft_id"`
	VaultID       string             `json:"vault_id"`
	DraftRelPath  string             `json:"draft_rel_path"`
	TargetRelPath string             `json:"target_rel_path,omitempty"`
	ApprovalID    string             `json:"approval_id,omitempty"`
	Status        string             `json:"status"`
	Overlap       []OverlapCandidate `json:"overlap,omitempty"`
}

// DraftProposer overrides or extends draft creation (used by governed kb_promote workflows).
type DraftProposer func(ctx context.Context, req DraftProposeRequest) (DraftProposeResult, error)

// NewVaultProvider constructs a VaultProvider for vCfg (supporting local and git modes),
// rejecting unsupported modes cleanly.
func NewVaultProvider(vCfg config.VaultConfig, opts ...GitVaultOption) (VaultProvider, error) {
	mode := strings.ToLower(strings.TrimSpace(vCfg.Mode))
	switch mode {
	case "", config.VaultModeLocal:
		return NewLocalVault(vCfg)
	case config.VaultModeGit:
		return NewGitVault(vCfg, opts...)
	default:
		return nil, errcode.ErrConfigInvalid.
			WithMsg(fmt.Sprintf("knowledge vault %q mode %q is not supported (expected %q or %q)", vCfg.ID, vCfg.Mode, config.VaultModeLocal, config.VaultModeGit)).
			WithHint("set knowledge.vaults[].mode to 'local' or 'git'")
	}
}

// BuildLocalVaults constructs configured local VaultProviders and normalized VaultConfig map.
// When cfg.Enabled is false it returns empty slices without error. Non-local vault modes are rejected with ErrConfigInvalid.
func BuildLocalVaults(cfg config.KnowledgeConfig) ([]VaultProvider, map[string]config.VaultConfig, error) {
	cfgMap := make(map[string]config.VaultConfig)
	if !cfg.Enabled {
		return nil, cfgMap, nil
	}
	vaults := make([]VaultProvider, 0, len(cfg.Vaults))
	for _, rawVCfg := range cfg.Vaults {
		vCfg := normalizeVaultConfig(rawVCfg)
		if vCfg.Mode != config.VaultModeLocal {
			return nil, nil, errcode.ErrConfigInvalid.
				WithMsg(fmt.Sprintf("knowledge vault %q mode %q is not supported yet (only %q is supported)", vCfg.ID, rawVCfg.Mode, config.VaultModeLocal)).
				WithHint("set knowledge.vaults[].mode to 'local'")
		}
		v, err := NewLocalVault(vCfg)
		if err != nil {
			return nil, nil, err
		}
		vaults = append(vaults, v)
		cfgMap[v.ID()] = vCfg
	}
	return vaults, cfgMap, nil
}

// BuildVaults constructs all configured VaultProviders (local and git modes) and returns the normalized VaultConfig map.
// When cfg.Enabled is false it returns empty slices without error.
func BuildVaults(cfg config.KnowledgeConfig, opts ...GitVaultOption) ([]VaultProvider, map[string]config.VaultConfig, error) {
	cfgMap := make(map[string]config.VaultConfig)
	if !cfg.Enabled {
		return nil, cfgMap, nil
	}
	vaults := make([]VaultProvider, 0, len(cfg.Vaults))
	for _, rawVCfg := range cfg.Vaults {
		vCfg := normalizeVaultConfig(rawVCfg)
		v, err := NewVaultProvider(vCfg, opts...)
		if err != nil {
			return nil, nil, err
		}
		vaults = append(vaults, v)
		cfgMap[v.ID()] = vCfg
	}
	return vaults, cfgMap, nil
}

// NewConfiguredSearcher constructs a Searcher wired with vaults and an optional Fail-Open Embedder.
func NewConfiguredSearcher(st store.KnowledgeStore, cfg config.KnowledgeConfig, vaults ...VaultProvider) *Searcher {
	opts := make([]SearchOption, 0, 2)
	if len(vaults) > 0 {
		opts = append(opts, WithVaults(vaults...))
	}
	if cfg.Embedding.Enabled {
		opts = append(opts, WithEmbedderClient(NewEmbedder(cfg.Embedding, st)))
	}
	return NewSearcher(st, opts...)
}

// ToolProvider implements sdk.ToolProvider exposing kb__search, kb__read, and kb__propose_draft.
// It never exposes destructive direct-publish tools (kb__write, kb__overwrite, or kb__delete).
type ToolProvider struct {
	cfg           config.KnowledgeConfig
	store         store.KnowledgeStore
	searcher      *Searcher
	vaults        map[string]VaultProvider
	vaultConfigs  map[string]config.VaultConfig
	vaultOrder    []string
	mu            sync.RWMutex
	draftProposer DraftProposer
}

// NewToolProvider constructs a knowledge sdk.ToolProvider backed by cfg, st, searcher, and vaults.
func NewToolProvider(cfg config.KnowledgeConfig, st store.KnowledgeStore, searcher *Searcher, vaults ...VaultProvider) *ToolProvider {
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
	return &ToolProvider{
		cfg:          cfg,
		store:        st,
		searcher:     searcher,
		vaults:       vaultMap,
		vaultConfigs: cfgMap,
		vaultOrder:   order,
	}
}

// SetDraftProposer attaches an optional governed draft proposer hook for kb__propose_draft.
func (p *ToolProvider) SetDraftProposer(fn DraftProposer) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.draftProposer = fn
	p.mu.Unlock()
}

// ListTools returns kb__propose_draft, kb__read, and kb__search when knowledge is enabled and vaults exist.
func (p *ToolProvider) ListTools(ctx context.Context) ([]sdk.ToolDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if p == nil || !p.cfg.Enabled || len(p.vaultOrder) == 0 {
		return nil, nil
	}
	defs := []sdk.ToolDefinition{
		{
			Server:        toolServerKB,
			Name:          "propose_draft",
			QualifiedName: toolNameKBProposeDraft,
			Description:   "Propose a new knowledge draft note into the vault drafts directory for human review (never writes directly to published notes).",
			InputSchema: map[string]any{
				"type": schemaTypeObject,
				"properties": map[string]any{
					"title": map[string]any{
						"type":        schemaTypeString,
						"description": "Concise title for the proposed knowledge note.",
					},
					"markdown_body": map[string]any{
						"type":        schemaTypeString,
						"description": "Markdown body content for the proposed draft.",
					},
					"tags": map[string]any{
						"type":        schemaTypeArray,
						"items":       map[string]any{"type": schemaTypeString},
						"description": "Optional topic tags.",
					},
					"summary": map[string]any{
						"type":        schemaTypeString,
						"description": "Optional one-line summary of the knowledge note.",
					},
					"vault_id": map[string]any{
						"type":        schemaTypeString,
						"description": "Optional target vault ID (defaults when a single vault is configured).",
					},
					"target_rel_path": map[string]any{
						"type":        schemaTypeString,
						"description": "Optional suggested published relative path upon human approval.",
					},
				},
				"required": []string{"title", "markdown_body"},
			},
		},
		{
			Server:        toolServerKB,
			Name:          "read",
			QualifiedName: toolNameKBRead,
			Description:   "Read a Markdown note inside the sandboxed knowledge vault using 1-based line pagination.",
			InputSchema: map[string]any{
				"type": schemaTypeObject,
				"properties": map[string]any{
					"rel_path": map[string]any{
						"type":        schemaTypeString,
						"description": "Vault-relative path of the Markdown note (e.g. 01-Notes/runbook.md).",
					},
					"vault_id": map[string]any{
						"type":        schemaTypeString,
						"description": "Optional vault ID (required when multiple vaults are configured).",
					},
					"offset_line": map[string]any{
						"type":        schemaTypeInteger,
						"description": "1-based starting line number (default 1).",
					},
					"limit_lines": map[string]any{
						"type":        schemaTypeInteger,
						"description": "Maximum number of lines to return (default 200, max 500).",
					},
				},
				"required": []string{"rel_path"},
			},
		},
		{
			Server:        toolServerKB,
			Name:          "search",
			QualifiedName: toolNameKBSearch,
			Description:   "Search workspace knowledge vaults using hybrid full-text, exact identifier, and optional semantic retrieval.",
			InputSchema: map[string]any{
				"type": schemaTypeObject,
				"properties": map[string]any{
					"query": map[string]any{
						"type":        schemaTypeString,
						"description": "Search query keywords, error code, path, or natural language question.",
					},
					"vault_id": map[string]any{
						"type":        schemaTypeString,
						"description": "Optional vault ID filter.",
					},
					"top_k": map[string]any{
						"type":        schemaTypeInteger,
						"description": "Maximum number of hits to return (default 5, max 50).",
					},
					"tags": map[string]any{
						"type":        schemaTypeArray,
						"items":       map[string]any{"type": schemaTypeString},
						"description": "Optional tag filter.",
					},
					"include_drafts": map[string]any{
						"type":        schemaTypeBoolean,
						"description": "Whether to include unverified draft notes in search results.",
					},
				},
				"required": []string{"query"},
			},
		},
	}
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].QualifiedName < defs[j].QualifiedName
	})
	return defs, nil
}

// CallTool executes kb__search, kb__read, or kb__propose_draft with JSON arguments.
func (p *ToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || !p.cfg.Enabled || len(p.vaultOrder) == 0 {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(errMsgKnowledgeDisabled)
	}
	switch qualifiedName {
	case toolNameKBSearch:
		return p.callSearch(ctx, argsJSON)
	case toolNameKBRead:
		return p.callRead(ctx, argsJSON)
	case toolNameKBProposeDraft:
		return p.callProposeDraft(ctx, argsJSON)
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown knowledge tool %q", qualifiedName))
	}
}

// Health returns health reports for configured vaults, or nil when knowledge is disabled.
func (p *ToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	if p == nil || !p.cfg.Enabled || len(p.vaultOrder) == 0 {
		return nil
	}
	reports := make([]sdk.HealthReport, 0, len(p.vaultOrder))
	for _, id := range p.vaultOrder {
		if v, ok := p.vaults[id]; ok && v != nil {
			reports = append(reports, v.Health(ctx))
		}
	}
	return reports
}

// Close releases any resources held by ToolProvider.
func (p *ToolProvider) Close() error {
	return nil
}

func (p *ToolProvider) callSearch(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	if p.searcher == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge searcher is not configured")
	}
	var args struct {
		Query         string   `json:"query"`
		VaultID       string   `json:"vault_id"`
		TopK          int      `json:"top_k"`
		Tags          []string `json:"tags"`
		IncludeDrafts bool     `json:"include_drafts"`
	}
	if err := decodeToolArgs(argsJSON, &args); err != nil {
		return sdk.ToolCallResult{}, err
	}
	if strings.TrimSpace(guard.SanitizeInvisibleUnicode(args.Query)) == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("query is required")
	}
	if vID := strings.TrimSpace(args.VaultID); vID != "" {
		if _, ok := p.vaults[vID]; !ok {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown knowledge vault %q", vID))
		}
	}

	res, err := p.searcher.Search(ctx, SearchRequest{
		Query:           args.Query,
		VaultID:         strings.TrimSpace(args.VaultID),
		TopK:            args.TopK,
		Tags:            args.Tags,
		IncludeDrafts:   args.IncludeDrafts,
		TelemetrySource: store.KBTelemetrySourceTool,
	})
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	content, err := encodeToolJSON(res)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return sdk.ToolCallResult{Content: content}, nil
}

func (p *ToolProvider) callRead(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var args struct {
		RelPath    string `json:"rel_path"`
		VaultID    string `json:"vault_id"`
		OffsetLine int    `json:"offset_line"`
		LimitLines int    `json:"limit_lines"`
	}
	if err := decodeToolArgs(argsJSON, &args); err != nil {
		return sdk.ToolCallResult{}, err
	}
	if strings.TrimSpace(args.RelPath) == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("rel_path is required")
	}
	cleanRel, err := NormalizeRelPath(args.RelPath)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	if err := validateReadableRelPath(cleanRel, true); err != nil {
		return sdk.ToolCallResult{}, err
	}

	vault, _, err := p.resolveVault(args.VaultID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	vf, err := vault.ReadFile(ctx, cleanRel)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}

	offsetLine := args.OffsetLine
	if offsetLine <= 0 {
		offsetLine = 1
	}
	limitLines := args.LimitLines
	if limitLines <= 0 {
		limitLines = defaultReadLimitLines
	}
	if limitLines > maxReadLimitLines {
		limitLines = maxReadLimitLines
	}

	lines := splitNormalizedLines(string(vf.Content))
	totalLines := len(lines)
	startIdx := offsetLine - 1
	var (
		sliced  []string
		hasMore bool
	)
	if startIdx < totalLines {
		endIdx := startIdx + limitLines
		if endIdx > totalLines {
			endIdx = totalLines
		}
		sliced = lines[startIdx:endIdx]
		hasMore = endIdx < totalLines
	}

	body := guard.SanitizeInvisibleUnicode(strings.Join(sliced, "\n"))
	truncated := false
	if utf8.RuneCountInString(body) > maxReadOutputRunes {
		body = truncateRunes(body, maxReadOutputRunes) + "\n...[truncated]"
		truncated = true
	}

	out := map[string]any{
		"vault_id":       vault.ID(),
		"rel_path":       vf.RelPath,
		"deep_link":      vault.DeepLink(vf.RelPath),
		"offset_line":    offsetLine,
		"limit_lines":    limitLines,
		"total_lines":    totalLines,
		"returned_lines": len(sliced),
		"has_more":       hasMore,
		"truncated":      truncated,
		"content":        body,
	}
	content, err := encodeToolJSON(out)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return sdk.ToolCallResult{Content: content}, nil
}

func (p *ToolProvider) callProposeDraft(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var req DraftProposeRequest
	if err := decodeToolArgs(argsJSON, &req); err != nil {
		return sdk.ToolCallResult{}, err
	}
	if strings.TrimSpace(req.Title) == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("title is required")
	}
	if strings.TrimSpace(req.MarkdownBody) == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("markdown_body is required")
	}

	vault, vCfg, err := p.resolveVault(req.VaultID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	req.VaultID = vault.ID()
	if strings.TrimSpace(req.CreatedBy) == "" {
		req.CreatedBy = toolNameKBProposeDraft
	}

	p.mu.RLock()
	proposer := p.draftProposer
	p.mu.RUnlock()
	if proposer != nil {
		res, propErr := proposer(ctx, req)
		if propErr != nil {
			return sdk.ToolCallResult{}, propErr
		}
		content, encErr := encodeToolJSON(res)
		if encErr != nil {
			return sdk.ToolCallResult{}, encErr
		}
		return sdk.ToolCallResult{Content: content}, nil
	}

	redactedTitle := strings.TrimSpace(sanitizeDraftText(req.Title))
	if redactedTitle == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("title is required")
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

	var targetRelPath string
	if trimmedTarget := strings.TrimSpace(req.TargetRelPath); trimmedTarget != "" {
		normTarget, normErr := NormalizeRelPath(trimmedTarget)
		if normErr != nil {
			return sdk.ToolCallResult{}, normErr
		}
		targetRelPath = normTarget
	}

	draftsDir, err := NormalizeRelPath(nonEmptyStr(vCfg.DraftsDir, defaultDraftsDir))
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("invalid vault drafts_dir").Wrap(err)
	}
	slug := slugifyFilename(redactedTitle)
	draftRelPath := path.Join(draftsDir, fmt.Sprintf("%s-%s.md", slug, shortRandomHex(4)))
	if _, normErr := NormalizeRelPath(draftRelPath); normErr != nil {
		return sdk.ToolCallResult{}, normErr
	}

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
		return sdk.ToolCallResult{}, err
	}
	rawBytes, err := doc.Render()
	if err != nil {
		return sdk.ToolCallResult{}, err
	}

	if _, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: draftRelPath,
			Content: rawBytes,
			Reason:  "kb__propose_draft",
			Author:  req.CreatedBy,
		},
	}); err != nil {
		return sdk.ToolCallResult{}, err
	}

	draftID := ""
	status := store.KBDraftStatusPendingReview
	if p.store != nil {
		inserted, insErr := p.store.InsertKBDraft(ctx, store.KBDraft{
			VaultID:       vault.ID(),
			DraftRelPath:  draftRelPath,
			TargetRelPath: targetRelPath,
			Status:        store.KBDraftStatusPendingReview,
			CreatedBy:     req.CreatedBy,
		})
		if insErr != nil {
			return sdk.ToolCallResult{}, insErr
		}
		draftID = inserted.ID
		status = inserted.Status
	}

	res := DraftProposeResult{
		DraftID:       draftID,
		VaultID:       vault.ID(),
		DraftRelPath:  draftRelPath,
		TargetRelPath: targetRelPath,
		Status:        status,
	}
	content, err := encodeToolJSON(res)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return sdk.ToolCallResult{Content: content}, nil
}

func (p *ToolProvider) resolveVault(rawVaultID string) (VaultProvider, config.VaultConfig, error) {
	id := strings.TrimSpace(rawVaultID)
	if id == "" {
		if len(p.vaultOrder) == 1 {
			id = p.vaultOrder[0]
		} else if _, ok := p.vaults[defaultVaultID]; ok {
			id = defaultVaultID
		} else {
			return nil, config.VaultConfig{}, errcode.ErrParamInvalid.WithMsg("vault_id is required when multiple vaults are configured")
		}
	}
	v, ok := p.vaults[id]
	if !ok || v == nil {
		return nil, config.VaultConfig{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown knowledge vault %q", id))
	}
	vCfg, ok := p.vaultConfigs[id]
	if !ok {
		vCfg = normalizeVaultConfig(config.VaultConfig{ID: id})
	}
	return v, vCfg, nil
}

// PreDispatchRetriever adapts Searcher for Fail-Open, bounded Pre-Dispatch KB prompt injection.
// It satisfies kernel.KnowledgeRetriever using pure standard-library types to avoid package cycles.
type PreDispatchRetriever struct {
	searcher *Searcher
	store    store.KnowledgeStore
}

// NewPreDispatchRetriever constructs a PreDispatchRetriever backed by searcher and optional telemetry store.
func NewPreDispatchRetriever(searcher *Searcher, st store.KnowledgeStore) *PreDispatchRetriever {
	if store.IsNil(st) {
		st = nil
	}
	return &PreDispatchRetriever{
		searcher: searcher,
		store:    st,
	}
}

// RetrieveForDispatch searches topK hits (respecting includeCuratedDrafts), formats snippets within maxChars
// runes, and records kb_telemetry (source='inject') only for hits actually included in the returned block.
func (r *PreDispatchRetriever) RetrieveForDispatch(ctx context.Context, query string, topK, maxChars int, includeCuratedDrafts bool) (string, error) {
	if r == nil || r.searcher == nil {
		return "", nil
	}
	trimmed := strings.TrimSpace(guard.SanitizeInvisibleUnicode(query))
	if trimmed == "" || !hasLetterOrDigit(trimmed) {
		return "", nil
	}
	if maxChars <= 0 {
		maxChars = defaultInjectMaxChars
	}

	res, err := r.searcher.Search(ctx, SearchRequest{
		Query:                trimmed,
		TopK:                 topK,
		ExcludeCuratedDrafts: !includeCuratedDrafts,
		SkipTelemetry:        true,
	})
	if err != nil {
		return "", err
	}
	if len(res.Hits) == 0 {
		return "", nil
	}

	var (
		b         strings.Builder
		usedRunes int
	)
	includedHits := make([]SearchHit, 0, len(res.Hits))
	for idx, h := range res.Hits {
		entry := formatInjectHit(idx+1, h)
		if entry == "" {
			continue
		}
		sep := ""
		if b.Len() > 0 {
			sep = "\n\n"
		}
		need := utf8.RuneCountInString(sep) + utf8.RuneCountInString(entry)
		if usedRunes+need > maxChars {
			if len(includedHits) == 0 && maxChars > 0 {
				truncated := truncateRunes(entry, maxChars)
				if truncated != "" {
					b.WriteString(truncated)
					includedHits = append(includedHits, h)
				}
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(entry)
		usedRunes += need
		includedHits = append(includedHits, h)
	}

	out := strings.TrimSpace(b.String())
	if out == "" || len(includedHits) == 0 {
		return "", nil
	}

	if r.store != nil {
		reqID := logger.RequestIDFromContext(ctx)
		if reqID == "" {
			reqID = logger.NewRequestID("kb")
		}
		entries := make([]store.KBTelemetryEntry, 0, len(includedHits))
		for _, h := range includedHits {
			entries = append(entries, store.KBTelemetryEntry{
				RequestID: reqID,
				VaultID:   h.VaultID,
				RelPath:   h.RelPath,
				Score:     h.Score,
				Source:    store.KBTelemetrySourceInject,
			})
		}
		if telErr := r.store.RecordKBTelemetry(ctx, entries...); telErr != nil {
			logger.Warn(ctx, "fail-open pre-dispatch kb telemetry write failed",
				zap.String("error", logger.RedactSecrets(telErr.Error())),
			)
		}
	}
	return out, nil
}

func formatInjectHit(rank int, h SearchHit) string {
	var b strings.Builder
	if h.CodeDrift || h.CodeDriftBanner != "" {
		banner := strings.TrimSpace(h.CodeDriftBanner)
		if banner == "" {
			banner = CodeDriftBanner
		}
		b.WriteString(banner)
		b.WriteByte('\n')
	}
	title := strings.TrimSpace(h.Title)
	if title == "" {
		title = h.RelPath
	}
	fmt.Fprintf(&b, "[%d] %s (path: %s, status: %s", rank, title, h.RelPath, nonEmptyStr(h.Status, store.KBStatusPublished))
	if h.DraftBanner != "" {
		fmt.Fprintf(&b, ", %s", h.DraftBanner)
	}
	if h.DeepLink != "" && h.DeepLink != h.RelPath {
		fmt.Fprintf(&b, ", link: %s", h.DeepLink)
	}
	b.WriteString(")")
	snip := strings.TrimSpace(h.Snippet)
	summary := strings.Join(strings.Fields(h.Summary), " ")
	switch {
	case summary != "" && snip != "" && strings.HasPrefix(summary, snip):
		b.WriteByte('\n')
		if utf8.RuneCountInString(snip) < maxSnippetRunes {
			b.WriteString(summary)
		} else {
			b.WriteString(snip)
		}
	default:
		if summary != "" && summary != snip && !strings.Contains(snip, summary) {
			b.WriteByte('\n')
			b.WriteString(summary)
		}
		if snip != "" {
			b.WriteByte('\n')
			b.WriteString(snip)
		}
	}
	return guard.SanitizeInvisibleUnicode(b.String())
}

func decodeToolArgs(raw string, dst any) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	if err := json.Unmarshal([]byte(trimmed), dst); err != nil {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid tool arguments JSON: %v", err)).Wrap(err)
	}
	return nil
}

func encodeToolJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", errcode.ErrInternal.WithMsg("failed to encode tool response JSON").Wrap(err)
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

func splitNormalizedLines(raw string) []string {
	if raw == "" {
		return nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return nil
	}
	return strings.Split(norm, "\n")
}

func normalizeVaultConfig(vc config.VaultConfig) config.VaultConfig {
	vc.ID = strings.TrimSpace(vc.ID)
	vc.Mode = strings.ToLower(strings.TrimSpace(vc.Mode))
	if vc.Mode == "" {
		vc.Mode = config.VaultModeLocal
	}
	if strings.TrimSpace(vc.DraftsDir) == "" {
		vc.DraftsDir = defaultDraftsDir
	}
	if strings.TrimSpace(vc.PublishedDir) == "" {
		vc.PublishedDir = defaultPublishedDir
	}
	if len(vc.PublishedDirs) > 0 {
		seen := make(map[string]struct{}, len(vc.PublishedDirs))
		cleaned := make([]string, 0, len(vc.PublishedDirs))
		for _, dir := range vc.PublishedDirs {
			trimmed := strings.TrimSpace(dir)
			if trimmed == "" {
				continue
			}
			if _, dup := seen[trimmed]; dup {
				continue
			}
			seen[trimmed] = struct{}{}
			cleaned = append(cleaned, trimmed)
		}
		vc.PublishedDirs = cleaned
	}
	if strings.TrimSpace(vc.GitDefaultBranch) == "" {
		vc.GitDefaultBranch = gitDefaultBranchName
	}
	vc.GitWriteStrategy = strings.ToLower(strings.TrimSpace(vc.GitWriteStrategy))
	if vc.GitWriteStrategy == "" && vc.Mode == config.VaultModeGit {
		vc.GitWriteStrategy = config.GitWritePRBranch
	}
	return vc
}

func slugifyFilename(title string) string {
	lower := strings.ToLower(strings.TrimSpace(title))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "draft"
	}
	return slug
}

func shortRandomHex(numBytes int) string {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "0000"
	}
	return hex.EncodeToString(buf)
}

func nonEmptyStr(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

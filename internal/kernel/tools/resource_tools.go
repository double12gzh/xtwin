// Package tools provides built-in tool providers for workspace resource reading, scheduling, and task search.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameResourceReadChunk is the built-in read-only tool for inspecting archived oversized logs/payloads.
	ToolNameResourceReadChunk = "resource__read_chunk"
	toolServerResource        = "resource"
	toolActionReadChunk       = "read_chunk"

	defaultResourceChunkLimit = 2000
	maxResourceChunkLimit     = 4000
	maxResourceFileBytes      = 16 * 1024 * 1024
)

var reValidResourceID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,96}$`)

// ResourceToolProvider exposes read-only UTF-8 rune-paginated access to <DataDir>/resources/<id>.txt.
type ResourceToolProvider struct {
	dataDir string
}

// NewResourceToolProvider creates a built-in sdk.ToolProvider backed by <dataDir>/resources.
func NewResourceToolProvider(dataDir string) *ResourceToolProvider {
	return &ResourceToolProvider{dataDir: strings.TrimSpace(dataDir)}
}

// ListTools returns resource__read_chunk when DataDir is configured.
func (p *ResourceToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.dataDir == "" {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        toolServerResource,
			Name:          toolActionReadChunk,
			QualifiedName: ToolNameResourceReadChunk,
			Description:   "Read a UTF-8 character chunk from an archived workspace resource (<DataDir>/resources/<resource_id>.txt).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"resource_id": map[string]any{
						"type":        "string",
						"description": "Archived resource identifier (e.g. from resource_id=<id> in a truncated payload).",
					},
					"offset_chars": map[string]any{
						"type":        "integer",
						"description": "0-based UTF-8 character (rune) offset (default 0).",
					},
					"limit_chars": map[string]any{
						"type":        "integer",
						"description": "Maximum UTF-8 characters (runes) to read (default 2000, max 4000).",
					},
				},
				"required": []string{"resource_id"},
			},
		},
	}, nil
}

type resourceReadChunkArgs struct {
	ResourceID  string `json:"resource_id"`
	OffsetChars int    `json:"offset_chars"`
	LimitChars  int    `json:"limit_chars"`
}

type resourceReadChunkOutput struct {
	ResourceID  string `json:"resource_id"`
	Content     string `json:"content"`
	OffsetChars int    `json:"offset_chars"`
	NextOffset  int    `json:"next_offset"`
	TotalChars  int    `json:"total_chars"`
	EOF         bool   `json:"eof"`
}

// CallTool executes resource__read_chunk with strict path confinement and symlink rejection.
func (p *ResourceToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.dataDir == "" {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("workspace data_dir is not configured for resource tools")
	}
	if qualifiedName != ToolNameResourceReadChunk {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown resource tool %q", qualifiedName))
	}

	var args resourceReadChunkArgs
	if raw := strings.TrimSpace(argsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for resource__read_chunk").Wrap(err)
		}
	}

	id, err := normalizeResourceID(args.ResourceID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	if args.OffsetChars < 0 {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("offset_chars must be >= 0")
	}
	limit := args.LimitChars
	if limit <= 0 {
		limit = defaultResourceChunkLimit
	}
	if limit > maxResourceChunkLimit {
		limit = maxResourceChunkLimit
	}

	resDir := filepath.Join(p.dataDir, "resources")
	if dirInfo, statErr := os.Lstat(resDir); statErr == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return sdk.ToolCallResult{}, errcode.ErrSecurityHighRisk.WithMsg("resources directory must not be a symlink")
	}

	targetPath := filepath.Join(resDir, id+".txt")
	if filepath.Dir(targetPath) != filepath.Clean(resDir) {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid resource_id path")
	}

	fi, err := os.Lstat(targetPath)
	if os.IsNotExist(err) {
		return sdk.ToolCallResult{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("resource %q not found", id))
	}
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.WithMsg("failed inspecting resource file").Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return sdk.ToolCallResult{}, errcode.ErrSecurityHighRisk.WithMsg("resource file must be a regular non-symlink file")
	}
	if fi.Size() > maxResourceFileBytes {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("resource file exceeds maximum readable size")
	}

	f, err := os.Open(targetPath) // #nosec G304 -- Lstat-verified regular file strictly inside <DataDir>/resources
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.WithMsg("failed opening resource file").Wrap(err)
	}
	defer func() { _ = f.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(f, maxResourceFileBytes+1))
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.WithMsg("failed reading resource file").Wrap(err)
	}
	if int64(len(rawBytes)) > maxResourceFileBytes {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("resource file exceeds maximum readable size")
	}

	runes := []rune(string(rawBytes))
	total := len(runes)
	start := args.OffsetChars
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	payload := resourceReadChunkOutput{
		ResourceID:  id,
		Content:     string(runes[start:end]),
		OffsetChars: start,
		NextOffset:  end,
		TotalChars:  total,
		EOF:         end >= total,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(encoded)}, nil
}

// Health returns nil so built-in resource tools do not add noise to external MCP health checks.
func (p *ResourceToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for ResourceToolProvider.
func (p *ResourceToolProvider) Close() error {
	return nil
}

func normalizeResourceID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errcode.ErrParamInvalid.WithMsg("resource_id is required")
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, `/\`) {
		return "", errcode.ErrParamInvalid.WithMsg("resource_id contains forbidden path characters")
	}
	id := strings.TrimSuffix(trimmed, ".txt")
	if id == "" || id == "." || strings.Contains(id, "..") || !reValidResourceID.MatchString(id) {
		return "", errcode.ErrParamInvalid.WithMsg("resource_id must match ^[A-Za-z0-9._-]{1,96}$")
	}
	return id, nil
}

type builtinCompositeToolProvider struct {
	providers []sdk.ToolProvider
}

// ComposeToolProviders merges multiple sdk.ToolProvider instances (e.g. ResourceToolProvider + KB + MCP)
// without introducing a package cycle on internal/mcp.
func ComposeToolProviders(providers ...sdk.ToolProvider) sdk.ToolProvider {
	active := make([]sdk.ToolProvider, 0, len(providers))
	for _, p := range providers {
		if p != nil {
			active = append(active, p)
		}
	}
	if len(active) == 0 {
		return nil
	}
	if len(active) == 1 {
		return active[0]
	}
	return &builtinCompositeToolProvider{providers: active}
}

func (c *builtinCompositeToolProvider) ListTools(ctx context.Context) ([]sdk.ToolDefinition, error) {
	seen := make(map[string]sdk.ToolDefinition)
	var firstErr error
	anyOK := false
	for _, p := range c.providers {
		defs, err := p.ListTools(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		anyOK = true
		for _, d := range defs {
			if _, exists := seen[d.QualifiedName]; !exists {
				seen[d.QualifiedName] = d
			}
		}
	}
	if !anyOK && firstErr != nil {
		return nil, firstErr
	}
	out := make([]sdk.ToolDefinition, 0, len(seen))
	for _, d := range seen {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].QualifiedName < out[j].QualifiedName })
	return out, nil
}

func (c *builtinCompositeToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	for _, p := range c.providers {
		defs, err := p.ListTools(ctx)
		if err == nil {
			for _, d := range defs {
				if d.QualifiedName == qualifiedName {
					return p.CallTool(ctx, qualifiedName, argsJSON)
				}
			}
		}
	}
	var lastErr error
	for _, p := range c.providers {
		res, err := p.CallTool(ctx, qualifiedName, argsJSON)
		if err == nil {
			return res, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return sdk.ToolCallResult{}, lastErr
	}
	return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown tool %q", qualifiedName))
}

func (c *builtinCompositeToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	var out []sdk.HealthReport
	for _, p := range c.providers {
		out = append(out, p.Health(ctx)...)
	}
	return out
}

func (c *builtinCompositeToolProvider) Close() error {
	var firstErr error
	for _, p := range c.providers {
		if err := p.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	intrinsicToolResourceReadChunk  = "resource__read_chunk"
	intrinsicToolSkillReadReference = "skill__read_reference"
)

type toolMatcher struct {
	allowAll bool
	exact    map[string]struct{}
	prefixes []string
}

func compileToolMatcher(allowlist []string) toolMatcher {
	norm := make([]string, 0, len(allowlist))
	for _, raw := range allowlist {
		if pat := strings.TrimSpace(raw); pat != "" {
			norm = append(norm, pat)
		}
	}
	if len(norm) == 0 {
		return toolMatcher{}
	}

	var m toolMatcher
	for _, pat := range norm {
		if pat == "*" {
			m.allowAll = true
			continue
		}
		if strings.HasSuffix(pat, "__*") && len(pat) > len("__*") {
			m.prefixes = append(m.prefixes, strings.TrimSuffix(pat, "*"))
			continue
		}
		if m.exact == nil {
			m.exact = make(map[string]struct{}, len(norm)+2)
		}
		m.exact[pat] = struct{}{}
	}
	if !m.allowAll {
		if m.exact == nil {
			m.exact = make(map[string]struct{}, 2)
		}
		m.exact[intrinsicToolResourceReadChunk] = struct{}{}
		m.exact[intrinsicToolSkillReadReference] = struct{}{}
	}
	return m
}

func (m toolMatcher) isEmpty() bool {
	return !m.allowAll && len(m.exact) == 0 && len(m.prefixes) == 0
}

func (m toolMatcher) allows(qualifiedName string) bool {
	if qualifiedName == "" || strings.TrimSpace(qualifiedName) == "" {
		return false
	}
	if m.allowAll {
		return true
	}
	if _, ok := m.exact[qualifiedName]; ok {
		return true
	}
	for _, p := range m.prefixes {
		if len(qualifiedName) > len(p) && strings.HasPrefix(qualifiedName, p) {
			return true
		}
	}
	return false
}

type scopedToolProvider struct {
	base    sdk.ToolProvider
	matcher toolMatcher
}

// ScopeToolProvider wraps base so ListTools and CallTool strictly enforce an agent's tools allowlist.
// When base is nil or allowlist is nil (omitted in config.yaml), base is returned unchanged.
// An explicit empty slice ([]string{}) blocks all tool discovery and execution.
func ScopeToolProvider(base sdk.ToolProvider, allowlist []string) sdk.ToolProvider {
	if base == nil || allowlist == nil {
		return base
	}
	return &scopedToolProvider{
		base:    base,
		matcher: compileToolMatcher(allowlist),
	}
}

func (s *scopedToolProvider) ListTools(ctx context.Context) ([]sdk.ToolDefinition, error) {
	if s.matcher.isEmpty() {
		return nil, nil
	}
	listed, err := s.base.ListTools(ctx)
	if err != nil {
		return nil, err
	}
	filtered := make([]sdk.ToolDefinition, 0, len(listed))
	for _, def := range listed {
		if s.matcher.allows(def.QualifiedName) {
			filtered = append(filtered, def)
		}
	}
	return filtered, nil
}

func (s *scopedToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if !s.matcher.allows(qualifiedName) {
		return sdk.ToolCallResult{}, errcode.ErrUnauthorized.WithMsg(
			fmt.Sprintf("tool %q is not permitted by agent tools allowlist", qualifiedName),
		)
	}
	return s.base.CallTool(ctx, qualifiedName, argsJSON)
}

func (s *scopedToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	return s.base.Health(ctx)
}

func (s *scopedToolProvider) Close() error {
	return s.base.Close()
}

// FilterToolDefinitions filters preloaded tool definitions against allowlist.
// When allowlist is nil, defs is returned unchanged.
func FilterToolDefinitions(defs []sdk.ToolDefinition, allowlist []string) []sdk.ToolDefinition {
	if allowlist == nil || len(defs) == 0 {
		return defs
	}
	matcher := compileToolMatcher(allowlist)
	if matcher.isEmpty() {
		return nil
	}
	filtered := make([]sdk.ToolDefinition, 0, len(defs))
	for _, def := range defs {
		if matcher.allows(def.QualifiedName) {
			filtered = append(filtered, def)
		}
	}
	return filtered
}

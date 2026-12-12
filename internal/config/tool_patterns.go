package config

import (
	"regexp"
	"sort"
	"strings"
)

var reMCPPrefixUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// MatchToolPattern reports whether qualifiedName matches pattern.
// Patterns support exact tool names and wildcard globs using '*' (0+ runes) and '?' (1 rune),
// such as "node__*", "mcp__write*", or "*__delete_*".
func MatchToolPattern(pattern, qualifiedName string) bool {
	pat := strings.TrimSpace(pattern)
	name := strings.TrimSpace(qualifiedName)
	if pat == "" || name == "" {
		return false
	}
	if !strings.ContainsAny(pat, "*?") {
		return pat == name
	}
	return matchWildcardRunes([]rune(pat), []rune(name))
}

func matchWildcardRunes(pat, name []rune) bool {
	pi, ni := 0, 0
	starIdx := -1
	matchIdx := 0

	for ni < len(name) {
		switch {
		case pi < len(pat) && (pat[pi] == '?' || pat[pi] == name[ni]):
			pi++
			ni++
		case pi < len(pat) && pat[pi] == '*':
			starIdx = pi
			matchIdx = ni
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			ni = matchIdx
		default:
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

// MatchesAnyToolPattern reports whether qualifiedName matches at least one pattern in patterns.
func MatchesAnyToolPattern(patterns []string, qualifiedName string) bool {
	for _, pat := range patterns {
		if MatchToolPattern(pat, qualifiedName) {
			return true
		}
	}
	return false
}

// NormalizeMCPApprovalPattern normalizes a tool pattern declared on an MCPServerConfig
// into a qualified pattern ("<server>__<tool>") unless it already contains "__".
func NormalizeMCPApprovalPattern(serverName, rawPattern string) string {
	pat := strings.TrimSpace(rawPattern)
	if pat == "" {
		return ""
	}
	if strings.Contains(pat, "__") {
		return pat
	}
	prefix := sanitizeMCPServerName(serverName)
	if pat == "*" {
		return prefix + "__*"
	}
	return prefix + "__" + pat
}

func sanitizeMCPServerName(serverName string) string {
	s := strings.Trim(reMCPPrefixUnsafe.ReplaceAllString(strings.TrimSpace(serverName), "_"), "_")
	if s == "" {
		return "mcp"
	}
	return s
}

// EffectiveRequireApprovalTools returns the deduplicated list of qualified tool approval
// patterns configured across Executor.RequireApprovalTools, MCPServers, and the target agent.
func (c *Config) EffectiveRequireApprovalTools(agentName string) []string {
	if c == nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(pat string) {
		clean := strings.TrimSpace(pat)
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	for _, pat := range c.Executor.RequireApprovalTools {
		add(pat)
	}
	for _, sc := range c.MCPServers {
		for _, pat := range sc.RequireApprovalTools {
			add(NormalizeMCPApprovalPattern(sc.Name, pat))
		}
	}
	if ag, ok := c.lookupAgentConfig(agentName); ok {
		for _, pat := range ag.RequireApprovalTools {
			add(pat)
		}
	}
	return out
}

func (c *Config) lookupAgentConfig(agentName string) (AgentConfig, bool) {
	if c == nil || len(c.Agents) == 0 {
		return AgentConfig{}, false
	}
	trimmed := strings.TrimSpace(agentName)
	if trimmed == "" {
		return AgentConfig{}, false
	}
	if ag, ok := c.Agents[agentName]; ok {
		return ag, true
	}
	if ag, ok := c.Agents[trimmed]; ok {
		return ag, true
	}
	keys := make([]string, 0, len(c.Agents))
	for k := range c.Agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.EqualFold(strings.TrimSpace(k), trimmed) {
			return c.Agents[k], true
		}
	}
	return AgentConfig{}, false
}

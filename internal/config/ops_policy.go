package config

import (
	"regexp"
	"strings"
)

var defaultAllowedOpsEnvs = []string{"dev", "test", "uat"}
var defaultProdEnvKeywords = []string{"prod", "production", "prd"}

var reProdEnvSegment = regexp.MustCompile(`(?i)(?:^|[-_.:/])(prod|production|prd)(?:$|[-_.:/])`)

// OpsPolicyConfig configures domain-specific operational policy guardrails and vocabularies.
type OpsPolicyConfig struct {
	Enabled         bool     `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	ProdEnvKeywords []string `json:"prod_env_keywords,omitempty" yaml:"prod_env_keywords,omitempty"`
	DecisionOptions []string `json:"decision_options,omitempty" yaml:"decision_options,omitempty"`
}

// DefaultProdEnvKeywords returns the safe ASCII production environment keywords.
func DefaultProdEnvKeywords() []string {
	out := make([]string, len(defaultProdEnvKeywords))
	copy(out, defaultProdEnvKeywords)
	return out
}

// IsProductionOpsEnv reports whether env designates a production environment using
// safe ASCII defaults that must be protected against automated ops/deploy mutations.
func IsProductionOpsEnv(env string) bool {
	return IsProductionOpsEnvWithKeywords(env, nil)
}

// IsProductionOpsEnvWithKeywords reports whether env designates a production environment
// against the safe ASCII defaults plus any configured preset/policy keywords.
func IsProductionOpsEnvWithKeywords(env string, extraKeywords []string) bool {
	norm := strings.ToLower(strings.TrimSpace(env))
	if norm == "" {
		return false
	}
	switch norm {
	case "prod", "production", "prd":
		return true
	}
	if reProdEnvSegment.MatchString(norm) {
		return true
	}
	for _, rawKW := range extraKeywords {
		kw := strings.ToLower(strings.TrimSpace(rawKW))
		if kw == "" {
			continue
		}
		if norm == kw || strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

// EffectiveAllowedOpsEnvs returns normalized non-production ops environments from g.AllowedOpsEnvs,
// defaulting to ["dev", "test", "uat"] when unset and always stripping production aliases.
func (g GateConfig) EffectiveAllowedOpsEnvs() []string {
	return normalizeAllowedOpsEnvs(g.AllowedOpsEnvs, nil)
}

// EffectiveAllowedOpsEnvsWithKeywords returns normalized non-production ops environments from
// g.AllowedOpsEnvs, stripping both ASCII defaults and extraProdKeywords.
func (g GateConfig) EffectiveAllowedOpsEnvsWithKeywords(extraProdKeywords []string) []string {
	return normalizeAllowedOpsEnvs(g.AllowedOpsEnvs, extraProdKeywords)
}

func normalizeAllowedOpsEnvs(raw, extraProdKeywords []string) []string {
	if len(raw) == 0 {
		out := make([]string, len(defaultAllowedOpsEnvs))
		copy(out, defaultAllowedOpsEnvs)
		return out
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm := strings.ToLower(strings.TrimSpace(item))
		if norm == "" || IsProductionOpsEnvWithKeywords(norm, extraProdKeywords) {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// EffectiveAllowedOpsEnvs returns the route's permitted non-production ops environments,
// falling back to global GateConfig.EffectiveAllowedOpsEnvs when unset on the agent.
func (a AgentConfig) EffectiveAllowedOpsEnvs(global GateConfig) []string {
	return a.EffectiveAllowedOpsEnvsWithKeywords(global, nil)
}

// EffectiveAllowedOpsEnvsWithKeywords returns the route's permitted non-production ops environments,
// stripping both ASCII defaults and extraProdKeywords.
func (a AgentConfig) EffectiveAllowedOpsEnvsWithKeywords(global GateConfig, extraProdKeywords []string) []string {
	if len(a.AllowedOpsEnvs) > 0 {
		return normalizeAllowedOpsEnvs(a.AllowedOpsEnvs, extraProdKeywords)
	}
	return global.EffectiveAllowedOpsEnvsWithKeywords(extraProdKeywords)
}

// EffectiveProdEnvKeywords returns the merged list of ASCII default production keywords
// and configured OpsPolicy.ProdEnvKeywords.
func (c *Config) EffectiveProdEnvKeywords() []string {
	if c == nil || len(c.OpsPolicy.ProdEnvKeywords) == 0 {
		return DefaultProdEnvKeywords()
	}
	seen := make(map[string]struct{}, len(defaultProdEnvKeywords)+len(c.OpsPolicy.ProdEnvKeywords))
	out := make([]string, 0, len(defaultProdEnvKeywords)+len(c.OpsPolicy.ProdEnvKeywords))
	for _, kw := range append(DefaultProdEnvKeywords(), c.OpsPolicy.ProdEnvKeywords...) {
		norm := strings.ToLower(strings.TrimSpace(kw))
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// IsRDPolicyEnabled reports whether R&D dispatch/approval policy extensions should be mounted.
func (c *Config) IsRDPolicyEnabled() bool {
	if c == nil {
		return false
	}
	if c.OpsPolicy.Enabled {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(c.Preset), "rd-team") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(c.Preset), PresetSolo) {
		return false
	}
	if len(c.OpsPolicy.ProdEnvKeywords) > 0 || len(c.OpsPolicy.DecisionOptions) > 0 ||
		len(c.Repos) > 0 || len(c.Gate.AllowedOpsEnvs) > 0 {
		return true
	}
	for _, ag := range c.Agents {
		if len(ag.CodeFixAllowlist) > 0 || len(ag.AllowedOpsEnvs) > 0 || len(ag.GroupEnvMap) > 0 {
			return true
		}
	}
	return false
}

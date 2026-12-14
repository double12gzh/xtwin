package config

import (
	"strings"
	"time"
)

// Knowledge vault mode and Git write strategy constants.
const (
	VaultModeLocal = "local"
	VaultModeGit   = "git"

	GitWritePRBranch   = "pr_branch"
	GitWriteDirectPush = "direct_push"
	GitWriteReadonly   = "readonly"
)

// VaultConfig configures one Markdown/Obsidian or Git-backed knowledge vault.
type VaultConfig struct {
	ID                string   `json:"id" yaml:"id"`
	Mode              string   `json:"mode" yaml:"mode"` // local | git
	RootPath          string   `json:"root_path,omitempty" yaml:"root_path,omitempty"`
	ObsidianVaultName string   `json:"obsidian_vault_name,omitempty" yaml:"obsidian_vault_name,omitempty"`
	DraftsDir         string   `json:"drafts_dir,omitempty" yaml:"drafts_dir,omitempty"`
	PublishedDir      string   `json:"published_dir,omitempty" yaml:"published_dir,omitempty"`
	PublishedDirs     []string `json:"published_dirs,omitempty" yaml:"published_dirs,omitempty"`
	GitRemoteURL      string   `json:"git_remote_url,omitempty" yaml:"git_remote_url,omitempty"`
	GitDefaultBranch  string   `json:"git_default_branch,omitempty" yaml:"git_default_branch,omitempty"`
	GitWriteStrategy  string   `json:"git_write_strategy,omitempty" yaml:"git_write_strategy,omitempty"` // pr_branch | direct_push | readonly
}

// KnowledgeInjectConfig controls Pre-Dispatch knowledge context injection.
type KnowledgeInjectConfig struct {
	Enabled              *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	TopK                 int   `json:"top_k,omitempty" yaml:"top_k,omitempty"`
	MaxChars             int   `json:"max_chars,omitempty" yaml:"max_chars,omitempty"`
	IncludeCuratedDrafts bool  `json:"include_curated_drafts,omitempty" yaml:"include_curated_drafts,omitempty"`
}

// IsEnabled reports whether Pre-Dispatch knowledge injection is enabled when KnowledgeConfig.Enabled is true (defaults to true).
func (k KnowledgeInjectConfig) IsEnabled() bool {
	return k.Enabled == nil || *k.Enabled
}

// EmbeddingConfig configures optional dense vector embeddings for hybrid retrieval (Fail-Open).
type EmbeddingConfig struct {
	Enabled   bool   `json:"enabled" yaml:"enabled"`
	BaseURL   string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Model     string `json:"model,omitempty" yaml:"model,omitempty"`
	Timeout   string `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// TimeoutDuration parses EmbeddingConfig.Timeout with a 5s fallback.
func (e EmbeddingConfig) TimeoutDuration() time.Duration {
	return ParseDurationOr(e.Timeout, 5*time.Second)
}

const (
	// KnowledgeLintSeverityWarning treats KB code_drift findings as doctor warnings (default).
	KnowledgeLintSeverityWarning = "warning"
	// KnowledgeLintSeverityInfo retains KB code_drift metrics without raising doctor warnings.
	KnowledgeLintSeverityInfo = "info"
	// KnowledgeLintSeverityOff disables KB code_drift checks.
	KnowledgeLintSeverityOff = "off"
)

// KnowledgeLintConfig controls how `xtwin kb lint` and `xtwin doctor` classify lint findings.
type KnowledgeLintConfig struct {
	CodeDriftSeverity  string   `json:"code_drift_severity,omitempty" yaml:"code_drift_severity,omitempty"` // warning | info | off
	IgnoreCodePrefixes []string `json:"ignore_code_prefixes,omitempty" yaml:"ignore_code_prefixes,omitempty"`
}

// EffectiveCodeDriftSeverity returns normalized code_drift_severity ("warning", "info", or "off").
func (l KnowledgeLintConfig) EffectiveCodeDriftSeverity() string {
	switch strings.ToLower(strings.TrimSpace(l.CodeDriftSeverity)) {
	case KnowledgeLintSeverityInfo:
		return KnowledgeLintSeverityInfo
	case KnowledgeLintSeverityOff, "disabled", "none":
		return KnowledgeLintSeverityOff
	default:
		return KnowledgeLintSeverityWarning
	}
}

// KnowledgeConfig configures the built-in zero-middleware knowledge engine and memory flywheel.
type KnowledgeConfig struct {
	Enabled                bool                  `json:"enabled" yaml:"enabled"`
	AutoCurateOnClose      bool                  `json:"auto_curate_on_close,omitempty" yaml:"auto_curate_on_close,omitempty"`
	AutoProposeSkillDrafts bool                  `json:"auto_propose_skill_drafts,omitempty" yaml:"auto_propose_skill_drafts,omitempty"`
	Vaults                 []VaultConfig         `json:"vaults,omitempty" yaml:"vaults,omitempty"`
	Inject                 KnowledgeInjectConfig `json:"inject,omitempty" yaml:"inject,omitempty"`
	Embedding              EmbeddingConfig       `json:"embedding,omitempty" yaml:"embedding,omitempty"`
	Lint                   KnowledgeLintConfig   `json:"lint,omitempty" yaml:"lint,omitempty"`
}

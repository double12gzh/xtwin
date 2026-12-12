package config

import (
	"strings"
	"time"
)

// ExecutorFallbackConfig configures an ordered fallback provider/model entry for OpenAI-compatible execution.
type ExecutorFallbackConfig struct {
	Name             string `json:"name,omitempty" yaml:"name,omitempty"`
	BaseURL          string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv        string `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Model            string `json:"model" yaml:"model"`
	Timeout          string `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailureThreshold int    `json:"failure_threshold,omitempty" yaml:"failure_threshold,omitempty"`
	Cooldown         string `json:"cooldown,omitempty" yaml:"cooldown,omitempty"`
}

// TimeoutDuration parses ExecutorFallbackConfig.Timeout, returning fallback when unset.
func (f ExecutorFallbackConfig) TimeoutDuration(fallback time.Duration) time.Duration {
	if s := strings.TrimSpace(f.Timeout); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	if fallback > 0 {
		return fallback
	}
	return 60 * time.Second
}

// EffectiveFailureThreshold returns FailureThreshold, returning fallback when unset.
func (f ExecutorFallbackConfig) EffectiveFailureThreshold(fallback int) int {
	if f.FailureThreshold > 0 {
		return f.FailureThreshold
	}
	if fallback > 0 {
		return fallback
	}
	return defaultExecutorFailureThreshold
}

// CooldownDuration parses ExecutorFallbackConfig.Cooldown, returning fallback when unset.
func (f ExecutorFallbackConfig) CooldownDuration(fallback time.Duration) time.Duration {
	raw := strings.ToLower(strings.TrimSpace(f.Cooldown))
	if raw == "" {
		if fallback > 0 {
			return fallback
		}
		return defaultExecutorCooldown
	}
	if isDisabledDurationToken(raw) {
		return 0
	}
	return ParseDurationOr(f.Cooldown, fallback)
}

// ExecutorConfig configures the active execution backend.
type ExecutorConfig struct {
	Type                      string                   `json:"type" yaml:"type"`
	Model                     string                   `json:"model,omitempty" yaml:"model,omitempty"`
	BaseURL                   string                   `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv                 string                   `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Command                   []string                 `json:"command,omitempty" yaml:"command,omitempty"`
	NodeHost                  string                   `json:"node_host,omitempty" yaml:"node_host,omitempty"`
	Timeout                   string                   `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	RenderMode                string                   `json:"render_mode,omitempty" yaml:"render_mode,omitempty"`
	Stream                    *bool                    `json:"stream,omitempty" yaml:"stream,omitempty"`
	StripThinkTags            *bool                    `json:"strip_think_tags,omitempty" yaml:"strip_think_tags,omitempty"`
	MaxSystemPromptChars      int                      `json:"max_system_prompt_chars,omitempty" yaml:"max_system_prompt_chars,omitempty"`
	SessionTTL                string                   `json:"session_ttl,omitempty" yaml:"session_ttl,omitempty"`
	SessionMaxMessages        int                      `json:"session_max_messages,omitempty" yaml:"session_max_messages,omitempty"`
	SessionKeepRecentMessages int                      `json:"session_keep_recent_messages,omitempty" yaml:"session_keep_recent_messages,omitempty"`
	SessionHistoryTokenBudget int                      `json:"session_history_token_budget,omitempty" yaml:"session_history_token_budget,omitempty"`
	SessionHistoryCharBudget  int                      `json:"session_history_char_budget,omitempty" yaml:"session_history_char_budget,omitempty"`
	SessionCompactionMode     string                   `json:"session_compaction_mode,omitempty" yaml:"session_compaction_mode,omitempty"` // auto | deterministic | llm
	FailureThreshold          int                      `json:"failure_threshold,omitempty" yaml:"failure_threshold,omitempty"`
	Cooldown                  string                   `json:"cooldown,omitempty" yaml:"cooldown,omitempty"`
	Fallbacks                 []ExecutorFallbackConfig `json:"fallbacks,omitempty" yaml:"fallbacks,omitempty"`
	RequireApprovalTools      []string                 `json:"require_approval_tools,omitempty" yaml:"require_approval_tools,omitempty"`
	Env                       map[string]string        `json:"env,omitempty" yaml:"env,omitempty"`
}

const (
	defaultExecutorSessionTTL                = 24 * time.Hour
	defaultExecutorSessionMaxMessages        = 40
	defaultExecutorSessionKeepRecentMessages = 6
	defaultExecutorSessionHistoryTokenBudget = 6000
	defaultExecutorSessionHistoryCharBudget  = 24000
	defaultExecutorFailureThreshold          = 3
	defaultExecutorCooldown                  = 30 * time.Second
)

// EffectiveFailureThreshold returns the transient failure count required to trip a provider circuit breaker (default 3).
func (e ExecutorConfig) EffectiveFailureThreshold() int {
	if e.FailureThreshold <= 0 {
		return defaultExecutorFailureThreshold
	}
	return e.FailureThreshold
}

// CooldownDuration parses ExecutorConfig.Cooldown with a 30s default (0/off disables circuit-breaker cooldown).
func (e ExecutorConfig) CooldownDuration() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(e.Cooldown))
	if raw == "" {
		return defaultExecutorCooldown
	}
	if isDisabledDurationToken(raw) {
		return 0
	}
	return ParseDurationOr(e.Cooldown, defaultExecutorCooldown)
}

// SessionTTLDuration parses ExecutorConfig.SessionTTL with a 24h default (0/off disables expiry).
func (e ExecutorConfig) SessionTTLDuration() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(e.SessionTTL))
	if raw == "" {
		return defaultExecutorSessionTTL
	}
	if isDisabledDurationToken(raw) {
		return 0
	}
	return ParseDurationOr(e.SessionTTL, defaultExecutorSessionTTL)
}

// EffectiveSessionMaxMessages returns the bounded per-session message storage limit (default 40).
func (e ExecutorConfig) EffectiveSessionMaxMessages() int {
	if e.SessionMaxMessages <= 0 {
		return defaultExecutorSessionMaxMessages
	}
	return e.SessionMaxMessages
}

// EffectiveSessionKeepRecentMessages returns the number of recent messages preserved across compaction (default 6).
func (e ExecutorConfig) EffectiveSessionKeepRecentMessages() int {
	if e.SessionKeepRecentMessages <= 0 {
		return defaultExecutorSessionKeepRecentMessages
	}
	return e.SessionKeepRecentMessages
}

// EffectiveSessionHistoryTokenBudget returns the token threshold triggering rolling compaction (default 6000).
func (e ExecutorConfig) EffectiveSessionHistoryTokenBudget() int {
	if e.SessionHistoryTokenBudget <= 0 {
		return defaultExecutorSessionHistoryTokenBudget
	}
	return e.SessionHistoryTokenBudget
}

// EffectiveSessionHistoryCharBudget returns the char threshold triggering rolling compaction (default 24000).
func (e ExecutorConfig) EffectiveSessionHistoryCharBudget() int {
	if e.SessionHistoryCharBudget <= 0 {
		return defaultExecutorSessionHistoryCharBudget
	}
	return e.SessionHistoryCharBudget
}

// EffectiveSessionCompactionMode returns the normalized compaction mode ("auto", "deterministic", or "llm").
func (e ExecutorConfig) EffectiveSessionCompactionMode() string {
	switch strings.ToLower(strings.TrimSpace(e.SessionCompactionMode)) {
	case "deterministic":
		return "deterministic"
	case "llm":
		return "llm"
	default:
		return "auto"
	}
}

// EffectiveMaxSystemPromptChars returns MaxSystemPromptChars with a 24,000-rune default.
func (e ExecutorConfig) EffectiveMaxSystemPromptChars() int {
	if e.MaxSystemPromptChars <= 0 {
		return 24000
	}
	return e.MaxSystemPromptChars
}

// ShouldStream reports whether OpenAIExecutor should request SSE streaming (defaults to true).
func (e ExecutorConfig) ShouldStream() bool {
	return e.Stream == nil || *e.Stream
}

// ShouldStripThinkTags reports whether reasoning <think> blocks should be stripped (defaults to true).
func (e ExecutorConfig) ShouldStripThinkTags() bool {
	return e.StripThinkTags == nil || *e.StripThinkTags
}

// TimeoutDuration parses ExecutorConfig.Timeout with a safe 60s fallback.
func (e ExecutorConfig) TimeoutDuration() time.Duration {
	if strings.TrimSpace(e.Timeout) != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(e.Timeout)); err == nil && d > 0 {
			return d
		}
	}
	return 60 * time.Second
}

// MCPServerConfig declares a Model Context Protocol tool server attached to the workspace.
type MCPServerConfig struct {
	Name                 string            `json:"name" yaml:"name"`
	Transport            string            `json:"transport" yaml:"transport"` // stdio | http
	Command              []string          `json:"command,omitempty" yaml:"command,omitempty"`
	URL                  string            `json:"url,omitempty" yaml:"url,omitempty"`
	RequireApprovalTools []string          `json:"require_approval_tools,omitempty" yaml:"require_approval_tools,omitempty"`
	Env                  map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// MulticaExecutorConfig configures the optional Multica CLI execution backend.
type MulticaExecutorConfig struct {
	Enabled       bool   `json:"enabled" yaml:"enabled"`
	CLIBin        string `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	Profile       string `json:"profile,omitempty" yaml:"profile,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty" yaml:"workspace_id,omitempty"`
	WorkspaceSlug string `json:"workspace_slug,omitempty" yaml:"workspace_slug,omitempty"`
	RuntimeID     string `json:"runtime_id,omitempty" yaml:"runtime_id,omitempty"`
	ProjectID     string `json:"project_id,omitempty" yaml:"project_id,omitempty"`
	DefaultStatus string `json:"default_status,omitempty" yaml:"default_status,omitempty"`
}

// OrcaExecutorConfig configures the optional Orca CLI execution backend.
type OrcaExecutorConfig struct {
	Enabled bool   `json:"enabled" yaml:"enabled"`
	CLIBin  string `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	Sender  string `json:"sender,omitempty" yaml:"sender,omitempty"`
}

// PiExecutorConfig configures the optional Pi / Oh-My-Pi (omp) CLI execution backend.
type PiExecutorConfig struct {
	Enabled      bool              `json:"enabled" yaml:"enabled"`
	CLIBin       string            `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	Dialect      string            `json:"dialect,omitempty" yaml:"dialect,omitempty"` // auto | pi | omp
	Mode         string            `json:"mode,omitempty" yaml:"mode,omitempty"`       // json (Phase 1)
	Model        string            `json:"model,omitempty" yaml:"model,omitempty"`
	Thinking     string            `json:"thinking,omitempty" yaml:"thinking,omitempty"`
	CWD          string            `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	SessionDir   string            `json:"session_dir,omitempty" yaml:"session_dir,omitempty"`
	SessionTTL   string            `json:"session_ttl,omitempty" yaml:"session_ttl,omitempty"`
	Timeout      string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Tools        []string          `json:"tools,omitempty" yaml:"tools,omitempty"`
	ExcludeTools []string          `json:"exclude_tools,omitempty" yaml:"exclude_tools,omitempty"`
	NoExtensions bool              `json:"no_extensions,omitempty" yaml:"no_extensions,omitempty"`
	ApprovalMode string            `json:"approval_mode,omitempty" yaml:"approval_mode,omitempty"` // omp: yolo | write | always-ask | always-ask-cached
	MaxCostUSD   float64           `json:"max_cost_usd,omitempty" yaml:"max_cost_usd,omitempty"`   // omp: per-run cost guardrail
	ExtraArgs    []string          `json:"extra_args,omitempty" yaml:"extra_args,omitempty"`
	Env          map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// TimeoutDuration parses PiExecutorConfig.Timeout with a 10m coding-agent default.
func (p PiExecutorConfig) TimeoutDuration() time.Duration {
	return ParseDurationOr(p.Timeout, 10*time.Minute)
}

// SessionTTLDuration parses PiExecutorConfig.SessionTTL with a 24h default.
func (p PiExecutorConfig) SessionTTLDuration() time.Duration {
	return ParseDurationOr(p.SessionTTL, 24*time.Hour)
}

// ACPExecutorConfig configures the optional generic ACP (Agent Client Protocol) CLI execution backend.
type ACPExecutorConfig struct {
	Enabled      bool              `json:"enabled" yaml:"enabled"`
	CLIBin       string            `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	Args         []string          `json:"args,omitempty" yaml:"args,omitempty"`
	Dialect      string            `json:"dialect,omitempty" yaml:"dialect,omitempty"` // auto | generic | claude | codex | gemini
	Model        string            `json:"model,omitempty" yaml:"model,omitempty"`
	CWD          string            `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	SessionTTL   string            `json:"session_ttl,omitempty" yaml:"session_ttl,omitempty"`
	Timeout      string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Tools        []string          `json:"tools,omitempty" yaml:"tools,omitempty"`
	ExcludeTools []string          `json:"exclude_tools,omitempty" yaml:"exclude_tools,omitempty"`
	ApprovalMode string            `json:"approval_mode,omitempty" yaml:"approval_mode,omitempty"` // auto | read_only | deny_all | interactive | write
	AuthMethod   string            `json:"auth_method,omitempty" yaml:"auth_method,omitempty"`
	Env          map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// TimeoutDuration parses ACPExecutorConfig.Timeout with a 10m coding-agent default.
func (a ACPExecutorConfig) TimeoutDuration() time.Duration {
	return ParseDurationOr(a.Timeout, 10*time.Minute)
}

// SessionTTLDuration parses ACPExecutorConfig.SessionTTL with a 24h default.
func (a ACPExecutorConfig) SessionTTLDuration() time.Duration {
	return ParseDurationOr(a.SessionTTL, 24*time.Hour)
}

// HybridExecutorConfig maps event kinds to specific executor names.
type HybridExecutorConfig struct {
	Enabled     bool              `json:"enabled" yaml:"enabled"`
	Default     string            `json:"default,omitempty" yaml:"default,omitempty"`
	KindRouting map[string]string `json:"kind_routing,omitempty" yaml:"kind_routing,omitempty"`
}

// ExecutorsConfig holds optional specialized execution engine settings.
type ExecutorsConfig struct {
	Multica *MulticaExecutorConfig `json:"multica,omitempty" yaml:"multica,omitempty"`
	Orca    *OrcaExecutorConfig    `json:"orca,omitempty" yaml:"orca,omitempty"`
	Pi      *PiExecutorConfig      `json:"pi,omitempty" yaml:"pi,omitempty"`
	ACP     *ACPExecutorConfig     `json:"acp,omitempty" yaml:"acp,omitempty"`
	Hybrid  *HybridExecutorConfig  `json:"hybrid,omitempty" yaml:"hybrid,omitempty"`
}

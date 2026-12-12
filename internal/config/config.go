// Package config loads a workspace's config.yaml and .env secrets with zero hardcoded tenant defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Gate mode constants.
const (
	GateAuto        = "AUTO"
	GateAutoLowRisk = "AUTO_LOW_RISK"
	GateAllManual   = "ALL_MANUAL"
)

// Preset constants.
const (
	PresetSolo = "solo"
	PresetTeam = "team"
)

// Store backend driver constants.
const (
	StoreDriverSQLite   = "sqlite"
	StoreDriverPostgres = "postgres"

	DefaultPostgresDSNEnv        = "XTWIN_POSTGRES_DSN"
	DefaultPostgresNotifyChannel = "xtwin_events"
	DefaultWebAuthTokenEnv       = "XTWIN_WEB_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
)

// StoreConfig selects and tunes the persistence backend.
// Solo mode defaults to embedded SQLite with zero middleware; multi-node team deployments may opt into PostgreSQL.
type StoreConfig struct {
	Driver        string `json:"driver,omitempty" yaml:"driver,omitempty"` // sqlite (default) | postgres
	DSNEnv        string `json:"dsn_env,omitempty" yaml:"dsn_env,omitempty"`
	MaxOpenConns  int    `json:"max_open_conns,omitempty" yaml:"max_open_conns,omitempty"`
	MaxIdleConns  int    `json:"max_idle_conns,omitempty" yaml:"max_idle_conns,omitempty"`
	NotifyChannel string `json:"notify_channel,omitempty" yaml:"notify_channel,omitempty"`
}

// Agent admission mode constants.
const (
	AdmissionModeAuto    = "auto"
	AdmissionModeObserve = "observe"
)

// Forge kind constants.
const (
	ForgeGitHub  = "github"
	ForgeGitCode = "gitcode"
	ForgeGitLab  = "gitlab"
)

// WorkspaceConfig defines paths and naming for a single XTwin workspace.
type WorkspaceConfig struct {
	Name         string `json:"name" yaml:"name"`
	ServiceLabel string `json:"service_label,omitempty" yaml:"service_label,omitempty"`
	TaskIDPrefix string `json:"task_id_prefix" yaml:"task_id_prefix"`
	DataDir      string `json:"data_dir" yaml:"data_dir"`
	LogDir       string `json:"log_dir" yaml:"log_dir"`
	PluginsDir   string `json:"plugins_dir" yaml:"plugins_dir"`
}

// IdentityConfig defines user-visible presentation metadata for the twin.
type IdentityConfig struct {
	DisplayName string `json:"display_name" yaml:"display_name"`
	ReplyPrefix string `json:"reply_prefix" yaml:"reply_prefix"`
}

// GateConfig configures deterministic human-in-the-loop safety gates.
type GateConfig struct {
	Mode            string   `json:"mode" yaml:"mode"`
	Paused          bool     `json:"paused" yaml:"paused"`
	OwnerIDs        []string `json:"owner_ids,omitempty" yaml:"owner_ids,omitempty"`
	OwnerDMThreadID string   `json:"owner_dm_thread_id,omitempty" yaml:"owner_dm_thread_id,omitempty"`
	MaxHandoffHops  int      `json:"max_handoff_hops,omitempty" yaml:"max_handoff_hops,omitempty"`
	AllowedOpsEnvs  []string `json:"allowed_ops_envs,omitempty" yaml:"allowed_ops_envs,omitempty"`
}

// EffectiveMaxHandoffHops returns MaxHandoffHops with a safe default of 8 hops.
func (g GateConfig) EffectiveMaxHandoffHops() int {
	if g.MaxHandoffHops <= 0 {
		return 8
	}
	return g.MaxHandoffHops
}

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

// RolesConfig binds canonical framework roles to named agents in Agents.
type RolesConfig struct {
	Default     string `json:"default" yaml:"default"`
	Coordinator string `json:"coordinator,omitempty" yaml:"coordinator,omitempty"`
}

// AgentConfig defines one specialist or personal twin persona.
type AgentConfig struct {
	Description          string            `json:"description,omitempty" yaml:"description,omitempty"`
	SoulFile             string            `json:"soul_file,omitempty" yaml:"soul_file,omitempty"`
	MemoryFile           string            `json:"memory_file,omitempty" yaml:"memory_file,omitempty"`
	RoutePrefix          string            `json:"route_prefix,omitempty" yaml:"route_prefix,omitempty"`
	RouteLabel           string            `json:"route_label,omitempty" yaml:"route_label,omitempty"`
	MentionAliases       []string          `json:"mention_aliases,omitempty" yaml:"mention_aliases,omitempty"`
	MatchChannels        []string          `json:"match_channels,omitempty" yaml:"match_channels,omitempty"`
	MatchThreads         []string          `json:"match_threads,omitempty" yaml:"match_threads,omitempty"`
	MatchThreadNames     []string          `json:"match_thread_names,omitempty" yaml:"match_thread_names,omitempty"`
	MatchKeywords        []string          `json:"match_keywords,omitempty" yaml:"match_keywords,omitempty"`
	ExclusiveThread      bool              `json:"exclusive_thread,omitempty" yaml:"exclusive_thread,omitempty"`
	Executor             string            `json:"executor,omitempty" yaml:"executor,omitempty"`
	OrchestratorTarget   map[string]string `json:"orchestrator_target,omitempty" yaml:"orchestrator_target,omitempty"`
	AdmissionMode        string            `json:"admission_mode,omitempty" yaml:"admission_mode,omitempty"` // auto | observe
	IsolateWorktree      bool              `json:"isolate_worktree,omitempty" yaml:"isolate_worktree,omitempty"`
	CWD                  string            `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	Model                string            `json:"model,omitempty" yaml:"model,omitempty"`
	Tools                []string          `json:"tools,omitempty" yaml:"tools,omitempty"`
	RequireApprovalTools []string          `json:"require_approval_tools,omitempty" yaml:"require_approval_tools,omitempty"`
	MaxConcurrent        int               `json:"max_concurrent,omitempty" yaml:"max_concurrent,omitempty"`
	HumanExpressSlot     *bool             `json:"human_express_slot,omitempty" yaml:"human_express_slot,omitempty"`
	CodeFixAllowlist     []string          `json:"code_fix_allowlist,omitempty" yaml:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs       []string          `json:"allowed_ops_envs,omitempty" yaml:"allowed_ops_envs,omitempty"`
	GroupEnvMap          map[string]string `json:"group_env_map,omitempty" yaml:"group_env_map,omitempty"`
	MissingCluePrompt    string            `json:"missing_clue_prompt,omitempty" yaml:"missing_clue_prompt,omitempty"`
	StormKeywords        []string          `json:"storm_keywords,omitempty" yaml:"storm_keywords,omitempty"`
	AutoReply            *bool             `json:"auto_reply,omitempty" yaml:"auto_reply,omitempty"`
	Env                  map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// IsAutoReplyEnabled reports whether automatic reply is permitted for this route (defaults to true when unset).
func (a AgentConfig) IsAutoReplyEnabled() bool {
	return a.AutoReply == nil || *a.AutoReply
}

// AutoReplyOverride returns the per-route auto_reply setting and whether it was explicitly configured.
func (a AgentConfig) AutoReplyOverride() (allowed bool, explicit bool) {
	if a.AutoReply == nil {
		return true, false
	}
	return *a.AutoReply, true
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

// ResolveThreadEnv resolves a configured environment label from GroupEnvMap using an exact
// threadID match first, then the longest case-insensitive substring match on threadTitle
// (breaking length ties lexicographically for determinism).
func (a AgentConfig) ResolveThreadEnv(threadID, threadTitle string) string {
	if len(a.GroupEnvMap) == 0 {
		return ""
	}
	tid := strings.TrimSpace(threadID)
	if tid != "" {
		if raw, ok := a.GroupEnvMap[tid]; ok {
			if clean := strings.TrimSpace(raw); clean != "" {
				return clean
			}
		}
	}
	title := strings.TrimSpace(threadTitle)
	if title == "" {
		return ""
	}
	lowTitle := strings.ToLower(title)
	bestKey := ""
	bestVal := ""
	for k, v := range a.GroupEnvMap {
		cleanKey := strings.TrimSpace(k)
		cleanVal := strings.TrimSpace(v)
		if cleanKey == "" || cleanVal == "" {
			continue
		}
		if strings.Contains(lowTitle, strings.ToLower(cleanKey)) {
			if len(cleanKey) > len(bestKey) || (len(cleanKey) == len(bestKey) && cleanKey < bestKey) {
				bestKey = cleanKey
				bestVal = cleanVal
			}
		}
	}
	return bestVal
}

// RouterConfig configures deterministic inbound event routing behavior.
type RouterConfig struct {
	DropUnmatchedGroupEvents bool `json:"drop_unmatched_group_events,omitempty" yaml:"drop_unmatched_group_events,omitempty"`
}

// CronJobConfig declares a 5-field timezone-aware cron job in config.yaml for solo/local scheduling.
type CronJobConfig struct {
	Name        string `json:"name" yaml:"name"`
	Schedule    string `json:"schedule" yaml:"schedule"`
	Timezone    string `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	TargetAgent string `json:"target_agent,omitempty" yaml:"target_agent,omitempty"`
	Prompt      string `json:"prompt" yaml:"prompt"`
	Channel     string `json:"channel,omitempty" yaml:"channel,omitempty"`
	ThreadID    string `json:"thread_id,omitempty" yaml:"thread_id,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty"`
}

// IsEnabled reports whether the cron job is enabled (defaults to true when omitted).
func (c CronJobConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// SchedulerConfig configures the unified 0-Token background job runner in `xtwin serve`.
type SchedulerConfig struct {
	Enabled                  bool                `json:"enabled" yaml:"enabled"`
	PRReconcileInterval      string              `json:"pr_reconcile_interval,omitempty" yaml:"pr_reconcile_interval,omitempty"`
	TrackerWatchInterval     string              `json:"tracker_watch_interval,omitempty" yaml:"tracker_watch_interval,omitempty"`
	WatchdogInterval         string              `json:"watchdog_interval,omitempty" yaml:"watchdog_interval,omitempty"`
	RadarAutoResolveInterval string              `json:"radar_auto_resolve_interval,omitempty" yaml:"radar_auto_resolve_interval,omitempty"`
	RadarDigestEnabled       bool                `json:"radar_digest_enabled,omitempty" yaml:"radar_digest_enabled,omitempty"`
	AlertCooldown            string              `json:"alert_cooldown,omitempty" yaml:"alert_cooldown,omitempty"`
	CleanupWorktree          bool                `json:"cleanup_worktree,omitempty" yaml:"cleanup_worktree,omitempty"`
	SLAReminderIntervals     []string            `json:"sla_reminder_intervals,omitempty" yaml:"sla_reminder_intervals,omitempty"`
	PostCheckCommand         []string            `json:"post_check_command,omitempty" yaml:"post_check_command,omitempty"`
	PostCheckCommands        map[string][]string `json:"post_check_commands,omitempty" yaml:"post_check_commands,omitempty"`
	PostCheckTimeout         string              `json:"post_check_timeout,omitempty" yaml:"post_check_timeout,omitempty"`
	CronJobs                 []CronJobConfig     `json:"cron_jobs,omitempty" yaml:"cron_jobs,omitempty"`
}

var defaultSLAReminderIntervals = []time.Duration{8 * time.Minute, 30 * time.Minute}

// EffectiveSLAReminderIntervals returns sorted, deduplicated positive SLA reminder thresholds,
// defaulting to [8m, 30m] when SLAReminderIntervals is unset.
func (s SchedulerConfig) EffectiveSLAReminderIntervals() []time.Duration {
	if len(s.SLAReminderIntervals) == 0 {
		out := make([]time.Duration, len(defaultSLAReminderIntervals))
		copy(out, defaultSLAReminderIntervals)
		return out
	}
	seen := make(map[time.Duration]struct{}, len(s.SLAReminderIntervals))
	out := make([]time.Duration, 0, len(s.SLAReminderIntervals))
	for _, raw := range s.SLAReminderIntervals {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		d, err := time.ParseDuration(trimmed)
		if err != nil || d <= 0 {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	if len(out) == 0 {
		out := make([]time.Duration, len(defaultSLAReminderIntervals))
		copy(out, defaultSLAReminderIntervals)
		return out
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ModelPricing defines USD pricing per 1,000,000 tokens for accurate cache-aware cost accounting.
type ModelPricing struct {
	InputPer1M      float64 `json:"input_per_1m" yaml:"input_per_1m"`
	OutputPer1M     float64 `json:"output_per_1m" yaml:"output_per_1m"`
	CacheReadPer1M  float64 `json:"cache_read_per_1m,omitempty" yaml:"cache_read_per_1m,omitempty"`
	CacheWritePer1M float64 `json:"cache_write_per_1m,omitempty" yaml:"cache_write_per_1m,omitempty"`
}

// WebhookSourceConfig configures one named external webhook ingress source under web.webhooks.
type WebhookSourceConfig struct {
	SecretEnv     string `json:"secret_env,omitempty" yaml:"secret_env,omitempty"`
	TargetAgent   string `json:"target_agent,omitempty" yaml:"target_agent,omitempty"`
	AdmissionMode string `json:"admission_mode,omitempty" yaml:"admission_mode,omitempty"` // auto | observe
	ChannelLabel  string `json:"channel_label,omitempty" yaml:"channel_label,omitempty"`
}

// RemoteNodeConfig configures a controlled SSH, subprocess `xtwin node --stdio`,
// or local Unix domain socket `xtwin node --unix-socket` execution host.
type RemoteNodeConfig struct {
	Host                 string   `json:"host,omitempty" yaml:"host,omitempty"`
	User                 string   `json:"user,omitempty" yaml:"user,omitempty"`
	Port                 int      `json:"port,omitempty" yaml:"port,omitempty"`
	IdentityFile         string   `json:"identity_file,omitempty" yaml:"identity_file,omitempty"`
	UnixSocket           string   `json:"unix_socket,omitempty" yaml:"unix_socket,omitempty"`
	AllowedRoot          string   `json:"allowed_root,omitempty" yaml:"allowed_root,omitempty"`
	AllowedRepoRoots     []string `json:"allowed_repo_roots,omitempty" yaml:"allowed_repo_roots,omitempty"`
	AllowedWorktreeRoots []string `json:"allowed_worktree_roots,omitempty" yaml:"allowed_worktree_roots,omitempty"`
	ControlPath          string   `json:"control_path,omitempty" yaml:"control_path,omitempty"`
	Readonly             bool     `json:"readonly,omitempty" yaml:"readonly,omitempty"`
	XTwinBin             string   `json:"xtwin_bin,omitempty" yaml:"xtwin_bin,omitempty"`
	Command              []string `json:"command,omitempty" yaml:"command,omitempty"`
}

// HasDualRoots reports whether explicit dual-root fields (allowed_repo_roots or allowed_worktree_roots) are configured.
func (r RemoteNodeConfig) HasDualRoots() bool {
	for _, item := range r.AllowedRepoRoots {
		if strings.TrimSpace(item) != "" {
			return true
		}
	}
	for _, item := range r.AllowedWorktreeRoots {
		if strings.TrimSpace(item) != "" {
			return true
		}
	}
	return false
}

// EffectiveRepoRoots returns the deduplicated read-only repository roots for this remote node.
// When dual-root fields are absent, legacy AllowedRoot is returned.
func (r RemoteNodeConfig) EffectiveRepoRoots() []string {
	out := dedupTrimmedStrings(r.AllowedRepoRoots)
	if len(out) == 0 {
		if legacy := strings.TrimSpace(r.AllowedRoot); legacy != "" {
			return []string{legacy}
		}
	}
	return out
}

// EffectiveWorktreeRoots returns the deduplicated writable worktree roots for this remote node.
// When dual-root fields are configured, it never falls back to AllowedRepoRoots or AllowedRoot.
func (r RemoteNodeConfig) EffectiveWorktreeRoots() []string {
	out := dedupTrimmedStrings(r.AllowedWorktreeRoots)
	if len(out) == 0 && !r.HasDualRoots() {
		if legacy := strings.TrimSpace(r.AllowedRoot); legacy != "" {
			return []string{legacy}
		}
	}
	return out
}

// WebConfig configures the optional embedded single-binary Web Console (`xtwin serve --web`).
type WebConfig struct {
	Enabled                      bool                           `json:"enabled" yaml:"enabled"`
	Addr                         string                         `json:"addr,omitempty" yaml:"addr,omitempty"`
	PublicURL                    string                         `json:"public_url,omitempty" yaml:"public_url,omitempty"`
	AuthTokenEnv                 string                         `json:"auth_token_env,omitempty" yaml:"auth_token_env,omitempty"`
	AllowUnauthenticatedLoopback bool                           `json:"allow_unauthenticated_loopback,omitempty" yaml:"allow_unauthenticated_loopback,omitempty"`
	DiscoverPeers                *bool                          `json:"discover_peers,omitempty" yaml:"discover_peers,omitempty"`
	ExpectedHosts                []string                       `json:"expected_hosts,omitempty" yaml:"expected_hosts,omitempty"`
	Webhooks                     map[string]WebhookSourceConfig `json:"webhooks,omitempty" yaml:"webhooks,omitempty"`
}

// EffectiveDiscoverPeers reports whether the single-workspace Web Console should surface
// non-secret peer workspaces in the top switcher (defaults to true unless explicitly disabled).
func (w WebConfig) EffectiveDiscoverPeers() bool {
	if w.DiscoverPeers != nil {
		return *w.DiscoverPeers
	}
	return true
}

// BudgetConfig controls monthly cost attribution, soft warnings, and optional hard-stop circuit breaking.
type BudgetConfig struct {
	MonthlyLimitUSD float64                 `json:"monthly_limit_usd,omitempty" yaml:"monthly_limit_usd,omitempty"`
	WarnPercent     float64                 `json:"warn_percent,omitempty" yaml:"warn_percent,omitempty"`
	HardStop        bool                    `json:"hard_stop,omitempty" yaml:"hard_stop,omitempty"`
	Pricing         map[string]ModelPricing `json:"pricing,omitempty" yaml:"pricing,omitempty"`
}

// CalculateCost computes USD cost for a single model invocation with cache-token separation.
func (b BudgetConfig) CalculateCost(model string, u *sdk.UsageMetrics) float64 {
	if u == nil {
		return 0
	}
	pricing, ok := b.lookupPricing(model)
	if !ok {
		return 0
	}
	billablePrompt := u.PromptTokens - u.CacheReadTokens - u.CacheCreationTokens
	if billablePrompt < 0 {
		billablePrompt = 0
	}
	const million = 1_000_000.0
	cost := (float64(billablePrompt)*pricing.InputPer1M +
		float64(u.CompletionTokens)*pricing.OutputPer1M +
		float64(u.CacheReadTokens)*pricing.CacheReadPer1M +
		float64(u.CacheCreationTokens)*pricing.CacheWritePer1M) / million
	return cost
}

func (b BudgetConfig) lookupPricing(model string) (ModelPricing, bool) {
	if len(b.Pricing) == 0 {
		return ModelPricing{}, false
	}
	needle := strings.TrimSpace(model)
	if p, ok := b.Pricing[needle]; ok {
		return p, true
	}
	for k, p := range b.Pricing {
		if strings.EqualFold(k, needle) {
			return p, true
		}
	}
	if p, ok := b.Pricing["default"]; ok {
		return p, true
	}
	return ModelPricing{}, false
}

// ParseDurationOr parses raw or returns fallback when empty/invalid.
func ParseDurationOr(raw string, fallback time.Duration) time.Duration {
	if s := strings.TrimSpace(raw); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func isDisabledDurationToken(s string) bool {
	switch s {
	case "0", "0s", "off", "false", "disabled", "none":
		return true
	default:
		return false
	}
}

// RepoContextRule maps a thread/environment context token to a target base branch.
type RepoContextRule struct {
	Context string `json:"context" yaml:"context"`
	Base    string `json:"base" yaml:"base"`
}

// RepoConfig describes one managed Git repository and its Forge/convention settings.
type RepoConfig struct {
	Short                   string            `json:"short,omitempty" yaml:"short,omitempty"`
	Path                    string            `json:"path,omitempty" yaml:"path,omitempty"`
	Forge                   string            `json:"forge,omitempty" yaml:"forge,omitempty"` // github | gitcode | gitlab
	APIBase                 string            `json:"api_base,omitempty" yaml:"api_base,omitempty"`
	Owner                   string            `json:"owner,omitempty" yaml:"owner,omitempty"`
	Repo                    string            `json:"repo,omitempty" yaml:"repo,omitempty"`
	TokenEnv                string            `json:"token_env,omitempty" yaml:"token_env,omitempty"`
	DefaultBranch           string            `json:"default_branch,omitempty" yaml:"default_branch,omitempty"`
	AllowedBases            []string          `json:"allowed_bases,omitempty" yaml:"allowed_bases,omitempty"`
	ContextRules            []RepoContextRule `json:"context_rules,omitempty" yaml:"context_rules,omitempty"`
	DevAgent                string            `json:"dev_agent,omitempty" yaml:"dev_agent,omitempty"`
	BranchPrefix            string            `json:"branch_prefix,omitempty" yaml:"branch_prefix,omitempty"`
	IssuePrefix             string            `json:"issue_prefix,omitempty" yaml:"issue_prefix,omitempty"`
	Stack                   string            `json:"stack,omitempty" yaml:"stack,omitempty"`
	VerifyCommands          []string          `json:"verify_commands,omitempty" yaml:"verify_commands,omitempty"`
	BlockQuickActions       *bool             `json:"block_quick_actions,omitempty" yaml:"block_quick_actions,omitempty"`
	RequireDistinctReviewer bool              `json:"require_distinct_reviewer,omitempty" yaml:"require_distinct_reviewer,omitempty"`
	CoAuthoredBy            string            `json:"co_authored_by,omitempty" yaml:"co_authored_by,omitempty"`
	CoWorkTreeIn            string            `json:"co_worktree_in,omitempty" yaml:"co_worktree_in,omitempty"`
	Env                     map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// ShouldBlockQuickActions reports whether Forge quick-action slash commands should be sanitized (defaults to true).
func (r RepoConfig) ShouldBlockQuickActions() bool {
	return r.BlockQuickActions == nil || *r.BlockQuickActions
}

const (
	defaultAdmissionMinLength            = 2
	defaultAdmissionStormWindow          = 300 * time.Second
	defaultThreadBatchMaxMessages        = 8
	defaultClassifierTimeout             = 5 * time.Second
	maxClassifierTimeout                 = 10 * time.Second
	defaultClassifierConfidenceThreshold = 0.75
	defaultClassifierCacheTTL            = 120 * time.Second
	defaultClassifierCacheSize           = 256
	defaultVisionMaxImages               = 3
	defaultVisionMaxImageBytes           = int64(6 * 1024 * 1024)
	defaultVisionTimeout                 = 15 * time.Second
	// DefaultServeDrainTimeout is the default graceful maintenance/shutdown drain window for `xtwin serve`.
	DefaultServeDrainTimeout = 20 * time.Second
)

// ServeConfig configures `xtwin serve` daemon lifecycle and maintenance draining behavior.
type ServeConfig struct {
	DrainTimeout      string `json:"drain_timeout,omitempty" yaml:"drain_timeout,omitempty"`
	MaintenanceNotice string `json:"maintenance_notice,omitempty" yaml:"maintenance_notice,omitempty"`
}

// DrainTimeoutDuration parses ServeConfig.DrainTimeout with a 20s fallback.
func (s ServeConfig) DrainTimeoutDuration() time.Duration {
	return ParseDurationOr(s.DrainTimeout, DefaultServeDrainTimeout)
}

// Stage-2 IntentClassifier HTTP protocol constants.
const (
	ClassifierProtocolAuto              = "auto"
	ClassifierProtocolOpenAICompletions = "openai-completions"
	ClassifierProtocolOpenAIResponses   = "openai-responses"
	ClassifierProtocolAnthropicMessages = "anthropic-messages"
)

// VisionConfig configures the optional pre-write cached Vision OCR enricher.
type VisionConfig struct {
	Enabled       bool   `json:"enabled" yaml:"enabled"`
	BaseURL       string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv     string `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Model         string `json:"model,omitempty" yaml:"model,omitempty"`
	MaxImages     int    `json:"max_images,omitempty" yaml:"max_images,omitempty"`
	MaxImageBytes int64  `json:"max_image_bytes,omitempty" yaml:"max_image_bytes,omitempty"`
	Timeout       string `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// EffectiveMaxImages returns MaxImages with a 3-image default.
func (v VisionConfig) EffectiveMaxImages() int {
	if v.MaxImages <= 0 {
		return defaultVisionMaxImages
	}
	return v.MaxImages
}

// EffectiveMaxImageBytes returns MaxImageBytes with a 6 MiB default.
func (v VisionConfig) EffectiveMaxImageBytes() int64 {
	if v.MaxImageBytes <= 0 {
		return defaultVisionMaxImageBytes
	}
	return v.MaxImageBytes
}

// TimeoutDuration parses VisionConfig.Timeout with a 15s fallback.
func (v VisionConfig) TimeoutDuration() time.Duration {
	return ParseDurationOr(v.Timeout, defaultVisionTimeout)
}

// IntentClassifierConfig configures the optional Stage-2 lightweight intent gate.
type IntentClassifierConfig struct {
	Enabled             bool    `json:"enabled" yaml:"enabled"`
	Protocol            string  `json:"protocol,omitempty" yaml:"protocol,omitempty"` // auto | openai-completions | openai-responses | anthropic-messages
	BaseURL             string  `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv           string  `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Model               string  `json:"model,omitempty" yaml:"model,omitempty"`
	Timeout             string  `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	ConfidenceThreshold float64 `json:"confidence_threshold,omitempty" yaml:"confidence_threshold,omitempty"`
	CacheTTL            string  `json:"cache_ttl,omitempty" yaml:"cache_ttl,omitempty"`
	CacheSize           int     `json:"cache_size,omitempty" yaml:"cache_size,omitempty"`
}

// NormalizeClassifierProtocol canonicalizes a configured classifier protocol string.
func NormalizeClassifierProtocol(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ClassifierProtocolAuto:
		return ClassifierProtocolAuto, true
	case ClassifierProtocolOpenAICompletions, "openai_completions", "openai", "completions", "chat-completions", "chat_completions":
		return ClassifierProtocolOpenAICompletions, true
	case ClassifierProtocolOpenAIResponses, "openai_responses", "responses":
		return ClassifierProtocolOpenAIResponses, true
	case ClassifierProtocolAnthropicMessages, "anthropic_messages", "anthropic", "messages":
		return ClassifierProtocolAnthropicMessages, true
	default:
		return "", false
	}
}

// EffectiveProtocol resolves the active LLM HTTP protocol using explicit config or BaseURL/Model auto-detection.
func (c IntentClassifierConfig) EffectiveProtocol() string {
	if norm, ok := NormalizeClassifierProtocol(c.Protocol); ok && norm != "" && norm != ClassifierProtocolAuto {
		return norm
	}
	lowURL := strings.ToLower(strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"))
	switch {
	case strings.HasSuffix(lowURL, "/responses") || strings.Contains(lowURL, "/responses"):
		return ClassifierProtocolOpenAIResponses
	case strings.HasSuffix(lowURL, "/messages") || strings.Contains(lowURL, "anthropic"):
		return ClassifierProtocolAnthropicMessages
	case strings.HasSuffix(lowURL, "/chat/completions"):
		return ClassifierProtocolOpenAICompletions
	}
	lowModel := strings.ToLower(strings.TrimSpace(c.Model))
	if strings.HasPrefix(lowModel, "claude") || strings.Contains(lowModel, "anthropic") {
		return ClassifierProtocolAnthropicMessages
	}
	if strings.Contains(strings.ToUpper(strings.TrimSpace(c.APIKeyEnv)), "ANTHROPIC") {
		return ClassifierProtocolAnthropicMessages
	}
	return ClassifierProtocolOpenAICompletions
}

// EffectiveAPIKeyEnv returns APIKeyEnv with a protocol-aware default (ANTHROPIC_API_KEY or OPENAI_API_KEY).
func (c IntentClassifierConfig) EffectiveAPIKeyEnv() string {
	if env := strings.TrimSpace(c.APIKeyEnv); env != "" {
		return env
	}
	if c.EffectiveProtocol() == ClassifierProtocolAnthropicMessages {
		return "ANTHROPIC_API_KEY"
	}
	return "OPENAI_API_KEY"
}

// CacheTTLDuration parses IntentClassifierConfig.CacheTTL (default 120s; 0 disables caching when explicitly disabled).
func (c IntentClassifierConfig) CacheTTLDuration() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(c.CacheTTL))
	if raw == "" {
		return defaultClassifierCacheTTL
	}
	if isDisabledDurationToken(raw) {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0
		}
		return d
	}
	return defaultClassifierCacheTTL
}

// EffectiveCacheSize returns CacheSize with a 256-entry default.
func (c IntentClassifierConfig) EffectiveCacheSize() int {
	if c.CacheSize <= 0 {
		return defaultClassifierCacheSize
	}
	return c.CacheSize
}

// TimeoutDuration parses IntentClassifierConfig.Timeout (default 5s, strictly clamped <= 10s).
func (c IntentClassifierConfig) TimeoutDuration() time.Duration {
	d := ParseDurationOr(c.Timeout, defaultClassifierTimeout)
	if d > maxClassifierTimeout {
		return maxClassifierTimeout
	}
	return d
}

// EffectiveConfidenceThreshold returns ConfidenceThreshold with a 0.75 fallback.
func (c IntentClassifierConfig) EffectiveConfidenceThreshold() float64 {
	if c.ConfidenceThreshold <= 0 {
		return defaultClassifierConfidenceThreshold
	}
	return c.ConfidenceThreshold
}

// AdmissionConfig configures the Stage-1 deterministic inbound noise filter and optional Stage-2 intent gate.
type AdmissionConfig struct {
	Enabled                bool                   `json:"enabled" yaml:"enabled"`
	FilterPureAck          *bool                  `json:"filter_pure_ack,omitempty" yaml:"filter_pure_ack,omitempty"`
	FilterPureCC           bool                   `json:"filter_pure_cc,omitempty" yaml:"filter_pure_cc,omitempty"`
	FilterDeferredProvide  bool                   `json:"filter_deferred_provide,omitempty" yaml:"filter_deferred_provide,omitempty"`
	MinLength              *int                   `json:"min_length,omitempty" yaml:"min_length,omitempty"`
	MaxInlineChars         int                    `json:"max_inline_chars,omitempty" yaml:"max_inline_chars,omitempty"`
	MaxOtherMentions       int                    `json:"max_other_mentions,omitempty" yaml:"max_other_mentions,omitempty"`
	StormWindow            string                 `json:"storm_window,omitempty" yaml:"storm_window,omitempty"`
	ThreadBatchWindow      string                 `json:"thread_batch_window,omitempty" yaml:"thread_batch_window,omitempty"`
	ThreadBatchMaxMessages int                    `json:"thread_batch_max_messages,omitempty" yaml:"thread_batch_max_messages,omitempty"`
	WorkWorkers            int                    `json:"work_workers,omitempty" yaml:"work_workers,omitempty"`
	HumanExpressSlot       *bool                  `json:"human_express_slot,omitempty" yaml:"human_express_slot,omitempty"`
	IgnorePatterns         []string               `json:"ignore_patterns,omitempty" yaml:"ignore_patterns,omitempty"`
	ExtraFaultIDKeys       []string               `json:"extra_fault_id_keys,omitempty" yaml:"extra_fault_id_keys,omitempty"`
	Classifier             IntentClassifierConfig `json:"classifier,omitempty" yaml:"classifier,omitempty"`
	Vision                 *VisionConfig          `json:"vision,omitempty" yaml:"vision,omitempty"`
}

// StormWindowDuration parses AdmissionConfig.StormWindow (default 300s; disabled <= 0 when set to 0/off/negative).
func (a AdmissionConfig) StormWindowDuration() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(a.StormWindow))
	if raw == "" {
		return defaultAdmissionStormWindow
	}
	if isDisabledDurationToken(raw) {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultAdmissionStormWindow
	}
	if d <= 0 {
		return 0
	}
	return d
}

// ThreadBatchWindowDuration parses AdmissionConfig.ThreadBatchWindow.
// It defaults to 0 (disabled) so zero-config workspaces retain immediate dispatch,
// and returns 0 when set to 0/off/false/disabled/none or a non-positive duration.
func (a AdmissionConfig) ThreadBatchWindowDuration() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(a.ThreadBatchWindow))
	if raw == "" || isDisabledDurationToken(raw) {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ThreadBatchMaxMessagesValue returns the per-thread debounce batch cap (defaults to 8 when <= 0).
func (a AdmissionConfig) ThreadBatchMaxMessagesValue() int {
	if a.ThreadBatchMaxMessages <= 0 {
		return defaultThreadBatchMaxMessages
	}
	return a.ThreadBatchMaxMessages
}

// WorkWorkersValue returns the regular work-lane worker concurrency (defaults to DefaultWorkWorkers when <= 0).
func (a AdmissionConfig) WorkWorkersValue() int {
	if a.WorkWorkers <= 0 {
		return DefaultWorkWorkers
	}
	return a.WorkWorkers
}

// HumanExpressSlotEnabled reports whether the +1 human-priority express slot is enabled
// for ingress work scheduling and default agent concurrency (defaults to true when unset).
func (a AdmissionConfig) HumanExpressSlotEnabled() bool {
	return a.HumanExpressSlot == nil || *a.HumanExpressSlot
}

// HumanExpressSlotsValue returns DefaultHumanExpressSlots (1) when enabled, or 0 when disabled.
func (a AdmissionConfig) HumanExpressSlotsValue() int {
	if a.HumanExpressSlotEnabled() {
		return DefaultHumanExpressSlots
	}
	return 0
}

// PureAckEnabled reports whether pure acknowledgment short-reply filtering is enabled (defaults to true).
func (a AdmissionConfig) PureAckEnabled() bool {
	return a.FilterPureAck == nil || *a.FilterPureAck
}

// MinLengthValue reports the minimum message length threshold (defaults to 2).
func (a AdmissionConfig) MinLengthValue() int {
	if a.MinLength == nil {
		return defaultAdmissionMinLength
	}
	return *a.MinLength
}

// OutboxConfig configures persistent inbound deduplication, deferred replay queue, and retention pruning.
type OutboxConfig struct {
	DedupTTL         string `json:"dedup_ttl,omitempty" yaml:"dedup_ttl,omitempty"`
	DeferredTTL      string `json:"deferred_ttl,omitempty" yaml:"deferred_ttl,omitempty"`
	DeferredMaxItems int    `json:"deferred_max_items,omitempty" yaml:"deferred_max_items,omitempty"`
	RetentionDays    int    `json:"retention_days,omitempty" yaml:"retention_days,omitempty"`
}

// DedupTTLDuration parses OutboxConfig.DedupTTL with a 24h fallback.
func (o OutboxConfig) DedupTTLDuration() time.Duration {
	return ParseDurationOr(o.DedupTTL, 24*time.Hour)
}

// DeferredTTLDuration parses OutboxConfig.DeferredTTL with a 24h fallback.
func (o OutboxConfig) DeferredTTLDuration() time.Duration {
	return ParseDurationOr(o.DeferredTTL, 24*time.Hour)
}

// SecurityConfig configures load-time plugin/skill verification and security gating.
type SecurityConfig struct {
	EnforceOnLoad bool   `json:"enforce_on_load,omitempty" yaml:"enforce_on_load,omitempty"`
	LockfilePath  string `json:"lockfile_path,omitempty" yaml:"lockfile_path,omitempty"`
}

// Config is the resolved runtime configuration for an XTwin workspace.
type Config struct {
	Version       string                      `json:"version" yaml:"version"`
	Preset        string                      `json:"preset" yaml:"preset"`
	Workspace     WorkspaceConfig             `json:"workspace" yaml:"workspace"`
	Store         StoreConfig                 `json:"store,omitempty" yaml:"store,omitempty"`
	Identity      IdentityConfig              `json:"identity" yaml:"identity"`
	Gate          GateConfig                  `json:"gate" yaml:"gate"`
	OpsPolicy     OpsPolicyConfig             `json:"ops_policy,omitempty" yaml:"ops_policy,omitempty"`
	Roles         RolesConfig                 `json:"roles" yaml:"roles"`
	Router        RouterConfig                `json:"router,omitempty" yaml:"router,omitempty"`
	Agents        map[string]AgentConfig      `json:"agents" yaml:"agents"`
	Executor      ExecutorConfig              `json:"executor" yaml:"executor"`
	Executors     ExecutorsConfig             `json:"executors,omitempty" yaml:"executors,omitempty"`
	Channels      ChannelsConfig              `json:"channels,omitempty" yaml:"channels,omitempty"`
	Trackers      TrackersConfig              `json:"trackers,omitempty" yaml:"trackers,omitempty"`
	Scheduler     SchedulerConfig             `json:"scheduler,omitempty" yaml:"scheduler,omitempty"`
	Admission     AdmissionConfig             `json:"admission,omitempty" yaml:"admission,omitempty"`
	Vision        VisionConfig                `json:"vision,omitempty" yaml:"vision,omitempty"`
	Outbox        OutboxConfig                `json:"outbox,omitempty" yaml:"outbox,omitempty"`
	Knowledge     KnowledgeConfig             `json:"knowledge,omitempty" yaml:"knowledge,omitempty"`
	Security      SecurityConfig              `json:"security,omitempty" yaml:"security,omitempty"`
	Serve         ServeConfig                 `json:"serve,omitempty" yaml:"serve,omitempty"`
	Web           WebConfig                   `json:"web,omitempty" yaml:"web,omitempty"`
	Budget        BudgetConfig                `json:"budget,omitempty" yaml:"budget,omitempty"`
	Repos         map[string]RepoConfig       `json:"repos,omitempty" yaml:"repos,omitempty"`
	RemoteNodes   map[string]RemoteNodeConfig `json:"remote_nodes,omitempty" yaml:"remote_nodes,omitempty"`
	Plugins       []sdk.PluginManifest        `json:"plugins,omitempty" yaml:"plugins,omitempty"`
	MCPServers    []MCPServerConfig           `json:"mcp_servers,omitempty" yaml:"mcp_servers,omitempty"`
	CommandGuards []CommandGuardConfig        `json:"command_guards,omitempty" yaml:"command_guards,omitempty"`
	WorkspaceRoot string                      `json:"workspace_root" yaml:"-"`
	ConfigPath    string                      `json:"config_path" yaml:"-"`
}

// EffectiveVision returns the active VisionConfig from top-level Vision or Admission.Vision.
func (c *Config) EffectiveVision() VisionConfig {
	if c == nil {
		return VisionConfig{}
	}
	if c.Vision.Enabled {
		return c.Vision
	}
	if c.Admission.Vision != nil {
		return *c.Admission.Vision
	}
	return c.Vision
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

// Load resolves workspaceRoot/configPath, loads .env without overwriting existing process env vars,
// parses YAML, applies sane defaults, and validates required invariants.
func Load(workspaceDir, explicitConfigPath string) (*Config, error) {
	return loadWithEnv(workspaceDir, explicitConfigPath, false)
}

// LoadIsolated resolves workspaceRoot/configPath using only that workspace's own .env values
// without reading or mutating process-wide environment variables. Safe for cross-workspace inspection.
func LoadIsolated(workspaceDir, explicitConfigPath string) (*Config, error) {
	return loadWithEnv(workspaceDir, explicitConfigPath, true)
}

func loadWithEnv(workspaceDir, explicitConfigPath string, isolated bool) (*Config, error) {
	cfgPath, wsRoot, err := resolvePaths(workspaceDir, explicitConfigPath)
	if err != nil {
		return nil, err
	}

	var lookup func(string) (string, bool)
	if isolated {
		dotEnv := parseDotEnvFile(filepath.Join(wsRoot, ".env"))
		lookup = func(k string) (string, bool) {
			v, ok := dotEnv[k]
			return v, ok
		}
	} else {
		LoadDotEnv(filepath.Join(wsRoot, ".env"))
		lookup = os.LookupEnv
	}

	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- user-selected workspace config file
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errcode.ErrConfigNotFound.WithMsg(fmt.Sprintf("config file not found: %s", cfgPath)).Wrap(err)
		}
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed to read config: %v", err)).Wrap(err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", cfgPath, err)).Wrap(err)
	}
	if err := mergeLocalOverlayYAML(&doc, filepath.Dir(cfgPath)); err != nil {
		return nil, err
	}
	expandYAMLStringEnvPlaceholdersWithLookup(&doc, lookup)

	var cfg Config
	if doc.Kind != 0 {
		if err := doc.Decode(&cfg); err != nil {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", cfgPath, err)).Wrap(err)
		}
	}

	cfg.WorkspaceRoot = wsRoot
	cfg.ConfigPath = cfgPath
	applyDefaults(&cfg)
	applyEnvOverridesWithLookup(&cfg, lookup)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ResolveRepo looks up a repository by exact key or short alias (case-insensitive).
func (c *Config) ResolveRepo(keyOrShort string) (string, RepoConfig, bool) {
	needle := strings.TrimSpace(keyOrShort)
	if needle == "" {
		return "", RepoConfig{}, false
	}
	for name, repo := range c.Repos {
		if strings.EqualFold(name, needle) || strings.EqualFold(repo.Short, needle) || strings.EqualFold(repo.Repo, needle) {
			return name, repo, true
		}
	}
	return "", RepoConfig{}, false
}

// HasAgentUsingExecutor returns true if any configured agent explicitly targets executorName.
func (c *Config) HasAgentUsingExecutor(executorName string) bool {
	needle := strings.ToLower(strings.TrimSpace(executorName))
	if needle == "" {
		return false
	}
	for _, agent := range c.Agents {
		if strings.EqualFold(strings.TrimSpace(agent.Executor), needle) {
			return true
		}
	}
	return false
}

// EventTimeoutDuration computes a safe per-event daemon execution deadline covering active executors.
func (c *Config) EventTimeoutDuration() time.Duration {
	best := 90 * time.Second
	if d := c.Executor.TimeoutDuration(); d > best {
		best = d
	}
	if c.Executors.Pi != nil && (c.Executors.Pi.Enabled || c.Executor.Type == "pi" || c.HasAgentUsingExecutor("pi")) {
		if d := c.Executors.Pi.TimeoutDuration(); d > best {
			best = d
		}
	}
	if c.Executors.ACP != nil && (c.Executors.ACP.Enabled || c.Executor.Type == "acp" || c.HasAgentUsingExecutor("acp")) {
		if d := c.Executors.ACP.TimeoutDuration(); d > best {
			best = d
		}
	}
	return best
}

// ReadAgentSoul loads an agent's SOUL.md (and optional MEMORY.md) if present, expanding confined {{fragment:<name>}} directives.
func (c *Config) ReadAgentSoul(agentName string) string {
	agent, ok := c.Agents[agentName]
	if !ok {
		return ""
	}
	fragDirs := make([]string, 0, 2)
	if strings.TrimSpace(c.WorkspaceRoot) != "" {
		fragDirs = append(fragDirs, filepath.Join(c.WorkspaceRoot, "agents", "fragments"))
	} else if strings.TrimSpace(agent.SoulFile) != "" {
		fragDirs = append(fragDirs, filepath.Join(filepath.Dir(filepath.Dir(agent.SoulFile)), "fragments"))
	}

	var parts []string
	if agent.SoulFile != "" {
		if b, err := os.ReadFile(agent.SoulFile); err == nil { // #nosec G304 -- workspace-scoped agent persona file
			if s := strings.TrimSpace(string(b)); s != "" {
				if expanded, expErr := ExpandPromptFragments(s, fragDirs...); expErr == nil {
					s = expanded
				}
				parts = append(parts, s)
			}
		}
	}
	if agent.MemoryFile != "" {
		if b, err := os.ReadFile(agent.MemoryFile); err == nil { // #nosec G304 -- workspace-scoped agent memory file
			if s := strings.TrimSpace(string(b)); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n\n---\n\n")
}

// LoadDotEnv parses a simple KEY=VALUE .env file without overwriting existing env vars.
// It deliberately exports parsed keys into the process environment because executors and
// CLI adapters resolve credentials by env-var name at dispatch time; real environment
// variables always win over .env entries.
func LoadDotEnv(path string) map[string]string {
	loaded := parseDotEnvFile(path)
	for k, v := range loaded {
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return loaded
}

func parseDotEnvFile(path string) map[string]string {
	loaded := make(map[string]string)
	raw, err := os.ReadFile(path) // #nosec G304 -- explicit workspace .env file
	if err != nil {
		return loaded
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k == "" {
			continue
		}
		loaded[k] = v
	}
	return loaded
}

// CodeRoots returns deduplicated existing directory paths from configured repository paths and agent CWDs.
func (c *Config) CodeRoots() []string {
	if c == nil {
		return nil
	}
	var raw []string
	repoKeys := make([]string, 0, len(c.Repos))
	for k := range c.Repos {
		repoKeys = append(repoKeys, k)
	}
	for _, k := range repoKeys {
		if p := strings.TrimSpace(c.Repos[k].Path); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	for _, ag := range c.Agents {
		if p := strings.TrimSpace(ag.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	if c.Executors.Pi != nil {
		if p := strings.TrimSpace(c.Executors.Pi.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	if c.Executors.ACP != nil {
		if p := strings.TrimSpace(c.Executors.ACP.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, cand := range raw {
		if cand == "" {
			continue
		}
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		info, statErr := os.Stat(abs)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}

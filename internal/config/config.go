// Package config loads a workspace's config.yaml and .env secrets with zero hardcoded tenant defaults.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

// Knowledge vault mode and Git write strategy constants.
const (
	VaultModeLocal = "local"
	VaultModeGit   = "git"

	GitWritePRBranch   = "pr_branch"
	GitWriteDirectPush = "direct_push"
	GitWriteReadonly   = "readonly"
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

var reProdEnvSegment = regexp.MustCompile(`(?i)(?:^|[-_.:/])(prod|production|prd)(?:$|[-_.:/])`)

// IsProductionOpsEnv reports whether env designates a production environment that must be
// protected against automated ops/deploy mutations.
func IsProductionOpsEnv(env string) bool {
	norm := strings.ToLower(strings.TrimSpace(env))
	if norm == "" {
		return false
	}
	switch norm {
	case "prod", "production", "prd", "生产", "生产环境", "线上", "线上环境":
		return true
	}
	return reProdEnvSegment.MatchString(norm)
}

// EffectiveAllowedOpsEnvs returns normalized non-production ops environments from g.AllowedOpsEnvs,
// defaulting to ["dev", "test", "uat"] when unset and always stripping production aliases.
func (g GateConfig) EffectiveAllowedOpsEnvs() []string {
	return normalizeAllowedOpsEnvs(g.AllowedOpsEnvs)
}

func normalizeAllowedOpsEnvs(raw []string) []string {
	if len(raw) == 0 {
		out := make([]string, len(defaultAllowedOpsEnvs))
		copy(out, defaultAllowedOpsEnvs)
		return out
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm := strings.ToLower(strings.TrimSpace(item))
		if norm == "" || IsProductionOpsEnv(norm) {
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
	Description        string            `json:"description,omitempty" yaml:"description,omitempty"`
	SoulFile           string            `json:"soul_file,omitempty" yaml:"soul_file,omitempty"`
	MemoryFile         string            `json:"memory_file,omitempty" yaml:"memory_file,omitempty"`
	RoutePrefix        string            `json:"route_prefix,omitempty" yaml:"route_prefix,omitempty"`
	RouteLabel         string            `json:"route_label,omitempty" yaml:"route_label,omitempty"`
	MentionAliases     []string          `json:"mention_aliases,omitempty" yaml:"mention_aliases,omitempty"`
	MatchChannels      []string          `json:"match_channels,omitempty" yaml:"match_channels,omitempty"`
	MatchThreads       []string          `json:"match_threads,omitempty" yaml:"match_threads,omitempty"`
	MatchThreadNames   []string          `json:"match_thread_names,omitempty" yaml:"match_thread_names,omitempty"`
	MatchKeywords      []string          `json:"match_keywords,omitempty" yaml:"match_keywords,omitempty"`
	ExclusiveThread    bool              `json:"exclusive_thread,omitempty" yaml:"exclusive_thread,omitempty"`
	Executor           string            `json:"executor,omitempty" yaml:"executor,omitempty"`
	OrchestratorTarget map[string]string `json:"orchestrator_target,omitempty" yaml:"orchestrator_target,omitempty"`
	AdmissionMode      string            `json:"admission_mode,omitempty" yaml:"admission_mode,omitempty"` // auto | observe
	IsolateWorktree    bool              `json:"isolate_worktree,omitempty" yaml:"isolate_worktree,omitempty"`
	CWD                string            `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	Model              string            `json:"model,omitempty" yaml:"model,omitempty"`
	Tools              []string          `json:"tools,omitempty" yaml:"tools,omitempty"`
	MaxConcurrent      int               `json:"max_concurrent,omitempty" yaml:"max_concurrent,omitempty"`
	CodeFixAllowlist   []string          `json:"code_fix_allowlist,omitempty" yaml:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs     []string          `json:"allowed_ops_envs,omitempty" yaml:"allowed_ops_envs,omitempty"`
	GroupEnvMap        map[string]string `json:"group_env_map,omitempty" yaml:"group_env_map,omitempty"`
	MissingCluePrompt  string            `json:"missing_clue_prompt,omitempty" yaml:"missing_clue_prompt,omitempty"`
	StormKeywords      []string          `json:"storm_keywords,omitempty" yaml:"storm_keywords,omitempty"`
	AutoReply          *bool             `json:"auto_reply,omitempty" yaml:"auto_reply,omitempty"`
	Env                map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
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
	if len(a.AllowedOpsEnvs) > 0 {
		return normalizeAllowedOpsEnvs(a.AllowedOpsEnvs)
	}
	return global.EffectiveAllowedOpsEnvs()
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

// ExecutorConfig configures the active execution backend.
type ExecutorConfig struct {
	Type                 string            `json:"type" yaml:"type"`
	Model                string            `json:"model,omitempty" yaml:"model,omitempty"`
	BaseURL              string            `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv            string            `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Command              []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Timeout              string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	RenderMode           string            `json:"render_mode,omitempty" yaml:"render_mode,omitempty"`
	StripThinkTags       *bool             `json:"strip_think_tags,omitempty" yaml:"strip_think_tags,omitempty"`
	MaxSystemPromptChars int               `json:"max_system_prompt_chars,omitempty" yaml:"max_system_prompt_chars,omitempty"`
	Env                  map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// EffectiveMaxSystemPromptChars returns MaxSystemPromptChars with a 24,000-rune default.
func (e ExecutorConfig) EffectiveMaxSystemPromptChars() int {
	if e.MaxSystemPromptChars <= 0 {
		return 24000
	}
	return e.MaxSystemPromptChars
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
	Name      string            `json:"name" yaml:"name"`
	Transport string            `json:"transport" yaml:"transport"` // stdio | http
	Command   []string          `json:"command,omitempty" yaml:"command,omitempty"`
	URL       string            `json:"url,omitempty" yaml:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// FeishuChannelConfig configures the optional built-in Feishu (`lark-cli`) Channel adapter.
type FeishuChannelConfig struct {
	Enabled               bool     `json:"enabled" yaml:"enabled"`
	CLIBin                string   `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	TenantDomain          string   `json:"tenant_domain,omitempty" yaml:"tenant_domain,omitempty"`
	AppID                 string   `json:"app_id,omitempty" yaml:"app_id,omitempty"`
	BotOpenID             string   `json:"bot_open_id,omitempty" yaml:"bot_open_id,omitempty"`
	DefaultChatID         string   `json:"default_chat_id,omitempty" yaml:"default_chat_id,omitempty"`
	WarnHours             float64  `json:"warn_hours,omitempty" yaml:"warn_hours,omitempty"`
	Events                []string `json:"events,omitempty" yaml:"events,omitempty"`
	RadarPollHistory      bool     `json:"radar_poll_history,omitempty" yaml:"radar_poll_history,omitempty"`
	ContextWindowMessages int      `json:"context_window_messages,omitempty" yaml:"context_window_messages,omitempty"`
}

const maxChannelContextWindowMessages = 10

// EffectiveContextWindowMessages returns ContextWindowMessages clamped to [0, 10].
func (f FeishuChannelConfig) EffectiveContextWindowMessages() int {
	if f.ContextWindowMessages <= 0 {
		return 0
	}
	if f.ContextWindowMessages > maxChannelContextWindowMessages {
		return maxChannelContextWindowMessages
	}
	return f.ContextWindowMessages
}

// TelegramChannelConfig configures the optional built-in pure-Go Telegram Bot API Channel adapter.
type TelegramChannelConfig struct {
	Enabled        bool     `json:"enabled" yaml:"enabled"`
	TokenEnv       string   `json:"token_env,omitempty" yaml:"token_env,omitempty"`
	APIBase        string   `json:"api_base,omitempty" yaml:"api_base,omitempty"`
	BotUsername    string   `json:"bot_username,omitempty" yaml:"bot_username,omitempty"`
	DefaultChatID  string   `json:"default_chat_id,omitempty" yaml:"default_chat_id,omitempty"`
	AllowedChatIDs []string `json:"allowed_chat_ids,omitempty" yaml:"allowed_chat_ids,omitempty"`
	PollTimeoutSec int      `json:"poll_timeout_sec,omitempty" yaml:"poll_timeout_sec,omitempty"`
}

// DingTalkChannelConfig configures the optional built-in DingTalk Channel backed strictly by `dws` CLI.
type DingTalkChannelConfig struct {
	Enabled                bool                `json:"enabled" yaml:"enabled"`
	CLIBin                 string              `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	Profile                string              `json:"profile,omitempty" yaml:"profile,omitempty"`
	ListenKind             string              `json:"listen_kind,omitempty" yaml:"listen_kind,omitempty"` // at-me | sender | group | all-direct | all-group
	Events                 []string            `json:"events,omitempty" yaml:"events,omitempty"`           // explicit dws event consume keys
	TargetChatID           string              `json:"target_chat_id,omitempty" yaml:"target_chat_id,omitempty"`
	TargetUserID           string              `json:"target_user_id,omitempty" yaml:"target_user_id,omitempty"`
	DefaultChatID          string              `json:"default_chat_id,omitempty" yaml:"default_chat_id,omitempty"`
	SendAs                 string              `json:"send_as,omitempty" yaml:"send_as,omitempty"`       // user | bot
	RobotCode              string              `json:"robot_code,omitempty" yaml:"robot_code,omitempty"` // required when send_as=bot
	ReplyMode              string              `json:"reply_mode,omitempty" yaml:"reply_mode,omitempty"` // quote | send
	AITag                  *bool               `json:"ai_tag,omitempty" yaml:"ai_tag,omitempty"`
	MaxCommandAge          string              `json:"max_command_age,omitempty" yaml:"max_command_age,omitempty"`
	StreamIdleTimeout      string              `json:"stream_idle_timeout,omitempty" yaml:"stream_idle_timeout,omitempty"`
	StreamMaxAge           string              `json:"stream_max_age,omitempty" yaml:"stream_max_age,omitempty"`
	CheckEventBus          bool                `json:"check_event_bus,omitempty" yaml:"check_event_bus,omitempty"`
	RadarPollHistory       bool                `json:"radar_poll_history,omitempty" yaml:"radar_poll_history,omitempty"`
	DisableAutoRadarPoll   *bool               `json:"disable_auto_radar_poll,omitempty" yaml:"disable_auto_radar_poll,omitempty"`
	ContextWindowMessages  int                 `json:"context_window_messages,omitempty" yaml:"context_window_messages,omitempty"`
	AliasGroups            map[string][]string `json:"alias_groups,omitempty" yaml:"alias_groups,omitempty"`
	GlobalMentionAliases   []string            `json:"global_mention_aliases,omitempty" yaml:"global_mention_aliases,omitempty"`
	PollAliasInterval      string              `json:"poll_alias_interval,omitempty" yaml:"poll_alias_interval,omitempty"`
	PollAliasWindow        string              `json:"poll_alias_window,omitempty" yaml:"poll_alias_window,omitempty"`
	PollAliasLimit         int                 `json:"poll_alias_limit,omitempty" yaml:"poll_alias_limit,omitempty"`
	MenuCooldown           string              `json:"menu_cooldown,omitempty" yaml:"menu_cooldown,omitempty"`
	PollOwnerDM            *bool               `json:"poll_owner_dm,omitempty" yaml:"poll_owner_dm,omitempty"`
	OwnerDMConversationID  string              `json:"owner_dm_conversation_id,omitempty" yaml:"owner_dm_conversation_id,omitempty"`
	PollOwnerDMMinInterval string              `json:"poll_owner_dm_min_interval,omitempty" yaml:"poll_owner_dm_min_interval,omitempty"`
	PollOwnerDMMaxInterval string              `json:"poll_owner_dm_max_interval,omitempty" yaml:"poll_owner_dm_max_interval,omitempty"`
	PollOwnerDMWindow      string              `json:"poll_owner_dm_window,omitempty" yaml:"poll_owner_dm_window,omitempty"`
	PollOwnerDMLimit       int                 `json:"poll_owner_dm_limit,omitempty" yaml:"poll_owner_dm_limit,omitempty"`
	BotAlertSenderPattern  string              `json:"bot_alert_sender_pattern,omitempty" yaml:"bot_alert_sender_pattern,omitempty"`
}

// ShouldPollRadarHistory reports whether DingTalk history polling is active for pending draft_reply approvals.
// When ListenKind is empty or "at-me" (which never delivers unmentioned Owner group replies over stream),
// on-demand polling for pending drafts is enabled by default unless DisableAutoRadarPoll is set to true.
func (d DingTalkChannelConfig) ShouldPollRadarHistory() bool {
	if d.RadarPollHistory {
		return true
	}
	kind := strings.ToLower(strings.TrimSpace(d.ListenKind))
	if kind == "" {
		kind = dingTalkListenKindAtMe
	}
	if kind == dingTalkListenKindAtMe {
		return d.DisableAutoRadarPoll == nil || !*d.DisableAutoRadarPoll
	}
	return false
}

// EffectiveContextWindowMessages returns ContextWindowMessages clamped to [0, 10].
func (d DingTalkChannelConfig) EffectiveContextWindowMessages() int {
	if d.ContextWindowMessages <= 0 {
		return 0
	}
	if d.ContextWindowMessages > maxChannelContextWindowMessages {
		return maxChannelContextWindowMessages
	}
	return d.ContextWindowMessages
}

const (
	dingTalkListenKindAtMe           = "at-me"
	defaultDingTalkMaxCommandAge     = 90 * time.Second
	defaultDingTalkStreamIdleTimeout = 30 * time.Minute
	defaultDingTalkStreamMaxAge      = 2 * time.Hour
	minDingTalkStreamRotation        = 5 * time.Minute
	defaultDingTalkPollAliasInterval = 15 * time.Second
	defaultDingTalkPollAliasWindow   = 60 * time.Minute
	defaultDingTalkPollAliasLimit    = 20
	defaultDingTalkMenuCooldown      = 25 * time.Second
	defaultDingTalkOwnerDMMinDelay   = 1 * time.Second
	defaultDingTalkOwnerDMMaxDelay   = 3 * time.Second
	defaultDingTalkPollOwnerDMWindow = 90 * time.Second
	defaultDingTalkPollOwnerDMLimit  = 50
)

// MaxCommandAgeDuration parses DingTalkChannelConfig.MaxCommandAge with a safe 90s fallback.
func (d DingTalkChannelConfig) MaxCommandAgeDuration() time.Duration {
	return ParseDurationOr(d.MaxCommandAge, defaultDingTalkMaxCommandAge)
}

// StreamIdleTimeoutDuration parses DingTalkChannelConfig.StreamIdleTimeout (default 30m, floor 5m, 0 when off).
func (d DingTalkChannelConfig) StreamIdleTimeoutDuration() time.Duration {
	return parseClampedStreamDuration(d.StreamIdleTimeout, defaultDingTalkStreamIdleTimeout)
}

// StreamMaxAgeDuration parses DingTalkChannelConfig.StreamMaxAge (default 2h, floor 5m, 0 when off).
func (d DingTalkChannelConfig) StreamMaxAgeDuration() time.Duration {
	return parseClampedStreamDuration(d.StreamMaxAge, defaultDingTalkStreamMaxAge)
}

// PollAliasIntervalDuration parses PollAliasInterval with a 15s default.
func (d DingTalkChannelConfig) PollAliasIntervalDuration() time.Duration {
	return ParseDurationOr(d.PollAliasInterval, defaultDingTalkPollAliasInterval)
}

// PollAliasWindowDuration parses PollAliasWindow with a 60m default.
func (d DingTalkChannelConfig) PollAliasWindowDuration() time.Duration {
	return ParseDurationOr(d.PollAliasWindow, defaultDingTalkPollAliasWindow)
}

// EffectivePollAliasLimit returns PollAliasLimit with a default of 20.
func (d DingTalkChannelConfig) EffectivePollAliasLimit() int {
	if d.PollAliasLimit <= 0 {
		return defaultDingTalkPollAliasLimit
	}
	return d.PollAliasLimit
}

// MenuCooldownDuration parses MenuCooldown (default 25s; 0 when explicitly disabled).
func (d DingTalkChannelConfig) MenuCooldownDuration() time.Duration {
	s := strings.ToLower(strings.TrimSpace(d.MenuCooldown))
	if s == "" {
		return defaultDingTalkMenuCooldown
	}
	if isDisabledDurationToken(s) {
		return 0
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return defaultDingTalkMenuCooldown
	}
	if parsed <= 0 {
		return 0
	}
	return parsed
}

// ShouldPollOwnerDM reports whether fallback owner self-DM polling is enabled (default true for at-me).
func (d DingTalkChannelConfig) ShouldPollOwnerDM() bool {
	if d.PollOwnerDM != nil {
		return *d.PollOwnerDM
	}
	kind := strings.ToLower(strings.TrimSpace(d.ListenKind))
	return kind == "" || kind == dingTalkListenKindAtMe
}

// PollOwnerDMBackoffBounds returns the adaptive backoff bounds for owner-DM polling (default 1s..3s).
func (d DingTalkChannelConfig) PollOwnerDMBackoffBounds() (minDelay, maxDelay time.Duration) {
	minDelay = ParseDurationOr(d.PollOwnerDMMinInterval, defaultDingTalkOwnerDMMinDelay)
	if minDelay < time.Second {
		minDelay = time.Second
	}
	maxDelay = ParseDurationOr(d.PollOwnerDMMaxInterval, defaultDingTalkOwnerDMMaxDelay)
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	return minDelay, maxDelay
}

// PollOwnerDMWindowDuration parses PollOwnerDMWindow with a 90s default.
func (d DingTalkChannelConfig) PollOwnerDMWindowDuration() time.Duration {
	return ParseDurationOr(d.PollOwnerDMWindow, defaultDingTalkPollOwnerDMWindow)
}

// EffectivePollOwnerDMLimit returns PollOwnerDMLimit with a default of 50.
func (d DingTalkChannelConfig) EffectivePollOwnerDMLimit() int {
	if d.PollOwnerDMLimit <= 0 {
		return defaultDingTalkPollOwnerDMLimit
	}
	return d.PollOwnerDMLimit
}

func isDisabledDurationToken(s string) bool {
	switch s {
	case "0", "0s", "off", "false", "disabled", "none":
		return true
	default:
		return false
	}
}

func parseClampedStreamDuration(raw string, fallback time.Duration) time.Duration {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return fallback
	}
	if isDisabledDurationToken(s) {
		return 0
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fallback
	}
	if parsed <= 0 {
		return 0
	}
	if parsed < minDingTalkStreamRotation {
		return minDingTalkStreamRotation
	}
	return parsed
}

// RouterConfig configures deterministic inbound event routing behavior.
type RouterConfig struct {
	DropUnmatchedGroupEvents bool `json:"drop_unmatched_group_events,omitempty" yaml:"drop_unmatched_group_events,omitempty"`
}

// DingTalkWebhookTargetConfig configures one HMAC-SHA256 signed DingTalk custom robot webhook target.
type DingTalkWebhookTargetConfig struct {
	GroupName      string `json:"group_name,omitempty" yaml:"group_name,omitempty"`
	ConversationID string `json:"conversation_id,omitempty" yaml:"conversation_id,omitempty"`
	Route          string `json:"route,omitempty" yaml:"route,omitempty"`
	WebhookURL     string `json:"webhook_url,omitempty" yaml:"webhook_url,omitempty"`
	WebhookURLEnv  string `json:"webhook_url_env,omitempty" yaml:"webhook_url_env,omitempty"`
	Secret         string `json:"secret,omitempty" yaml:"secret,omitempty"`         //nolint:gosec // G117: user-configured runtime secret field
	SecretEnv      string `json:"secret_env,omitempty" yaml:"secret_env,omitempty"` //nolint:gosec // G101: env var name, not a secret
}

// ResolveEndpoint returns the webhook URL and signing secret from env vars (if configured) or direct fields.
func (t DingTalkWebhookTargetConfig) ResolveEndpoint() (webhookURL, secret string) {
	if envName := strings.TrimSpace(t.WebhookURLEnv); envName != "" {
		webhookURL = strings.TrimSpace(os.Getenv(envName))
	}
	if webhookURL == "" {
		webhookURL = strings.TrimSpace(t.WebhookURL)
	}
	if envName := strings.TrimSpace(t.SecretEnv); envName != "" {
		secret = strings.TrimSpace(os.Getenv(envName))
	}
	if secret == "" {
		secret = strings.TrimSpace(t.Secret)
	}
	return webhookURL, secret
}

// DingTalkBroadcastConfig configures signed custom DingTalk webhook outbound targets
// for multi-group per-item confirmation broadcast cards.
type DingTalkBroadcastConfig struct {
	Enabled       bool                                   `json:"enabled" yaml:"enabled"`
	WebhookURL    string                                 `json:"webhook_url,omitempty" yaml:"webhook_url,omitempty"`
	WebhookURLEnv string                                 `json:"webhook_url_env,omitempty" yaml:"webhook_url_env,omitempty"`
	Secret        string                                 `json:"secret,omitempty" yaml:"secret,omitempty"`         //nolint:gosec // G117: user-configured runtime secret field
	SecretEnv     string                                 `json:"secret_env,omitempty" yaml:"secret_env,omitempty"` //nolint:gosec // G101: env var name, not a secret
	Timeout       string                                 `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Targets       map[string]DingTalkWebhookTargetConfig `json:"targets,omitempty" yaml:"targets,omitempty"`
}

// TimeoutDuration parses DingTalkBroadcastConfig.Timeout with a 10s fallback.
func (b DingTalkBroadcastConfig) TimeoutDuration() time.Duration {
	return ParseDurationOr(b.Timeout, 10*time.Second)
}

// ResolveTarget resolves the webhook URL, signing secret, and target metadata for targetID.
// When targetID matches a key in Targets (or matches ConversationID), that entry is preferred;
// missing URL/secret fields fall back to the top-level DingTalkBroadcastConfig fields/env vars.
func (b DingTalkBroadcastConfig) ResolveTarget(targetID string) (webhookURL, secret string, meta DingTalkWebhookTargetConfig, ok bool) {
	needle := strings.TrimSpace(targetID)
	if needle != "" && len(b.Targets) > 0 {
		if t, exact := b.Targets[needle]; exact {
			meta = t
			ok = true
		} else {
			for _, cand := range b.Targets {
				if strings.EqualFold(strings.TrimSpace(cand.ConversationID), needle) {
					meta = cand
					ok = true
					break
				}
			}
		}
	}
	webhookURL, secret = meta.ResolveEndpoint()
	if webhookURL == "" {
		if envName := strings.TrimSpace(b.WebhookURLEnv); envName != "" {
			webhookURL = strings.TrimSpace(os.Getenv(envName))
		}
		if webhookURL == "" {
			webhookURL = strings.TrimSpace(b.WebhookURL)
		}
	}
	if secret == "" {
		if envName := strings.TrimSpace(b.SecretEnv); envName != "" {
			secret = strings.TrimSpace(os.Getenv(envName))
		}
		if secret == "" {
			secret = strings.TrimSpace(b.Secret)
		}
	}
	if webhookURL != "" && needle == "" {
		ok = true
	}
	return webhookURL, secret, meta, ok && webhookURL != ""
}

// ChannelsConfig holds optional inbound/outbound IM channel adapter configurations.
type ChannelsConfig struct {
	Feishu            *FeishuChannelConfig     `json:"feishu,omitempty" yaml:"feishu,omitempty"`
	Telegram          *TelegramChannelConfig   `json:"telegram,omitempty" yaml:"telegram,omitempty"`
	DingTalk          *DingTalkChannelConfig   `json:"dingtalk,omitempty" yaml:"dingtalk,omitempty"`
	DingTalkBroadcast *DingTalkBroadcastConfig `json:"dingtalk_broadcast,omitempty" yaml:"dingtalk_broadcast,omitempty"`
}

// FeishuBaseTrackerConfig configures optional Feishu Bitable / Smart Table task synchronization.
type FeishuBaseTrackerConfig struct {
	Enabled         bool              `json:"enabled" yaml:"enabled"`
	BaseToken       string            `json:"base_token,omitempty" yaml:"base_token,omitempty"`
	TableID         string            `json:"table_id,omitempty" yaml:"table_id,omitempty"`
	CLIBin          string            `json:"cli_bin,omitempty" yaml:"cli_bin,omitempty"`
	StatusMapping   map[string]string `json:"status_mapping,omitempty" yaml:"status_mapping,omitempty"`
	FieldMapping    map[string]string `json:"field_mapping,omitempty" yaml:"field_mapping,omitempty"`
	SelectFields    []string          `json:"select_fields,omitempty" yaml:"select_fields,omitempty"`
	TriggerStatuses []string          `json:"trigger_statuses,omitempty" yaml:"trigger_statuses,omitempty"`
}

// TrackersConfig holds optional external task ledger configurations.
type TrackersConfig struct {
	FeishuBase *FeishuBaseTrackerConfig `json:"feishu_base,omitempty" yaml:"feishu_base,omitempty"`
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

// RemoteNodeConfig configures a controlled SSH or subprocess `xtwin node --stdio` remote node.
type RemoteNodeConfig struct {
	Host                 string   `json:"host,omitempty" yaml:"host,omitempty"`
	User                 string   `json:"user,omitempty" yaml:"user,omitempty"`
	Port                 int      `json:"port,omitempty" yaml:"port,omitempty"`
	IdentityFile         string   `json:"identity_file,omitempty" yaml:"identity_file,omitempty"`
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

func dedupTrimmedStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		clean := strings.TrimSpace(item)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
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
	ExpectedHosts                []string                       `json:"expected_hosts,omitempty" yaml:"expected_hosts,omitempty"`
	Webhooks                     map[string]WebhookSourceConfig `json:"webhooks,omitempty" yaml:"webhooks,omitempty"`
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
	Hybrid  *HybridExecutorConfig  `json:"hybrid,omitempty" yaml:"hybrid,omitempty"`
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
	defaultClassifierTimeout             = 5 * time.Second
	maxClassifierTimeout                 = 10 * time.Second
	defaultClassifierConfidenceThreshold = 0.75
	defaultClassifierCacheTTL            = 120 * time.Second
	defaultClassifierCacheSize           = 256
	defaultVisionMaxImages               = 3
	defaultVisionMaxImageBytes           = int64(6 * 1024 * 1024)
	defaultVisionTimeout                 = 15 * time.Second
)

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
	Enabled               bool                   `json:"enabled" yaml:"enabled"`
	FilterPureAck         *bool                  `json:"filter_pure_ack,omitempty" yaml:"filter_pure_ack,omitempty"`
	FilterPureCC          bool                   `json:"filter_pure_cc,omitempty" yaml:"filter_pure_cc,omitempty"`
	FilterDeferredProvide bool                   `json:"filter_deferred_provide,omitempty" yaml:"filter_deferred_provide,omitempty"`
	MinLength             *int                   `json:"min_length,omitempty" yaml:"min_length,omitempty"`
	MaxInlineChars        int                    `json:"max_inline_chars,omitempty" yaml:"max_inline_chars,omitempty"`
	MaxOtherMentions      int                    `json:"max_other_mentions,omitempty" yaml:"max_other_mentions,omitempty"`
	StormWindow           string                 `json:"storm_window,omitempty" yaml:"storm_window,omitempty"`
	IgnorePatterns        []string               `json:"ignore_patterns,omitempty" yaml:"ignore_patterns,omitempty"`
	Classifier            IntentClassifierConfig `json:"classifier,omitempty" yaml:"classifier,omitempty"`
	Vision                *VisionConfig          `json:"vision,omitempty" yaml:"vision,omitempty"`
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

// KnowledgeConfig configures the built-in zero-middleware knowledge engine and memory flywheel.
type KnowledgeConfig struct {
	Enabled           bool                  `json:"enabled" yaml:"enabled"`
	AutoCurateOnClose bool                  `json:"auto_curate_on_close,omitempty" yaml:"auto_curate_on_close,omitempty"`
	Vaults            []VaultConfig         `json:"vaults,omitempty" yaml:"vaults,omitempty"`
	Inject            KnowledgeInjectConfig `json:"inject,omitempty" yaml:"inject,omitempty"`
	Embedding         EmbeddingConfig       `json:"embedding,omitempty" yaml:"embedding,omitempty"`
}

// Config is the resolved runtime configuration for an XTwin workspace.
type Config struct {
	Version       string                      `json:"version" yaml:"version"`
	Preset        string                      `json:"preset" yaml:"preset"`
	Workspace     WorkspaceConfig             `json:"workspace" yaml:"workspace"`
	Store         StoreConfig                 `json:"store,omitempty" yaml:"store,omitempty"`
	Identity      IdentityConfig              `json:"identity" yaml:"identity"`
	Gate          GateConfig                  `json:"gate" yaml:"gate"`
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

// Load resolves workspaceRoot/configPath, loads .env without overwriting existing process env vars,
// parses YAML, applies sane defaults, and validates required invariants.
func Load(workspaceDir, explicitConfigPath string) (*Config, error) {
	cfgPath, wsRoot, err := resolvePaths(workspaceDir, explicitConfigPath)
	if err != nil {
		return nil, err
	}

	LoadDotEnv(filepath.Join(wsRoot, ".env"))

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
	expandYAMLStringEnvPlaceholders(&doc)

	var cfg Config
	if doc.Kind != 0 {
		if err := doc.Decode(&cfg); err != nil {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", cfgPath, err)).Wrap(err)
		}
	}

	cfg.WorkspaceRoot = wsRoot
	cfg.ConfigPath = cfgPath
	applyDefaults(&cfg)
	applyEnvOverrides(&cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func resolvePaths(workspaceDir, explicitConfigPath string) (cfgPath, wsRoot string, err error) {
	if explicit := strings.TrimSpace(explicitConfigPath); explicit != "" {
		absCfg, absErr := filepath.Abs(explicit)
		if absErr != nil {
			return "", "", errcode.ErrParamInvalid.Wrap(absErr)
		}
		if ws := strings.TrimSpace(workspaceDir); ws != "" {
			absWS, wsErr := filepath.Abs(ws)
			if wsErr != nil {
				return "", "", errcode.ErrParamInvalid.Wrap(wsErr)
			}
			return absCfg, absWS, nil
		}
		return absCfg, filepath.Dir(absCfg), nil
	}

	ws := strings.TrimSpace(workspaceDir)
	if ws == "" {
		ws = strings.TrimSpace(os.Getenv("XTWIN_WORKSPACE"))
	}
	if ws == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return "", "", errcode.ErrInternal.Wrap(wdErr)
		}
		ws = wd
	}
	absWS, absErr := filepath.Abs(ws)
	if absErr != nil {
		return "", "", errcode.ErrParamInvalid.Wrap(absErr)
	}
	for _, candidate := range []string{"config.yaml", "config.yml", filepath.Join("config", "config.yaml")} {
		p := filepath.Join(absWS, candidate)
		if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
			return p, absWS, nil
		}
	}
	return filepath.Join(absWS, "config.yaml"), absWS, nil
}

const (
	defaultVaultID    = "default"
	defaultMainBranch = "main"
)

func boolPtr(v bool) *bool {
	return &v
}

func intPtr(v int) *int {
	return &v
}

func applyDefaults(cfg *Config) {
	if cfg.Version == "" {
		cfg.Version = "1"
	}
	if cfg.Preset == "" {
		cfg.Preset = PresetSolo
	}
	if cfg.Workspace.Name == "" {
		cfg.Workspace.Name = filepath.Base(cfg.WorkspaceRoot)
	}
	if cfg.Workspace.ServiceLabel == "" {
		safeName := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(cfg.Workspace.Name), " ", "-"))
		if safeName == "" {
			safeName = defaultVaultID
		}
		cfg.Workspace.ServiceLabel = "io.xtwin." + safeName
	}
	if cfg.Workspace.TaskIDPrefix == "" {
		cfg.Workspace.TaskIDPrefix = "T"
	}
	cfg.Workspace.TaskIDPrefix = strings.ToUpper(strings.TrimSpace(cfg.Workspace.TaskIDPrefix))
	cfg.Workspace.DataDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.DataDir, "data")
	cfg.Workspace.LogDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.LogDir, "logs")
	cfg.Workspace.PluginsDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.PluginsDir, "plugins")

	if cfg.Identity.DisplayName == "" {
		cfg.Identity.DisplayName = "XTwin"
	}
	if cfg.Identity.ReplyPrefix == "" {
		cfg.Identity.ReplyPrefix = fmt.Sprintf("[%s]", cfg.Identity.DisplayName)
	}

	if cfg.Gate.Mode == "" {
		if cfg.Preset == PresetTeam {
			cfg.Gate.Mode = GateAllManual
		} else {
			cfg.Gate.Mode = GateAuto
		}
	}
	cfg.Gate.Mode = strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))

	if cfg.Executor.Type == "" {
		cfg.Executor.Type = "echo"
	}
	cfg.Executor.Type = strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
	if cfg.Executor.RenderMode == "" {
		cfg.Executor.RenderMode = "markdown"
	}
	if cfg.Executor.StripThinkTags == nil {
		cfg.Executor.StripThinkTags = boolPtr(true)
	}

	if cfg.Agents == nil {
		cfg.Agents = map[string]AgentConfig{
			"assistant": {
				Description: "Default XTwin assistant",
				RoutePrefix: "/ask",
				RouteLabel:  "General Assistant",
			},
		}
	}
	for name, agent := range cfg.Agents {
		if agent.SoulFile != "" {
			agent.SoulFile = resolveRelPath(cfg.WorkspaceRoot, agent.SoulFile, "")
		}
		if agent.MemoryFile != "" {
			agent.MemoryFile = resolveRelPath(cfg.WorkspaceRoot, agent.MemoryFile, "")
		}
		if agent.CWD != "" {
			agent.CWD = resolveRelPath(cfg.WorkspaceRoot, agent.CWD, "")
		}
		if agent.Executor != "" {
			agent.Executor = strings.ToLower(strings.TrimSpace(agent.Executor))
		}
		agent.AdmissionMode = strings.ToLower(strings.TrimSpace(agent.AdmissionMode))
		if agent.AdmissionMode == "" {
			agent.AdmissionMode = AdmissionModeAuto
		}
		cfg.Agents[name] = agent
	}
	if cfg.Executors.Pi != nil {
		if cfg.Executors.Pi.CWD != "" {
			cfg.Executors.Pi.CWD = resolveRelPath(cfg.WorkspaceRoot, cfg.Executors.Pi.CWD, "")
		}
		if cfg.Executors.Pi.SessionDir != "" {
			cfg.Executors.Pi.SessionDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Executors.Pi.SessionDir, "")
		} else {
			cfg.Executors.Pi.SessionDir = filepath.Join(cfg.Workspace.DataDir, "pi-sessions")
		}
	}
	if cfg.Roles.Default == "" {
		for name := range cfg.Agents {
			cfg.Roles.Default = name
			break
		}
	}
	if cfg.Budget.MonthlyLimitUSD > 0 && cfg.Budget.WarnPercent <= 0 {
		cfg.Budget.WarnPercent = 80
	}
	if cfg.Web.Enabled && strings.TrimSpace(cfg.Web.Addr) == "" {
		cfg.Web.Addr = "127.0.0.1:8080"
	}
	if strings.TrimSpace(cfg.Web.AuthTokenEnv) == "" {
		cfg.Web.AuthTokenEnv = DefaultWebAuthTokenEnv
	}
	if len(cfg.Web.ExpectedHosts) > 0 {
		cleaned := make([]string, 0, len(cfg.Web.ExpectedHosts))
		for _, h := range cfg.Web.ExpectedHosts {
			if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		cfg.Web.ExpectedHosts = cleaned
	}

	applyReliabilityAndKnowledgeDefaults(cfg)
}

func applyReliabilityAndKnowledgeDefaults(cfg *Config) {
	if cfg.Admission.FilterPureAck == nil {
		cfg.Admission.FilterPureAck = boolPtr(true)
	}
	if cfg.Admission.MinLength == nil {
		cfg.Admission.MinLength = intPtr(defaultAdmissionMinLength)
	}
	if cfg.Admission.MaxInlineChars == 0 {
		cfg.Admission.MaxInlineChars = 16384
	}
	if !cfg.Vision.Enabled && cfg.Admission.Vision != nil {
		cfg.Vision = *cfg.Admission.Vision
	}

	if strings.TrimSpace(cfg.Outbox.DedupTTL) == "" {
		cfg.Outbox.DedupTTL = "24h"
	}
	if strings.TrimSpace(cfg.Outbox.DeferredTTL) == "" {
		cfg.Outbox.DeferredTTL = "24h"
	}
	if cfg.Outbox.DeferredMaxItems == 0 {
		cfg.Outbox.DeferredMaxItems = 200
	}
	if cfg.Outbox.RetentionDays == 0 {
		cfg.Outbox.RetentionDays = 30
	}

	if cfg.Knowledge.Inject.Enabled == nil {
		cfg.Knowledge.Inject.Enabled = boolPtr(true)
	}
	if cfg.Knowledge.Inject.TopK == 0 {
		cfg.Knowledge.Inject.TopK = 3
	}
	if cfg.Knowledge.Inject.MaxChars == 0 {
		cfg.Knowledge.Inject.MaxChars = 2400
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.APIKeyEnv) == "" {
		cfg.Knowledge.Embedding.APIKeyEnv = "OPENAI_API_KEY"
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.Model) == "" {
		cfg.Knowledge.Embedding.Model = "text-embedding-3-small"
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.Timeout) == "" {
		cfg.Knowledge.Embedding.Timeout = "5s"
	}

	for i := range cfg.Knowledge.Vaults {
		v := &cfg.Knowledge.Vaults[i]
		v.ID = strings.TrimSpace(v.ID)
		if v.ID == "" && i == 0 {
			v.ID = defaultVaultID
		}
		v.Mode = strings.ToLower(strings.TrimSpace(v.Mode))
		if v.Mode == "" {
			v.Mode = VaultModeLocal
		}
		if v.Mode == VaultModeLocal {
			v.RootPath = resolveRelPath(cfg.WorkspaceRoot, v.RootPath, "vault")
		} else if strings.TrimSpace(v.RootPath) != "" {
			v.RootPath = resolveRelPath(cfg.WorkspaceRoot, v.RootPath, "")
		}
		if strings.TrimSpace(v.DraftsDir) == "" {
			v.DraftsDir = "00-Drafts"
		}
		if strings.TrimSpace(v.PublishedDir) == "" {
			v.PublishedDir = "01-Notes"
		}
		v.PublishedDirs = dedupTrimmedStrings(v.PublishedDirs)
		if strings.TrimSpace(v.GitDefaultBranch) == "" {
			v.GitDefaultBranch = defaultMainBranch
		}
		v.GitWriteStrategy = strings.ToLower(strings.TrimSpace(v.GitWriteStrategy))
		if v.GitWriteStrategy == "" {
			v.GitWriteStrategy = GitWritePRBranch
		}
	}

	for name, repo := range cfg.Repos {
		if repo.BlockQuickActions == nil {
			repo.BlockQuickActions = boolPtr(true)
		}
		cfg.Repos[name] = repo
	}

	if cfg.Channels.DingTalk != nil && strings.TrimSpace(cfg.Channels.DingTalk.MaxCommandAge) == "" {
		cfg.Channels.DingTalk.MaxCommandAge = "90s"
	}

	cfg.Store.Driver = strings.ToLower(strings.TrimSpace(cfg.Store.Driver))
	if cfg.Store.Driver == "" {
		cfg.Store.Driver = StoreDriverSQLite
	}
	if strings.TrimSpace(cfg.Store.DSNEnv) == "" {
		cfg.Store.DSNEnv = DefaultPostgresDSNEnv
	}
	if cfg.Store.MaxOpenConns == 0 {
		cfg.Store.MaxOpenConns = 25
	}
	if cfg.Store.MaxIdleConns == 0 {
		cfg.Store.MaxIdleConns = 5
	}
	if strings.TrimSpace(cfg.Store.NotifyChannel) == "" {
		cfg.Store.NotifyChannel = DefaultPostgresNotifyChannel
	}
}

func applyEnvOverrides(cfg *Config) {
	if owners := strings.TrimSpace(os.Getenv("XTWIN_OWNER_IDS")); owners != "" {
		cfg.Gate.OwnerIDs = ParseCSV(owners)
	}
	if dmThread := strings.TrimSpace(os.Getenv("XTWIN_OWNER_DM_THREAD_ID")); dmThread != "" {
		cfg.Gate.OwnerDMThreadID = dmThread
	}
	if mode := strings.TrimSpace(os.Getenv("XTWIN_GATE_MODE")); mode != "" {
		cfg.Gate.Mode = strings.ToUpper(mode)
	}
	if execType := strings.TrimSpace(os.Getenv("XTWIN_EXECUTOR_TYPE")); execType != "" {
		cfg.Executor.Type = strings.ToLower(execType)
	}
	if storeDriver := strings.TrimSpace(os.Getenv("XTWIN_STORE_DRIVER")); storeDriver != "" {
		cfg.Store.Driver = strings.ToLower(storeDriver)
	}
	if cfg.Channels.Feishu != nil {
		if v := strings.TrimSpace(os.Getenv("FEISHU_APP_ID")); v != "" {
			cfg.Channels.Feishu.AppID = v
		}
		if v := strings.TrimSpace(os.Getenv("FEISHU_BOT_OPEN_ID")); v != "" {
			cfg.Channels.Feishu.BotOpenID = v
		}
		if v := strings.TrimSpace(os.Getenv("FEISHU_TENANT_DOMAIN")); v != "" {
			cfg.Channels.Feishu.TenantDomain = v
		}
		if v := strings.TrimSpace(os.Getenv("FEISHU_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.Feishu.DefaultChatID = v
		} else if v := strings.TrimSpace(os.Getenv("FEISHU_GROUP_CHAT_ID")); v != "" && cfg.Channels.Feishu.DefaultChatID == "" {
			cfg.Channels.Feishu.DefaultChatID = v
		}
		if v := strings.TrimSpace(os.Getenv("LARK_CLI_COMMAND")); v != "" {
			cfg.Channels.Feishu.CLIBin = v
		}
	}
	if cfg.Channels.Telegram != nil {
		if v := strings.TrimSpace(os.Getenv("TELEGRAM_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.Telegram.DefaultChatID = v
		}
		if v := strings.TrimSpace(os.Getenv("TELEGRAM_API_BASE")); v != "" {
			cfg.Channels.Telegram.APIBase = v
		}
	}
	if cfg.Channels.DingTalk != nil {
		if v := strings.TrimSpace(os.Getenv("DWS_CLI_COMMAND")); v != "" {
			cfg.Channels.DingTalk.CLIBin = v
		}
		if v := strings.TrimSpace(os.Getenv("DWS_PROFILE")); v != "" {
			cfg.Channels.DingTalk.Profile = v
		}
		if v := strings.TrimSpace(os.Getenv("DINGTALK_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.DingTalk.DefaultChatID = v
		}
	}
	if cfg.Trackers.FeishuBase != nil {
		if v := strings.TrimSpace(os.Getenv("FEISHU_DEFAULT_BASE_TOKEN")); v != "" {
			cfg.Trackers.FeishuBase.BaseToken = v
		}
		if v := strings.TrimSpace(os.Getenv("FEISHU_DEFAULT_TABLE_ID")); v != "" {
			cfg.Trackers.FeishuBase.TableID = v
		}
	}
	if cfg.Executors.Multica != nil {
		if v := strings.TrimSpace(os.Getenv("MULTICA_PROFILE")); v != "" {
			cfg.Executors.Multica.Profile = v
		}
		if v := strings.TrimSpace(os.Getenv("MULTICA_WORKSPACE_ID")); v != "" {
			cfg.Executors.Multica.WorkspaceID = v
		}
		if v := strings.TrimSpace(os.Getenv("MULTICA_WORKSPACE_SLUG")); v != "" {
			cfg.Executors.Multica.WorkspaceSlug = v
		}
		if v := strings.TrimSpace(os.Getenv("MULTICA_CLI_COMMAND")); v != "" {
			cfg.Executors.Multica.CLIBin = v
		}
	}
	for name, rn := range cfg.RemoteNodes {
		prefix := "XTWIN_NODE_" + strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_")) + "_"
		if v := strings.TrimSpace(os.Getenv(prefix + "HOST")); v != "" {
			rn.Host = v
		}
		if v := strings.TrimSpace(os.Getenv(prefix + "USER")); v != "" {
			rn.User = v
		}
		if v := strings.TrimSpace(os.Getenv(prefix + "PORT")); v != "" {
			if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
				rn.Port = p
			}
		}
		if v := strings.TrimSpace(os.Getenv(prefix + "XTWIN_BIN")); v != "" {
			rn.XTwinBin = v
		}
		if v := strings.TrimSpace(os.Getenv(prefix + "ALLOWED_REPO_ROOTS")); v != "" {
			rn.AllowedRepoRoots = ParseCSV(v)
		}
		if v := strings.TrimSpace(os.Getenv(prefix + "ALLOWED_WORKTREE_ROOTS")); v != "" {
			rn.AllowedWorktreeRoots = ParseCSV(v)
		}
		cfg.RemoteNodes[name] = rn
	}
	if cfg.Executors.Pi != nil {
		if v := strings.TrimSpace(os.Getenv("PI_CLI_COMMAND")); v != "" {
			cfg.Executors.Pi.CLIBin = v
		}
	}
	for name, repo := range cfg.Repos {
		if repo.Path != "" {
			repo.Path = resolveRelPath(cfg.WorkspaceRoot, repo.Path, "")
		}
		if repo.Repo == "" {
			repo.Repo = name
		}
		if repo.DefaultBranch == "" && len(repo.AllowedBases) == 0 {
			repo.DefaultBranch = defaultMainBranch
		}
		repo.Forge = strings.ToLower(strings.TrimSpace(repo.Forge))
		if repo.Forge == "" {
			repo.Forge = ForgeGitHub
		}
		cfg.Repos[name] = repo
	}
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
	return best
}

// Validate checks critical configuration invariants.
func (c *Config) Validate() error {
	switch c.Gate.Mode {
	case GateAuto, GateAutoLowRisk, GateAllManual:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported gate.mode %q (expected AUTO, AUTO_LOW_RISK, or ALL_MANUAL)", c.Gate.Mode))
	}
	switch strings.ToLower(strings.TrimSpace(c.Executor.RenderMode)) {
	case "", "markdown", "compact":
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("executor.render_mode %q is invalid (expected markdown or compact)", c.Executor.RenderMode))
	}
	if len(c.Agents) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("at least one agent must be configured under agents")
	}
	if _, ok := c.Agents[c.Roles.Default]; !ok {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("roles.default %q does not exist in agents", c.Roles.Default))
	}
	for name, agent := range c.Agents {
		switch strings.ToLower(strings.TrimSpace(agent.AdmissionMode)) {
		case "", AdmissionModeAuto, AdmissionModeObserve:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("agents.%s.admission_mode %q is invalid (expected auto or observe)", name, agent.AdmissionMode))
		}
		for i, kw := range agent.MatchKeywords {
			if _, err := regexp.Compile(kw); err != nil {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("agents.%s.match_keywords[%d] invalid RE2 regex %q: %v", name, i, kw, err)).Wrap(err)
			}
		}
	}
	for pIdx, pm := range c.Plugins {
		for i, kw := range pm.MatchKeywords {
			if _, err := regexp.Compile(kw); err != nil {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("plugins[%d].match_keywords[%d] invalid RE2 regex %q: %v", pIdx, i, kw, err)).Wrap(err)
			}
		}
	}
	if err := c.validateAdmission(); err != nil {
		return err
	}
	if err := c.validateOutbox(); err != nil {
		return err
	}
	if err := c.validateRepos(); err != nil {
		return err
	}
	if c.Channels.Feishu != nil && c.Channels.Feishu.ContextWindowMessages < 0 {
		return errcode.ErrConfigInvalid.WithMsg("channels.feishu.context_window_messages must be >= 0")
	}
	if c.Channels.DingTalk != nil {
		if c.Channels.DingTalk.ContextWindowMessages < 0 {
			return errcode.ErrConfigInvalid.WithMsg("channels.dingtalk.context_window_messages must be >= 0")
		}
		if err := validatePositiveDuration("channels.dingtalk.max_command_age", c.Channels.DingTalk.MaxCommandAge); err != nil {
			return err
		}
		if err := validateOptionalStreamDuration("channels.dingtalk.stream_idle_timeout", c.Channels.DingTalk.StreamIdleTimeout); err != nil {
			return err
		}
		if err := validateOptionalStreamDuration("channels.dingtalk.stream_max_age", c.Channels.DingTalk.StreamMaxAge); err != nil {
			return err
		}
	}
	if c.Channels.DingTalkBroadcast != nil {
		if err := validatePositiveDuration("channels.dingtalk_broadcast.timeout", c.Channels.DingTalkBroadcast.Timeout); err != nil {
			return err
		}
	}
	if err := validatePositiveDuration("scheduler.radar_auto_resolve_interval", c.Scheduler.RadarAutoResolveInterval); err != nil {
		return err
	}
	for i, raw := range c.Scheduler.SLAReminderIntervals {
		field := fmt.Sprintf("scheduler.sla_reminder_intervals[%d]", i)
		if strings.TrimSpace(raw) == "" {
			return errcode.ErrConfigInvalid.WithMsg(field + " must not be empty")
		}
		if err := validatePositiveDuration(field, raw); err != nil {
			return err
		}
	}
	if pubURL := strings.TrimSpace(c.Web.PublicURL); pubURL != "" {
		u, uErr := url.Parse(pubURL)
		if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("web.public_url %q must be a valid http:// or https:// URL", c.Web.PublicURL))
		}
	}
	for i, h := range c.Web.ExpectedHosts {
		if strings.Contains(h, "://") || strings.ContainsAny(h, "/?#@ \t\r\n") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("web.expected_hosts[%d] %q must be a host or host:port without URL scheme or path", i, h))
		}
	}
	for srcName, wh := range c.Web.Webhooks {
		switch strings.ToLower(strings.TrimSpace(wh.AdmissionMode)) {
		case "", AdmissionModeAuto, AdmissionModeObserve:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("web.webhooks.%s.admission_mode %q is invalid (expected auto or observe)", srcName, wh.AdmissionMode))
		}
	}
	for nodeName, rn := range c.RemoteNodes {
		hasRoots := strings.TrimSpace(rn.AllowedRoot) != "" || rn.HasDualRoots()
		if !hasRoots && len(rn.Command) == 0 {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s requires allowed_root or allowed_repo_roots/allowed_worktree_roots", nodeName))
		}
		if strings.HasPrefix(strings.TrimSpace(rn.Host), "-") || strings.HasPrefix(strings.TrimSpace(rn.User), "-") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s host/user must not start with '-'", nodeName))
		}
		if strings.HasPrefix(strings.TrimSpace(rn.ControlPath), "-") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.control_path must not start with '-'", nodeName))
		}
	}
	if err := c.validateStore(); err != nil {
		return err
	}
	return c.validateKnowledge()
}

var reSQLIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (c *Config) validateStore() error {
	switch strings.ToLower(strings.TrimSpace(c.Store.Driver)) {
	case "", StoreDriverSQLite, StoreDriverPostgres:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported store.driver %q (expected sqlite or postgres)", c.Store.Driver))
	}
	if c.Store.MaxOpenConns < 0 {
		return errcode.ErrConfigInvalid.WithMsg("store.max_open_conns must be >= 0")
	}
	if c.Store.MaxIdleConns < 0 {
		return errcode.ErrConfigInvalid.WithMsg("store.max_idle_conns must be >= 0")
	}
	if ch := strings.TrimSpace(c.Store.NotifyChannel); ch != "" && !reSQLIdent.MatchString(ch) {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("store.notify_channel %q must be a valid SQL identifier", ch))
	}
	return nil
}

func (c *Config) validateAdmission() error {
	if c.Admission.MinLength != nil && *c.Admission.MinLength < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.min_length must be >= 0")
	}
	if c.Admission.MaxInlineChars < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.max_inline_chars must be >= 0")
	}
	if sw := strings.ToLower(strings.TrimSpace(c.Admission.StormWindow)); sw != "" && !isDisabledDurationToken(sw) {
		if _, err := time.ParseDuration(sw); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.storm_window invalid duration %q: %v", c.Admission.StormWindow, err)).Wrap(err)
		}
	}
	for i, pat := range c.Admission.IgnorePatterns {
		if _, err := regexp.Compile(pat); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.ignore_patterns[%d] invalid RE2 regex %q: %v", i, pat, err)).Wrap(err)
		}
	}
	if _, ok := NormalizeClassifierProtocol(c.Admission.Classifier.Protocol); !ok {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.classifier.protocol %q is unsupported (use auto, openai-completions, openai-responses, or anthropic-messages)", c.Admission.Classifier.Protocol))
	}
	if err := validatePositiveDuration("admission.classifier.timeout", c.Admission.Classifier.Timeout); err != nil {
		return err
	}
	if err := validateOptionalStreamDuration("admission.classifier.cache_ttl", c.Admission.Classifier.CacheTTL); err != nil {
		return err
	}
	if c.Admission.Classifier.CacheSize < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.classifier.cache_size must be >= 0")
	}
	if c.Admission.Classifier.ConfidenceThreshold < 0 || c.Admission.Classifier.ConfidenceThreshold > 1 {
		return errcode.ErrConfigInvalid.WithMsg("admission.classifier.confidence_threshold must be between 0 and 1")
	}
	effVis := c.Vision
	if !effVis.Enabled && c.Admission.Vision != nil {
		effVis = *c.Admission.Vision
	}
	if effVis.MaxImages < 0 {
		return errcode.ErrConfigInvalid.WithMsg("vision.max_images must be >= 0")
	}
	if effVis.MaxImageBytes < 0 {
		return errcode.ErrConfigInvalid.WithMsg("vision.max_image_bytes must be >= 0")
	}
	return validatePositiveDuration("vision.timeout", effVis.Timeout)
}

func (c *Config) validateOutbox() error {
	if err := validatePositiveDuration("outbox.dedup_ttl", c.Outbox.DedupTTL); err != nil {
		return err
	}
	if err := validatePositiveDuration("outbox.deferred_ttl", c.Outbox.DeferredTTL); err != nil {
		return err
	}
	if c.Outbox.DeferredMaxItems < 0 {
		return errcode.ErrConfigInvalid.WithMsg("outbox.deferred_max_items must be >= 0")
	}
	if c.Outbox.RetentionDays < 0 {
		return errcode.ErrConfigInvalid.WithMsg("outbox.retention_days must be >= 0")
	}
	return nil
}

func (c *Config) validateRepos() error {
	for name, repo := range c.Repos {
		forge := strings.ToLower(strings.TrimSpace(repo.Forge))
		switch forge {
		case "", ForgeGitHub, ForgeGitCode, ForgeGitLab:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.forge %q is unsupported (expected github, gitcode, or gitlab)", name, repo.Forge))
		}
		allowedSet := make(map[string]struct{}, len(repo.AllowedBases))
		for _, rawBase := range repo.AllowedBases {
			b := strings.TrimSpace(rawBase)
			if !isValidRepoBranchName(b) {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.allowed_bases contains invalid branch name %q", name, rawBase))
			}
			allowedSet[b] = struct{}{}
		}
		if def := strings.TrimSpace(repo.DefaultBranch); def != "" && len(allowedSet) > 0 {
			if _, ok := allowedSet[def]; !ok {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.default_branch %q must be included in allowed_bases", name, repo.DefaultBranch))
			}
		}
		seenCtx := make(map[string]string, len(repo.ContextRules))
		for _, rule := range repo.ContextRules {
			ctxKey := strings.TrimSpace(rule.Context)
			base := strings.TrimSpace(rule.Base)
			if ctxKey == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules contains empty context", name))
			}
			if !isValidRepoBranchName(base) {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules[%q] has invalid base branch %q", name, ctxKey, rule.Base))
			}
			if len(allowedSet) > 0 {
				if _, ok := allowedSet[base]; !ok {
					return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules[%q] base %q must be included in allowed_bases", name, ctxKey, base))
				}
			}
			if prev, dup := seenCtx[ctxKey]; dup && prev != base {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules has conflicting bases for context %q", name, ctxKey))
			}
			seenCtx[ctxKey] = base
		}
	}
	return nil
}

var repoBranchNamePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,200}$`)

func isValidRepoBranchName(name string) bool {
	if name == "" ||
		strings.Contains(name, "..") ||
		strings.Contains(name, "//") ||
		strings.Contains(name, "@{") ||
		strings.HasPrefix(name, "/") ||
		strings.HasPrefix(name, "-") ||
		strings.HasPrefix(name, ".") ||
		strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") {
		return false
	}
	return repoBranchNamePattern.MatchString(name)
}

func (c *Config) validateKnowledge() error {
	if c.Knowledge.Inject.TopK < 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.inject.top_k must be >= 0")
	}
	if c.Knowledge.Inject.MaxChars < 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.inject.max_chars must be >= 0")
	}
	if err := validatePositiveDuration("knowledge.embedding.timeout", c.Knowledge.Embedding.Timeout); err != nil {
		return err
	}
	if c.Knowledge.Enabled && len(c.Knowledge.Vaults) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.vaults must define at least one vault when knowledge.enabled is true")
	}
	seenIDs := make(map[string]struct{}, len(c.Knowledge.Vaults))
	for i, v := range c.Knowledge.Vaults {
		id := strings.TrimSpace(v.ID)
		if id == "" {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].id must not be empty", i))
		}
		if _, dup := seenIDs[id]; dup {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].id %q is duplicated", i, id))
		}
		seenIDs[id] = struct{}{}

		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		switch mode {
		case VaultModeLocal:
			if c.Knowledge.Enabled && strings.TrimSpace(v.RootPath) == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].root_path must not be empty for local mode", i))
			}
		case VaultModeGit:
			if c.Knowledge.Enabled && strings.TrimSpace(v.GitRemoteURL) == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].git_remote_url must not be empty for git mode", i))
			}
			ws := strings.ToLower(strings.TrimSpace(v.GitWriteStrategy))
			switch ws {
			case "", GitWritePRBranch, GitWriteDirectPush, GitWriteReadonly:
			default:
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].git_write_strategy %q is invalid (expected pr_branch, direct_push, or readonly)", i, v.GitWriteStrategy))
			}
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].mode %q is invalid (expected local or git)", i, v.Mode))
		}
	}
	return nil
}

func validatePositiveDuration(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q is not a valid duration: %v", field, raw, err)).Wrap(err)
	}
	if d <= 0 {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q must be > 0", field, raw))
	}
	return nil
}

func validateOptionalStreamDuration(field, raw string) error {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || isDisabledDurationToken(s) {
		return nil
	}
	if _, err := time.ParseDuration(s); err != nil {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q is not a valid duration: %v", field, raw, err)).Wrap(err)
	}
	return nil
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

// ValidateAgentSoulFragments checks all configured workspace agent SOUL.md files for invalid, missing,
// or symlinked {{fragment:<name>}} directives and returns human-readable error descriptions.
func (c *Config) ValidateAgentSoulFragments() []string {
	if c == nil || len(c.Agents) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Agents))
	for name := range c.Agents {
		names = append(names, name)
	}
	sort.Strings(names)

	var problems []string
	for _, name := range names {
		ag := c.Agents[name]
		if strings.TrimSpace(ag.SoulFile) == "" {
			continue
		}
		b, err := os.ReadFile(ag.SoulFile) // #nosec G304 -- workspace-scoped agent persona file
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" || !strings.Contains(s, "{{fragment:") {
			continue
		}
		var fragDirs []string
		if strings.TrimSpace(c.WorkspaceRoot) != "" {
			fragDirs = append(fragDirs, filepath.Join(c.WorkspaceRoot, "agents", "fragments"))
		} else {
			fragDirs = append(fragDirs, filepath.Join(filepath.Dir(filepath.Dir(ag.SoulFile)), "fragments"))
		}
		if _, expErr := ExpandPromptFragments(s, fragDirs...); expErr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, expErr))
		}
	}
	return problems
}

// LoadDotEnv parses a simple KEY=VALUE .env file without overwriting existing env vars.
// It deliberately exports parsed keys into the process environment because executors and
// CLI adapters resolve credentials by env-var name at dispatch time; real environment
// variables always win over .env entries.
func LoadDotEnv(path string) map[string]string {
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
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return loaded
}

// ParseCSV splits a comma- or whitespace-separated list into trimmed non-empty tokens.
func ParseCSV(raw string) []string {
	cleaned := strings.ReplaceAll(raw, ",", " ")
	fields := strings.Fields(cleaned)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if t := strings.TrimSpace(f); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func resolveRelPath(root, configured, fallbackRel string) string {
	val := strings.TrimSpace(configured)
	if val == "" || (strings.HasPrefix(val, "${") && strings.HasSuffix(val, "}")) {
		if fallbackRel == "" {
			return ""
		}
		val = fallbackRel
	}
	if val == "~" || strings.HasPrefix(val, "~/") {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			if val == "~" {
				return filepath.Clean(home)
			}
			return filepath.Clean(filepath.Join(home, strings.TrimPrefix(val, "~/")))
		}
	}
	if filepath.IsAbs(val) {
		return filepath.Clean(val)
	}
	return filepath.Join(root, val)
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

var reYAMLEnvPlaceholder = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandYAMLStringEnvPlaceholders expands ${VAR_NAME} placeholders inside YAML string scalar values
// when the corresponding environment variable is set and non-empty (leaving unset placeholders intact
// for offline verification and preventing YAML structural injection).
func expandYAMLStringEnvPlaceholders(node *yaml.Node) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			expandYAMLStringEnvPlaceholders(child)
		}
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			expandYAMLStringEnvPlaceholders(node.Content[i])
		}
	case yaml.ScalarNode:
		if (node.Tag == "!!str" || node.Tag == "") && strings.Contains(node.Value, "${") {
			node.Value = reYAMLEnvPlaceholder.ReplaceAllStringFunc(node.Value, func(match string) string {
				name := match[2 : len(match)-1]
				if val, ok := os.LookupEnv(name); ok && strings.TrimSpace(val) != "" {
					return val
				}
				return match
			})
		}
	}
}

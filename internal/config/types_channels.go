package config

import (
	"os"
	"sort"
	"strings"
	"time"
)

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

// IsInvalidDingTalkDMTarget reports whether a DingTalk DM target uses a group conversation ID (cid...)
// or an empty dm: prefix instead of a valid direct openDingTalkId.
func IsInvalidDingTalkDMTarget(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "dm:") {
		inner := strings.TrimSpace(strings.TrimPrefix(s, "dm:"))
		return inner == "" || strings.HasPrefix(inner, "cid")
	}
	return strings.HasPrefix(s, "cid")
}

// EffectivePollOwnerDMLimit returns PollOwnerDMLimit with a default of 50.
func (d DingTalkChannelConfig) EffectivePollOwnerDMLimit() int {
	if d.PollOwnerDMLimit <= 0 {
		return defaultDingTalkPollOwnerDMLimit
	}
	return d.PollOwnerDMLimit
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

// DingTalkWebhookTargetConfig configures one HMAC-SHA256 signed DingTalk custom robot webhook target.
type DingTalkWebhookTargetConfig struct {
	GroupName      string   `json:"group_name,omitempty" yaml:"group_name,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty" yaml:"conversation_id,omitempty"`
	Route          string   `json:"route,omitempty" yaml:"route,omitempty"`
	Services       []string `json:"services,omitempty" yaml:"services,omitempty"`
	Tags           []string `json:"tags,omitempty" yaml:"tags,omitempty"`
	DeliveryMode   string   `json:"delivery_mode,omitempty" yaml:"delivery_mode,omitempty"` // webhook | card
	WebhookURL     string   `json:"webhook_url,omitempty" yaml:"webhook_url,omitempty"`
	WebhookURLEnv  string   `json:"webhook_url_env,omitempty" yaml:"webhook_url_env,omitempty"`
	Secret         string   `json:"secret,omitempty" yaml:"secret,omitempty"`         //nolint:gosec // G117: user-configured runtime secret field
	SecretEnv      string   `json:"secret_env,omitempty" yaml:"secret_env,omitempty"` //nolint:gosec // G101: env var name, not a secret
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

// ResolveTargetsByService returns deterministic, deduplicated target keys matching service (case-insensitive).
func (b DingTalkBroadcastConfig) ResolveTargetsByService(service string) []string {
	return b.resolveTargetsByAttr(service, func(t DingTalkWebhookTargetConfig) []string { return t.Services })
}

// MatchTargetsByService resolves exact service matches first, falling back to longest substring pattern matches.
func (b DingTalkBroadcastConfig) MatchTargetsByService(service string) []string {
	if exact := b.ResolveTargetsByService(service); len(exact) > 0 {
		return exact
	}
	want := strings.ToLower(strings.TrimSpace(service))
	if want == "" || len(b.Targets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(b.Targets))
	for k := range b.Targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	bestLen := 0
	var out []string
	for _, k := range keys {
		if strings.EqualFold(k, "default") {
			continue
		}
		targetBest := 0
		for _, cand := range b.Targets[k].Services {
			pat := strings.ToLower(strings.TrimSpace(cand))
			if pat != "" && strings.Contains(want, pat) && len(pat) > targetBest {
				targetBest = len(pat)
			}
		}
		if targetBest == 0 {
			continue
		}
		if targetBest > bestLen {
			bestLen = targetBest
			out = []string{k}
		} else if targetBest == bestLen {
			out = append(out, k)
		}
	}
	return out
}

// ResolveTargetsByTag returns deterministic, deduplicated target keys matching tag (case-insensitive).
func (b DingTalkBroadcastConfig) ResolveTargetsByTag(tag string) []string {
	return b.resolveTargetsByAttr(tag, func(t DingTalkWebhookTargetConfig) []string { return t.Tags })
}

func (b DingTalkBroadcastConfig) resolveTargetsByAttr(needle string, getter func(DingTalkWebhookTargetConfig) []string) []string {
	want := strings.ToLower(strings.TrimSpace(needle))
	if want == "" || len(b.Targets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(b.Targets))
	for k := range b.Targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		for _, cand := range getter(b.Targets[k]) {
			if strings.ToLower(strings.TrimSpace(cand)) == want {
				out = append(out, k)
				break
			}
		}
	}
	return out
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

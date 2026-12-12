package pluginhost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	jsonRPCVersion         = "2.0"
	jsonRPCMethodNotFound  = -32601
	defaultL2JobInterval   = 5 * time.Minute
	defaultL2PollInterval  = 2 * time.Second
	defaultL2InboundPath   = "/events"
	defaultL2HealthPath    = "/health"
	l2ListenModePoll       = "poll"
	l2ListenModeWebhook    = "webhook"
	l2ListenModeSSE        = "sse"
	l2ListenModeStream     = "stream"
	envJobInterval         = "XTWIN_JOB_INTERVAL"
	envTrackerWatchable    = "XTWIN_TRACKER_WATCHABLE"
	envForgeIssues         = "XTWIN_FORGE_ISSUES"
	envChannelCapabilities = "XTWIN_CHANNEL_CAPABILITIES"
	envChannelListenMode   = "XTWIN_CHANNEL_LISTEN_MODE"
	envChannelListenAddr   = "XTWIN_CHANNEL_LISTEN_ADDR"
	envChannelInboundPath  = "XTWIN_CHANNEL_INBOUND_PATH"
	envChannelStreamURL    = "XTWIN_CHANNEL_STREAM_URL"
	envChannelPollInterval = "XTWIN_CHANNEL_POLL_INTERVAL"
	envChannelSecret       = "XTWIN_CHANNEL_WEBHOOK_SECRET" //nolint:gosec // G101: env var key name, not a secret value
)

type l2Client interface {
	Name() string
	Manifest() sdk.PluginManifest
	Stages() []sdk.HookStage
	CallRPC(ctx context.Context, method string, params any) (json.RawMessage, error)
	Evaluate(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error)
	Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error)
	Health(ctx context.Context) sdk.HealthReport
	ListenChannel(ctx context.Context, opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) error
}

type l2ManifestOptions struct {
	Interval      time.Duration
	Watchable     bool
	IssueForge    bool
	ChannelCaps   sdk.ChannelCapabilities
	ListenMode    string
	ListenAddr    string
	InboundPath   string
	StreamURL     string
	PollInterval  time.Duration
	WebhookSecret string
}

type rawL2ManifestYAML struct {
	Interval      string    `yaml:"interval"`
	Watchable     *bool     `yaml:"watchable"`
	IssueForge    *bool     `yaml:"issue_forge"`
	Capabilities  yaml.Node `yaml:"capabilities"`
	ListenMode    string    `yaml:"listen_mode"`
	ListenAddr    string    `yaml:"listen_addr"`
	InboundPath   string    `yaml:"inbound_path"`
	StreamURL     string    `yaml:"stream_url"`
	PollInterval  string    `yaml:"poll_interval"`
	WebhookSecret string    `yaml:"webhook_secret"`
}

type l2ChannelCapsYAML struct {
	SupportsInboundListen    bool `yaml:"supports_inbound_listen"`
	SupportsOwnerDM          bool `yaml:"supports_owner_dm"`
	SupportsStreamStatus     bool `yaml:"supports_stream_status"`
	SupportsInteractiveCards bool `yaml:"supports_interactive_cards"`
	SupportsMenuCardContext  bool `yaml:"supports_menu_card_context"`
	SupportsCardRef          bool `yaml:"supports_card_ref"`
	SupportsProgressCards    bool `yaml:"supports_progress_cards"`
	SupportsEventEnrichment  bool `yaml:"supports_event_enrichment"`
	SupportsAttachments      bool `yaml:"supports_attachments"`
	SupportsCommentReplies   bool `yaml:"supports_comment_replies"`
	SupportsThreadActivity   bool `yaml:"supports_thread_activity"`
}

func (c l2ChannelCapsYAML) toSDK() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		SupportsInboundListen:    c.SupportsInboundListen,
		SupportsOwnerDM:          c.SupportsOwnerDM,
		SupportsStreamStatus:     c.SupportsStreamStatus,
		SupportsInteractiveCards: c.SupportsInteractiveCards,
		SupportsMenuCardContext:  c.SupportsMenuCardContext,
		SupportsCardRef:          c.SupportsCardRef,
		SupportsProgressCards:    c.SupportsProgressCards,
		SupportsEventEnrichment:  c.SupportsEventEnrichment,
		SupportsAttachments:      c.SupportsAttachments,
		SupportsCommentReplies:   c.SupportsCommentReplies,
		SupportsThreadActivity:   c.SupportsThreadActivity,
	}
}

func resolveL2ManifestOptions(m sdk.PluginManifest) (l2ManifestOptions, error) {
	opts := l2ManifestOptions{
		InboundPath:  defaultL2InboundPath,
		PollInterval: defaultL2PollInterval,
	}
	if m.Kind == sdk.PluginKindJob {
		opts.Interval = defaultL2JobInterval
	}

	var rawYAML rawL2ManifestYAML
	if m.SourcePath != "" && strings.EqualFold(filepath.Base(m.SourcePath), "plugin.yaml") {
		rawBytes, err := os.ReadFile(m.SourcePath) // #nosec G304 -- scoped plugin.yaml manifest path
		if err != nil {
			return opts, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed reading %s: %v", m.SourcePath, err)).Wrap(err)
		}
		if err := yaml.Unmarshal(rawBytes, &rawYAML); err != nil {
			return opts, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", m.SourcePath, err)).Wrap(err)
		}
	}

	if err := applyYAMLOptions(&opts, rawYAML, m.Name); err != nil {
		return opts, err
	}
	if err := applyEnvOptions(&opts, m.Env, m.Name); err != nil {
		return opts, err
	}

	if opts.ListenAddr != "" && opts.ListenMode == "" {
		opts.ListenMode = l2ListenModeWebhook
	}
	if opts.StreamURL != "" && opts.ListenMode == "" {
		opts.ListenMode = l2ListenModeSSE
	}
	if opts.ListenMode != "" {
		opts.ChannelCaps.SupportsInboundListen = true
	}
	if opts.ChannelCaps.SupportsInboundListen && opts.ListenMode == "" {
		opts.ListenMode = l2ListenModePoll
	}
	if !strings.HasPrefix(opts.InboundPath, "/") {
		opts.InboundPath = "/" + opts.InboundPath
	}
	return opts, nil
}

func applyYAMLOptions(opts *l2ManifestOptions, rawYAML rawL2ManifestYAML, pluginName string) error {
	if s := strings.TrimSpace(rawYAML.Interval); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid interval %q", pluginName, rawYAML.Interval))
		}
		opts.Interval = d
	}
	if rawYAML.Watchable != nil {
		opts.Watchable = *rawYAML.Watchable
	}
	if rawYAML.IssueForge != nil {
		opts.IssueForge = *rawYAML.IssueForge
	}
	if rawYAML.Capabilities.Kind != 0 {
		switch rawYAML.Capabilities.Kind {
		case yaml.SequenceNode:
			var names []string
			if err := rawYAML.Capabilities.Decode(&names); err != nil {
				return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid capabilities list: %v", pluginName, err)).Wrap(err)
			}
			applyCapabilityTokens(opts, names)
		case yaml.MappingNode:
			var cy l2ChannelCapsYAML
			if err := rawYAML.Capabilities.Decode(&cy); err != nil {
				return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid capabilities map: %v", pluginName, err)).Wrap(err)
			}
			opts.ChannelCaps = cy.toSDK()
		default:
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q capabilities must be a list or map", pluginName))
		}
	}
	if v := strings.ToLower(strings.TrimSpace(rawYAML.ListenMode)); v != "" {
		opts.ListenMode = v
	}
	if v := strings.TrimSpace(rawYAML.ListenAddr); v != "" {
		opts.ListenAddr = v
	}
	if v := strings.TrimSpace(rawYAML.InboundPath); v != "" {
		opts.InboundPath = v
	}
	if v := strings.TrimSpace(rawYAML.StreamURL); v != "" {
		opts.StreamURL = v
	}
	if v := strings.TrimSpace(rawYAML.PollInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid poll_interval %q", pluginName, rawYAML.PollInterval))
		}
		opts.PollInterval = d
	}
	if v := strings.TrimSpace(rawYAML.WebhookSecret); v != "" {
		opts.WebhookSecret = v
	}
	return nil
}

func applyEnvOptions(opts *l2ManifestOptions, env map[string]string, pluginName string) error {
	if len(env) == 0 {
		return nil
	}
	if s := strings.TrimSpace(env[envJobInterval]); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid %s %q", pluginName, envJobInterval, s))
		}
		opts.Interval = d
	}
	if s := strings.TrimSpace(env[envTrackerWatchable]); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid %s %q", pluginName, envTrackerWatchable, s))
		}
		opts.Watchable = b
	}
	if s := strings.TrimSpace(env[envForgeIssues]); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid %s %q", pluginName, envForgeIssues, s))
		}
		opts.IssueForge = b
	}
	if s := strings.TrimSpace(env[envChannelCapabilities]); s != "" {
		if strings.HasPrefix(s, "{") {
			var caps sdk.ChannelCapabilities
			if err := json.Unmarshal([]byte(s), &caps); err != nil {
				return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid %s JSON: %v", pluginName, envChannelCapabilities, err)).Wrap(err)
			}
			opts.ChannelCaps = caps
		} else {
			applyCapabilityTokens(opts, strings.Split(s, ","))
		}
	}
	if v := strings.ToLower(strings.TrimSpace(env[envChannelListenMode])); v != "" {
		opts.ListenMode = v
	}
	if v := strings.TrimSpace(env[envChannelListenAddr]); v != "" {
		opts.ListenAddr = v
	}
	if v := strings.TrimSpace(env[envChannelInboundPath]); v != "" {
		opts.InboundPath = v
	}
	if v := strings.TrimSpace(env[envChannelStreamURL]); v != "" {
		opts.StreamURL = v
	}
	if v := strings.TrimSpace(env[envChannelPollInterval]); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q invalid %s %q", pluginName, envChannelPollInterval, v))
		}
		opts.PollInterval = d
	}
	if v := strings.TrimSpace(env[envChannelSecret]); v != "" {
		opts.WebhookSecret = v
	}
	return nil
}

func applyCapabilityTokens(opts *l2ManifestOptions, tokens []string) {
	for _, raw := range tokens {
		tok := strings.ToLower(strings.TrimSpace(raw))
		tok = strings.TrimPrefix(tok, "supports_")
		switch tok {
		case "inbound_listen", "listen", "serveable":
			opts.ChannelCaps.SupportsInboundListen = true
		case "owner_dm":
			opts.ChannelCaps.SupportsOwnerDM = true
		case "stream_status":
			opts.ChannelCaps.SupportsStreamStatus = true
		case "interactive_cards", "interactive":
			opts.ChannelCaps.SupportsInteractiveCards = true
		case "menu_card_context":
			opts.ChannelCaps.SupportsMenuCardContext = true
		case "card_ref":
			opts.ChannelCaps.SupportsCardRef = true
		case "progress_cards":
			opts.ChannelCaps.SupportsProgressCards = true
		case "event_enrichment":
			opts.ChannelCaps.SupportsEventEnrichment = true
		case "attachments":
			opts.ChannelCaps.SupportsAttachments = true
		case "comment_replies":
			opts.ChannelCaps.SupportsCommentReplies = true
		case "thread_activity":
			opts.ChannelCaps.SupportsThreadActivity = true
		case "watchable", "poll_records":
			opts.Watchable = true
		case "issues", "issue_forge":
			opts.IssueForge = true
		}
	}
}

// --- Channel L2 Adapters ---

type l2Channel struct {
	client l2Client
	opts   l2ManifestOptions
}

type l2ServeableChannel struct {
	*l2Channel
}

type l2InteractiveChannel struct {
	*l2Channel
}

type l2ServeableInteractiveChannel struct {
	*l2ServeableChannel
}

func newL2Channel(client l2Client, opts l2ManifestOptions) sdk.Channel {
	base := &l2Channel{client: client, opts: opts}
	switch {
	case opts.ChannelCaps.SupportsInboundListen && opts.ChannelCaps.SupportsInteractiveCards:
		return &l2ServeableInteractiveChannel{l2ServeableChannel: &l2ServeableChannel{l2Channel: base}}
	case opts.ChannelCaps.SupportsInboundListen:
		return &l2ServeableChannel{l2Channel: base}
	case opts.ChannelCaps.SupportsInteractiveCards:
		return &l2InteractiveChannel{l2Channel: base}
	default:
		return base
	}
}

func (c *l2Channel) Name() string {
	return c.client.Name()
}

func (c *l2Channel) ChannelCapabilities() sdk.ChannelCapabilities {
	return c.opts.ChannelCaps
}

func (c *l2Channel) Health(ctx context.Context) sdk.HealthReport {
	return c.client.Health(ctx)
}

func (c *l2Channel) Send(ctx context.Context, threadID, text string, meta map[string]string) error {
	params := map[string]any{
		"thread_id": threadID,
		"text":      text,
	}
	if len(meta) > 0 {
		params["meta"] = meta
	}
	_, err := c.client.CallRPC(ctx, "channel.send", params)
	return err
}

func (c *l2ServeableChannel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if onEvent == nil {
		return errcode.ErrParamMissing.WithMsg("channel Listen callback must not be nil")
	}
	return c.client.ListenChannel(ctx, c.opts, onEvent)
}

func sendApprovalCardRPC(ctx context.Context, client l2Client, threadID string, card sdk.ApprovalCard) (string, error) {
	raw, err := client.CallRPC(ctx, "channel.send_approval_card", map[string]any{
		"thread_id": threadID,
		"card":      card,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		ExternalRef string `json:"external_ref"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &out) == nil && strings.TrimSpace(out.ExternalRef) != "" {
		return strings.TrimSpace(out.ExternalRef), nil
	}
	return card.ApprovalID, nil
}

func updateCallbackCardRPC(ctx context.Context, client l2Client, callbackToken string, outcome sdk.ActionOutcome, operatorID string) error {
	_, err := client.CallRPC(ctx, "channel.update_callback_card", map[string]any{
		"callback_token": callbackToken,
		"outcome":        outcome,
		"operator_id":    operatorID,
	})
	return err
}

func (c *l2InteractiveChannel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	return sendApprovalCardRPC(ctx, c.client, threadID, card)
}

func (c *l2InteractiveChannel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, operatorID string) error {
	return updateCallbackCardRPC(ctx, c.client, callbackToken, outcome, operatorID)
}

func (c *l2ServeableInteractiveChannel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	return sendApprovalCardRPC(ctx, c.client, threadID, card)
}

func (c *l2ServeableInteractiveChannel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, operatorID string) error {
	return updateCallbackCardRPC(ctx, c.client, callbackToken, outcome, operatorID)
}

type channelPollResponse struct {
	Events     []sdk.Event `json:"events"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

func runChannelPollLoop(ctx context.Context, client l2Client, interval time.Duration, onEvent func(context.Context, sdk.Event)) error {
	if interval <= 0 {
		interval = defaultL2PollInterval
	}
	cursor := ""
	pollOnce := func() {
		raw, err := client.CallRPC(ctx, "channel.poll", map[string]any{
			"cursor": cursor,
			"limit":  50,
		})
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn(ctx, "l2 channel poll failed",
					zap.String("channel", client.Name()),
					zap.String("error", logger.RedactSecrets(err.Error())),
				)
			}
			return
		}
		var resp channelPollResponse
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &resp); err != nil {
				var bare []sdk.Event
				if bareErr := json.Unmarshal(raw, &bare); bareErr != nil {
					logger.Warn(ctx, "l2 channel poll returned invalid JSON",
						zap.String("channel", client.Name()),
						zap.String("error", logger.RedactSecrets(err.Error())),
					)
					return
				}
				resp.Events = bare
			}
		}
		if resp.NextCursor != "" {
			cursor = resp.NextCursor
		}
		for _, ev := range resp.Events {
			dispatchInboundEvent(ctx, client.Name(), ev, onEvent)
		}
	}

	pollOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			pollOnce()
		}
	}
}

func dispatchInboundEvent(parentCtx context.Context, channelName string, ev sdk.Event, onEvent func(context.Context, sdk.Event)) {
	ev = normalizeInboundEvent(channelName, ev)
	evCtx := logger.WithRequestID(parentCtx, ev.RequestID)
	onEvent(evCtx, ev)
}

func normalizeInboundEvent(channelName string, ev sdk.Event) sdk.Event {
	if strings.TrimSpace(ev.Channel) == "" {
		ev.Channel = channelName
	}
	if strings.TrimSpace(ev.Kind) == "" {
		ev.Kind = "message"
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if strings.TrimSpace(ev.RequestID) == "" {
		ev.RequestID = fmt.Sprintf("l2-%s-%d", channelName, time.Now().UTC().UnixNano())
	}
	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = ev.RequestID
	}
	return ev
}

func decodeInboundChannelLine(line []byte) (sdk.Event, bool, error) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return sdk.Event{}, false, nil
	}
	var env struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil && (env.JSONRPC != "" || len(env.Params) > 0 || len(env.Result) > 0) {
		payload := env.Params
		if len(payload) == 0 {
			payload = env.Result
		}
		if len(payload) == 0 {
			return sdk.Event{}, false, nil
		}
		var ev sdk.Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			return sdk.Event{}, false, err
		}
		return ev, true, nil
	}
	var ev sdk.Event
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return sdk.Event{}, false, err
	}
	return ev, true, nil
}

func readSSEEventStream(ctx context.Context, body io.Reader, channelName string, onEvent func(context.Context, sdk.Event)) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if raw == "" || raw == "[DONE]" {
			return
		}
		var ev sdk.Event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			logger.Warn(ctx, "l2 sse stream skipped invalid event JSON",
				zap.String("channel", channelName),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return
		}
		dispatchInboundEvent(ctx, channelName, ev, onEvent)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// --- Tracker L2 Adapters ---

type l2Tracker struct {
	client l2Client
}

type l2WatchableTracker struct {
	*l2Tracker
}

func newL2Tracker(client l2Client, opts l2ManifestOptions) sdk.Tracker {
	base := &l2Tracker{client: client}
	if opts.Watchable {
		return &l2WatchableTracker{l2Tracker: base}
	}
	return base
}

func (t *l2Tracker) Name() string {
	return t.client.Name()
}

func (t *l2Tracker) Health(ctx context.Context) sdk.HealthReport {
	return t.client.Health(ctx)
}

func (t *l2Tracker) SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error {
	params := map[string]any{
		"task_id": taskID,
		"status":  status,
	}
	if len(fields) > 0 {
		params["fields"] = fields
	}
	_, err := t.client.CallRPC(ctx, "tracker.sync_task", params)
	return err
}

func (t *l2WatchableTracker) PollRecords(ctx context.Context, limit int) ([]sdk.TrackerRecord, error) {
	raw, err := t.client.CallRPC(ctx, "tracker.poll_records", map[string]any{
		"limit": limit,
	})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var wrapped struct {
		Records []sdk.TrackerRecord `json:"records"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Records != nil {
		return wrapped.Records, nil
	}
	var bare []sdk.TrackerRecord
	if err := json.Unmarshal(raw, &bare); err == nil {
		return bare, nil
	}
	return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("tracker %q returned invalid poll_records JSON", t.Name()))
}

// --- Forge L2 Adapters ---

type l2Forge struct {
	client l2Client
}

type l2IssueForge struct {
	*l2Forge
}

func newL2Forge(client l2Client, opts l2ManifestOptions) sdk.Forge {
	base := &l2Forge{client: client}
	if opts.IssueForge {
		return &l2IssueForge{l2Forge: base}
	}
	return base
}

func (f *l2Forge) Name() string {
	return f.client.Name()
}

func (f *l2Forge) Health(ctx context.Context) sdk.HealthReport {
	return f.client.Health(ctx)
}

func (f *l2Forge) ListPRs(ctx context.Context, owner, repo, state string, limit int) ([]sdk.PRSummary, error) {
	raw, err := f.client.CallRPC(ctx, "forge.list_prs", map[string]any{
		"owner": owner,
		"repo":  repo,
		"state": state,
		"limit": limit,
	})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var wrapped struct {
		PRs []sdk.PRSummary `json:"prs"`
	}
	var prs []sdk.PRSummary
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.PRs != nil {
		prs = wrapped.PRs
	} else if err := json.Unmarshal(raw, &prs); err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("forge %q returned invalid list_prs JSON", f.Name())).Wrap(err)
	}
	for i := range prs {
		if prs[i].Forge == "" {
			prs[i].Forge = f.Name()
		}
	}
	return prs, nil
}

func (f *l2Forge) GetPR(ctx context.Context, owner, repo string, number int) (sdk.PRSummary, error) {
	raw, err := f.client.CallRPC(ctx, "forge.get_pr", map[string]any{
		"owner":  owner,
		"repo":   repo,
		"number": number,
	})
	if err != nil {
		return sdk.PRSummary{}, err
	}
	return f.unmarshalPRSummary(raw, "get_pr")
}

func (f *l2Forge) CreatePR(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, error) {
	raw, err := f.client.CallRPC(ctx, "forge.create_pr", req)
	if err != nil {
		return sdk.PRSummary{}, err
	}
	return f.unmarshalPRSummary(raw, "create_pr")
}

func (f *l2Forge) unmarshalPRSummary(raw json.RawMessage, op string) (sdk.PRSummary, error) {
	var wrapped struct {
		PR *sdk.PRSummary `json:"pr"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.PR != nil {
		if wrapped.PR.Forge == "" {
			wrapped.PR.Forge = f.Name()
		}
		return *wrapped.PR, nil
	}
	var pr sdk.PRSummary
	if err := json.Unmarshal(raw, &pr); err != nil {
		return sdk.PRSummary{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("forge %q returned invalid %s JSON", f.Name(), op)).Wrap(err)
	}
	if pr.Forge == "" {
		pr.Forge = f.Name()
	}
	return pr, nil
}

func (f *l2Forge) ListComments(ctx context.Context, owner, repo string, number int) ([]sdk.PRComment, error) {
	raw, err := f.client.CallRPC(ctx, "forge.list_comments", map[string]any{
		"owner":  owner,
		"repo":   repo,
		"number": number,
	})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var wrapped struct {
		Comments []sdk.PRComment `json:"comments"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Comments != nil {
		return wrapped.Comments, nil
	}
	var bare []sdk.PRComment
	if err := json.Unmarshal(raw, &bare); err == nil {
		return bare, nil
	}
	return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("forge %q returned invalid list_comments JSON", f.Name()))
}

func (f *l2IssueForge) GetIssue(ctx context.Context, owner, repo string, number int) (sdk.IssueSummary, error) {
	raw, err := f.client.CallRPC(ctx, "forge.get_issue", map[string]any{
		"owner":  owner,
		"repo":   repo,
		"number": number,
	})
	if err != nil {
		return sdk.IssueSummary{}, err
	}
	var issue sdk.IssueSummary
	if err := json.Unmarshal(raw, &issue); err != nil {
		return sdk.IssueSummary{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("forge %q returned invalid get_issue JSON", f.Name())).Wrap(err)
	}
	if issue.Forge == "" {
		issue.Forge = f.Name()
	}
	return issue, nil
}

func (f *l2IssueForge) LinkIssue(ctx context.Context, req sdk.LinkIssueRequest) error {
	_, err := f.client.CallRPC(ctx, "forge.link_issue", req)
	return err
}

func (f *l2IssueForge) CloseIssue(ctx context.Context, req sdk.CloseIssueRequest) (sdk.IssueSummary, error) {
	raw, err := f.client.CallRPC(ctx, "forge.close_issue", req)
	if err != nil {
		return sdk.IssueSummary{}, err
	}
	var issue sdk.IssueSummary
	if err := json.Unmarshal(raw, &issue); err != nil {
		return sdk.IssueSummary{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("forge %q returned invalid close_issue JSON", f.Name())).Wrap(err)
	}
	if issue.Forge == "" {
		issue.Forge = f.Name()
	}
	return issue, nil
}

// --- Job L2 Adapter ---

type l2Job struct {
	client   l2Client
	interval time.Duration
}

func newL2Job(client l2Client, opts l2ManifestOptions) *l2Job {
	return &l2Job{
		client:   client,
		interval: opts.Interval,
	}
}

func (j *l2Job) Name() string {
	return j.client.Name()
}

func (j *l2Job) Interval() time.Duration {
	return j.interval
}

func (j *l2Job) Health(ctx context.Context) sdk.HealthReport {
	return j.client.Health(ctx)
}

func (j *l2Job) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	start := time.Now()
	raw, err := j.client.CallRPC(ctx, "job.run", map[string]any{
		"dry_run": dryRun,
	})
	if err != nil {
		return sdk.JobResult{}, err
	}
	var res sdk.JobResult
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &res); err != nil {
			return sdk.JobResult{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("job %q returned invalid job.run JSON", j.Name())).Wrap(err)
		}
	}
	if res.JobName == "" {
		res.JobName = j.Name()
	}
	res.DryRun = dryRun
	if res.DurationMS == 0 {
		res.DurationMS = time.Since(start).Milliseconds()
	}
	return res, nil
}

// --- Shared Health & HTTP helpers ---

func isValidHealthState(state sdk.HealthState) bool {
	switch state {
	case sdk.HealthHealthy, sdk.HealthWarning, sdk.HealthDanger, sdk.HealthUnknown:
		return true
	default:
		return false
	}
}

func isJSONRPCMethodNotFound(err error) bool {
	var rpcErr *jsonRPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == jsonRPCMethodNotFound
}

func newRequestID(ctx context.Context) string {
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		return reqID
	}
	return fmt.Sprintf("xtwin-%d", time.Now().UTC().UnixNano())
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	raw, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

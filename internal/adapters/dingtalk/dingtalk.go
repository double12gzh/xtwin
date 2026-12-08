// Package dingtalk implements XTwin's optional DingTalk Channel adapter (sdk.ServeableChannel)
// strictly backed by the official DingTalk Workspace CLI (`dws event` + `dws chat` + `dws auth`).
package dingtalk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ExecFunc allows unit tests to stub out `dws` CLI executions cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string) (stdout, stderr string, err error)

// AuditRecorder persists security/rejection audit entries into XTwin's local store.
type AuditRecorder interface {
	RecordAudit(ctx context.Context, entry store.AuditEntry) error
}

const (
	channelName            = "dingtalk"
	eventKindAction        = "action"
	eventKindCard          = "card"
	eventKindReaction      = "reaction"
	menuCommandPrefix      = "/menu"
	eventTypeCardAction    = "user_card_action_triggered"
	metaKeyConversationID  = "conversation_id"
	metaKeyMessageID       = "message_id"
	metaKeySenderOpenID    = "sender_open_dingtalk_id"
	metaKeySenderUserID    = "sender_user_id"
	metaKeyEventType       = "event_type"
	metaKeySubscribeID     = "subscribe_id"
	metaKeyBizID           = "biz_id"
	metaKeyCallbackToken   = "callback_token"
	sendAsUser             = "user"
	sendAsBot              = "bot"
	replyModeQuote         = "quote"
	replyModeSend          = "send"
	msgFormatMarkdown      = "markdown"
	kindAtMe               = "at-me"
	kindSender             = "sender"
	kindGroup              = "group"
	kindAllDirect          = "all-direct"
	kindAllGroup           = "all-group"
	strTrue                = "true"
	strFalse               = "false"
	envDWSDisableKeychain  = "DWS_DISABLE_KEYCHAIN"
	maxEventFrameBytes     = 2 * 1024 * 1024
	maxFutureCommandSkew   = 60 * time.Second
	maxTrackedSentMessages = 512
)

var (
	reLeadingAt = regexp.MustCompile(`^(@\S+\s+)+`)
	reAtToken   = regexp.MustCompile(`(?:^|[\s,;:([{"'，、])@([^\s@,;:)}"'，。！？、]+)`)
	reSpaces    = regexp.MustCompile(`\s+`)
)

// Channel implements sdk.ServeableChannel, sdk.InteractiveChannel, and sdk.ProgressChannel for DingTalk strictly via the `dws` CLI.
type Channel struct {
	cfg                 config.DingTalkChannelConfig
	bin                 string
	execFn              ExecFunc
	replyPrefix         string
	auditStore          AuditRecorder
	cursorStore         store.CursorStore
	nowFn               func() time.Time
	cardPool            *CardPool
	cardPoolPath        string
	pollStatePath       string
	pollMu              sync.Mutex
	pollPersistMu       sync.Mutex
	pollState           *pollPersistentState
	activeChildPID      atomic.Int64
	leaseIdleOverride   time.Duration
	leaseMaxAgeOverride time.Duration
	leaseTickOverride   time.Duration
	leaseGraceOverride  time.Duration
	sentMu              sync.Mutex
	sentMsgOrder        []string
	sentMsgIDs          map[string]struct{}
	sentCardTitleOrder  []string
	sentCardTitles      map[string]struct{}
	streamSeenOrder     []string
	streamSeenIDs       map[string]struct{}
	pollClaimedOrder    []string
	pollClaimedIDs      map[string]struct{}
	ownerMu             sync.RWMutex
	ownerSet            map[string]struct{}
	ownerUserID         string
	ownerOpenID         string
	aliasMu             sync.RWMutex
	aliasGroups         map[string][]string
	lastMenuActiveNano  atomic.Int64
	streamConnected     atomic.Bool
	menuLockMu          sync.Mutex
	menuBizLocks        map[string]*sync.Mutex
	menuRevMu           sync.Mutex
	menuLastRev         map[string]uint64
	droppedCache        *droppedMessageCache
	localLocation       *time.Location
	limiterMu           sync.RWMutex
	subprocessLimiter   sdk.SubprocessAcquireFunc
}

// NewChannel constructs a DingTalk Channel bound to cfg.
func NewChannel(cfg config.DingTalkChannelConfig) *Channel {
	if strings.TrimSpace(cfg.ListenKind) == "" {
		cfg.ListenKind = kindAtMe
	}
	if strings.TrimSpace(cfg.SendAs) == "" {
		cfg.SendAs = sendAsUser
	}
	if strings.TrimSpace(cfg.ReplyMode) == "" {
		cfg.ReplyMode = replyModeQuote
	}
	return &Channel{
		cfg:          cfg,
		bin:          ResolveDWSBinary(cfg.CLIBin),
		nowFn:        func() time.Time { return time.Now().UTC() },
		cardPool:     NewCardPool(maxActiveCards),
		sentMsgIDs:   make(map[string]struct{}),
		droppedCache: newDroppedMessageCache(defaultDroppedMessageTTL, defaultDroppedMessageMax),
	}
}

// Name returns "dingtalk".
func (c *Channel) Name() string { return channelName }

// IsStreamConnected reports whether the DingTalk `dws event` stream consumer has signaled readiness
// and is currently connected, reading purely from in-memory atomic state with zero subprocess calls.
func (c *Channel) IsStreamConnected() bool {
	return c != nil && c.streamConnected.Load()
}

// Binary returns the resolved `dws` executable path.
func (c *Channel) Binary() string { return c.bin }

// SetReplyPrefix configures the twin's outbound reply prefix so echoed replies can be ignored.
func (c *Channel) SetReplyPrefix(prefix string) {
	if c == nil {
		return
	}
	c.replyPrefix = strings.TrimSpace(prefix)
}

// SetOwnerIDs configures workspace owner user/openDingTalk IDs so owner self-messages
// can be distinguished from gateway self-echoes.
func (c *Channel) SetOwnerIDs(ids []string) {
	if c == nil {
		return
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	c.ownerMu.Lock()
	c.ownerSet = set
	c.ownerMu.Unlock()
}

func (c *Channel) ownerIDSet() map[string]struct{} {
	if c == nil {
		return nil
	}
	c.ownerMu.RLock()
	defer c.ownerMu.RUnlock()
	if len(c.ownerSet) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(c.ownerSet))
	for k := range c.ownerSet {
		cp[k] = struct{}{}
	}
	return cp
}

func (c *Channel) localLoc() *time.Location {
	if c != nil && c.localLocation != nil {
		return c.localLocation
	}
	return nil
}

// SetAuditStore configures an AuditRecorder for rejected stale/skewed inbound control commands
// and automatically wires store.CursorStore if supported.
func (c *Channel) SetAuditStore(st AuditRecorder) {
	if c == nil {
		return
	}
	c.auditStore = st
	if cs, ok := st.(store.CursorStore); ok {
		c.cursorStore = cs
	}
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (c *Channel) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if c == nil {
		return
	}
	c.limiterMu.Lock()
	c.subprocessLimiter = fn
	c.limiterMu.Unlock()
}

func (c *Channel) acquireSubprocess(ctx context.Context) (func(), error) {
	if sdk.SubprocessLimiterFromContext(ctx) != nil {
		return sdk.AcquireSubprocess(ctx)
	}
	if c != nil {
		c.limiterMu.RLock()
		fn := c.subprocessLimiter
		c.limiterMu.RUnlock()
		if fn != nil {
			return sdk.AcquireSubprocess(sdk.WithSubprocessLimiter(ctx, fn))
		}
	}
	return func() {}, nil
}

// Health checks `dws` availability and runs read-only `dws auth status --readonly --format json`.
func (c *Channel) Health(ctx context.Context) sdk.HealthReport {
	if c.execFn == nil {
		if _, err := exec.LookPath(c.bin); err != nil {
			return sdk.HealthReport{
				Name:       c.Name(),
				Kind:       string(sdk.PluginKindChannel),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("dws binary %q not found", c.bin),
				ActionHint: "install DingTalk CLI ('dws') or configure channels.dingtalk.cli_bin",
			}
		}
	}

	args := []string{"auth", "status", "--readonly", "--format", "json"}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(ctx, args)
	if err != nil {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: "run 'dws auth login' to authorize DingTalk CLI",
		}
	}

	auth, hasAuth := res["authenticated"].(bool)
	msg, _ := res["message"].(string)
	if hasAuth && !auth {
		detail := "dws CLI is not authenticated"
		if strings.TrimSpace(msg) != "" {
			detail = fmt.Sprintf("dws CLI not authenticated (%s)", strings.TrimSpace(msg))
		}
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     detail,
			ActionHint: "run 'dws auth login' to sign in to DingTalk",
		}
	}

	if warnRep, warn := c.inspectEventBusWarning(ctx); warn {
		return warnRep
	}

	profileInfo := "default"
	if p := strings.TrimSpace(c.cfg.Profile); p != "" {
		profileInfo = p
	}
	return sdk.HealthReport{
		Name:   c.Name(),
		Kind:   string(sdk.PluginKindChannel),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("dws ready (profile=%s, listen_kind=%s, send_as=%s)", profileInfo, c.cfg.ListenKind, c.cfg.SendAs),
	}
}

// Send delivers a message or quoted reply strictly through `dws chat +messages-reply` / `dws chat +messages-send`.
func (c *Channel) Send(ctx context.Context, threadID, text string, meta map[string]string) error {
	args, err := BuildSendArgs(c.cfg, threadID, text, meta)
	if err != nil {
		return err
	}
	res, err := c.runJSON(ctx, args)
	if err != nil {
		return err
	}
	if sentID := extractSentMessageID(res); sentID != "" {
		c.recordSentMessageID(sentID)
	}
	return nil
}

// BuildSendArgs constructs exact `dws chat` CLI arguments following the dws event-to-chat handoff contract.
func BuildSendArgs(cfg config.DingTalkChannelConfig, threadID, text string, meta map[string]string) ([]string, error) {
	sendAs := strings.ToLower(strings.TrimSpace(cfg.SendAs))
	if sendAs == "" {
		sendAs = sendAsUser
	}
	if sendAs != sendAsUser && sendAs != sendAsBot {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported channels.dingtalk.send_as %q (expected user or bot)", cfg.SendAs))
	}
	if sendAs == sendAsBot && strings.TrimSpace(cfg.RobotCode) == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("channels.dingtalk.robot_code is required when send_as is bot")
	}

	replyMode := strings.ToLower(strings.TrimSpace(cfg.ReplyMode))
	if replyMode == "" {
		replyMode = replyModeQuote
	}
	aiTag := sendAs == sendAsBot
	if cfg.AITag != nil {
		aiTag = *cfg.AITag
	}

	replyTo := ""
	senderOpenID := ""
	eventType := ""
	format := ""
	if meta != nil {
		replyTo = strings.TrimSpace(meta[sdk.MetaKeyReplyTo])
		senderOpenID = strings.TrimSpace(meta[metaKeySenderOpenID])
		eventType = strings.TrimSpace(meta[metaKeyEventType])
		format = strings.ToLower(strings.TrimSpace(meta["format"]))
	}

	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(cfg.DefaultChatID)
	}
	isDM := strings.HasPrefix(target, "dm:") || isDirectEventType(eventType)

	// Quote-reply path when responding to an inbound message with a verified message_id.
	if replyMode == replyModeQuote && replyTo != "" {
		args := []string{
			"chat", "+messages-reply",
			"--as", sendAs,
			"--message-id", replyTo,
			"--content", text,
			fmt.Sprintf("--ai-tag=%t", aiTag),
			"--yes", "-f", "json",
		}
		args = appendProfileFlag(args, cfg.Profile)
		if sendAs == sendAsBot {
			args = append(args, "--robot-code", strings.TrimSpace(cfg.RobotCode))
			if target != "" && !strings.HasPrefix(target, "dm:") {
				args = append(args, "--group", target)
			}
			return args, nil
		}
		if isDM {
			dmID := strings.TrimSpace(senderOpenID)
			if dmID == "" {
				candidate := strings.TrimSpace(strings.TrimPrefix(target, "dm:"))
				if candidate != "" && !strings.HasPrefix(candidate, "cid") {
					dmID = candidate
				}
			}
			if dmID != "" {
				args = append(args, "--open-dingtalk-id", dmID)
			} else if target != "" {
				args = append(args, "--group", target)
			}
		} else if target != "" {
			args = append(args, "--group", target)
		}
		return args, nil
	}

	// Standard proactive/direct send path via `dws chat +messages-send`.
	args := []string{
		"chat", "+messages-send",
		"--as", sendAs,
		fmt.Sprintf("--ai-tag=%t", aiTag),
		"--yes", "-f", "json",
	}
	args = appendProfileFlag(args, cfg.Profile)
	if sendAs == sendAsBot {
		args = append(args, "--robot-code", strings.TrimSpace(cfg.RobotCode))
	}

	switch {
	case strings.HasPrefix(target, "dm:"):
		dmID := strings.TrimSpace(strings.TrimPrefix(target, "dm:"))
		if dmID == "" {
			return nil, errcode.ErrParamMissing.WithMsg("empty dm: target openDingTalkId")
		}
		if sendAs == sendAsBot {
			args = append(args, "--open-dingtalk-ids", dmID)
		} else {
			args = append(args, "--open-dingtalk-id", dmID)
		}
	case isDM && senderOpenID != "":
		if sendAs == sendAsBot {
			args = append(args, "--open-dingtalk-ids", senderOpenID)
		} else {
			args = append(args, "--open-dingtalk-id", senderOpenID)
		}
	case target != "":
		args = append(args, "--group", target)
	default:
		return nil, errcode.ErrParamMissing.WithMsg("dingtalk Send requires threadID (conversation_id or dm:<openDingTalkId>) or channels.dingtalk.default_chat_id")
	}

	if format == msgFormatMarkdown {
		args = append(args, "--markdown", text)
	} else {
		args = append(args, "--text", text)
	}
	return args, nil
}

// BuildListenArgs constructs exact `dws event +listen-im` or `dws event consume` arguments.
func BuildListenArgs(cfg config.DingTalkChannelConfig) ([]string, error) {
	if len(cfg.Events) > 0 {
		args := make([]string, 0, len(cfg.Events)+10)
		args = append(args, "event", "consume")
		for _, evKey := range cfg.Events {
			if k := strings.TrimSpace(evKey); k != "" {
				args = append(args, k)
			}
		}
		args = append(args, "--flatten", "-f", "ndjson")
		if gid := strings.TrimSpace(cfg.TargetChatID); gid != "" {
			args = append(args, "--group", gid)
		}
		if uid := strings.TrimSpace(cfg.TargetUserID); uid != "" {
			args = append(args, "--open-dingtalk-id", uid)
		}
		args = appendProfileFlag(args, cfg.Profile)
		return args, nil
	}

	kind := strings.ToLower(strings.TrimSpace(cfg.ListenKind))
	if kind == "" {
		kind = kindAtMe
	}
	switch kind {
	case kindAtMe, kindSender, kindGroup, kindAllDirect, kindAllGroup:
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported channels.dingtalk.listen_kind %q", cfg.ListenKind))
	}

	if kind == kindAtMe && strings.TrimSpace(cfg.TargetChatID) == "" && strings.TrimSpace(cfg.TargetUserID) == "" {
		args := make([]string, 0, len(DefaultStreamEvents)+8)
		args = append(args, "event", "consume")
		args = append(args, DefaultStreamEvents...)
		args = append(args, "--flatten", "-f", "ndjson")
		args = appendProfileFlag(args, cfg.Profile)
		return args, nil
	}

	args := []string{"event", "+listen-im", "--kind", kind, "--events", "message", "-f", "ndjson"}
	switch kind {
	case kindGroup:
		if strings.TrimSpace(cfg.TargetChatID) == "" {
			return nil, errcode.ErrConfigInvalid.WithMsg("channels.dingtalk.target_chat_id is required when listen_kind is group")
		}
		args = append(args, "--chat-id", strings.TrimSpace(cfg.TargetChatID))
	case kindSender:
		if strings.TrimSpace(cfg.TargetUserID) == "" {
			return nil, errcode.ErrConfigInvalid.WithMsg("channels.dingtalk.target_user_id is required when listen_kind is sender")
		}
		args = append(args, "--open-dingtalk-id", strings.TrimSpace(cfg.TargetUserID))
	}
	args = appendProfileFlag(args, cfg.Profile)
	return args, nil
}

// Listen manages a long-lived `dws event` DingTalk Stream subprocess until ctx is canceled.
// Respects the dws lifecycle contract: waits for stderr `[event] ready`, parses NDJSON stdout,
// and shuts down gracefully with SIGTERM (never SIGKILL) so ephemeral subscriptions cancel cleanly.
func (c *Channel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if _, err := exec.LookPath(c.bin); err != nil {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("dws binary %q not found", c.bin)).
			WithHint("install DingTalk CLI ('dws') or set channels.dingtalk.cli_bin in config.yaml").
			Wrap(err)
	}
	args, err := BuildListenArgs(c.cfg)
	if err != nil {
		return err
	}

	bgCtx, bgCancel := context.WithCancel(ctx)
	bgWG := c.startPollingLoops(bgCtx, onEvent)
	defer func() {
		bgCancel()
		bgWG.Wait()
	}()

	attempt := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sawReady, rotated := c.runConsumerSession(ctx, args, onEvent)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if rotated {
			attempt = 0
			continue
		}
		delay := 5 * time.Second
		if sawReady {
			attempt = 0
		} else {
			exp := attempt
			if exp > 4 {
				exp = 4
			}
			delay = time.Duration(math.Min(60, 5*math.Pow(2, float64(exp)))) * time.Second
			attempt++
		}
		logger.Warn(ctx, "dingtalk dws event consumer exited, scheduling retry",
			zap.Bool("saw_ready", sawReady),
			zap.Duration("retry_in", delay),
		)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (c *Channel) runConsumerOnce(ctx context.Context, args []string, onEvent func(context.Context, sdk.Event)) bool {
	sawReady, _ := c.runConsumerSession(ctx, args, onEvent)
	return sawReady
}

func (c *Channel) runConsumerSession(ctx context.Context, args []string, onEvent func(context.Context, sdk.Event)) (ready, rotated bool) {
	defer c.streamConnected.Store(false)
	cmd := exec.Command(c.bin, args...) // #nosec G204 -- configured dws binary
	cmd.Env = dwsEnv()
	cmd.Stdin = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, false
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return false, false
	}
	startedAt := time.Now().UTC()
	if err := cmd.Start(); err != nil {
		logger.Warn(ctx, "failed starting dingtalk dws event consumer", zap.Error(err))
		return false, false
	}
	childPID := 0
	if cmd.Process != nil {
		childPID = cmd.Process.Pid
		c.activeChildPID.Store(int64(childPID))
	}
	defer c.activeChildPID.CompareAndSwap(int64(childPID), 0)

	var (
		lastActivityNano atomic.Int64
		wasRotated       atomic.Bool
	)
	lastActivityNano.Store(startedAt.UnixNano())

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.terminateOwnedChild(ctx, cmd, childPID, doneCh)
		case <-doneCh:
		}
	}()
	c.startLeaseMonitor(ctx, cmd, childPID, startedAt, &lastActivityNano, doneCh, &wasRotated)

	var (
		sawReady bool
		readyMu  sync.Mutex
		errDone  = make(chan struct{})
	)
	go func() {
		defer close(errDone)
		errScanner := bufio.NewScanner(stderr)
		errScanner.Buffer(make([]byte, 0, 64*1024), maxEventFrameBytes)
		for errScanner.Scan() {
			line := strings.TrimSpace(errScanner.Text())
			if line == "" {
				continue
			}
			if strings.Contains(line, "[event] ready ") {
				c.streamConnected.Store(true)
				lastActivityNano.Store(time.Now().UTC().UnixNano())
				readyMu.Lock()
				sawReady = true
				readyMu.Unlock()
			}
			logger.Info(ctx, "dingtalk dws event consumer status",
				zap.String("detail", logger.RedactSecrets(line)),
			)
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxEventFrameBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lastActivityNano.Store(time.Now().UTC().UnixNano())
		evCtx, _ := logger.EnsureRequestID(ctx, "dt")
		if ev, ok := c.AcceptInboundEvent(evCtx, line); ok && onEvent != nil {
			ev.RequestID = logger.RequestIDFromContext(evCtx)
			onEvent(evCtx, ev)
		}
	}
	if scanErr := scanner.Err(); scanErr != nil && ctx.Err() == nil {
		logger.Warn(ctx, "dingtalk dws event stream scanner stopped",
			zap.Error(scanErr),
		)
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	<-errDone
	_ = cmd.Wait()
	close(doneCh)

	readyMu.Lock()
	defer readyMu.Unlock()
	return sawReady, wasRotated.Load()
}

// AcceptInboundEvent parses one flattened `dws event` NDJSON line and enforces Channel-level
// self-echo suppression and control-command freshness / clock-skew guardrails.
func (c *Channel) AcceptInboundEvent(ctx context.Context, rawLine string) (sdk.Event, bool) {
	return c.acceptInboundEventAt(ctx, rawLine, c.now())
}

func (c *Channel) acceptInboundEventAt(ctx context.Context, rawLine string, now time.Time) (sdk.Event, bool) {
	raw, err := unmarshalJSONMap(rawLine)
	if err != nil {
		return sdk.Event{}, false
	}
	raw = unwrapDWSEnvelope(raw)
	ev, ok, hasTimestamp := parseInboundEventMapInLocation(raw, now, c.localLoc())
	if !ok {
		return sdk.Event{}, false
	}
	if c.isSelfEcho(raw, ev) {
		if ev.Metadata != nil {
			if msgID := strings.TrimSpace(ev.Metadata[metaKeyMessageID]); msgID != "" {
				c.recordStreamSeenMessageID(msgID)
			}
		}
		logger.Debug(ctx, "ignoring dingtalk self-echo event",
			zap.String("event_id", ev.ID),
			zap.String(metaKeyMessageID, ev.Metadata[metaKeyMessageID]),
		)
		return sdk.Event{}, false
	}
	if c.shouldDropExternalDirectMessage(raw, ev) {
		if ev.Metadata != nil {
			if msgID := strings.TrimSpace(ev.Metadata[metaKeyMessageID]); msgID != "" {
				c.recordStreamSeenMessageID(msgID)
			}
		}
		logger.Debug(ctx, "ignoring non-owner or third-party dingtalk direct message",
			zap.String("event_id", ev.ID),
			zap.String("thread_id", ev.ThreadID),
			zap.String("actor_id", ev.ActorID),
		)
		return sdk.Event{}, false
	}
	if !c.checkCommandFreshness(ctx, ev, hasTimestamp, now) {
		return sdk.Event{}, false
	}
	if isMenuInteractionEvent(ev) {
		c.RecordMenuInteractionAt(now)
	}
	if strings.EqualFold(strings.TrimSpace(c.cfg.ListenKind), kindAtMe) &&
		ev.Kind != eventKindReaction &&
		ev.Metadata != nil &&
		ev.Metadata[sdk.MetaKeyChatType] == sdk.ChatTypeGroup {
		ev.Metadata[sdk.MetaKeyBotAddressed] = strTrue
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" && ev.RequestID == "" {
		ev.RequestID = reqID
	}
	if ev.Metadata != nil {
		if msgID := strings.TrimSpace(ev.Metadata[metaKeyMessageID]); msgID != "" {
			if c.hasPollClaimedMessageID(msgID) {
				logger.Debug(ctx, "ignoring dingtalk stream event already handled by poller",
					zap.String("event_id", ev.ID),
					zap.String(metaKeyMessageID, msgID),
				)
				return sdk.Event{}, false
			}
			c.recordStreamSeenMessageID(msgID)
		}
	}
	return ev, true
}

func (c *Channel) recordStreamSeenMessageID(msgID string) {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if c.streamSeenIDs == nil {
		c.streamSeenIDs = make(map[string]struct{}, 64)
	}
	if _, exists := c.streamSeenIDs[id]; exists {
		return
	}
	c.streamSeenIDs[id] = struct{}{}
	c.streamSeenOrder = append(c.streamSeenOrder, id)
	if len(c.streamSeenOrder) > maxTrackedSentMessages {
		drop := c.streamSeenOrder[0]
		c.streamSeenOrder = c.streamSeenOrder[1:]
		delete(c.streamSeenIDs, drop)
	}
}

func (c *Channel) hasPollClaimedMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return false
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	_, ok := c.pollClaimedIDs[id]
	return ok
}

func (c *Channel) claimPolledMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return true
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if _, seenByStream := c.streamSeenIDs[id]; seenByStream {
		return false
	}
	if _, seenByPoll := c.pollClaimedIDs[id]; seenByPoll {
		return false
	}
	if c.pollClaimedIDs == nil {
		c.pollClaimedIDs = make(map[string]struct{}, 64)
	}
	c.pollClaimedIDs[id] = struct{}{}
	c.pollClaimedOrder = append(c.pollClaimedOrder, id)
	if len(c.pollClaimedOrder) > maxTrackedSentMessages {
		drop := c.pollClaimedOrder[0]
		c.pollClaimedOrder = c.pollClaimedOrder[1:]
		delete(c.pollClaimedIDs, drop)
	}
	return true
}

func (c *Channel) hasStreamSeenMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return false
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	_, ok := c.streamSeenIDs[id]
	return ok
}

// ParseInboundEvent converts one flattened `dws event` NDJSON line into a canonical sdk.Event.
// Supports both IM message events and `user_card_action_triggered` interactive card callbacks.
func ParseInboundEvent(rawLine string) (sdk.Event, bool) {
	raw, err := unmarshalJSONMap(rawLine)
	if err != nil {
		return sdk.Event{}, false
	}
	ev, ok, _ := parseInboundEventMap(raw, time.Now().UTC())
	return ev, ok
}

func unmarshalJSONMap(rawLine string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(rawLine))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("empty json object")
	}
	return raw, nil
}

func unwrapDWSEnvelope(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return raw
	}
	inner := asJSONMap(raw["data"])
	if len(inner) == 0 {
		return raw
	}
	merged := make(map[string]any, len(raw)+len(inner))
	for k, v := range raw {
		if k == "data" {
			continue
		}
		merged[k] = v
	}
	for k, v := range inner {
		if v == nil {
			continue
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			if _, exists := merged[k]; exists {
				continue
			}
		}
		merged[k] = v
	}
	return merged
}

func asJSONMap(v any) map[string]any {
	switch val := v.(type) {
	case map[string]any:
		return val
	case string:
		trimmed := strings.TrimSpace(val)
		if !strings.HasPrefix(trimmed, "{") {
			return nil
		}
		m, err := unmarshalJSONMap(trimmed)
		if err != nil {
			return nil
		}
		return m
	default:
		return nil
	}
}

func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s := anyToString(v); s != "" {
			return s
		}
	}
	return ""
}

func firstMapString(maps []map[string]any, keys ...string) string {
	for _, m := range maps {
		if len(m) == 0 {
			continue
		}
		for _, k := range keys {
			if s := anyToString(m[k]); s != "" {
				return s
			}
		}
	}
	return ""
}

func parseInboundEventMap(raw map[string]any, now time.Time) (sdk.Event, bool, bool) {
	return parseInboundEventMapInLocation(raw, now, nil)
}

func parseInboundEventMapInLocation(raw map[string]any, now time.Time, loc *time.Location) (sdk.Event, bool, bool) {
	raw = unwrapDWSEnvelope(raw)
	if isBotPayload(raw) {
		return sdk.Event{}, false, false
	}
	var (
		ts    time.Time
		hasTS bool
	)
	if loc == nil {
		ts, hasTS = parseEventTimestamp(raw)
	} else {
		ts, hasTS = parseEventTimestampInLocation(raw, loc)
	}
	if !hasTS {
		ts = now.UTC()
	}

	evType := firstNonEmptyString(raw["type"], raw[metaKeyEventType], raw["eventType"])
	eventID := firstNonEmptyString(raw["event_id"], raw["eventId"], raw["id"])
	subID := firstNonEmptyString(raw[metaKeySubscribeID], raw["subscribeId"])

	if evType == eventTypeCardAction {
		ev, ok := parseCardActionEvent(raw, eventID, subID, ts)
		return ev, ok, hasTS
	}
	if isDingTalkReactionPayload(raw, evType) {
		ev, ok := parseDingTalkReactionEvent(raw, evType, eventID, subID, ts)
		return ev, ok, hasTS
	}

	msgID := firstNonEmptyString(raw[metaKeyMessageID], raw["messageId"], raw["open_message_id"], raw["openMessageId"], raw["msgId"])
	convID := firstNonEmptyString(raw[metaKeyConversationID], raw["conversationId"], raw["openConversationId"])
	senderName := firstNonEmptyString(raw["sender"], raw["senderNick"])
	senderOpenID := firstNonEmptyString(
		raw[metaKeySenderOpenID],
		raw["senderOpenDingTalkId"],
		raw["senderOpenDingtalkId"],
		raw["openDingTalkId"],
	)
	if senderOpenID == "" {
		if cand := anyToString(raw["senderId"]); looksLikeOpenDingTalkID(cand) {
			senderOpenID = cand
		}
	}
	senderUserID := firstNonEmptyString(raw[metaKeySenderUserID], raw["senderUserId"], raw["senderStaffId"], raw["staffId"], raw["userId"])
	rawText, attachments, richAt, richMentions := extractDingTalkMessageAndAttachments(raw)
	text := cleanMentionText(rawText)
	if text == "" && len(attachments) > 0 {
		text = sdk.PlaceholderImageAttachment
	}
	if text == "" {
		return sdk.Event{}, false, false
	}
	if eventID == "" {
		eventID = msgID
	}

	chatType := resolveDingTalkChatType(raw, evType, convID)
	meta := map[string]string{
		metaKeyConversationID: convID,
		metaKeyMessageID:      msgID,
		metaKeySenderOpenID:   senderOpenID,
		metaKeyEventType:      evType,
	}
	if senderUserID != "" {
		meta[metaKeySenderUserID] = senderUserID
	}
	if chatType != "" {
		meta[sdk.MetaKeyChatType] = chatType
	}
	if subID != "" {
		meta[metaKeySubscribeID] = subID
	}
	contentMap := asJSONMap(raw["content"])
	replyTo := firstNonEmptyString(
		raw["reply_to_message_id"],
		raw["replyToMessageId"],
		raw["originalMsgId"],
		raw["original_message_id"],
		raw["quoteMsgId"],
		raw["quote_message_id"],
		raw["inReplyTo"],
		contentMap["reply_to_message_id"],
		contentMap["replyToMessageId"],
		contentMap["originalMsgId"],
		contentMap["original_message_id"],
		contentMap["quoteMsgId"],
		contentMap["quote_message_id"],
	)
	if replyTo != "" {
		meta[sdk.MetaKeyReplyTo] = replyTo
	}
	rootMsgID := firstNonEmptyString(
		raw[sdk.MetaKeyRootMessageID],
		raw["rootMessageId"],
		raw["thread_root_id"],
		raw["threadRootId"],
		contentMap[sdk.MetaKeyRootMessageID],
		contentMap["rootMessageId"],
		replyTo,
	)
	if rootMsgID != "" {
		meta[sdk.MetaKeyRootMessageID] = rootMsgID
	}
	if quoted := extractDingTalkQuotedText(raw); quoted != "" {
		meta[sdk.MetaKeyQuotedText] = quoted
	}
	if title := firstNonEmptyString(raw["conversation_title"], raw["conversationTitle"], raw["group_name"], raw["groupName"]); title != "" {
		meta[sdk.MetaKeyThreadName] = title
	}
	mentionedNames, mentionCount := collectDingTalkMentions(rawText, richMentions)
	if mentionCount > 0 {
		meta["mention_count"] = strconv.Itoa(mentionCount)
	}
	if len(mentionedNames) > 0 {
		meta[sdk.MetaKeyMentionedNames] = strings.Join(mentionedNames, " ")
	}
	if chatType == sdk.ChatTypeGroup {
		hasExplicitAtFlag := raw["is_in_at_list"] != nil || raw["isInAtList"] != nil
		var addressed bool
		if hasExplicitAtFlag {
			addressed = isTruthyBool(raw["is_in_at_list"]) ||
				isTruthyBool(raw["isInAtList"]) ||
				strings.HasPrefix(text, "/") ||
				strings.Contains(strings.ToLower(evType), "at")
		} else {
			addressed = richAt ||
				reLeadingAt.MatchString(strings.TrimSpace(rawText)) ||
				strings.HasPrefix(text, "/") ||
				strings.Contains(strings.ToLower(evType), "at")
		}
		if addressed {
			meta[sdk.MetaKeyBotAddressed] = strTrue
		} else {
			meta[sdk.MetaKeyBotAddressed] = strFalse
		}
	}

	return sdk.Event{
		ID:          eventID,
		Channel:     channelName,
		ActorID:     nonEmpty(senderOpenID, senderUserID),
		ActorName:   senderName,
		ThreadID:    convID,
		Kind:        nonEmpty(evType, "message"),
		Text:        text,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   ts,
	}, true, hasTS
}

func parseCardActionEvent(raw map[string]any, eventID, subID string, ts time.Time) (sdk.Event, bool) {
	payload := asJSONMap(raw["payload"])
	body := asJSONMap(payload["body"])
	if len(body) == 0 {
		body = asJSONMap(raw["body"])
	}
	if len(body) == 0 && (payload["a2uiEvent"] != nil || payload["actionData"] != nil) {
		body = payload
	}
	if len(body) == 0 {
		return sdk.Event{}, false
	}

	operatorDTO := asJSONMap(body["operatorDTO"])
	openID := firstNonEmptyString(
		operatorDTO["openDingTalkId"],
		operatorDTO["open_dingtalk_id"],
		raw[metaKeySenderOpenID],
		raw["senderOpenDingTalkId"],
		raw["senderOpenDingtalkId"],
	)
	userID := firstNonEmptyString(operatorDTO["userId"], operatorDTO["staffId"], operatorDTO["uid"])
	actorName := firstNonEmptyString(operatorDTO["nick"], operatorDTO["name"])
	actorID := nonEmpty(openID, userID)

	bizDTO := asJSONMap(body["bizInfoDTO"])
	convDTO := asJSONMap(body["conversationContextDTO"])
	cid := firstNonEmptyString(bizDTO["openConversationId"], bizDTO["conversationId"], convDTO["cid"], raw[metaKeyConversationID])
	bizID := firstNonEmptyString(bizDTO["bizId"], raw[metaKeyBizID])

	resolvedEventID := firstNonEmptyString(
		eventID,
		raw["eventId"],
		raw[metaKeyMessageID],
		raw["messageId"],
		payload["eventId"],
		body["callbackId"],
		body["callback_id"],
	)

	a2uiEvent := asJSONMap(body["a2uiEvent"])
	a2uiAction := asJSONMap(a2uiEvent[eventKindAction])
	a2uiEvtInner := asJSONMap(a2uiEvent["event"])
	a2uiCtx := asJSONMap(a2uiAction["context"])
	a2uiEvtCtx := asJSONMap(a2uiEvtInner["context"])
	a2uiTopCtx := asJSONMap(a2uiEvent["context"])
	actionData := asJSONMap(body["actionData"])
	legacyCtx := asJSONMap(actionData["context"])
	ctxSources := []map[string]any{a2uiCtx, a2uiEvtCtx, a2uiTopCtx, a2uiAction, a2uiEvtInner, legacyCtx}

	approvalID := firstMapString(ctxSources, "approval_id", "approvalId")
	action := firstMapString(ctxSources, eventKindAction)
	if action == "" && approvalID != "" {
		if s, isStr := a2uiEvent[eventKindAction].(string); isStr && strings.TrimSpace(s) != "" && !strings.HasPrefix(strings.TrimSpace(s), "{") {
			action = strings.TrimSpace(s)
		} else {
			action = firstNonEmptyString(a2uiAction["name"], a2uiEvtInner["name"])
		}
	}
	expectedFP := firstMapString(ctxSources, "expected_fingerprint", "expectedFingerprint")
	selectedOpt := firstMapString(ctxSources, "selected_option", "selectedOption")
	selectedOptIdx := firstMapString(ctxSources, "selected_option_index", "selectedOptionIndex")
	menuIntentID := firstMapString(ctxSources, "menu_intent_id", "intent_id")
	editedDraftValue := firstMapString(ctxSources, "value", "edited_draft_reply", "editedDraftReply")
	if editedDraftValue == "" {
		editedDraftValue = firstNonEmptyString(a2uiEvent["value"], body["value"])
	}

	meta := map[string]string{
		metaKeyConversationID: cid,
		metaKeyBizID:          bizID,
		metaKeyEventType:      eventTypeCardAction,
		metaKeySubscribeID:    subID,
	}
	if editedDraftValue != "" {
		meta["edited_draft_reply"] = editedDraftValue
		meta["context_value"] = editedDraftValue
	}
	if bizID != "" {
		meta[metaKeyCallbackToken] = bizID
	}
	if openID != "" {
		meta[metaKeySenderOpenID] = openID
	}
	if userID != "" {
		meta[metaKeySenderUserID] = userID
	}
	if expectedFP != "" {
		meta["expected_fingerprint"] = expectedFP
	}
	if selectedOpt != "" {
		meta[sdk.MetaKeySelectedOption] = selectedOpt
	}
	if selectedOptIdx != "" {
		meta[sdk.MetaKeySelectedOptionIndex] = selectedOptIdx
	}
	if menuIntentID != "" {
		meta["menu_intent_id"] = menuIntentID
		meta["intent_id"] = menuIntentID
		if bizID != "" {
			meta["existing_message_id"] = bizID
		}
	}

	if approvalID == "" || action == "" {
		if approvalID != "" {
			return sdk.Event{}, false
		}
		if menuIntentID != "" {
			fallbackID := "dt:menu:" + menuIntentID
			if bizID != "" {
				fallbackID = fmt.Sprintf("dt:menu:%s:%s", bizID, menuIntentID)
			}
			return sdk.Event{
				ID:        nonEmpty(resolvedEventID, fallbackID),
				Channel:   channelName,
				ActorID:   actorID,
				ActorName: actorName,
				ThreadID:  cid,
				Kind:      eventKindCard,
				Text:      menuCommandPrefix + " " + menuIntentID,
				Metadata:  meta,
				Timestamp: ts,
			}, true
		}
		outcome := firstMapString(ctxSources, "outcome")
		if outcome == "" {
			return sdk.Event{}, false
		}
		fallbackID := "dt:card:" + outcome
		if bizID != "" {
			fallbackID = fmt.Sprintf("dt:card:%s:%s", bizID, outcome)
		}
		return sdk.Event{
			ID:        nonEmpty(resolvedEventID, fallbackID),
			Channel:   channelName,
			ActorID:   actorID,
			ActorName: actorName,
			ThreadID:  cid,
			Kind:      eventKindCard,
			Text:      outcome,
			Metadata:  meta,
			Timestamp: ts,
		}, true
	}

	meta[sdk.MetaKeyApprovalID] = approvalID
	meta[eventKindAction] = action
	fallbackID := fmt.Sprintf("dt:card:%s:%s", approvalID, action)
	if bizID != "" {
		fallbackID = fmt.Sprintf("dt:card:%s:%s:%s", bizID, approvalID, action)
	}
	return sdk.Event{
		ID:        nonEmpty(resolvedEventID, fallbackID),
		Channel:   channelName,
		ActorID:   actorID,
		ActorName: actorName,
		ThreadID:  cid,
		Kind:      eventKindAction,
		Text:      action,
		Metadata:  meta,
		Timestamp: ts,
	}, true
}

func extractDingTalkMessageAndAttachments(raw map[string]any) (rawText string, attachments []sdk.AttachmentRef, sawAt bool, richMentions []string) {
	content := raw["content"]
	rawText = extractRawMessageText(content)

	addImage := func(fileID, picURL, name string) {
		fid := strings.TrimSpace(fileID)
		u := strings.TrimSpace(picURL)
		if fid == "" && u == "" {
			return
		}
		for _, ex := range attachments {
			if (fid != "" && ex.FileID == fid) || (u != "" && ex.URL == u) {
				return
			}
		}
		attachments = append(attachments, sdk.AttachmentRef{
			Kind:   sdk.AttachmentKindImage,
			FileID: fid,
			URL:    u,
			Name:   strings.TrimSpace(name),
		})
	}

	inspectMap := func(m map[string]any) {
		if len(m) == 0 {
			return
		}
		dlCode := firstNonEmptyString(m["downloadCode"], m["download_code"], m["mediaId"], m["media_id"])
		picURL := firstNonEmptyString(m["picURL"], m["pic_url"], m["pictureDownloadCode"])
		msgType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(m["msgtype"], m["msgType"], m["type"])))
		if dlCode != "" || picURL != "" {
			if msgType == "" || msgType == "picture" || msgType == sdk.AttachmentKindImage || picURL != "" || m["downloadCode"] != nil || m["download_code"] != nil || m["mediaId"] != nil || m["media_id"] != nil {
				addImage(dlCode, picURL, firstNonEmptyString(m["fileName"], m["name"]))
			}
		}
		if richArr, ok := m["richText"].([]any); ok {
			var parts []string
			for _, elem := range richArr {
				em := asJSONMap(elem)
				if len(em) == 0 {
					continue
				}
				if em["at"] != nil || firstNonEmptyString(em["openDingTalkId"], em["userId"]) != "" {
					sawAt = true
					atMap := asJSONMap(em["at"])
					if atName := firstNonEmptyString(em["name"], em["nick"], atMap["name"], atMap["nick"]); atName != "" {
						richMentions = append(richMentions, "@"+strings.TrimPrefix(strings.TrimSpace(atName), "@"))
					} else {
						richMentions = append(richMentions, "@_at_user")
					}
				}
				if t := firstNonEmptyString(em["text"]); t != "" {
					parts = append(parts, t)
				}
				elemDL := firstNonEmptyString(em["downloadCode"], em["download_code"], em["mediaId"], em["media_id"])
				elemURL := firstNonEmptyString(em["picURL"], em["pic_url"], em["url"])
				elemType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(em["type"])))
				if elemDL != "" || elemURL != "" || elemType == "picture" || elemType == sdk.AttachmentKindImage {
					addImage(elemDL, elemURL, firstNonEmptyString(em["fileName"], em["name"]))
				}
			}
			if rawText == "" && len(parts) > 0 {
				rawText = strings.Join(parts, " ")
			}
		}
	}

	inspectMap(raw)
	if cm := asJSONMap(content); len(cm) > 0 {
		inspectMap(cm)
	}
	return rawText, attachments, sawAt, richMentions
}

func collectDingTalkMentions(rawText string, richMentions []string) (names []string, count int) {
	seen := make(map[string]struct{})
	for _, m := range reAtToken.FindAllStringSubmatch(rawText, -1) {
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			continue
		}
		count++
		tok := "@" + strings.TrimSpace(m[1])
		key := strings.ToLower(tok)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	for _, rm := range richMentions {
		trimmed := strings.TrimSpace(rm)
		if trimmed == "" {
			continue
		}
		if trimmed == "@_at_user" {
			count++
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			names = append(names, trimmed)
			count++
		}
	}
	return names, count
}

func extractRawMessageText(content any) string {
	switch v := content.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		if strings.HasPrefix(trimmed, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
				if t, ok := obj["text"].(string); ok {
					return strings.TrimSpace(t)
				}
			}
		}
		return trimmed
	case map[string]any:
		if t, ok := v["text"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	return ""
}

func extractDingTalkQuotedText(raw map[string]any) string {
	if s := firstNonEmptyString(raw[sdk.MetaKeyQuotedText], raw["quoteContent"], raw["quote_content"], raw["originalContent"], raw["original_content"]); s != "" {
		return s
	}
	if contentMap := asJSONMap(raw["content"]); len(contentMap) > 0 {
		if s := firstNonEmptyString(contentMap["quoteContent"], contentMap["quote_content"], contentMap[sdk.MetaKeyQuotedText]); s != "" {
			return s
		}
	}
	return ""
}

func resolveDingTalkChatType(raw map[string]any, evType, convID string) string {
	convType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(
		raw["conversation_type"], raw["conversationType"], raw[sdk.MetaKeyChatType], raw["chatType"],
	)))
	switch {
	case isDirectEventType(evType),
		convType == "1",
		convType == sdk.ChatTypeDirect,
		convType == "p2p",
		convType == "private",
		strings.HasPrefix(strings.TrimSpace(convID), "dm:"):
		return sdk.ChatTypeDirect
	case convType == "2",
		convType == sdk.ChatTypeGroup,
		strings.Contains(strings.ToLower(strings.TrimSpace(evType)), sdk.ChatTypeGroup),
		strings.HasPrefix(strings.TrimSpace(convID), "cid"):
		return sdk.ChatTypeGroup
	default:
		return ""
	}
}

func cleanMentionText(s string) string {
	out := strings.TrimSpace(s)
	out = reLeadingAt.ReplaceAllString(out, "")
	return strings.TrimSpace(reSpaces.ReplaceAllString(out, " "))
}

func isDirectEventType(evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	return strings.Contains(lower, "_o2o_") || strings.Contains(lower, sdk.ChatTypeDirect)
}

func appendProfileFlag(args []string, profile string) []string {
	if p := strings.TrimSpace(profile); p != "" {
		return append(args, "--profile", p)
	}
	return args
}

func (c *Channel) runJSON(ctx context.Context, args []string) (map[string]any, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	release, acqErr := c.acquireSubprocess(ctx)
	if acqErr != nil {
		return nil, acqErr
	}
	defer release()

	var (
		stdout string
		stderr string
		err    error
	)
	if c.execFn != nil {
		stdout, stderr, err = c.execFn(ctx, c.bin, args)
	} else {
		cmd := exec.CommandContext(ctx, c.bin, args...) // #nosec G204 -- configured dws binary
		cmd.Env = dwsEnv()
		cmd.Stdin = nil
		cmd.WaitDelay = 250 * time.Millisecond
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		stdout = outBuf.String()
		stderr = errBuf.String()
	}

	raw := strings.TrimSpace(stdout)
	if raw == "" {
		raw = strings.TrimSpace(stderr)
	}
	parsed := map[string]any{}
	if raw != "" {
		if jErr := json.Unmarshal([]byte(raw), &parsed); jErr != nil {
			parsed = map[string]any{"raw": raw}
		}
	}
	if errObj, hasErr := parsed["error"]; hasErr && errObj != nil {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("dws failed: %s", logger.RedactSecrets(raw))).
			Wrap(err)
	}
	if successVal, hasSuccess := parsed["success"].(bool); hasSuccess && !successVal {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("dws returned unsuccessful response: %s", logger.RedactSecrets(raw))).
			Wrap(err)
	}
	if err != nil {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("dws command failed: %s", logger.RedactSecrets(raw))).
			Wrap(err)
	}
	return parsed, nil
}

// ResolveDWSBinary locates the `dws` executable on PATH or standard Homebrew/local install paths.
func ResolveDWSBinary(configured string) string {
	if s := strings.TrimSpace(configured); s != "" {
		return s
	}
	if p, err := exec.LookPath("dws"); err == nil {
		return p
	}
	for _, cand := range []string{"/opt/homebrew/bin/dws", "/usr/local/bin/dws"} {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return "dws"
}

func anyToString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case json.Number:
		return strings.TrimSpace(val.String())
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	default:
		return ""
	}
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func dwsEnv() []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+1)
	prefix := envDWSDisableKeychain + "="
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, prefix+"1")
	return env
}

func (c *Channel) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (c *Channel) recordSentMessageID(id string) {
	id = strings.TrimSpace(id)
	if c == nil || id == "" {
		return
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if c.sentMsgIDs == nil {
		c.sentMsgIDs = make(map[string]struct{})
	}
	if _, exists := c.sentMsgIDs[id]; exists {
		return
	}
	if len(c.sentMsgOrder) >= maxTrackedSentMessages {
		oldest := c.sentMsgOrder[0]
		c.sentMsgOrder = c.sentMsgOrder[1:]
		delete(c.sentMsgIDs, oldest)
	}
	c.sentMsgOrder = append(c.sentMsgOrder, id)
	c.sentMsgIDs[id] = struct{}{}
}

func (c *Channel) hasSentMessageID(id string) bool {
	id = strings.TrimSpace(id)
	if c == nil || id == "" {
		return false
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	_, ok := c.sentMsgIDs[id]
	return ok
}

func extractSentMessageID(res map[string]any) string {
	if len(res) == 0 {
		return ""
	}
	idKeys := []string{"messageId", "message_id", "openMessageId", "open_message_id"}
	for _, key := range idKeys {
		if id := anyToString(res[key]); id != "" {
			return id
		}
	}
	for _, containerKey := range []string{"data", "result"} {
		if sub, ok := res[containerKey].(map[string]any); ok {
			for _, key := range idKeys {
				if id := anyToString(sub[key]); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

var reReceiptUnconfirmed = regexp.MustCompile(`^(/\S+)\s+未确认完成，请核对：`)

var commandReceiptEchoPrefixes = []string{
	"已收到 /",
	"上次命令执行中",
	"⚠️ 命令未执行",
	"ℹ️ 未识别的私聊命令",
	"📊 系统状态",
	"✅ 【决策已放行】",
	"🙈 【决策已忽略】",
	"ℹ️ 【决策待核对】",
	"⚠️ 【决策待核对】",
	"📌 【待拍板/决策提醒】",
	"Draft Reply Confirmation |",
	`Draft Reply Confirmation \|`,
	"Approval Required |",
	`Approval Required \|`,
	"XTwin Control Menu",
	"XTwin Help",
	"XTwin Controls",
	"XTwin Scheduled",
	"XTwin 使用帮助",
	"XTwin 操作菜单",
	"XTwin ",
	"Resolved |",
	`Resolved \|`,
	"Working |",
	`Working \|`,
	"Completed |",
	`Completed \|`,
	"Failed |",
	`Failed \|`,
}

func isBotSenderTypeValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case sendAsBot, "robot", "chatbot", "app", "system":
		return true
	default:
		return false
	}
}

func isBotPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	if senderObj := asJSONMap(raw["sender"]); len(senderObj) > 0 {
		containers = append(containers, senderObj)
		if isBotSenderTypeValue(anyToString(senderObj["type"])) {
			return true
		}
	}
	for _, m := range containers {
		for _, key := range []string{"sender_type", "senderType", "send_type", "sendType"} {
			if isBotSenderTypeValue(anyToString(m[key])) {
				return true
			}
		}
		for _, key := range []string{"is_bot", "isBot", "sender_is_bot", "senderIsBot", "is_robot", "isRobot", "sender_is_robot", "senderIsRobot"} {
			if isTruthyBool(m[key]) {
				return true
			}
		}
	}
	return false
}

func isSelfPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	for _, m := range containers {
		for _, key := range []string{"is_self", "isSelf"} {
			if isTruthyBool(m[key]) {
				return true
			}
		}
	}
	return false
}

func isA2UICardEchoPayload(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
	}
	for _, m := range containers {
		if firstNonEmptyString(m["flowStatus"], m["flow_status"], m["cardBizId"], m["card_biz_id"]) != "" {
			return true
		}
	}
	return false
}

var dingtalkEchoUnescaper = strings.NewReplacer(
	`\|`, "|",
	`\-`, "-",
	`\(`, "(",
	`\)`, ")",
	`\+`, "+",
	`\_`, "_",
	`\#`, "#",
)

func normalizeCardEchoText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	unescaped := dingtalkEchoUnescaper.Replace(trimmed)
	return strings.TrimSpace(strings.TrimLeft(unescaped, "*_# >`"))
}

func normalizeCardEchoFirstLine(text string) string {
	norm := normalizeCardEchoText(text)
	if norm == "" {
		return ""
	}
	if idx := strings.IndexByte(norm, '\n'); idx >= 0 {
		norm = norm[:idx]
	}
	return strings.TrimSpace(strings.TrimRight(norm, "*_` "))
}

func (c *Channel) recordSentCardTitle(title string) {
	norm := normalizeCardEchoFirstLine(title)
	if c == nil || norm == "" {
		return
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if c.sentCardTitles == nil {
		c.sentCardTitles = make(map[string]struct{}, 32)
	}
	if _, exists := c.sentCardTitles[norm]; exists {
		return
	}
	c.sentCardTitles[norm] = struct{}{}
	c.sentCardTitleOrder = append(c.sentCardTitleOrder, norm)
	if len(c.sentCardTitleOrder) > maxTrackedSentMessages {
		drop := c.sentCardTitleOrder[0]
		c.sentCardTitleOrder = c.sentCardTitleOrder[1:]
		delete(c.sentCardTitles, drop)
	}
}

func (c *Channel) matchesSentCardTitle(text string) bool {
	if c == nil {
		return false
	}
	firstLine := normalizeCardEchoFirstLine(text)
	fullNorm := normalizeCardEchoText(text)
	if firstLine == "" {
		return false
	}
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if len(c.sentCardTitles) == 0 {
		return false
	}
	if _, ok := c.sentCardTitles[firstLine]; ok {
		return true
	}
	for title := range c.sentCardTitles {
		if len(title) >= 4 && strings.HasPrefix(fullNorm, title) {
			return true
		}
	}
	return false
}

func isCommandReceiptEcho(text string, isSelf bool) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "（按钮文案；不代表已提交或已执行）") {
		return true
	}
	normalized := normalizeCardEchoText(trimmed)
	if reReceiptUnconfirmed.MatchString(trimmed) || reReceiptUnconfirmed.MatchString(normalized) {
		return true
	}
	for _, prefix := range commandReceiptEchoPrefixes {
		if strings.HasPrefix(trimmed, prefix) || strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	if isSelf && (strings.HasPrefix(trimmed, "已收到 ") || strings.HasPrefix(normalized, "已收到 ")) {
		return true
	}
	return false
}

func isTruthyBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		lower := strings.ToLower(strings.TrimSpace(val))
		return lower == strTrue || lower == "1"
	case json.Number:
		return strings.TrimSpace(val.String()) == "1"
	case float64:
		return val == 1
	case int:
		return val == 1
	case int64:
		return val == 1
	default:
		return false
	}
}

func (c *Channel) matchesRobotCode(raw map[string]any, actorID string) bool {
	if c == nil {
		return false
	}
	robotCode := strings.TrimSpace(c.cfg.RobotCode)
	if robotCode == "" {
		return false
	}
	if actorID == robotCode {
		return true
	}
	for _, key := range []string{
		"sender_id", "senderId",
		metaKeySenderOpenID, "senderOpenDingtalkId",
		"sender_chatbot_user_id", "senderChatbotUserId",
	} {
		if anyToString(raw[key]) == robotCode {
			return true
		}
	}
	return false
}

func (c *Channel) hasConfiguredOwners() bool {
	if c == nil {
		return false
	}
	if strings.TrimSpace(c.cfg.TargetUserID) != "" {
		return true
	}
	return len(c.ownerIDSet()) > 0
}

func (c *Channel) isConfiguredOwnerEvent(raw map[string]any, ev sdk.Event) bool {
	if c == nil {
		return false
	}
	owners := c.ownerIDSet()
	if targetUID := strings.TrimSpace(c.cfg.TargetUserID); targetUID != "" {
		if owners == nil {
			owners = make(map[string]struct{}, 1)
		}
		owners[targetUID] = struct{}{}
	}
	if len(owners) == 0 {
		return false
	}
	for _, cand := range []string{
		ev.ActorID,
		ev.Metadata[metaKeySenderOpenID],
		ev.Metadata[metaKeySenderUserID],
	} {
		if id := strings.TrimSpace(cand); id != "" {
			if _, ok := owners[id]; ok {
				return true
			}
		}
	}
	return matchingSenderActor(raw, owners) != ""
}

func (c *Channel) isSelfEcho(raw map[string]any, ev sdk.Event) bool {
	if c == nil {
		return false
	}
	if msgID := ev.Metadata[metaKeyMessageID]; msgID != "" && c.hasSentMessageID(msgID) {
		return true
	}
	if c.matchesRobotCode(raw, ev.ActorID) {
		return true
	}
	if ev.Kind != eventKindAction && ev.Kind != eventKindCard {
		if isA2UICardEchoPayload(raw) || c.matchesSentCardTitle(ev.Text) {
			return true
		}
		if c.replyPrefix != "" && strings.HasPrefix(strings.TrimSpace(ev.Text), c.replyPrefix) {
			return true
		}
		if isCommandReceiptEcho(ev.Text, isSelfPayload(raw)) {
			return true
		}
	}
	if isSelfPayload(raw) && c.hasConfiguredOwners() && !c.isConfiguredOwnerEvent(raw, ev) {
		return true
	}
	return false
}

// shouldDropExternalDirectMessage enforces fail-closed O2O isolation when owners are configured:
// `user_im_message_receive_o2o_all` delivers EVERY 1:1 DM (colleagues, executives, bots).
// When acting as the owner's personal account, non-owner O2O DMs and 1:1 DMs outside the
// configured owner self-DM conversation must never trigger automated replies or dispatches.
func (c *Channel) shouldDropExternalDirectMessage(raw map[string]any, ev sdk.Event) bool {
	if c == nil || !c.hasConfiguredOwners() {
		return false
	}
	if ev.Kind == eventKindAction || ev.Kind == eventKindCard || ev.Kind == eventKindReaction {
		return false
	}
	isDirect := ev.Metadata != nil && (strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) ||
		isDirectEventType(strings.TrimSpace(ev.Metadata[metaKeyEventType])))
	if !isDirect {
		return false
	}
	if !c.isConfiguredOwnerEvent(raw, ev) {
		return true
	}
	if ownerDMCID := strings.TrimSpace(c.cfg.OwnerDMConversationID); ownerDMCID != "" && !isUnexpandedEnvPlaceholder(ownerDMCID) {
		convID := strings.TrimSpace(ev.ThreadID)
		if convID == "" && ev.Metadata != nil {
			convID = strings.TrimSpace(ev.Metadata[metaKeyConversationID])
		}
		if convID != "" && convID != ownerDMCID {
			return true
		}
	}
	return false
}

func isControlCommand(ev sdk.Event) bool {
	if ev.Kind == eventKindAction {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(ev.Text), "/")
}

func commandVerb(ev sdk.Event) string {
	if ev.Kind == eventKindAction {
		return logger.RedactSecrets(nonEmpty(ev.Metadata[eventKindAction], eventKindAction))
	}
	fields := strings.Fields(strings.TrimSpace(ev.Text))
	if len(fields) == 0 {
		return "/"
	}
	return logger.RedactSecrets(fields[0])
}

func (c *Channel) checkCommandFreshness(ctx context.Context, ev sdk.Event, hasTimestamp bool, now time.Time) bool {
	if !hasTimestamp || !isControlCommand(ev) {
		return true
	}
	maxAge := c.cfg.MaxCommandAgeDuration()
	maxSkew := maxAge
	if maxSkew > maxFutureCommandSkew {
		maxSkew = maxFutureCommandSkew
	}
	age := now.Sub(ev.Timestamp)
	if age > maxAge {
		summary := fmt.Sprintf("rejected stale dingtalk command %s (age=%s max_command_age=%s)", commandVerb(ev), age.Round(time.Second), maxAge)
		c.recordRejectedAudit(ctx, ev, "dingtalk.command_stale", summary)
		logger.Warn(ctx, "rejected stale dingtalk control command",
			zap.String("action", "dingtalk.command_stale"),
			zap.String("actor", ev.ActorID),
			zap.Duration("age", age.Round(time.Second)),
			zap.Duration("max_command_age", maxAge),
		)
		return false
	}
	if age < -maxSkew {
		skew := (-age).Round(time.Second)
		summary := fmt.Sprintf("rejected future clock-skewed dingtalk command %s (skew=%s max_skew=%s)", commandVerb(ev), skew, maxSkew)
		c.recordRejectedAudit(ctx, ev, "dingtalk.command_skew", summary)
		logger.Warn(ctx, "rejected future clock-skewed dingtalk control command",
			zap.String("action", "dingtalk.command_skew"),
			zap.String("actor", ev.ActorID),
			zap.Duration("skew", skew),
			zap.Duration("max_skew", maxSkew),
		)
		return false
	}
	return true
}

func (c *Channel) recordRejectedAudit(ctx context.Context, ev sdk.Event, action, summary string) {
	if c == nil || c.auditStore == nil {
		return
	}
	entry := store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     nonEmpty(ev.ActorID, "anonymous"),
		Action:    action,
		Target:    nonEmpty(ev.ThreadID, channelName),
		Status:    "rejected",
		Summary:   logger.RedactSecrets(summary),
	}
	if err := c.auditStore.RecordAudit(ctx, entry); err != nil {
		logger.Warn(ctx, "failed recording dingtalk rejected command audit",
			zap.String("action", action),
			zap.Error(err),
		)
	}
}

func parseEventTimestamp(raw map[string]any) (time.Time, bool) {
	return parseEventTimestampInLocation(raw, time.Local)
}

func parseEventTimestampInLocation(raw map[string]any, loc *time.Location) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	containers := []map[string]any{raw}
	if payload := asJSONMap(raw["payload"]); len(payload) > 0 {
		containers = append(containers, payload)
		if body := asJSONMap(payload["body"]); len(body) > 0 {
			containers = append(containers, body)
		}
	}
	if body := asJSONMap(raw["body"]); len(body) > 0 {
		containers = append(containers, body)
	}
	tsKeys := []string{
		"timestamp", "create_at", "created_at", "createAt", "createdAt",
		"create_time", "createTime", "send_time", "sendTime", "event_time", "time",
	}
	for _, m := range containers {
		for _, k := range tsKeys {
			if val, exists := m[k]; exists && val != nil {
				var (
					ts time.Time
					ok bool
				)
				if loc == nil {
					ts, ok = parseTimestampValue(val)
				} else {
					ts, ok = parseTimestampValueInLocation(val, loc)
				}
				if ok {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

func parseTimestampValue(v any) (time.Time, bool) {
	return parseTimestampValueInLocation(v, time.Local)
}

func parseTimestampValueInLocation(v any, loc *time.Location) (time.Time, bool) {
	switch val := v.(type) {
	case json.Number:
		if n, err := val.Int64(); err == nil {
			return epochToTime(n)
		}
		if f, err := val.Float64(); err == nil {
			return epochFloatToTime(f)
		}
		return time.Time{}, false
	case float64:
		return epochFloatToTime(val)
	case int64:
		return epochToTime(val)
	case int:
		return epochToTime(int64(val))
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}, false
		}
		explicitLayouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999-0700",
			"2006-01-02T15:04:05-0700",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05Z07:00",
		}
		for _, layout := range explicitLayouts {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), true
			}
		}
		if loc == nil {
			loc = time.Local
		}
		naiveLayouts := []string{
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
		}
		for _, layout := range naiveLayouts {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t.UTC(), true
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return epochToTime(n)
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return epochFloatToTime(f)
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

func epochToTime(n int64) (time.Time, bool) {
	if n <= 0 {
		return time.Time{}, false
	}
	switch {
	case n >= 1e17:
		return time.Unix(0, n).UTC(), true
	case n >= 1e14:
		return time.UnixMicro(n).UTC(), true
	case n >= 1e11:
		return time.UnixMilli(n).UTC(), true
	default:
		return time.Unix(n, 0).UTC(), true
	}
}

func epochFloatToTime(f float64) (time.Time, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return time.Time{}, false
	}
	switch {
	case f >= 1e17:
		return time.Unix(0, int64(f)).UTC(), true
	case f >= 1e14:
		return time.UnixMicro(int64(f)).UTC(), true
	case f >= 1e11:
		return time.UnixMilli(int64(f)).UTC(), true
	default:
		sec := int64(f)
		nsec := int64((f - float64(sec)) * float64(time.Second))
		return time.Unix(sec, nsec).UTC(), true
	}
}

// HasActorActivitySince implements sdk.ThreadActivityReader via read-only `dws chat +chat-messages`
// when channels.dingtalk.radar_poll_history is enabled or listen_kind is "at-me" without disable_auto_radar_poll.
func (c *Channel) HasActorActivitySince(ctx context.Context, threadID, afterMessageID string, afterTime time.Time, actorIDs []string) (bool, string, error) {
	if c == nil || !c.cfg.ShouldPollRadarHistory() {
		return false, "", nil
	}
	target := strings.TrimSpace(strings.TrimPrefix(threadID, "dm:"))
	if target == "" || len(actorIDs) == 0 {
		return false, "", nil
	}
	actors := make(map[string]struct{}, len(actorIDs))
	for _, id := range actorIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			actors[trimmed] = struct{}{}
		}
	}
	if len(actors) == 0 {
		return false, "", nil
	}

	refMsgID := strings.TrimSpace(afterMessageID)
	args := []string{
		"chat", "+chat-messages",
		"--open-conversation-id", target,
		"--limit", "20",
		"-f", "json",
	}
	if !afterTime.IsZero() {
		startTime := afterTime.UTC()
		if refMsgID != "" {
			startTime = startTime.Add(-15 * time.Minute)
		}
		args = append(args, "--start", startTime.Format(time.RFC3339))
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(ctx, args)
	if err != nil {
		return false, "", err
	}
	items := extractHistoryItems(res)
	floor := afterTime.UTC().Truncate(time.Second)

	for _, item := range items {
		msgID := firstNonEmptyString(item[metaKeyMessageID], item["messageId"], item["openMessageId"], item["id"])
		if msgID != "" && msgID == refMsgID {
			if reactorID := findDingTalkReactionActor(item, actors); reactorID != "" {
				return true, reactorID, nil
			}
			continue
		}
		if msgID != "" && c.hasSentMessageID(msgID) {
			continue
		}
		if isBotPayload(item) {
			continue
		}
		if itemText := cleanMentionText(extractHistoryItemText(item)); itemText != "" {
			if c.replyPrefix != "" && strings.HasPrefix(itemText, c.replyPrefix) {
				continue
			}
			if isCommandReceiptEcho(itemText, isSelfPayload(item)) {
				continue
			}
		}
		senderID := matchingSenderActor(item, actors)
		if senderID == "" || c.matchesRobotCode(item, senderID) {
			continue
		}
		if refMsgID != "" {
			replyTo := firstNonEmptyString(
				item["reply_to_message_id"],
				item["replyToMessageId"],
				item["originalMsgId"],
				item["original_message_id"],
				item["inReplyTo"],
			)
			if replyTo == refMsgID {
				return true, senderID, nil
			}
		}
		if !floor.IsZero() {
			ts, ok := parseEventTimestampInLocation(item, c.localLoc())
			if !ok || ts.UTC().Truncate(time.Second).Before(floor) {
				continue
			}
		}
		return true, senderID, nil
	}
	return false, "", nil
}

func extractHistoryItemText(item map[string]any) string {
	if len(item) == 0 {
		return ""
	}
	if t, _, _, _ := extractDingTalkMessageAndAttachments(item); strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t)
	}
	return strings.TrimSpace(firstNonEmptyString(item["text"], item["msgText"]))
}

func matchingSenderActor(item map[string]any, actors map[string]struct{}) string {
	if len(item) == 0 || len(actors) == 0 {
		return ""
	}
	senderObj := asJSONMap(item["sender"])
	candidates := []string{
		anyToString(item[metaKeySenderOpenID]),
		anyToString(item["senderOpenDingtalkId"]),
		anyToString(item["openDingTalkId"]),
		anyToString(item[metaKeySenderUserID]),
		anyToString(item["senderUserId"]),
		anyToString(item["senderStaffId"]),
		anyToString(item["sender_id"]),
		anyToString(item["senderId"]),
		anyToString(item["userId"]),
		anyToString(senderObj["openDingTalkId"]),
		anyToString(senderObj["userId"]),
		anyToString(senderObj["id"]),
	}
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if _, match := actors[id]; match {
			return id
		}
	}
	return ""
}

func isDingTalkReactionPayload(raw map[string]any, evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	if strings.Contains(lower, "reaction") || strings.Contains(lower, "emotion") {
		return true
	}
	if lower == "" && (raw["target_message_id"] != nil || raw["targetMessageId"] != nil) &&
		(raw["emoji"] != nil || raw["reaction"] != nil || raw["emotion"] != nil) {
		return true
	}
	return false
}

func parseDingTalkReactionEvent(raw map[string]any, evType, eventID, subID string, ts time.Time) (sdk.Event, bool) {
	lower := strings.ToLower(strings.TrimSpace(evType))
	if strings.Contains(lower, "delete") || strings.Contains(lower, "remove") || strings.Contains(lower, "cancel") {
		return sdk.Event{}, false
	}
	if act := strings.ToLower(firstNonEmptyString(raw["action"], raw["operation"])); act == "delete" || act == "remove" || act == "cancel" {
		return sdk.Event{}, false
	}
	targetMsgID := firstNonEmptyString(
		raw["target_message_id"],
		raw["targetMessageId"],
		raw["reaction_message_id"],
		raw["reactionMessageId"],
		raw[metaKeyMessageID],
		raw["messageId"],
	)
	senderObj := asJSONMap(raw["sender"])
	operatorObj := asJSONMap(raw["operator"])
	senderOpenID := firstNonEmptyString(
		raw[metaKeySenderOpenID],
		raw["senderOpenDingtalkId"],
		raw["openDingTalkId"],
		raw[metaKeySenderUserID],
		raw["senderId"],
		raw["userId"],
		senderObj["openDingTalkId"],
		senderObj["userId"],
		operatorObj["openDingTalkId"],
		operatorObj["userId"],
	)
	if targetMsgID == "" || senderOpenID == "" {
		return sdk.Event{}, false
	}
	convID := firstNonEmptyString(raw[metaKeyConversationID], raw["conversationId"], raw["openConversationId"])
	senderName := firstNonEmptyString(raw["senderNick"], senderObj["nick"], senderObj["name"])
	if s, ok := raw["sender"].(string); ok && strings.TrimSpace(s) != "" {
		senderName = strings.TrimSpace(s)
	}
	chatType := resolveDingTalkChatType(raw, evType, convID)
	if chatType == "" && convID != "" && !strings.HasPrefix(convID, "dm:") {
		chatType = sdk.ChatTypeGroup
	}
	meta := map[string]string{
		metaKeyConversationID:   convID,
		metaKeyMessageID:        targetMsgID,
		metaKeySenderOpenID:     senderOpenID,
		metaKeyEventType:        evType,
		"reaction_target_id":    targetMsgID,
		sdk.MetaKeyReplyTo:      targetMsgID,
		sdk.MetaKeyBotAddressed: strFalse,
	}
	if chatType != "" {
		meta[sdk.MetaKeyChatType] = chatType
	}
	if subID != "" {
		meta[metaKeySubscribeID] = subID
	}
	if eventID == "" {
		eventID = fmt.Sprintf("rx:%s:%s", targetMsgID, senderOpenID)
	}
	return sdk.Event{
		ID:        eventID,
		Channel:   channelName,
		ActorID:   senderOpenID,
		ActorName: senderName,
		ThreadID:  convID,
		Kind:      eventKindReaction,
		Text:      "[reaction]",
		Metadata:  meta,
		Timestamp: ts,
	}, true
}

func findDingTalkReactionActor(item map[string]any, actors map[string]struct{}) string {
	for _, key := range []string{"reactions", "reactionList", "reaction_list", "emotions"} {
		rawSlice, ok := item[key].([]any)
		if !ok {
			continue
		}
		for _, elem := range rawSlice {
			rxMap := asJSONMap(elem)
			if len(rxMap) == 0 || isBotPayload(rxMap) {
				continue
			}
			opMap := asJSONMap(rxMap["operator"])
			userMap := asJSONMap(rxMap["user"])
			senderMap := asJSONMap(rxMap["sender"])
			if directID := firstNonEmptyString(
				rxMap["openDingTalkId"],
				rxMap["open_dingtalk_id"],
				rxMap[metaKeySenderOpenID],
				rxMap["senderOpenDingtalkId"],
				rxMap["operatorId"],
				rxMap["operator_id"],
				rxMap["userId"],
				rxMap["user_id"],
				rxMap["uid"],
				opMap["openDingTalkId"],
				opMap["open_dingtalk_id"],
				opMap["userId"],
				opMap["id"],
				userMap["openDingTalkId"],
				userMap["open_dingtalk_id"],
				userMap["userId"],
				userMap["id"],
				senderMap["openDingTalkId"],
				senderMap["userId"],
			); directID != "" {
				if _, match := actors[directID]; match {
					return directID
				}
			}
			for _, listKey := range []string{"users", "userIds", "openDingTalkIds", "reactors", "operators"} {
				uSlice, ok := rxMap[listKey].([]any)
				if !ok {
					continue
				}
				for _, uElem := range uSlice {
					if s, isStr := uElem.(string); isStr {
						trimmed := strings.TrimSpace(s)
						if _, match := actors[trimmed]; match {
							return trimmed
						}
						continue
					}
					uObj := asJSONMap(uElem)
					if len(uObj) == 0 || isBotPayload(uObj) {
						continue
					}
					uid := firstNonEmptyString(
						uObj["openDingTalkId"],
						uObj["open_dingtalk_id"],
						uObj[metaKeySenderOpenID],
						uObj["senderOpenDingtalkId"],
						uObj["operatorId"],
						uObj["userId"],
						uObj["user_id"],
						uObj["uid"],
						uObj["id"],
					)
					if _, match := actors[uid]; match {
						return uid
					}
				}
			}
		}
	}
	return ""
}

// EnrichEvent implements sdk.EventEnricher by optionally loading a bounded preceding group message
// context window into ev.Metadata[sdk.MetaKeyContextWindow] when ContextWindowMessages > 0.
func (c *Channel) EnrichEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string)
	}
	if c == nil {
		return ev, true
	}
	limit := c.cfg.EffectiveContextWindowMessages()
	if limit <= 0 ||
		strings.TrimSpace(ev.Metadata[sdk.MetaKeyContextWindow]) != "" ||
		ev.Kind == eventKindAction ||
		ev.Kind == eventKindCard ||
		ev.Kind == eventKindReaction ||
		strings.HasPrefix(strings.TrimSpace(ev.Text), "/") ||
		!strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		return ev, true
	}
	target := strings.TrimSpace(ev.ThreadID)
	if target == "" || strings.HasPrefix(target, "dm:") {
		return ev, true
	}

	args := []string{
		"chat", "+chat-messages",
		"--open-conversation-id", target,
		"--no-reactions",
		"--limit", strconv.Itoa(limit + 1),
		"-f", "json",
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(ctx, args)
	if err != nil {
		return ev, true
	}
	items := extractHistoryItems(res)
	if len(items) == 0 {
		return ev, true
	}

	type windowLine struct {
		ts    time.Time
		hasTS bool
		line  string
	}
	curMsgID := strings.TrimSpace(ev.Metadata[metaKeyMessageID])
	entries := make([]windowLine, 0, len(items))
	for _, item := range items {
		msgID := firstNonEmptyString(item[metaKeyMessageID], item["messageId"], item["openMessageId"], item["id"])
		if curMsgID != "" && msgID == curMsgID {
			continue
		}
		rawText, _, _, _ := extractDingTalkMessageAndAttachments(item)
		clean := strings.Join(strings.Fields(cleanMentionText(rawText)), " ")
		if clean == "" {
			continue
		}
		clean = truncateContextRunes(clean, 240)
		senderObj := asJSONMap(item["sender"])
		senderLabel := firstNonEmptyString(
			item["senderNick"],
			senderObj["nick"],
			senderObj["name"],
		)
		if senderLabel == "" {
			if s, ok := item["sender"].(string); ok && strings.TrimSpace(s) != "" {
				senderLabel = strings.TrimSpace(s)
			}
		}
		if senderLabel == "" {
			senderLabel = firstNonEmptyString(
				item[metaKeySenderOpenID],
				item["senderOpenDingtalkId"],
				item["openDingTalkId"],
				senderObj["openDingTalkId"],
				"member",
			)
		}
		ts, hasTS := parseEventTimestampInLocation(item, c.localLoc())
		entries = append(entries, windowLine{
			ts:    ts,
			hasTS: hasTS,
			line:  fmt.Sprintf("[%s]: %s", senderLabel, clean),
		})
	}
	if len(entries) == 0 {
		return ev, true
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].hasTS && entries[j].hasTS {
			return entries[i].ts.Before(entries[j].ts)
		}
		return false
	})
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, e.line)
	}
	ev.Metadata[sdk.MetaKeyContextWindow] = strings.Join(lines, "\n")
	return ev, true
}

func truncateContextRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func extractHistoryItems(res map[string]any) []map[string]any {
	if len(res) == 0 {
		return nil
	}
	containers := []map[string]any{res}
	if data := asJSONMap(res["data"]); len(data) > 0 {
		containers = append(containers, data)
	}
	for _, m := range containers {
		for _, key := range []string{"items", "messages", "list", "records"} {
			rawSlice, ok := m[key].([]any)
			if !ok {
				continue
			}
			out := make([]map[string]any, 0, len(rawSlice))
			for _, elem := range rawSlice {
				if row := asJSONMap(elem); len(row) > 0 {
					out = append(out, row)
				}
			}
			return out
		}
	}
	return nil
}

// dingtalkMediaOrigins lists the vendor-controlled CDN suffixes that may serve inbound media.
var dingtalkMediaOrigins = []string{".dingtalk.com", ".alicdn.com", ".aliyuncs.com"}

// allowedDingTalkMediaURL rejects non-HTTPS, userinfo, non-default ports, literal-IP,
// private-network, and non-vendor hosts so an attacker-controlled picURL cannot turn the
// gateway into an SSRF probe.
func allowedDingTalkMediaURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || net.ParseIP(host) != nil {
		return false
	}
	for _, origin := range dingtalkMediaOrigins {
		if strings.HasSuffix(host, origin) {
			return true
		}
	}
	return false
}

// DownloadAttachment implements sdk.AttachmentDownloader for DingTalk image attachments
// via direct URL or `dws chat +messages-resource-download` inside an isolated temporary directory.
func (c *Channel) DownloadAttachment(ctx context.Context, ev sdk.Event, att sdk.AttachmentRef, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 6 * 1024 * 1024
	}
	if u := strings.TrimSpace(att.URL); u != "" {
		if !allowedDingTalkMediaURL(u) {
			return nil, "", errcode.ErrParamInvalid.WithMsg("dingtalk attachment URL is not an allowed media origin")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
		if err == nil {
			cli := &http.Client{
				Timeout: 20 * time.Second,
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					if len(via) >= 3 {
						return errcode.ErrParamInvalid.WithMsg("dingtalk attachment download exceeded redirect limit")
					}
					if !allowedDingTalkMediaURL(req.URL.String()) {
						return errcode.ErrParamInvalid.WithMsg("dingtalk attachment redirect left the allowed media origins")
					}
					return nil
				},
			}
			resp, doErr := cli.Do(req) // #nosec G704 -- URL constrained to DingTalk media origins by allowedDingTalkMediaURL
			if doErr == nil {
				data, rErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
				ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
				_ = resp.Body.Close()
				if rErr == nil && resp.StatusCode < http.StatusBadRequest && len(data) > 0 {
					return data, nonEmpty(ct, att.MimeType), nil
				}
			}
		}
	}

	resID := strings.TrimSpace(att.FileID)
	if resID == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("dingtalk attachment requires file_id or url")
	}
	msgID := ""
	convID := strings.TrimSpace(ev.ThreadID)
	if ev.Metadata != nil {
		msgID = strings.TrimSpace(ev.Metadata[metaKeyMessageID])
		if convID == "" {
			convID = strings.TrimSpace(ev.Metadata[metaKeyConversationID])
		}
	}

	tmpDir, err := os.MkdirTemp("", "xtwin-dt-att-*")
	if err != nil {
		return nil, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	relOut := "attachment.bin"
	resType := sdk.AttachmentKindImage
	if strings.EqualFold(strings.TrimSpace(att.Kind), sdk.AttachmentKindFile) {
		resType = sdk.AttachmentKindFile
	}
	args := []string{
		"chat", "+messages-resource-download",
		"--type", resType,
		"--resource-id", resID,
		"--output", relOut,
		"-f", "json",
	}
	if msgID != "" {
		args = append(args, "--message-id", msgID)
	}
	if convID != "" && !strings.HasPrefix(convID, "dm:") {
		args = append(args, "--open-conversation-id", convID)
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	release, acqErr := c.acquireSubprocess(ctx)
	if acqErr != nil {
		return nil, "", acqErr
	}
	defer release()

	if c.execFn != nil {
		if _, _, runErr := c.execFn(ctx, c.bin, args); runErr != nil {
			return nil, "", errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(runErr.Error())).Wrap(runErr)
		}
	} else {
		cmd := exec.CommandContext(ctx, c.bin, args...) // #nosec G204 -- configured dws binary
		cmd.Dir = tmpDir
		cmd.Env = dwsEnv()
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if runErr := cmd.Run(); runErr != nil {
			raw := nonEmpty(outBuf.String(), errBuf.String())
			return nil, "", errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(raw)).Wrap(runErr)
		}
	}

	target := resolveDownloadedAttachmentFile(tmpDir, relOut)
	f, err := os.Open(target) // #nosec G304 -- file written inside dedicated temporary directory
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	return data, nonEmpty(att.MimeType, http.DetectContentType(data)), nil
}

func resolveDownloadedAttachmentFile(tmpDir, preferredRel string) string {
	direct := filepath.Join(tmpDir, preferredRel)
	if fi, err := os.Lstat(direct); err == nil && fi.Mode().IsRegular() {
		return direct
	}
	entries, err := os.ReadDir(tmpDir)
	if err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && ent.Type().IsRegular() {
				return filepath.Join(tmpDir, ent.Name())
			}
		}
	}
	return direct
}

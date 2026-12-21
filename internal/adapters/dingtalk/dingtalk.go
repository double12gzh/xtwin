// Package dingtalk implements XTwin's optional DingTalk Channel adapter (sdk.ServeableChannel)
// strictly backed by the official DingTalk Workspace CLI (`dws event` + `dws chat` + `dws auth`).
package dingtalk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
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

// Channel implements sdk.ServeableChannel, sdk.InteractiveChannel, and sdk.ProgressChannel for DingTalk strictly via the `dws` CLI.
type Channel struct {
	cfg                config.DingTalkChannelConfig
	bin                string
	execFn             ExecFunc
	replyPrefix        string
	auditStore         AuditRecorder
	nowFn              func() time.Time
	sleepFn            func(context.Context, time.Duration) error
	localLocation      *time.Location
	botAlertSenderRe   *regexp.Regexp
	lastMenuActiveNano atomic.Int64
	dedup              channelDedupState
	cards              channelCardState
	poll               channelPollState
	owner              channelOwnerState
	stream             channelStreamState
	limiter            channelLimiterState
}

type channelDedupState struct {
	claimMu        sync.Mutex
	sentMsgs       *boundedDedupSet
	sentCardTitles *boundedDedupSet
	streamSeen     *boundedDedupSet
	pollClaimed    *boundedDedupSet
}

type channelCardState struct {
	mu           sync.Mutex
	pool         *CardPool
	poolPath     string
	menuLockMu   sync.Mutex
	menuBizLocks map[string]*sync.Mutex
	menuRevMu    sync.Mutex
	menuLastRev  map[string]uint64
	asyncEnabled atomic.Bool
	asyncMu      sync.Mutex
	asyncSem     chan struct{}
	asyncWG      sync.WaitGroup
}

type channelPollState struct {
	mu           sync.Mutex
	persistMu    sync.Mutex
	statePath    string
	state        *pollPersistentState
	cursorStore  store.CursorStore
	droppedCache *droppedMessageCache
	aliasMu      sync.RWMutex
	aliasGroups  map[string][]string
}

type channelOwnerState struct {
	mu     sync.RWMutex
	set    map[string]struct{}
	userID string
	openID string
}

type channelStreamState struct {
	connected      atomic.Bool
	activeChildPID atomic.Int64
	leaseMu        sync.Mutex
	idleOverride   time.Duration
	maxAgeOverride time.Duration
	tickOverride   time.Duration
	graceOverride  time.Duration
}

type channelLimiterState struct {
	mu      sync.RWMutex
	acquire sdk.SubprocessAcquireFunc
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
		cfg:              cfg,
		bin:              ResolveDWSBinary(cfg.CLIBin),
		botAlertSenderRe: compileOptionalPattern(cfg.BotAlertSenderPattern),
		nowFn:            func() time.Time { return time.Now().UTC() },
		dedup: channelDedupState{
			sentMsgs:       newBoundedDedupSet(maxTrackedSentMessages),
			sentCardTitles: newBoundedDedupSet(maxTrackedSentMessages),
			streamSeen:     newBoundedDedupSet(maxTrackedSentMessages),
			pollClaimed:    newBoundedDedupSet(maxTrackedSentMessages),
		},
		cards: channelCardState{
			pool: NewCardPool(maxActiveCards),
		},
		poll: channelPollState{
			droppedCache: newDroppedMessageCache(defaultDroppedMessageTTL, defaultDroppedMessageMax),
		},
	}
}

// Name returns "dingtalk".
func (c *Channel) Name() string { return channelName }

// ChannelCapabilities declares the converged capability profile supported by DingTalk.
func (c *Channel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsStreamStatus:     true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsProgressCards:    true,
		SupportsEventEnrichment:  true,
		SupportsAttachments:      true,
		SupportsThreadActivity:   true,
	}
}

// IsStreamConnected reports whether the DingTalk `dws event` stream consumer has signaled readiness
// and is currently connected, reading purely from in-memory atomic state with zero subprocess calls.
func (c *Channel) IsStreamConnected() bool {
	return c != nil && c.stream.connected.Load()
}

const defaultCardMaintenanceConcurrency = 4

func (c *Channel) ensureCardAsyncSem() chan struct{} {
	c.cards.asyncMu.Lock()
	defer c.cards.asyncMu.Unlock()
	if c.cards.asyncSem == nil {
		c.cards.asyncSem = make(chan struct{}, defaultCardMaintenanceConcurrency)
	}
	return c.cards.asyncSem
}

// EnableAsyncCardMaintenance switches non-critical secondary A2UI updates (evicted-card FINISH
// and initial INPUTTING transitions) to bounded background execution drained via DrainCardMaintenance.
func (c *Channel) EnableAsyncCardMaintenance() {
	if c == nil {
		return
	}
	_ = c.ensureCardAsyncSem()
	c.cards.asyncEnabled.Store(true)
}

// DrainCardMaintenance waits for in-flight async card maintenance calls to finish or ctx to expire.
func (c *Channel) DrainCardMaintenance(ctx context.Context) error {
	if c == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		c.cards.asyncWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Channel) runCardMaintenanceOp(callCtx context.Context, name string, timeout time.Duration, fn func(context.Context)) {
	if fn == nil {
		return
	}
	if c == nil || !c.cards.asyncEnabled.Load() {
		fn(callCtx)
		return
	}
	sem := c.ensureCardAsyncSem()
	baseCtx := sdk.WithInteractiveExecution(context.WithoutCancel(callCtx), false)
	c.cards.asyncWG.Add(1)
	go func() {
		defer c.cards.asyncWG.Done()
		sem <- struct{}{}
		defer func() { <-sem }()

		bgCtx := baseCtx
		cancel := func() {}
		if timeout > 0 {
			bgCtx, cancel = context.WithTimeout(baseCtx, timeout)
		}
		defer cancel()

		defer func() {
			if rec := recover(); rec != nil {
				logger.Warn(bgCtx, "async dingtalk card maintenance panicked",
					zap.String("op", name),
					zap.String("panic", logger.RedactSecrets(fmt.Sprint(rec))),
				)
			}
		}()

		fn(bgCtx)
	}()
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
	c.owner.mu.Lock()
	c.owner.set = set
	c.owner.mu.Unlock()
}

func (c *Channel) ownerIDSet() map[string]struct{} {
	if c == nil {
		return nil
	}
	c.owner.mu.RLock()
	defer c.owner.mu.RUnlock()
	if len(c.owner.set) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(c.owner.set))
	for k := range c.owner.set {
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
		c.poll.mu.Lock()
		c.poll.cursorStore = cs
		c.poll.mu.Unlock()
	}
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (c *Channel) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if c == nil {
		return
	}
	c.limiter.mu.Lock()
	c.limiter.acquire = fn
	c.limiter.mu.Unlock()
}

func (c *Channel) acquireSubprocess(ctx context.Context) (func(), error) {
	if sdk.SubprocessLimiterFromContext(ctx) != nil {
		return sdk.AcquireSubprocess(ctx)
	}
	if c != nil {
		c.limiter.mu.RLock()
		fn := c.limiter.acquire
		c.limiter.mu.RUnlock()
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
	for _, entry := range []struct {
		field string
		val   string
	}{
		{field: "channels.dingtalk.default_chat_id", val: c.cfg.DefaultChatID},
		{field: "channels.dingtalk.target_chat_id", val: c.cfg.TargetChatID},
	} {
		trimmed := strings.TrimSpace(entry.val)
		if strings.HasPrefix(trimmed, "dm:") && config.IsInvalidDingTalkDMTarget(trimmed) {
			return sdk.HealthReport{
				Name:       c.Name(),
				Kind:       string(sdk.PluginKindChannel),
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("%s (%q) wraps a group cid inside dm:", entry.field, trimmed),
				ActionHint: "use dm:<openDingTalkId> for DM targets or a bare cid... for group targets",
			}
		}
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
	idemKey := ""
	if meta != nil {
		replyTo = strings.TrimSpace(meta[sdk.MetaKeyReplyTo])
		senderOpenID = strings.TrimSpace(meta[metaKeySenderOpenID])
		eventType = strings.TrimSpace(meta[metaKeyEventType])
		format = strings.ToLower(strings.TrimSpace(meta["format"]))
		idemKey = strings.TrimSpace(meta[sdk.MetaKeyIdempotencyKey])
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
		if idemKey != "" {
			args = append(args, "--idempotency-key", idemKey)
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
	defer c.stream.connected.Store(false)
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
		c.stream.activeChildPID.Store(int64(childPID))
	}
	defer c.stream.activeChildPID.CompareAndSwap(int64(childPID), 0)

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
				c.stream.connected.Store(true)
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
	if c.isStreamBotAlertMessage(raw, ev) {
		if ev.Metadata != nil {
			if msgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); msgID != "" {
				c.recordStreamSeenMessageID(msgID)
			}
		}
		logger.Debug(ctx, "ignoring dingtalk bot or alert stream event",
			zap.String("event_id", ev.ID),
			zap.String("actor_name", ev.ActorName),
			zap.String("message_id", ev.Metadata[sdk.MetaKeyMessageID]),
		)
		return sdk.Event{}, false
	}
	if c.isSelfEcho(raw, ev) {
		if ev.Metadata != nil {
			if msgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); msgID != "" {
				c.recordStreamSeenMessageID(msgID)
			}
		}
		logger.Debug(ctx, "ignoring dingtalk self-echo event",
			zap.String("event_id", ev.ID),
			zap.String("message_id", ev.Metadata[sdk.MetaKeyMessageID]),
		)
		return sdk.Event{}, false
	}
	if c.shouldDropExternalDirectMessage(raw, ev) {
		if ev.Metadata != nil {
			if msgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); msgID != "" {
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
		if msgID := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); msgID != "" {
			if !c.claimStreamMessageID(msgID) {
				logger.Debug(ctx, "ignoring dingtalk stream event already handled by poller",
					zap.String("event_id", ev.ID),
					zap.String("message_id", msgID),
				)
				return sdk.Event{}, false
			}
		}
	}
	return ev, true
}

func (c *Channel) recordStreamSeenMessageID(msgID string) {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return
	}
	c.dedup.claimMu.Lock()
	defer c.dedup.claimMu.Unlock()
	c.dedup.streamSeen.Add(id)
}

func (c *Channel) claimStreamMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return true
	}
	c.dedup.claimMu.Lock()
	defer c.dedup.claimMu.Unlock()
	if c.dedup.pollClaimed.Has(id) {
		return false
	}
	c.dedup.streamSeen.Add(id)
	return true
}

func (c *Channel) claimPolledMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return true
	}
	c.dedup.claimMu.Lock()
	defer c.dedup.claimMu.Unlock()
	if c.dedup.streamSeen.Has(id) || c.dedup.pollClaimed.Has(id) {
		return false
	}
	c.dedup.pollClaimed.Add(id)
	return true
}

func (c *Channel) hasStreamSeenMessageID(msgID string) bool {
	id := strings.TrimSpace(msgID)
	if c == nil || id == "" {
		return false
	}
	return c.dedup.streamSeen.Has(id)
}

var dwsRetryBackoff = []time.Duration{
	300 * time.Millisecond,
	900 * time.Millisecond,
}

func (c *Channel) runJSON(ctx context.Context, args []string) (map[string]any, error) {
	maxAttempts := 1
	if isRetrySafeDWSCommand(args) {
		maxAttempts = 1 + len(dwsRetryBackoff)
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, ctx.Err()
		}
		res, err := c.runJSONOnce(ctx, args)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if attempt+1 >= maxAttempts || !isTransientDWSError(err) || ctx.Err() != nil {
			return nil, err
		}
		if sleepErr := c.waitRetryBackoff(ctx, dwsRetryBackoff[attempt]); sleepErr != nil {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (c *Channel) waitRetryBackoff(ctx context.Context, d time.Duration) error {
	if c != nil && c.sleepFn != nil {
		return c.sleepFn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRetrySafeDWSCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for i, arg := range args {
		switch arg {
		case "--idempotency-key", "--uuid":
			if i+1 < len(args) && strings.TrimSpace(args[i+1]) != "" {
				return true
			}
		default:
			if (strings.HasPrefix(arg, "--idempotency-key=") && strings.TrimSpace(strings.TrimPrefix(arg, "--idempotency-key=")) != "") ||
				(strings.HasPrefix(arg, "--uuid=") && strings.TrimSpace(strings.TrimPrefix(arg, "--uuid=")) != "") {
				return true
			}
		}
	}
	a0 := strings.ToLower(strings.TrimSpace(args[0]))
	a1 := ""
	if len(args) > 1 {
		a1 = strings.ToLower(strings.TrimSpace(args[1]))
	}
	switch a0 + " " + a1 {
	case "auth status",
		"chat +chat-messages",
		"event status",
		"profile list",
		"contact user",
		"contact search",
		"contact get":
		return true
	default:
		return false
	}
}

func isTransientDWSError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	for _, marker := range []string{
		"TIMEOUT_ERROR",
		"THREADPOOL_BUSY",
		"HSF",
		"502",
		"503",
		"504",
		"BAD GATEWAY",
		"SERVICE UNAVAILABLE",
		"GATEWAY TIMEOUT",
		"CONNECTION RESET",
		"I/O TIMEOUT",
		"CONTEXT DEADLINE EXCEEDED",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (c *Channel) runJSONOnce(ctx context.Context, args []string) (map[string]any, error) {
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
	c.dedup.sentMsgs.Add(id)
}

func (c *Channel) hasSentMessageID(id string) bool {
	id = strings.TrimSpace(id)
	if c == nil || id == "" {
		return false
	}
	return c.dedup.sentMsgs.Has(id)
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

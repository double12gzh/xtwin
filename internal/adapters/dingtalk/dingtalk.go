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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ExecFunc allows unit tests to stub out `dws` CLI executions cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string) (stdout, stderr string, err error)

const (
	sendAsUser     = "user"
	sendAsBot      = "bot"
	replyModeQuote = "quote"
	replyModeSend  = "send"
	kindAtMe       = "at-me"
	kindSender     = "sender"
	kindGroup      = "group"
	kindAllDirect  = "all-direct"
	kindAllGroup   = "all-group"
)

var (
	reLeadingAt = regexp.MustCompile(`^@\S+\s+`)
	reSpaces    = regexp.MustCompile(`\s+`)
)

// Channel implements sdk.ServeableChannel for DingTalk strictly via the `dws` CLI.
type Channel struct {
	cfg    config.DingTalkChannelConfig
	bin    string
	execFn ExecFunc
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
		cfg: cfg,
		bin: ResolveDWSBinary(cfg.CLIBin),
	}
}

// Name returns "dingtalk".
func (c *Channel) Name() string { return "dingtalk" }

// Binary returns the resolved `dws` executable path.
func (c *Channel) Binary() string { return c.bin }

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
	_, err = c.runJSON(ctx, args)
	return err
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
	aiTag := true
	if cfg.AITag != nil {
		aiTag = *cfg.AITag
	}

	replyTo := ""
	senderOpenID := ""
	eventType := ""
	format := ""
	if meta != nil {
		replyTo = strings.TrimSpace(meta["reply_to"])
		senderOpenID = strings.TrimSpace(meta["sender_open_dingtalk_id"])
		eventType = strings.TrimSpace(meta["event_type"])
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
			dmID := strings.TrimPrefix(target, "dm:")
			if senderOpenID != "" {
				dmID = senderOpenID
			}
			if dmID != "" {
				args = append(args, "--open-dingtalk-id", dmID)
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

	if format == "markdown" {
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

	attempt := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sawReady := c.runConsumerOnce(ctx, args, onEvent)
		if ctx.Err() != nil {
			return ctx.Err()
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
	cmd := exec.Command(c.bin, args...) // #nosec G204 -- configured dws binary
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return false
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return false
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		logger.Warn(ctx, "failed starting dingtalk dws event consumer", zap.Error(err))
		return false
	}

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = stdinPipe.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
		case <-doneCh:
		}
	}()

	var (
		sawReady bool
		readyMu  sync.Mutex
		errDone  = make(chan struct{})
	)
	go func() {
		defer close(errDone)
		errScanner := bufio.NewScanner(stderr)
		errScanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for errScanner.Scan() {
			line := strings.TrimSpace(errScanner.Text())
			if line == "" {
				continue
			}
			if strings.Contains(line, "[event] ready ") {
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
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if ev, ok := ParseInboundEvent(line); ok && onEvent != nil {
			evCtx, _ := logger.EnsureRequestID(ctx, "dt")
			ev.RequestID = logger.RequestIDFromContext(evCtx)
			onEvent(evCtx, ev)
		}
	}
	<-errDone
	_ = cmd.Wait()
	close(doneCh)
	_ = stdinPipe.Close()

	readyMu.Lock()
	defer readyMu.Unlock()
	return sawReady
}

// ParseInboundEvent converts one flattened `dws event` NDJSON line into a canonical sdk.Event.
// Supports both IM message events and `user_card_action_triggered` interactive card callbacks.
func ParseInboundEvent(rawLine string) (sdk.Event, bool) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(rawLine), &raw); err != nil {
		return sdk.Event{}, false
	}
	evType, _ := raw["type"].(string)
	eventID, _ := raw["event_id"].(string)
	subID, _ := raw["subscribe_id"].(string)

	if evType == "user_card_action_triggered" {
		return parseCardActionEvent(raw, eventID, subID)
	}

	msgID, _ := raw["message_id"].(string)
	convID, _ := raw["conversation_id"].(string)
	senderName, _ := raw["sender"].(string)
	senderOpenID, _ := raw["sender_open_dingtalk_id"].(string)
	text := extractMessageText(raw["content"])
	if text == "" {
		return sdk.Event{}, false
	}
	if eventID == "" {
		eventID = msgID
	}

	meta := map[string]string{
		"conversation_id":         convID,
		"message_id":              msgID,
		"sender_open_dingtalk_id": senderOpenID,
		"event_type":              evType,
	}
	if subID != "" {
		meta["subscribe_id"] = subID
	}

	return sdk.Event{
		ID:        eventID,
		Channel:   "dingtalk",
		ActorID:   senderOpenID,
		ActorName: senderName,
		ThreadID:  convID,
		Kind:      nonEmpty(evType, "message"),
		Text:      text,
		Metadata:  meta,
		Timestamp: time.Now().UTC(),
	}, true
}

func parseCardActionEvent(raw map[string]any, eventID, subID string) (sdk.Event, bool) {
	payload, _ := raw["payload"].(map[string]any)
	body, _ := payload["body"].(map[string]any)
	if len(body) == 0 {
		return sdk.Event{}, false
	}
	operatorDTO, _ := body["operatorDTO"].(map[string]any)
	actorID := anyToString(operatorDTO["uid"])

	convDTO, _ := body["conversationContextDTO"].(map[string]any)
	cid, _ := convDTO["cid"].(string)
	bizDTO, _ := body["bizInfoDTO"].(map[string]any)
	bizID, _ := bizDTO["bizId"].(string)

	actionData, _ := body["actionData"].(map[string]any)
	ctxObj, _ := actionData["context"].(map[string]any)

	approvalID, _ := ctxObj["approval_id"].(string)
	action, _ := ctxObj["action"].(string)
	if approvalID == "" && action == "" {
		outcome, _ := ctxObj["outcome"].(string)
		if outcome == "" {
			return sdk.Event{}, false
		}
		meta := map[string]string{
			"conversation_id": cid,
			"biz_id":          bizID,
			"event_type":      "user_card_action_triggered",
			"subscribe_id":    subID,
		}
		return sdk.Event{
			ID:        nonEmpty(eventID, "dt:card:"+bizID),
			Channel:   "dingtalk",
			ActorID:   actorID,
			ThreadID:  cid,
			Kind:      "card",
			Text:      outcome,
			Metadata:  meta,
			Timestamp: time.Now().UTC(),
		}, true
	}

	return sdk.Event{
		ID:       nonEmpty(eventID, fmt.Sprintf("dt:card:%s:%s", approvalID, action)),
		Channel:  "dingtalk",
		ActorID:  actorID,
		ThreadID: cid,
		Kind:     "action",
		Text:     action,
		Metadata: map[string]string{
			"approval_id":     approvalID,
			"action":          action,
			"conversation_id": cid,
			"biz_id":          bizID,
			"event_type":      "user_card_action_triggered",
			"subscribe_id":    subID,
		},
		Timestamp: time.Now().UTC(),
	}, true
}

func extractMessageText(content any) string {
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
					return cleanMentionText(t)
				}
			}
		}
		return cleanMentionText(trimmed)
	case map[string]any:
		if t, ok := v["text"].(string); ok {
			return cleanMentionText(t)
		}
	}
	return ""
}

func cleanMentionText(s string) string {
	out := strings.TrimSpace(s)
	out = reLeadingAt.ReplaceAllString(out, "")
	return strings.TrimSpace(reSpaces.ReplaceAllString(out, " "))
}

func isDirectEventType(evType string) bool {
	lower := strings.ToLower(strings.TrimSpace(evType))
	return strings.Contains(lower, "_o2o_") || strings.Contains(lower, "direct")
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
	var (
		stdout string
		stderr string
		err    error
	)
	if c.execFn != nil {
		stdout, stderr, err = c.execFn(ctx, c.bin, args)
	} else {
		cmd := exec.CommandContext(ctx, c.bin, args...) // #nosec G204 -- configured dws binary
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

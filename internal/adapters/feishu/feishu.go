// Package feishu implements XTwin's optional Feishu/Lark Channel (sdk.ServeableChannel)
// and Bitable/Smart-Table Tracker (sdk.Tracker) backed by the official native Go lark-cli binary.
package feishu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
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

// ExecFunc allows unit tests to stub out lark-cli invocations cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string, stdin string) (stdout, stderr string, err error)

const (
	identityBot   = "bot"
	senderTypeApp = "app"
)

var (
	reAtPlaceholder = regexp.MustCompile(`@_user_\d+`)
	reMultiSpace    = regexp.MustCompile(`\s+`)
)

// SlashCommand describes one dynamically generated Feishu slash command.
type SlashCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Channel implements sdk.ServeableChannel for Feishu using the native Go lark-cli sidecar.
type Channel struct {
	cfg               config.FeishuChannelConfig
	bin               string
	isNative          bool
	replyPrefix       string
	execFn            ExecFunc
	ownerMu           sync.RWMutex
	ownerSet          map[string]struct{}
	limiterMu         sync.RWMutex
	subprocessLimiter sdk.SubprocessAcquireFunc
}

// NewChannel creates a Feishu Channel bound to cfg.
func NewChannel(cfg config.FeishuChannelConfig) *Channel {
	bin, native := ResolveNativeLarkCLI(cfg.CLIBin)
	if len(cfg.Events) == 0 {
		cfg.Events = []string{"im.message.receive_v1"}
	}
	return &Channel{
		cfg:      cfg,
		bin:      bin,
		isNative: native,
	}
}

// SetOwnerIDs configures workspace owner OpenIDs for passive group reply auto-resolution.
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

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (c *Channel) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if c == nil {
		return
	}
	c.limiterMu.Lock()
	c.subprocessLimiter = fn
	c.limiterMu.Unlock()
}

func (c *Channel) withFallbackLimiter(ctx context.Context) context.Context {
	if c == nil || sdk.SubprocessLimiterFromContext(ctx) != nil {
		return ctx
	}
	c.limiterMu.RLock()
	fn := c.subprocessLimiter
	c.limiterMu.RUnlock()
	if fn != nil {
		return sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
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

// Name returns "feishu".
func (c *Channel) Name() string { return "feishu" }

// Binary returns the resolved lark-cli path and whether it is a native binary (bypassing Node shims).
func (c *Channel) Binary() (string, bool) { return c.bin, c.isNative }

// Send delivers a text message (or quoted reply when meta["reply_to"] is set) via Bot identity.
func (c *Channel) Send(ctx context.Context, threadID, text string, meta map[string]string) error {
	contentBytes, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	replyTo := ""
	if meta != nil {
		replyTo = strings.TrimSpace(meta[sdk.MetaKeyReplyTo])
	}
	if replyTo != "" {
		bodyBytes, _ := json.Marshal(map[string]any{
			"msg_type":        "text",
			"content":         string(contentBytes),
			"reply_in_thread": false,
		})
		_, err = c.runJSON(ctx, []string{
			"api", "POST", fmt.Sprintf("/open-apis/im/v1/messages/%s/reply", replyTo),
			"--as", "bot", "--data", "-", "--json",
		}, string(bodyBytes))
		return err
	}

	target := strings.TrimSpace(threadID)
	if target == "" {
		target = c.cfg.DefaultChatID
	}
	if target == "" {
		return errcode.ErrParamMissing.WithMsg("feishu Send requires threadID or channels.feishu.default_chat_id")
	}
	receiveType := "chat_id"
	if strings.HasPrefix(target, "ou_") {
		receiveType = "open_id"
	}
	paramsJSON, _ := json.Marshal(map[string]string{"receive_id_type": receiveType})
	bodyBytes, _ := json.Marshal(map[string]any{
		"receive_id": target,
		"msg_type":   "text",
		"content":    string(contentBytes),
	})
	_, err = c.runJSON(ctx, []string{
		"api", "POST", "/open-apis/im/v1/messages",
		"--as", "bot", "--params", string(paramsJSON), "--data", "-", "--json",
	}, string(bodyBytes))
	return err
}

// Listen starts staggered managed `lark-cli event consume` goroutines per configured event key
// until ctx is canceled.
func (c *Channel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if _, err := exec.LookPath(c.bin); err != nil {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("lark-cli binary %q not found", c.bin)).
			WithHint("install @larksuite/cli or set channels.feishu.cli_bin in config.yaml").
			Wrap(err)
	}
	var wg sync.WaitGroup
	stagger := []time.Duration{0, 2 * time.Second, 3500 * time.Millisecond}
	idx := 0
	for _, evKey := range c.cfg.Events {
		key := strings.TrimSpace(evKey)
		if key == "" {
			continue
		}
		identity := identityBot
		if strings.HasPrefix(key, "drive.") {
			identity = "user"
		}
		var startDelay time.Duration
		if idx < len(stagger) {
			startDelay = stagger[idx]
		} else {
			startDelay = time.Duration(idx) * 2 * time.Second
		}
		idx++
		wg.Add(1)
		go func(eventKey, asIdentity string, delay time.Duration) {
			defer wg.Done()
			if delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			c.consumeLoop(ctx, eventKey, asIdentity, onEvent)
		}(key, identity, startDelay)
	}
	wg.Wait()
	return ctx.Err()
}

func (c *Channel) consumeLoop(ctx context.Context, eventKey, identity string, onEvent func(context.Context, sdk.Event)) {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		sawReady := c.runConsumerOnce(ctx, eventKey, identity, onEvent)
		if ctx.Err() != nil {
			return
		}
		delay := 3 * time.Second
		if sawReady {
			attempt = 0
		} else {
			exp := attempt
			if exp > 3 {
				exp = 3
			}
			backoff := math.Min(30, 3*math.Pow(2, float64(exp)))
			delay = time.Duration(backoff) * time.Second
			attempt++
		}
		logger.Warn(ctx, "feishu event consumer exited, scheduling retry",
			zap.String("event_key", eventKey),
			zap.Bool("saw_ready", sawReady),
			zap.Duration("retry_in", delay),
		)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *Channel) runConsumerOnce(ctx context.Context, eventKey, identity string, onEvent func(context.Context, sdk.Event)) bool {
	cmd := exec.Command(c.bin, "event", "consume", eventKey, "--as", identity) // #nosec G204 -- configured lark-cli binary
	cmd.Env = larkEnv()
	// Keep stdin open so lark-cli does not interpret EOF as a shutdown signal.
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
		logger.Warn(ctx, "failed starting feishu event consumer", zap.String("event_key", eventKey), zap.Error(err))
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
			if strings.Contains(line, "ready event_key=") || strings.Contains(line, `"type":"ready"`) {
				readyMu.Lock()
				sawReady = true
				readyMu.Unlock()
			}
			logger.Info(ctx, "feishu event consumer status",
				zap.String("event_key", eventKey),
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
		if strings.Contains(line, `"type":"ready"`) {
			readyMu.Lock()
			sawReady = true
			readyMu.Unlock()
			continue
		}
		if ev, ok := ParseInboundEventWithBotAndOwners(eventKey, line, c.cfg.BotOpenID, c.ownerIDSet()); ok && onEvent != nil {
			evCtx, _ := logger.EnsureRequestID(ctx, "feishu")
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

// ParseInboundEvent converts a raw lark-cli or webhook JSON event line into a canonical sdk.Event.
func ParseInboundEvent(eventKey, rawLine string) (sdk.Event, bool) {
	return ParseInboundEventWithBot(eventKey, rawLine, "")
}

// ParseInboundEventWithBot converts either flattened lark-cli NDJSON or nested Feishu Event v2 JSON
// into a canonical sdk.Event, filtering bot self-messages and unmentioned group chatter.
func ParseInboundEventWithBot(eventKey, rawLine, botOpenID string) (sdk.Event, bool) {
	return ParseInboundEventWithBotAndOwners(eventKey, rawLine, botOpenID, nil)
}

// ParseInboundEventWithBotAndOwners converts Feishu IM events into sdk.Event while allowing
// unmentioned group replies from configured workspace owners to pass with bot_addressed=false
// for passive draft auto-resolution.
func ParseInboundEventWithBotAndOwners(eventKey, rawLine, botOpenID string, ownerIDs map[string]struct{}) (sdk.Event, bool) {
	if eventKey == "drive.notice.comment_add_v1" {
		return ParseCommentNoticeEvent(rawLine)
	}
	if eventKey == "card.action.trigger" {
		if act, ok := ParseCardActionEvent(rawLine); ok {
			meta := map[string]string{
				"action":                 act.Action,
				sdk.MetaKeyCallbackToken: act.CallbackToken,
				"event_key":              eventKey,
			}
			if strings.TrimSpace(act.ApprovalID) != "" {
				meta[sdk.MetaKeyApprovalID] = act.ApprovalID
			}
			if strings.TrimSpace(act.SelectedOption) != "" {
				meta[sdk.MetaKeySelectedOption] = strings.TrimSpace(act.SelectedOption)
			}
			for k, v := range act.Metadata {
				if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
					meta[k] = v
				}
			}
			menuIntentID := strings.TrimSpace(meta["menu_intent_id"])
			evID := strings.TrimSpace(meta["event_id"])
			if evID == "" {
				if menuIntentID != "" {
					ref := strings.TrimSpace(act.CallbackToken)
					if ref == "" {
						ref = strings.TrimSpace(meta["existing_message_id"])
					}
					evID = fmt.Sprintf("card:menu:%s:%s", menuIntentID, ref)
				} else {
					evID = fmt.Sprintf("card:%s:%s", act.ApprovalID, act.CallbackToken)
				}
			}
			evText := act.Action
			if menuIntentID != "" {
				evText = "/menu " + menuIntentID
			}
			return sdk.Event{
				ID:        evID,
				Channel:   "feishu",
				ActorID:   act.ActorID,
				ThreadID:  act.ThreadID,
				Kind:      "action",
				Text:      evText,
				Metadata:  meta,
				Timestamp: time.Now().UTC(),
			}, true
		}
		return sdk.Event{}, false
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(eventKey)), "reaction") {
		return parseFeishuReactionEvent(eventKey, rawLine, botOpenID, ownerIDs)
	}

	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}

	var (
		eventID    string
		actorID    string
		senderType string
		chatID     string
		chatType   string
		chatName   string
		msgType    string
		msgID      string
		parentID   string
		rootID     string
		rawContent string
		mentions   []any
	)

	if evMap, ok := envelope["event"].(map[string]any); ok {
		// Standard nested Feishu Event v2 envelope.
		header, _ := envelope["header"].(map[string]any)
		eventID, _ = header["event_id"].(string)
		msgMap, _ := evMap["message"].(map[string]any)
		senderMap, _ := evMap["sender"].(map[string]any)
		senderIDMap, _ := senderMap["sender_id"].(map[string]any)
		actorID, _ = senderIDMap["open_id"].(string)
		senderType, _ = senderMap["sender_type"].(string)
		chatID, _ = msgMap["chat_id"].(string)
		chatType, _ = msgMap["chat_type"].(string)
		chatName, _ = msgMap["chat_name"].(string)
		msgType, _ = msgMap["message_type"].(string)
		if msgType == "" {
			msgType, _ = msgMap["msg_type"].(string)
		}
		msgID, _ = msgMap["message_id"].(string)
		parentID, _ = msgMap["parent_id"].(string)
		rootID, _ = msgMap["root_id"].(string)
		rawContent, _ = msgMap["content"].(string)
		mentions, _ = msgMap["mentions"].([]any)
	} else {
		// Flattened native `lark-cli event consume` NDJSON envelope.
		eventID, _ = envelope["event_id"].(string)
		actorID, _ = envelope["sender_id"].(string)
		senderType, _ = envelope["sender_type"].(string)
		chatID, _ = envelope["chat_id"].(string)
		chatType, _ = envelope["chat_type"].(string)
		chatName, _ = envelope["chat_name"].(string)
		msgType, _ = envelope["msg_type"].(string)
		if msgType == "" {
			msgType, _ = envelope["message_type"].(string)
		}
		msgID, _ = envelope["message_id"].(string)
		if msgID == "" {
			msgID, _ = envelope["id"].(string)
		}
		parentID, _ = envelope["parent_id"].(string)
		rootID, _ = envelope["root_id"].(string)
		rawContent, _ = envelope["content"].(string)
		mentions, _ = envelope["mentions"].([]any)
	}

	// Ignore bot self-messages to prevent reply loops.
	stLower := strings.ToLower(strings.TrimSpace(senderType))
	if stLower == identityBot || stLower == senderTypeApp {
		return sdk.Event{}, false
	}
	botID := strings.TrimSpace(botOpenID)
	if botID != "" && actorID == botID {
		return sdk.Event{}, false
	}

	normChatType := normalizeFeishuChatType(chatType)
	isGroup := normChatType == sdk.ChatTypeGroup
	botAddressed := !isGroup

	// In group chats with a known botOpenID, only respond when the bot is explicitly mentioned,
	// except allow unmentioned owner replies through with bot_addressed=false for passive auto-resolve.
	if isGroup {
		if botID != "" {
			if mentionsContain(mentions, botID) {
				botAddressed = true
			} else if _, isOwner := ownerIDs[strings.TrimSpace(actorID)]; isOwner {
				botAddressed = false
			} else {
				return sdk.Event{}, false
			}
		} else {
			botAddressed = len(mentions) > 0
		}
	}

	text, attachments := extractFeishuContentAndAttachments(msgType, rawContent)
	text = stripMentionNames(text, mentions)
	if text == "" && len(attachments) > 0 {
		text = sdk.PlaceholderImageAttachment
	}
	if text == "" {
		return sdk.Event{}, false
	}
	if isGroup && strings.HasPrefix(text, "/") {
		botAddressed = true
	}
	if eventID == "" {
		eventID = msgID
	}
	meta := map[string]string{
		"chat_id":           chatID,
		sdk.MetaKeyChatType: normChatType,
		"message_id":        msgID,
		"event_key":         eventKey,
	}
	if isGroup {
		if botAddressed {
			meta[sdk.MetaKeyBotAddressed] = "true"
		} else {
			meta[sdk.MetaKeyBotAddressed] = "false"
		}
	}
	if strings.TrimSpace(parentID) != "" {
		meta["parent_id"] = strings.TrimSpace(parentID)
		meta[sdk.MetaKeyReplyTo] = strings.TrimSpace(parentID)
	}
	if strings.TrimSpace(rootID) != "" {
		meta["root_id"] = strings.TrimSpace(rootID)
		meta[sdk.MetaKeyRootMessageID] = strings.TrimSpace(rootID)
	} else if strings.TrimSpace(parentID) != "" {
		meta[sdk.MetaKeyRootMessageID] = strings.TrimSpace(parentID)
	}
	if strings.TrimSpace(chatName) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(chatName)
	}
	if len(mentions) > 0 {
		meta["mention_count"] = strconv.Itoa(len(mentions))
		if mentionedNames := extractFeishuMentionedNames(mentions); mentionedNames != "" {
			meta[sdk.MetaKeyMentionedNames] = mentionedNames
		}
	}
	if quoted := extractFeishuQuotedText(envelope); quoted != "" {
		meta[sdk.MetaKeyQuotedText] = quoted
	}
	return sdk.Event{
		ID:          eventID,
		Channel:     "feishu",
		ActorID:     actorID,
		ThreadID:    chatID,
		Kind:        eventKey,
		Text:        text,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   time.Now().UTC(),
	}, true
}

func normalizeFeishuChatType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case sdk.ChatTypeGroup:
		return sdk.ChatTypeGroup
	case "p2p", sdk.ChatTypeDirect, "private":
		return sdk.ChatTypeDirect
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func extractFeishuQuotedText(envelope map[string]any) string {
	for _, key := range []string{sdk.MetaKeyQuotedText, "parent_content", "quote_content"} {
		if s, ok := envelope[key].(string); ok && strings.TrimSpace(s) != "" {
			return extractTextFromContent(s)
		}
	}
	if evMap, ok := envelope["event"].(map[string]any); ok {
		if msgMap, ok2 := evMap["message"].(map[string]any); ok2 {
			for _, key := range []string{sdk.MetaKeyQuotedText, "parent_content", "quote_content"} {
				if s, ok3 := msgMap[key].(string); ok3 && strings.TrimSpace(s) != "" {
					return extractTextFromContent(s)
				}
			}
		}
	}
	return ""
}

func mentionsContain(mentions []any, targetOpenID string) bool {
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := m["id"].(string); id == targetOpenID {
			return true
		}
		if oid, _ := m["open_id"].(string); oid == targetOpenID {
			return true
		}
		if idObj, ok := m["id"].(map[string]any); ok {
			if oid, _ := idObj["open_id"].(string); oid == targetOpenID {
				return true
			}
		}
	}
	return false
}

func extractFeishuMentionedNames(mentions []any) string {
	seen := make(map[string]struct{}, len(mentions))
	names := make([]string, 0, len(mentions))
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "@"))
		if trimmed == "" {
			continue
		}
		tok := "@" + trimmed
		key := strings.ToLower(tok)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	return strings.Join(names, " ")
}

func stripMentionNames(text string, mentions []any) string {
	out := text
	for _, item := range mentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if key, _ := m["key"].(string); key != "" {
			out = strings.ReplaceAll(out, key, " ")
		}
		if name, _ := m["name"].(string); name != "" {
			out = strings.ReplaceAll(out, "@"+name, " ")
		}
	}
	out = reAtPlaceholder.ReplaceAllString(out, " ")
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(out, " "))
}

func extractFeishuContentAndAttachments(msgType, rawContent string) (string, []sdk.AttachmentRef) {
	trimmed := strings.TrimSpace(rawContent)
	if trimmed == "" {
		return "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		if strings.EqualFold(strings.TrimSpace(msgType), sdk.AttachmentKindImage) {
			return "", nil
		}
		return trimmed, nil
	}

	var attachments []sdk.AttachmentRef
	addImageKey := func(imgKey string) {
		k := strings.TrimSpace(imgKey)
		if k == "" {
			return
		}
		for _, ex := range attachments {
			if ex.FileID == k {
				return
			}
		}
		attachments = append(attachments, sdk.AttachmentRef{
			Kind:   sdk.AttachmentKindImage,
			FileID: k,
		})
	}

	if imgKey, ok := obj["image_key"].(string); ok && strings.TrimSpace(imgKey) != "" {
		addImageKey(imgKey)
	}
	if t, ok := obj["text"].(string); ok {
		cleaned := reAtPlaceholder.ReplaceAllString(t, " ")
		return strings.TrimSpace(reMultiSpace.ReplaceAllString(cleaned, " ")), attachments
	}

	// Handle Feishu rich-text `post` (direct `{title, content: [[...]]}` or locale-wrapped `{zh_cn: {title, content}}`).
	postBody := obj
	if _, hasContent := postBody["content"].([]any); !hasContent {
		for _, val := range obj {
			if sub, ok := val.(map[string]any); ok {
				if _, ok2 := sub["content"].([]any); ok2 {
					postBody = sub
					break
				}
			}
		}
	}
	if rows, ok := postBody["content"].([]any); ok {
		var textParts []string
		if title, _ := postBody["title"].(string); strings.TrimSpace(title) != "" {
			textParts = append(textParts, strings.TrimSpace(title))
		}
		for _, row := range rows {
			elems, ok2 := row.([]any)
			if !ok2 {
				continue
			}
			for _, elem := range elems {
				em, ok3 := elem.(map[string]any)
				if !ok3 {
					continue
				}
				tag, _ := em["tag"].(string)
				switch strings.ToLower(strings.TrimSpace(tag)) {
				case "text", "a":
					if s, _ := em["text"].(string); strings.TrimSpace(s) != "" {
						textParts = append(textParts, strings.TrimSpace(s))
					}
				case "img":
					if k, _ := em["image_key"].(string); k != "" {
						addImageKey(k)
					}
				}
			}
		}
		joined := reAtPlaceholder.ReplaceAllString(strings.Join(textParts, " "), " ")
		return strings.TrimSpace(reMultiSpace.ReplaceAllString(joined, " ")), attachments
	}

	if len(attachments) > 0 || strings.EqualFold(strings.TrimSpace(msgType), sdk.AttachmentKindImage) {
		return "", attachments
	}
	return trimmed, attachments
}

func extractTextFromContent(rawContent string) string {
	txt, _ := extractFeishuContentAndAttachments("", rawContent)
	return txt
}

// Health inspects native lark-cli binary presence and Feishu auth/bus readiness.
func (c *Channel) Health(ctx context.Context) sdk.HealthReport {
	if c.execFn == nil {
		if _, err := exec.LookPath(c.bin); err != nil {
			return sdk.HealthReport{
				Name:       c.Name(),
				Kind:       string(sdk.PluginKindChannel),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("lark-cli binary %q not found", c.bin),
				ActionHint: "install @larksuite/cli or configure channels.feishu.cli_bin",
			}
		}
	}
	authRes, err := c.runJSON(ctx, []string{"auth", "status", "--json"}, "")
	if err != nil {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: "run 'lark-cli auth login --recommend' to refresh Feishu authorization",
		}
	}
	mode := "wrapper"
	if c.isNative {
		mode = "native-go"
	}
	state, oauthDetail, hint := EvaluateOAuthHealth(authRes, c.cfg.WarnHours, time.Now().UTC())
	return sdk.HealthReport{
		Name:       c.Name(),
		Kind:       string(sdk.PluginKindChannel),
		State:      state,
		Detail:     fmt.Sprintf("lark-cli ready (%s, app=%s); %s", mode, c.cfg.AppID, oauthDetail),
		ActionHint: hint,
	}
}

// DynamicSlashCommands derives Feishu slash commands cleanly from workspace Agents (zero hardcoding).
func DynamicSlashCommands(cfg *config.Config) []SlashCommand {
	cmds := []SlashCommand{
		{Command: "status", Description: "Inspect XTwin gate, executor, and health status (0-Token)"},
		{Command: "help", Description: "List available XTwin commands"},
		{Command: "menu", Description: "Open interactive XTwin control menu (0-Token)"},
		{Command: "digest", Description: "Summarize pending draft replies and approvals (0-Token)"},
		{Command: "gate", Description: "Inspect or switch approval gate (AUTO|AUTO_LOW_RISK|ALL_MANUAL)"},
		{Command: "engine", Description: "Inspect or switch active executor backend (0-Token)"},
		{Command: "radar", Description: "Inspect or switch mention radar policy (DM_DRAFT|AUTO_LOW_RISK|OFF)"},
	}
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		agent := cfg.Agents[name]
		pfx := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(agent.RoutePrefix)), "/")
		if pfx == "" {
			continue
		}
		desc := strings.TrimSpace(agent.Description)
		if desc == "" {
			desc = "Route directly to agent " + name
		}
		cmds = append(cmds, SlashCommand{Command: pfx, Description: desc})
	}
	return cmds
}

func (c *Channel) runJSON(ctx context.Context, args []string, stdin string) (map[string]any, error) {
	return runLarkJSON(c.withFallbackLimiter(ctx), c.bin, c.execFn, args, stdin)
}

// HasActorActivitySince implements sdk.ThreadActivityReader via read-only `lark-cli im +chat-messages-list`
// when channels.feishu.radar_poll_history is enabled.
func (c *Channel) HasActorActivitySince(ctx context.Context, threadID, afterMessageID string, afterTime time.Time, actorIDs []string) (bool, string, error) {
	if c == nil || !c.cfg.RadarPollHistory {
		return false, "", nil
	}
	chatID := strings.TrimSpace(threadID)
	if chatID == "" || len(actorIDs) == 0 {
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
		"im", "+chat-messages-list",
		"--as", identityBot,
		"--chat-id", chatID,
		"--page-size", "20",
	}
	if !afterTime.IsZero() {
		startTime := afterTime.UTC()
		if refMsgID != "" {
			startTime = startTime.Add(-15 * time.Minute)
		}
		args = append(args, "--start", startTime.Format(time.RFC3339))
	}
	args = append(args, "--json")

	res, err := c.runJSON(ctx, args, "")
	if err != nil {
		return false, "", err
	}
	items := extractFeishuHistoryItems(res)
	floor := afterTime.UTC().Truncate(time.Second)
	botID := strings.TrimSpace(c.cfg.BotOpenID)

	for _, item := range items {
		msgID, _ := item["message_id"].(string)
		if msgID == "" {
			msgID, _ = item["id"].(string)
		}
		if msgID != "" && msgID == refMsgID {
			if reactorID := findFeishuReactionActor(item, actors, botID); reactorID != "" {
				return true, reactorID, nil
			}
			continue
		}
		senderID, senderType := extractFeishuHistorySender(item)
		stLower := strings.ToLower(strings.TrimSpace(senderType))
		if stLower == identityBot || stLower == senderTypeApp || (botID != "" && senderID == botID) {
			continue
		}
		if _, match := actors[senderID]; !match {
			continue
		}
		parentID, _ := item["parent_id"].(string)
		if refMsgID != "" && strings.TrimSpace(parentID) == refMsgID {
			return true, senderID, nil
		}
		if !floor.IsZero() {
			ts, ok := parseFeishuMessageTime(item)
			if !ok || ts.UTC().Truncate(time.Second).Before(floor) {
				continue
			}
		}
		return true, senderID, nil
	}
	return false, "", nil
}

func parseFeishuReactionEvent(eventKey, rawLine, botOpenID string, ownerIDs map[string]struct{}) (sdk.Event, bool) {
	lowerKey := strings.ToLower(strings.TrimSpace(eventKey))
	if strings.Contains(lowerKey, "delete") || strings.Contains(lowerKey, "remove") {
		return sdk.Event{}, false
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}
	var (
		eventID string
		msgID   string
		chatID  string
		opType  string
		actorID string
	)
	if header, ok := envelope["header"].(map[string]any); ok {
		eventID, _ = header["event_id"].(string)
	}
	src := envelope
	if evMap, ok := envelope["event"].(map[string]any); ok && len(evMap) > 0 {
		src = evMap
	}
	if eventID == "" {
		eventID, _ = envelope["event_id"].(string)
	}
	msgID, _ = src["message_id"].(string)
	chatID, _ = src["chat_id"].(string)
	opType, _ = src["operator_type"].(string)
	if opType == "" {
		opType, _ = src["sender_type"].(string)
	}
	actorID = extractFeishuActorOpenID(src)
	if actorID == "" && src != nil {
		actorID, _ = envelope["sender_id"].(string)
	}
	msgID = strings.TrimSpace(msgID)
	chatID = strings.TrimSpace(chatID)
	actorID = strings.TrimSpace(actorID)
	opLower := strings.ToLower(strings.TrimSpace(opType))
	if msgID == "" || actorID == "" || opLower == identityBot || opLower == senderTypeApp {
		return sdk.Event{}, false
	}
	if strings.TrimSpace(botOpenID) != "" && actorID == strings.TrimSpace(botOpenID) {
		return sdk.Event{}, false
	}
	if len(ownerIDs) > 0 {
		if _, isOwner := ownerIDs[actorID]; !isOwner {
			return sdk.Event{}, false
		}
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = fmt.Sprintf("rx:%s:%s", msgID, actorID)
	}
	meta := map[string]string{
		"message_id":            msgID,
		"reaction_target_id":    msgID,
		sdk.MetaKeyReplyTo:      msgID,
		sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
		sdk.MetaKeyBotAddressed: "false",
		"event_key":             eventKey,
	}
	if chatID != "" {
		meta["chat_id"] = chatID
	}
	return sdk.Event{
		ID:        eventID,
		Channel:   "feishu",
		ActorID:   actorID,
		ThreadID:  chatID,
		Kind:      "reaction",
		Text:      "[reaction]",
		Metadata:  meta,
		Timestamp: time.Now().UTC(),
	}, true
}

func extractFeishuActorOpenID(m map[string]any) string {
	for _, key := range []string{"user_id", "operator_id", "operator", "sender_id", "open_id"} {
		val, exists := m[key]
		if !exists || val == nil {
			continue
		}
		if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if sub, ok := val.(map[string]any); ok {
			for _, subKey := range []string{"open_id", "operator_id", "id", "user_id"} {
				if s, ok2 := sub[subKey].(string); ok2 && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
				if nested, ok2 := sub[subKey].(map[string]any); ok2 {
					if s, ok3 := nested["open_id"].(string); ok3 && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
	}
	return ""
}

func findFeishuReactionActor(item map[string]any, actors map[string]struct{}, botID string) string {
	for _, key := range []string{"reactions", "reaction_list", "reactionList", "emotions"} {
		arr, ok := item[key].([]any)
		if !ok {
			continue
		}
		for _, elem := range arr {
			rx, ok := elem.(map[string]any)
			if !ok || len(rx) == 0 {
				continue
			}
			opType, _ := rx["operator_type"].(string)
			if opMap, ok2 := rx["operator"].(map[string]any); ok2 && opType == "" {
				opType, _ = opMap["operator_type"].(string)
			}
			opLower := strings.ToLower(strings.TrimSpace(opType))
			if opLower == identityBot || opLower == senderTypeApp {
				continue
			}
			if uid := extractFeishuActorOpenID(rx); uid != "" {
				if botID != "" && uid == botID {
					continue
				}
				if _, match := actors[uid]; match {
					return uid
				}
			}
			if users, ok2 := rx["users"].([]any); ok2 {
				for _, u := range users {
					if s, ok3 := u.(string); ok3 {
						trimmed := strings.TrimSpace(s)
						if trimmed != "" && trimmed != botID {
							if _, match := actors[trimmed]; match {
								return trimmed
							}
						}
						continue
					}
					if uMap, ok3 := u.(map[string]any); ok3 {
						uid := extractFeishuActorOpenID(uMap)
						if uid != "" && uid != botID {
							if _, match := actors[uid]; match {
								return uid
							}
						}
					}
				}
			}
		}
	}
	return ""
}

func extractFeishuHistoryItems(res map[string]any) []map[string]any {
	containers := []map[string]any{res}
	if data, ok := res["data"].(map[string]any); ok && len(data) > 0 {
		containers = append(containers, data)
	}
	for _, m := range containers {
		for _, key := range []string{"items", "messages", "list"} {
			arr, ok := m[key].([]any)
			if !ok {
				continue
			}
			out := make([]map[string]any, 0, len(arr))
			for _, v := range arr {
				if row, ok2 := v.(map[string]any); ok2 && len(row) > 0 {
					out = append(out, row)
				}
			}
			return out
		}
	}
	return nil
}

func extractFeishuHistorySender(item map[string]any) (senderID, senderType string) {
	if senderMap, ok := item["sender"].(map[string]any); ok {
		senderType, _ = senderMap["sender_type"].(string)
		if id, ok2 := senderMap["id"].(string); ok2 && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id), senderType
		}
		if openID, ok2 := senderMap["open_id"].(string); ok2 && strings.TrimSpace(openID) != "" {
			return strings.TrimSpace(openID), senderType
		}
		if idMap, ok2 := senderMap["sender_id"].(map[string]any); ok2 {
			if openID, ok3 := idMap["open_id"].(string); ok3 && strings.TrimSpace(openID) != "" {
				return strings.TrimSpace(openID), senderType
			}
		}
	}
	senderID, _ = item["sender_id"].(string)
	senderType, _ = item["sender_type"].(string)
	return strings.TrimSpace(senderID), senderType
}

func parseFeishuMessageTime(item map[string]any) (time.Time, bool) {
	for _, key := range []string{"create_time", "created_at", "timestamp"} {
		raw, exists := item[key]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				continue
			}
			if ts, ok := parseTimestamp(s); ok {
				return ts, true
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
				if n >= 1e11 {
					return time.UnixMilli(n).UTC(), true
				}
				return time.Unix(n, 0).UTC(), true
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				if n >= 1e11 {
					return time.UnixMilli(n).UTC(), true
				}
				return time.Unix(n, 0).UTC(), true
			}
		case float64:
			n := int64(v)
			if n >= 1e11 {
				return time.UnixMilli(n).UTC(), true
			}
			if n > 0 {
				return time.Unix(n, 0).UTC(), true
			}
		case int64:
			if v >= 1e11 {
				return time.UnixMilli(v).UTC(), true
			}
			if v > 0 {
				return time.Unix(v, 0).UTC(), true
			}
		case int:
			n := int64(v)
			if n >= 1e11 {
				return time.UnixMilli(n).UTC(), true
			}
			if n > 0 {
				return time.Unix(n, 0).UTC(), true
			}
		}
	}
	return time.Time{}, false
}

// DownloadAttachment implements sdk.AttachmentDownloader for Feishu image resources
// via `lark-cli im +messages-resources-download`.
func (c *Channel) DownloadAttachment(ctx context.Context, ev sdk.Event, att sdk.AttachmentRef, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 6 * 1024 * 1024
	}
	fileKey := strings.TrimSpace(att.FileID)
	if fileKey == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("feishu attachment requires file_id (image_key)")
	}
	msgID := ""
	if ev.Metadata != nil {
		msgID = strings.TrimSpace(ev.Metadata["message_id"])
	}
	if msgID == "" {
		msgID = strings.TrimSpace(ev.ID)
	}
	if msgID == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("feishu attachment download requires message_id")
	}

	tmpDir, err := os.MkdirTemp("", "xtwin-feishu-att-*")
	if err != nil {
		return nil, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	relOut := "resource.bin"
	resType := sdk.AttachmentKindImage
	if strings.EqualFold(strings.TrimSpace(att.Kind), sdk.AttachmentKindFile) {
		resType = sdk.AttachmentKindFile
	}
	args := []string{
		"im", "+messages-resources-download",
		"--as", identityBot,
		"--message-id", msgID,
		"--file-key", fileKey,
		"--type", resType,
		"--output", relOut,
		"--json",
	}
	if _, err := runLarkJSONInDir(c.withFallbackLimiter(ctx), c.bin, tmpDir, c.execFn, args, ""); err != nil {
		return nil, "", err
	}
	target := resolveDownloadedTempFile(tmpDir, relOut)
	f, err := os.Open(target) // #nosec G304 -- file written inside dedicated temporary directory
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	mimeType := strings.TrimSpace(att.MimeType)
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	return data, mimeType, nil
}

func resolveDownloadedTempFile(tmpDir, preferredRel string) string {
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

// BaseTracker implements sdk.Tracker for Feishu Bitable / Smart Table via lark-cli.
type BaseTracker struct {
	cfg               config.FeishuBaseTrackerConfig
	bin               string
	execFn            ExecFunc
	limiterMu         sync.RWMutex
	subprocessLimiter sdk.SubprocessAcquireFunc
}

// NewBaseTracker constructs a Feishu Base sdk.Tracker.
func NewBaseTracker(cfg config.FeishuBaseTrackerConfig) *BaseTracker {
	bin, _ := ResolveNativeLarkCLI(cfg.CLIBin)
	return &BaseTracker{cfg: cfg, bin: bin}
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (b *BaseTracker) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if b == nil {
		return
	}
	b.limiterMu.Lock()
	b.subprocessLimiter = fn
	b.limiterMu.Unlock()
}

func (b *BaseTracker) withFallbackLimiter(ctx context.Context) context.Context {
	if b == nil || sdk.SubprocessLimiterFromContext(ctx) != nil {
		return ctx
	}
	b.limiterMu.RLock()
	fn := b.subprocessLimiter
	b.limiterMu.RUnlock()
	if fn != nil {
		return sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
}

// Name returns "feishu_base".
func (b *BaseTracker) Name() string { return "feishu_base" }

// SyncTask upserts a task record into the configured Feishu Base table.
// It honors optional field_mapping, select_fields, and status_mapping from config.yaml,
// and resolves an existing record_id from fields or via PollRecords lookup to update in place.
func (b *BaseTracker) SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return errcode.ErrConfigInvalid.
			WithMsg("feishu_base tracker requires base_token and table_id").
			WithHint("set trackers.feishu_base.base_token and table_id in config.yaml or .env")
	}

	recordID := extractRecordID(fields)
	if recordID == "" && strings.TrimSpace(taskID) != "" {
		foundID, err := b.findRecordID(ctx, taskID, extractScalar(fields[fieldKeyPRURL]))
		if err != nil {
			return err
		}
		recordID = foundID
	}

	payload := b.buildSyncPayload(taskID, status, recordID, fields)
	if len(payload) == 0 {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	args := []string{
		"base", "+record-upsert", "--as", "user",
		"--base-token", b.cfg.BaseToken,
		"--table-id", b.cfg.TableID,
	}
	if recordID != "" {
		args = append(args, "--record-id", recordID)
	}
	args = append(args, "--json", string(raw))
	_, err = runLarkJSON(b.withFallbackLimiter(ctx), b.bin, b.execFn, args, "")
	return err
}

// Health verifies Feishu Base configuration and lark-cli availability.
func (b *BaseTracker) Health(_ context.Context) sdk.HealthReport {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return sdk.HealthReport{
			Name:       b.Name(),
			Kind:       string(sdk.PluginKindTracker),
			State:      sdk.HealthWarning,
			Detail:     "base_token or table_id is not configured",
			ActionHint: "set trackers.feishu_base.base_token and table_id in config.yaml",
		}
	}
	if b.execFn == nil {
		if _, err := exec.LookPath(b.bin); err != nil {
			return sdk.HealthReport{
				Name:       b.Name(),
				Kind:       string(sdk.PluginKindTracker),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("lark-cli binary %q not found", b.bin),
				ActionHint: "install @larksuite/cli",
			}
		}
	}
	return sdk.HealthReport{
		Name:   b.Name(),
		Kind:   string(sdk.PluginKindTracker),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for base=%s table=%s", b.cfg.BaseToken, b.cfg.TableID),
	}
}

func runLarkJSON(ctx context.Context, bin string, execFn ExecFunc, args []string, stdin string) (map[string]any, error) {
	return runLarkJSONInDir(ctx, bin, "", execFn, args, stdin)
}

func runLarkJSONInDir(ctx context.Context, bin, dir string, execFn ExecFunc, args []string, stdin string) (map[string]any, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	release, acqErr := sdk.AcquireSubprocess(ctx)
	if acqErr != nil {
		return nil, acqErr
	}
	defer release()

	var stdout, stderr string
	var err error
	if execFn != nil {
		stdout, stderr, err = execFn(ctx, bin, args, stdin)
	} else {
		cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- configured lark-cli sidecar binary
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = larkEnv()
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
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
			parsed = map[string]any{"ok": err == nil, "raw": raw}
		}
	}
	okVal, hasOK := parsed["ok"].(bool)
	if err != nil || (hasOK && !okVal) {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("lark-cli failed: %s", logger.RedactSecrets(raw))).
			Wrap(err)
	}
	return parsed, nil
}

func larkEnv() []string {
	return append(os.Environ(),
		"LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1",
		"LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1",
	)
}

// ResolveNativeLarkCLI locates the native Go lark-cli binary, bypassing Node wrapper shims when present.
func ResolveNativeLarkCLI(configured string) (string, bool) {
	if s := strings.TrimSpace(configured); s != "" && s != "lark-cli" {
		if info, err := os.Stat(s); err == nil && !info.IsDir() {
			if isNativeBinary(s) {
				return s, true
			}
			if resolved, rErr := filepath.EvalSymlinks(s); rErr == nil {
				if isNativeBinary(resolved) {
					return resolved, true
				}
				dir := filepath.Dir(resolved)
				for _, probe := range []string{
					filepath.Join(dir, "lark-cli"),
					filepath.Join(filepath.Dir(dir), "bin", "lark-cli"),
				} {
					if pInfo, pErr := os.Stat(probe); pErr == nil && !pInfo.IsDir() && isNativeBinary(probe) {
						return probe, true
					}
				}
			}
			return s, false
		}
		return s, false
	}
	home, _ := os.UserHomeDir()
	candidates := make([]string, 0, 8)
	if p, err := exec.LookPath("lark-cli"); err == nil {
		candidates = append(candidates, p)
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "tools", "nodejs", "lib", "node_modules", "@larksuite", "cli", "bin", "lark-cli"),
			filepath.Join(home, "tools", "nodejs", "bin", "lark-cli"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/lib/node_modules/@larksuite/cli/bin/lark-cli",
		"/usr/local/lib/node_modules/@larksuite/cli/bin/lark-cli",
		"/opt/homebrew/bin/lark-cli",
		"/usr/local/bin/lark-cli",
	)

	var fallback string
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		if fallback == "" {
			fallback = cand
		}
		if isNativeBinary(cand) {
			return cand, true
		}
		if resolved, err := filepath.EvalSymlinks(cand); err == nil {
			if isNativeBinary(resolved) {
				return resolved, true
			}
			dir := filepath.Dir(resolved)
			for _, probe := range []string{
				filepath.Join(dir, "lark-cli"),
				filepath.Join(filepath.Dir(dir), "bin", "lark-cli"),
			} {
				if pInfo, pErr := os.Stat(probe); pErr == nil && !pInfo.IsDir() && isNativeBinary(probe) {
					return probe, true
				}
			}
		}
	}
	if fallback != "" {
		return fallback, isNativeBinary(fallback)
	}
	return "lark-cli", false
}

func isNativeBinary(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- probing known lark-cli binary candidates
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	n, err := f.Read(magic[:])
	if err != nil || n < 4 {
		return false
	}
	if magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		return true
	}
	switch {
	case magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe,
		magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf,
		magic[0] == 0xce && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe,
		magic[0] == 0xca && magic[1] == 0xfe && magic[2] == 0xba && magic[3] == 0xbe:
		return true
	}
	return false
}

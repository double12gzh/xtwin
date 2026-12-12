// Package telegram implements XTwin's zero-dependency pure-Go Telegram Bot API adapter
// supporting sdk.ServeableChannel (long polling) and sdk.InteractiveChannel (inline keyboard approval cards).
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultAPIBase        = "https://api.telegram.org"
	defaultTokenEnv       = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	defaultPollTimeoutSec = 30
	maxMessageRunes       = 4000
	callbackPrefix        = "xtwin:"
	menuCallbackPrefix    = "mnu:"
)

var reTelegramAtMention = regexp.MustCompile(`(?:^|[\s,;:([{"'，、])@([a-zA-Z0-9_-]+)`)

// Channel implements sdk.ServeableChannel and sdk.InteractiveChannel over the Telegram Bot HTTP API.
type Channel struct {
	cfg     config.TelegramChannelConfig
	client  *http.Client
	pollCli *http.Client
	allowed map[string]struct{}

	mu          sync.RWMutex
	botUsername string
	ownerSet    map[string]struct{}
}

// NewChannel constructs a Telegram Channel bound to cfg.
func NewChannel(cfg config.TelegramChannelConfig) *Channel {
	if strings.TrimSpace(cfg.APIBase) == "" {
		cfg.APIBase = defaultAPIBase
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if strings.TrimSpace(cfg.TokenEnv) == "" {
		cfg.TokenEnv = defaultTokenEnv
	}
	if cfg.PollTimeoutSec <= 0 || cfg.PollTimeoutSec > 50 {
		cfg.PollTimeoutSec = defaultPollTimeoutSec
	}

	allowed := make(map[string]struct{}, len(cfg.AllowedChatIDs))
	for _, cid := range cfg.AllowedChatIDs {
		if t := strings.TrimSpace(cid); t != "" {
			allowed[t] = struct{}{}
		}
	}

	return &Channel{
		cfg:         cfg,
		client:      &http.Client{Timeout: 20 * time.Second},
		pollCli:     &http.Client{Timeout: time.Duration(cfg.PollTimeoutSec+15) * time.Second},
		allowed:     allowed,
		botUsername: strings.TrimPrefix(strings.TrimSpace(cfg.BotUsername), "@"),
	}
}

// Name returns "telegram".
func (c *Channel) Name() string { return "telegram" }

// ChannelCapabilities declares the converged capability profile supported by Telegram.
func (c *Channel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsAttachments:      true,
	}
}

func (c *Channel) resolveToken() string {
	return strings.TrimSpace(os.Getenv(c.cfg.TokenEnv))
}

func (c *Channel) currentBotUsername() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.botUsername
}

func (c *Channel) setBotUsername(u string) {
	u = strings.TrimPrefix(strings.TrimSpace(u), "@")
	if u == "" {
		return
	}
	c.mu.Lock()
	c.botUsername = u
	c.mu.Unlock()
}

// SetOwnerIDs configures workspace owner user IDs for passive group reply auto-resolution.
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
	c.mu.Lock()
	c.ownerSet = set
	c.mu.Unlock()
}

func (c *Channel) ownerIDSet() map[string]struct{} {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.ownerSet) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(c.ownerSet))
	for k := range c.ownerSet {
		cp[k] = struct{}{}
	}
	return cp
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result,omitempty"`
	ErrorCode   int             `json:"error_code,omitempty"`
	Description string          `json:"description,omitempty"`
}

type tgUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

type tgChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"` // private | group | supergroup | channel
	Title string `json:"title,omitempty"`
}

type tgPhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FileSize     int64  `json:"file_size,omitempty"`
}

type tgFile struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size,omitempty"`
	FilePath string `json:"file_path,omitempty"`
}

type tgMessage struct {
	MessageID       int64         `json:"message_id"`
	MessageThreadID int64         `json:"message_thread_id,omitempty"`
	From            *tgUser       `json:"from,omitempty"`
	Chat            tgChat        `json:"chat"`
	Date            int64         `json:"date"`
	ReplyToMessage  *tgMessage    `json:"reply_to_message,omitempty"`
	Text            string        `json:"text,omitempty"`
	Caption         string        `json:"caption,omitempty"`
	Photo           []tgPhotoSize `json:"photo,omitempty"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message,omitempty"`
	Data    string     `json:"data,omitempty"`
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message,omitempty"`
	CallbackQuery *tgCallbackQuery `json:"callback_query,omitempty"`
}

type tgInlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type tgInlineMarkup struct {
	InlineKeyboard [][]tgInlineButton `json:"inline_keyboard"`
}

type tgBotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Health verifies Bot token configuration and live Telegram Bot API reachability via getMe.
func (c *Channel) Health(ctx context.Context) sdk.HealthReport {
	token := c.resolveToken()
	if token == "" {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("missing Telegram bot token in env %s", c.cfg.TokenEnv),
			ActionHint: fmt.Sprintf("set %s in workspace .env (obtain from @BotFather)", c.cfg.TokenEnv),
		}
	}
	me, err := c.getMe(ctx)
	if err != nil {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: "verify Telegram Bot token and outbound network access to api.telegram.org",
		}
	}
	c.setBotUsername(me.Username)
	return sdk.HealthReport{
		Name:   c.Name(),
		Kind:   string(sdk.PluginKindChannel),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("telegram bot @%s ready (id=%d)", me.Username, me.ID),
	}
}

// Send delivers text to threadID (or default_chat_id), automatically chunking messages > 4000 runes.
func (c *Channel) Send(ctx context.Context, threadID, text string, meta map[string]string) error {
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(c.cfg.DefaultChatID)
	}
	if target == "" {
		return errcode.ErrParamMissing.WithMsg("telegram Send requires threadID or channels.telegram.default_chat_id")
	}

	replyToID := int64(0)
	if meta != nil {
		if raw := strings.TrimSpace(meta[sdk.MetaKeyReplyTo]); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
				replyToID = parsed
			}
		}
	}

	chunks := splitRunes(text, maxMessageRunes)
	for i, chunk := range chunks {
		payload := map[string]any{
			"chat_id": target,
			"text":    chunk,
		}
		if i == 0 && replyToID > 0 {
			payload["reply_to_message_id"] = replyToID
		}
		if _, err := c.callAPI(ctx, c.client, "sendMessage", payload); err != nil {
			return err
		}
	}
	return nil
}

type tgMenuButtonSpec struct {
	Label   string         `json:"label"`
	Action  string         `json:"action"`
	Primary bool           `json:"primary,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}

func buildTelegramMenuMarkup(rawButtonsJSON string) tgInlineMarkup {
	trimmed := strings.TrimSpace(rawButtonsJSON)
	if trimmed == "" {
		return tgInlineMarkup{}
	}
	var specs []tgMenuButtonSpec
	if json.Unmarshal([]byte(trimmed), &specs) != nil || len(specs) == 0 {
		return tgInlineMarkup{}
	}
	rows := make([][]tgInlineButton, 0, len(specs))
	var pending *tgInlineButton
	flush := func() {
		if pending != nil {
			rows = append(rows, []tgInlineButton{*pending})
			pending = nil
		}
	}
	for _, spec := range specs {
		lbl := strings.TrimSpace(spec.Label)
		if lbl == "" {
			continue
		}
		var intentID string
		if spec.Context != nil {
			if s, ok := spec.Context[sdk.MetaKeyMenuIntentID].(string); ok && strings.TrimSpace(s) != "" {
				intentID = strings.TrimSpace(s)
			} else if s, ok := spec.Context[sdk.MetaKeyIntentID].(string); ok && strings.TrimSpace(s) != "" {
				intentID = strings.TrimSpace(s)
			}
		}
		if intentID == "" {
			continue
		}
		cbData := menuCallbackPrefix + intentID
		if len(cbData) >= 64 {
			continue
		}
		btn := tgInlineButton{Text: lbl, CallbackData: cbData}
		if len([]rune(lbl)) <= 20 {
			if pending == nil {
				cp := btn
				pending = &cp
			} else {
				rows = append(rows, []tgInlineButton{*pending, btn})
				pending = nil
			}
		} else {
			flush()
			rows = append(rows, []tgInlineButton{btn})
		}
	}
	flush()
	return tgInlineMarkup{InlineKeyboard: rows}
}

func (c *Channel) sendMenuCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(c.cfg.DefaultChatID)
	}
	title := strings.TrimSpace(card.Title)
	if title == "" {
		title = "XTwin Control Menu"
	}
	text := title
	if summary := strings.TrimSpace(card.Summary); summary != "" {
		text = title + "\n\n" + summary
	}
	var rawBtns, existingID string
	if card.Metadata != nil {
		rawBtns = card.Metadata[sdk.MetaKeyMenuButtonsJSON]
		existingID = strings.TrimSpace(card.Metadata[sdk.MetaKeyExistingMessageID])
	}
	markup := buildTelegramMenuMarkup(rawBtns)

	if existingID != "" {
		editChatID := target
		var editMsgID int64
		if cID, mID, ok := parseCallbackToken(existingID); ok {
			editChatID = cID
			editMsgID = mID
		} else if mID, err := strconv.ParseInt(existingID, 10, 64); err == nil && mID > 0 {
			editMsgID = mID
		}
		if editChatID != "" && editMsgID > 0 {
			payload := map[string]any{
				"chat_id":    editChatID,
				"message_id": editMsgID,
				"text":       text,
			}
			if len(markup.InlineKeyboard) > 0 {
				payload["reply_markup"] = markup
			}
			if _, err := c.callAPI(ctx, c.client, "editMessageText", payload); err != nil {
				return "", err
			}
			return strconv.FormatInt(editMsgID, 10), nil
		}
	}

	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("SendApprovalCard requires threadID or channels.telegram.default_chat_id")
	}
	payload := map[string]any{
		"chat_id": target,
		"text":    text,
	}
	if len(markup.InlineKeyboard) > 0 {
		payload["reply_markup"] = markup
	}
	rawRes, err := c.callAPI(ctx, c.client, "sendMessage", payload)
	if err != nil {
		return "", err
	}
	var sent tgMessage
	if err := json.Unmarshal(rawRes, &sent); err == nil && sent.MessageID > 0 {
		return strconv.FormatInt(sent.MessageID, 10), nil
	}
	return "", nil
}

// SendApprovalCard implements sdk.InteractiveChannel by delivering a message with Approve/Defer/Reject buttons (or `/menu` inline keyboard).
func (c *Channel) SendApprovalCard(ctx context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return c.sendMenuCard(ctx, threadID, card)
	}
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(c.cfg.DefaultChatID)
	}
	if target == "" {
		return "", errcode.ErrParamMissing.WithMsg("SendApprovalCard requires threadID or channels.telegram.default_chat_id")
	}
	view := sdk.BuildApprovalCardView(card)
	lines := []string{
		view.Title,
		fmt.Sprintf("%s: %s", view.IDLabel, view.IDValue),
		fmt.Sprintf("Subject: %s", view.Subject),
	}
	if view.AgentName != "" {
		lines = append(lines, fmt.Sprintf("Target Agent: %s", view.AgentName))
	}
	if view.SourceURL != "" {
		lines = append(lines, fmt.Sprintf("Source: %s", view.SourceURL))
	}
	if view.OriginalText != "" {
		lines = append(lines, "", "Original Message:", view.OriginalText)
	}
	if view.Question != "" {
		lines = append(lines, "", "Question: "+view.Question)
	}
	if view.Summary != "" {
		if view.IsDraftReply {
			lines = append(lines, "", "Proposed Reply:", view.Summary)
		} else {
			lines = append(lines, "", view.Summary)
		}
	}
	if view.ConfirmURL != "" {
		lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", view.ConfirmURL))
	}

	var markup tgInlineMarkup
	if len(view.Actions) > 0 {
		rows := make([][]tgInlineButton, 0, len(view.Actions))
		optIdx := 0
		for _, act := range view.Actions {
			cbData := callbackPrefix + act.ID + ":" + card.ApprovalID
			if act.Metadata != nil && act.Metadata[sdk.MetaKeySelectedOption] != "" {
				cbData = fmt.Sprintf("opt:%d:%s", optIdx, card.ApprovalID)
				optIdx++
			}
			rows = append(rows, []tgInlineButton{{Text: act.Label, CallbackData: cbData}})
		}
		markup = tgInlineMarkup{InlineKeyboard: rows}
	}
	rawRes, err := c.callAPI(ctx, c.client, "sendMessage", map[string]any{
		"chat_id":      target,
		"text":         strings.Join(lines, "\n"),
		"reply_markup": markup,
	})
	if err != nil {
		return "", err
	}
	var sent tgMessage
	if err := json.Unmarshal(rawRes, &sent); err == nil && sent.MessageID > 0 {
		return strconv.FormatInt(sent.MessageID, 10), nil
	}
	return "", nil
}

// Compile-time proof of the optional channel seams and capability families implemented by this adapter.
var (
	_ sdk.CapabilityChannel      = (*Channel)(nil)
	_ sdk.MessagingChannel       = (*Channel)(nil)
	_ sdk.InteractiveCardChannel = (*Channel)(nil)
	_ sdk.AttachmentDownloader   = (*Channel)(nil)
	_ sdk.MenuCardContextChannel = (*Channel)(nil)
	_ sdk.OwnerDMChannel         = (*Channel)(nil)
	_ sdk.CardRefChannel         = (*Channel)(nil)
)

// MenuCardContext implements sdk.MenuCardContextChannel: action/card events carry the
// reference of the previously sent card so /menu updates it in place.
func (c *Channel) MenuCardContext(ev sdk.Event) map[string]string {
	out := map[string]string{}
	if ev.Metadata == nil || !isMenuActionEvent(ev) {
		return out
	}
	if cb := strings.TrimSpace(ev.Metadata[sdk.MetaKeyCallbackToken]); cb != "" {
		out[sdk.MetaKeyExistingMessageID] = cb
		return out
	}
	if mid := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID]); mid != "" {
		out[sdk.MetaKeyExistingMessageID] = mid
	}
	return out
}

func isMenuActionEvent(ev sdk.Event) bool {
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "action") || strings.EqualFold(strings.TrimSpace(ev.Kind), "card") {
		return true
	}
	if ev.Metadata == nil {
		return false
	}
	return strings.TrimSpace(ev.Metadata[sdk.MetaKeyMenuIntentID]) != "" || strings.TrimSpace(ev.Metadata[sdk.MetaKeyIntentID]) != ""
}

// OwnerDMThreadID implements sdk.OwnerDMChannel: Telegram chat IDs are used as-is.
func (c *Channel) OwnerDMThreadID(ownerID string) (string, bool) {
	if id := strings.TrimSpace(ownerID); id != "" {
		return id, true
	}
	return "", false
}

// DefaultThreadID implements sdk.OwnerDMChannel.
func (c *Channel) DefaultThreadID() string { return strings.TrimSpace(c.cfg.DefaultChatID) }

// ResolveCallbackRef implements sdk.CardRefChannel, prefixing a bare message ID with
// the thread (or default chat) so UpdateCallbackCard can parse chat_id:message_id.
func (c *Channel) ResolveCallbackRef(externalRef, threadID string) string {
	tok := strings.TrimSpace(externalRef)
	if tok == "" || strings.Contains(tok, ":") {
		return tok
	}
	if t := strings.TrimSpace(threadID); t != "" {
		return t + ":" + tok
	}
	if d := strings.TrimSpace(c.cfg.DefaultChatID); d != "" {
		return d + ":" + tok
	}
	return tok
}

// UpdateCallbackCard implements sdk.InteractiveChannel by replacing the inline keyboard message with the outcome.
func (c *Channel) UpdateCallbackCard(ctx context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	tok := strings.TrimSpace(callbackToken)
	if tok != "" && !strings.Contains(tok, ":") && strings.TrimSpace(c.cfg.DefaultChatID) != "" {
		tok = strings.TrimSpace(c.cfg.DefaultChatID) + ":" + tok
	}
	chatID, msgID, ok := parseCallbackToken(tok)
	if !ok {
		return nil
	}
	text := fmt.Sprintf("%s\n\n%s", outcome.Title, outcome.Body)
	_, err := c.callAPI(ctx, c.client, "editMessageText", map[string]any{
		"chat_id":    chatID,
		"message_id": msgID,
		"text":       text,
	})
	return err
}

// Listen starts Telegram Bot API long-polling (`getUpdates`) until ctx is canceled.
func (c *Channel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if c.resolveToken() == "" {
		return errcode.ErrConfigInvalid.
			WithMsg(fmt.Sprintf("missing Telegram bot token in env %s", c.cfg.TokenEnv)).
			WithHint(fmt.Sprintf("export %s in workspace .env and restart", c.cfg.TokenEnv))
	}

	if c.currentBotUsername() == "" {
		if me, err := c.getMe(ctx); err == nil {
			c.setBotUsername(me.Username)
			logger.Info(ctx, "telegram bot identity resolved", zap.String("username", me.Username))
		} else {
			logger.Warn(ctx, "failed resolving telegram bot username via getMe", zap.Error(err))
		}
	}

	var (
		offset  int64
		attempt int
	)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		updates, err := c.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			exp := attempt
			if exp > 4 {
				exp = 4
			}
			delay := time.Duration(math.Min(30, 2*math.Pow(2, float64(exp)))) * time.Second
			attempt++
			logger.Warn(ctx, "telegram getUpdates failed, backing off", zap.Error(err), zap.Duration("retry_in", delay))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			continue
		}
		attempt = 0

		for _, upd := range updates {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			ev, callbackQueryID, ok := ParseUpdateWithOwners(upd, c.currentBotUsername(), c.allowed, c.ownerIDSet())
			if callbackQueryID != "" {
				_ = c.answerCallbackQuery(ctx, callbackQueryID)
			}
			if ok && onEvent != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				evCtx, _ := logger.EnsureRequestID(ctx, "tg")
				ev.RequestID = logger.RequestIDFromContext(evCtx)
				onEvent(evCtx, ev)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
		}
	}
}

// SyncBotCommands registers dynamic slash commands from workspace Agents via setMyCommands.
func (c *Channel) SyncBotCommands(ctx context.Context, cfg *config.Config) error {
	cmds := []tgBotCommand{
		{Command: "status", Description: "Inspect XTwin gate and executor status"},
		{Command: "help", Description: "List available XTwin commands"},
		{Command: "menu", Description: "Open interactive XTwin control menu"},
		{Command: "digest", Description: "Summarize pending draft replies and approvals"},
		{Command: "gate", Description: "Switch gate mode (AUTO|AUTO_LOW_RISK|ALL_MANUAL)"},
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
			desc = "Route to agent " + name
		}
		cmds = append(cmds, tgBotCommand{Command: pfx, Description: desc})
	}
	_, err := c.callAPI(ctx, c.client, "setMyCommands", map[string]any{"commands": cmds})
	return err
}

// ParseUpdate converts a Telegram Update (message or callback_query) into a canonical sdk.Event.
// Returns callbackQueryID when an inline button callback needs acknowledgment via answerCallbackQuery.
func ParseUpdate(upd tgUpdate, botUsername string, allowedChats map[string]struct{}) (ev sdk.Event, callbackQueryID string, ok bool) {
	return ParseUpdateWithOwners(upd, botUsername, allowedChats, nil)
}

// ParseUpdateWithOwners converts a Telegram Update into sdk.Event while allowing unmentioned group
// replies from configured workspace owners to pass with bot_addressed=false for passive auto-resolution.
func ParseUpdateWithOwners(upd tgUpdate, botUsername string, allowedChats, ownerIDs map[string]struct{}) (ev sdk.Event, callbackQueryID string, ok bool) {
	if upd.CallbackQuery != nil {
		cq := upd.CallbackQuery
		if cq.From.IsBot {
			return sdk.Event{}, "", false
		}
		if menuIntentID, isMenu := parseMenuCallbackData(cq.Data); isMenu {
			chatID := ""
			cbToken := ""
			msgIDStr := ""
			if cq.Message != nil {
				chatID = strconv.FormatInt(cq.Message.Chat.ID, 10)
				if len(allowedChats) > 0 {
					if _, allowed := allowedChats[chatID]; !allowed {
						return sdk.Event{}, cq.ID, false
					}
				}
				msgIDStr = strconv.FormatInt(cq.Message.MessageID, 10)
				cbToken = fmt.Sprintf("%d:%d", cq.Message.Chat.ID, cq.Message.MessageID)
			}
			meta := map[string]string{
				"action":                "menu_select",
				sdk.MetaKeyMenuIntentID: menuIntentID,
				sdk.MetaKeyIntentID:     menuIntentID,
			}
			if cbToken != "" {
				meta[sdk.MetaKeyCallbackToken] = cbToken
			}
			if msgIDStr != "" {
				meta[sdk.MetaKeyMessageID] = msgIDStr
				meta[sdk.MetaKeyExistingMessageID] = msgIDStr
			}
			return sdk.Event{
				ID:        fmt.Sprintf("tg:cb:%d", upd.UpdateID),
				Channel:   "telegram",
				ActorID:   strconv.FormatInt(cq.From.ID, 10),
				ActorName: formatUserName(cq.From),
				ThreadID:  chatID,
				Kind:      "action",
				Text:      "/menu " + menuIntentID,
				Metadata:  meta,
				Timestamp: time.Now().UTC(),
			}, cq.ID, true
		}
		action, approvalID, selectedOptIdx, valid := parseCallbackDataWithOption(cq.Data)
		if !valid {
			return sdk.Event{}, cq.ID, false
		}
		chatID := ""
		cbToken := ""
		if cq.Message != nil {
			chatID = strconv.FormatInt(cq.Message.Chat.ID, 10)
			if len(allowedChats) > 0 {
				if _, allowed := allowedChats[chatID]; !allowed {
					return sdk.Event{}, cq.ID, false
				}
			}
			cbToken = fmt.Sprintf("%d:%d", cq.Message.Chat.ID, cq.Message.MessageID)
		}
		meta := map[string]string{
			sdk.MetaKeyApprovalID:    approvalID,
			"action":                 action,
			sdk.MetaKeyCallbackToken: cbToken,
		}
		if selectedOptIdx != "" {
			meta[sdk.MetaKeySelectedOptionIndex] = selectedOptIdx
		}
		return sdk.Event{
			ID:        fmt.Sprintf("tg:cb:%d", upd.UpdateID),
			Channel:   "telegram",
			ActorID:   strconv.FormatInt(cq.From.ID, 10),
			ActorName: formatUserName(cq.From),
			ThreadID:  chatID,
			Kind:      "action",
			Text:      action,
			Metadata:  meta,
			Timestamp: time.Now().UTC(),
		}, cq.ID, true
	}

	if upd.Message == nil || upd.Message.From == nil || upd.Message.From.IsBot {
		return sdk.Event{}, "", false
	}
	msg := upd.Message
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if len(allowedChats) > 0 {
		if _, allowed := allowedChats[chatID]; !allowed {
			return sdk.Event{}, "", false
		}
	}

	rawText := strings.TrimSpace(msg.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(msg.Caption)
	}
	attachments := extractTelegramPhotoAttachments(msg.Photo)
	if rawText == "" && len(attachments) == 0 {
		return sdk.Event{}, "", false
	}

	actorID := strconv.FormatInt(msg.From.ID, 10)
	isGroup := msg.Chat.Type == sdk.ChatTypeGroup || msg.Chat.Type == "supergroup"
	cleanText, directed, mentioned := normalizeMessageTextWithMention(rawText, botUsername, isGroup)
	botAddressed := !isGroup || mentioned
	if !directed {
		if isGroup {
			if _, isOwner := ownerIDs[actorID]; isOwner && !strings.HasPrefix(strings.TrimSpace(rawText), "/") {
				cleanText = strings.TrimSpace(rawText)
				directed = true
				botAddressed = false
			}
		}
	}
	if directed && cleanText == "" && len(attachments) > 0 {
		cleanText = sdk.PlaceholderImageAttachment
	}
	if !directed || cleanText == "" {
		return sdk.Event{}, "", false
	}

	normChatType := normalizeTelegramChatType(msg.Chat.Type)
	meta := map[string]string{
		"chat_id":            chatID,
		sdk.MetaKeyChatType:  normChatType,
		sdk.MetaKeyMessageID: strconv.FormatInt(msg.MessageID, 10),
	}
	if isGroup {
		if botAddressed {
			meta[sdk.MetaKeyBotAddressed] = "true"
		} else {
			meta[sdk.MetaKeyBotAddressed] = "false"
		}
	}
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.MessageID > 0 {
		meta[sdk.MetaKeyReplyTo] = strconv.FormatInt(msg.ReplyToMessage.MessageID, 10)
		rootMsg := msg.ReplyToMessage
		for rootMsg.ReplyToMessage != nil && rootMsg.ReplyToMessage.MessageID > 0 {
			rootMsg = rootMsg.ReplyToMessage
		}
		meta[sdk.MetaKeyRootMessageID] = strconv.FormatInt(rootMsg.MessageID, 10)
		quoted := strings.TrimSpace(msg.ReplyToMessage.Text)
		if quoted == "" {
			quoted = strings.TrimSpace(msg.ReplyToMessage.Caption)
		}
		if quoted != "" {
			meta[sdk.MetaKeyQuotedText] = quoted
		}
	} else if msg.MessageThreadID > 0 {
		meta[sdk.MetaKeyRootMessageID] = strconv.FormatInt(msg.MessageThreadID, 10)
	}
	if strings.TrimSpace(msg.Chat.Title) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(msg.Chat.Title)
	}
	if mentionedNames, mentionCount := extractTelegramMentions(rawText); mentionCount > 0 {
		meta[sdk.MetaKeyMentionCount] = strconv.Itoa(mentionCount)
		meta[sdk.MetaKeyMentionedNames] = mentionedNames
	}
	msgTS := time.Now().UTC()
	if msg.Date > 0 {
		msgTS = time.Unix(msg.Date, 0).UTC()
	}

	return sdk.Event{
		ID:          fmt.Sprintf("tg:msg:%d:%d", msg.Chat.ID, msg.MessageID),
		Channel:     "telegram",
		ActorID:     actorID,
		ActorName:   formatUserName(*msg.From),
		ThreadID:    chatID,
		Kind:        "message",
		Text:        cleanText,
		Attachments: attachments,
		Metadata:    meta,
		Timestamp:   msgTS,
	}, "", true
}

func extractTelegramMentions(raw string) (string, int) {
	matches := reTelegramAtMention.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return "", 0
	}
	seen := make(map[string]struct{}, len(matches))
	names := make([]string, 0, len(matches))
	count := 0
	for _, m := range matches {
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			continue
		}
		count++
		tok := "@" + strings.TrimSpace(m[1])
		key := strings.ToLower(tok)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			names = append(names, tok)
		}
	}
	return strings.Join(names, " "), count
}

func extractTelegramPhotoAttachments(photos []tgPhotoSize) []sdk.AttachmentRef {
	if len(photos) == 0 {
		return nil
	}
	bestIdx := -1
	var bestSize int64
	var bestPixels int64
	for i, p := range photos {
		if strings.TrimSpace(p.FileID) == "" {
			continue
		}
		pixels := int64(p.Width) * int64(p.Height)
		if bestIdx < 0 ||
			(p.FileSize > 0 && p.FileSize > bestSize) ||
			(p.FileSize == bestSize && pixels > bestPixels) {
			bestIdx = i
			bestSize = p.FileSize
			bestPixels = pixels
		}
	}
	if bestIdx < 0 {
		return nil
	}
	best := photos[bestIdx]
	return []sdk.AttachmentRef{
		{
			Kind:      sdk.AttachmentKindImage,
			FileID:    strings.TrimSpace(best.FileID),
			MimeType:  "image/jpeg",
			SizeBytes: best.FileSize,
		},
	}
}

func normalizeTelegramChatType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case sdk.ChatTypeGroup, "supergroup":
		return sdk.ChatTypeGroup
	case "private", sdk.ChatTypeDirect:
		return sdk.ChatTypeDirect
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeMessageTextWithMention(raw, botUsername string, isGroup bool) (string, bool, bool) {
	bot := strings.TrimPrefix(strings.TrimSpace(botUsername), "@")
	out := strings.TrimSpace(raw)
	mentioned := false

	// Normalize `/cmd@BotName rest` -> `/cmd rest` (and ignore `/cmd@OtherBot`).
	if strings.HasPrefix(out, "/") {
		fields := strings.Fields(out)
		if len(fields) > 0 {
			head := fields[0]
			if cmd, target, hasAt := strings.Cut(head, "@"); hasAt {
				if bot != "" && !strings.EqualFold(target, bot) {
					return "", false, false
				}
				fields[0] = cmd
				out = strings.Join(fields, " ")
				mentioned = true
			} else {
				mentioned = true
			}
		}
	}

	if bot != "" {
		atTag := "@" + bot
		if idx := strings.Index(strings.ToLower(out), strings.ToLower(atTag)); idx >= 0 {
			out = strings.TrimSpace(out[:idx] + " " + out[idx+len(atTag):])
			mentioned = true
		}
	}

	if isGroup && bot != "" && !mentioned {
		return "", false, false
	}
	return strings.TrimSpace(out), true, mentioned
}

func parseMenuCallbackData(data string) (string, bool) {
	trimmed := strings.TrimSpace(data)
	var rest string
	switch {
	case strings.HasPrefix(trimmed, menuCallbackPrefix):
		rest = strings.TrimSpace(strings.TrimPrefix(trimmed, menuCallbackPrefix))
	case strings.HasPrefix(trimmed, callbackPrefix+menuCallbackPrefix):
		rest = strings.TrimSpace(strings.TrimPrefix(trimmed, callbackPrefix+menuCallbackPrefix))
	default:
		return "", false
	}
	if rest == "" || len(rest) > 48 {
		return "", false
	}
	return rest, true
}

func parseCallbackDataWithOption(data string) (action, approvalID, selectedOptionIdx string, ok bool) {
	trimmed := strings.TrimSpace(data)
	optRest := ""
	switch {
	case strings.HasPrefix(trimmed, "opt:"):
		optRest = strings.TrimPrefix(trimmed, "opt:")
	case strings.HasPrefix(trimmed, callbackPrefix+"opt:"):
		optRest = strings.TrimPrefix(trimmed, callbackPrefix+"opt:")
	}
	if optRest != "" {
		rawIdx, aprID, found := strings.Cut(optRest, ":")
		if !found || strings.TrimSpace(aprID) == "" {
			return "", "", "", false
		}
		idx, err := strconv.Atoi(strings.TrimSpace(rawIdx))
		if err != nil || idx < 0 {
			return "", "", "", false
		}
		return "approve", strings.TrimSpace(aprID), strconv.Itoa(idx), true
	}
	action, approvalID, ok = parseCallbackData(trimmed)
	return action, approvalID, "", ok
}

func parseCallbackData(data string) (action, approvalID string, ok bool) {
	if !strings.HasPrefix(data, callbackPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(data, callbackPrefix)
	action, approvalID, ok = strings.Cut(rest, ":")
	if !ok || strings.TrimSpace(action) == "" || strings.TrimSpace(approvalID) == "" {
		return "", "", false
	}
	return strings.TrimSpace(action), strings.TrimSpace(approvalID), true
}

func parseCallbackToken(token string) (chatID string, msgID int64, ok bool) {
	c, m, found := strings.Cut(strings.TrimSpace(token), ":")
	if !found || c == "" {
		return "", 0, false
	}
	id, err := strconv.ParseInt(m, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	return c, id, true
}

func (c *Channel) getMe(ctx context.Context) (tgUser, error) {
	raw, err := c.callAPI(ctx, c.client, "getMe", nil)
	if err != nil {
		return tgUser{}, err
	}
	var user tgUser
	if err := json.Unmarshal(raw, &user); err != nil {
		return tgUser{}, errcode.ErrInternal.Wrap(err)
	}
	return user, nil
}

func (c *Channel) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	raw, err := c.callAPI(ctx, c.pollCli, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         c.cfg.PollTimeoutSec,
		"allowed_updates": []string{"message", "callback_query"},
	})
	if err != nil {
		return nil, err
	}
	var updates []tgUpdate
	if err := json.Unmarshal(raw, &updates); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return updates, nil
}

func (c *Channel) answerCallbackQuery(ctx context.Context, queryID string) error {
	_, err := c.callAPI(ctx, c.client, "answerCallbackQuery", map[string]any{
		"callback_query_id": queryID,
	})
	return err
}

// DownloadAttachment implements sdk.AttachmentDownloader for Telegram Bot API attachments
// via getFile followed by bounded streaming from /file/bot<token>/<file_path>.
func (c *Channel) DownloadAttachment(ctx context.Context, _ sdk.Event, att sdk.AttachmentRef, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 6 * 1024 * 1024
	}
	token := c.resolveToken()
	if token == "" {
		return nil, "", errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("missing Telegram bot token in env %s", c.cfg.TokenEnv))
	}
	fileID := strings.TrimSpace(att.FileID)
	if fileID == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("telegram attachment requires file_id")
	}
	rawFile, err := c.callAPI(ctx, c.client, "getFile", map[string]any{"file_id": fileID})
	if err != nil {
		return nil, "", err
	}
	var info tgFile
	if err := json.Unmarshal(rawFile, &info); err != nil || strings.TrimSpace(info.FilePath) == "" {
		return nil, "", errcode.ErrExecutorFailed.WithMsg("telegram getFile returned empty file_path")
	}
	if info.FileSize > maxBytes {
		return nil, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("telegram attachment exceeds %d bytes", maxBytes))
	}
	downloadURL := fmt.Sprintf("%s/file/bot%s/%s", c.cfg.APIBase, token, strings.TrimLeft(info.FilePath, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, http.NoBody)
	if err != nil {
		return nil, "", errcode.ErrInternal.WithMsg(logger.RedactSecrets(err.Error()))
	}
	resp, err := c.client.Do(req) // #nosec G704 -- configured Telegram Bot API file endpoint
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, "", errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("telegram file download HTTP %d", resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	mimeType := strings.TrimSpace(att.MimeType)
	if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" && ct != "application/octet-stream" {
		mimeType = ct
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	return data, mimeType, nil
}

func (c *Channel) callAPI(ctx context.Context, cli *http.Client, method string, body map[string]any) (json.RawMessage, error) {
	token := c.resolveToken()
	if token == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("missing Telegram bot token in env %s", c.cfg.TokenEnv))
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", c.cfg.APIBase, token, method)

	var reqBody io.Reader
	httpMethod := http.MethodGet
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, errcode.ErrInternal.Wrap(err)
		}
		reqBody = bytes.NewReader(raw)
		httpMethod = http.MethodPost
	}

	req, err := http.NewRequestWithContext(ctx, httpMethod, endpoint, reqBody)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg(logger.RedactSecrets(err.Error()))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := cli.Do(req) // #nosec G704 -- configured Telegram Bot API endpoint
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("telegram %s failed: %s", method, logger.RedactSecrets(err.Error())))
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	var parsed apiResponse
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("telegram %s HTTP %d: invalid JSON response", method, resp.StatusCode))
	}
	if !parsed.OK || resp.StatusCode >= 400 {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("telegram %s error %d: %s", method, parsed.ErrorCode, logger.RedactSecrets(parsed.Description)))
	}
	return parsed.Result, nil
}

func formatUserName(u tgUser) string {
	if u.Username != "" {
		return "@" + u.Username
	}
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

func splitRunes(text string, limit int) []string {
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}
	out := make([]string, 0, (len(runes)/limit)+1)
	for len(runes) > limit {
		out = append(out, string(runes[:limit]))
		runes = runes[limit:]
	}
	if len(runes) > 0 {
		out = append(out, string(runes))
	}
	return out
}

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

// OwnerDMThreadID implements sdk.OwnerDMChannel: Telegram chat IDs are used as-is.
func (c *Channel) OwnerDMThreadID(ownerID string) (string, bool) {
	if id := strings.TrimSpace(ownerID); id != "" {
		return id, true
	}
	return "", false
}

// DefaultThreadID implements sdk.OwnerDMChannel.
func (c *Channel) DefaultThreadID() string { return strings.TrimSpace(c.cfg.DefaultChatID) }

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

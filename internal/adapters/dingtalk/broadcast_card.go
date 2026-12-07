package dingtalk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Broadcast card action names, item lifecycle states, and rendering limits.
const (
	BroadcastSurfacePrefix = "xtwin-broadcast-"
	BroadcastActionSend    = "xtwin_broadcast_send"
	BroadcastActionDismiss = "xtwin_broadcast_dismiss"
	BroadcastActionRefresh = "xtwin_broadcast_refresh"

	BroadcastStateReady     = "ready"
	BroadcastStateRunning   = "running"
	BroadcastStateSucceeded = "succeeded"
	BroadcastStateFailed    = "failed"
	BroadcastStateUnknown   = "unknown"
	BroadcastStateExpired   = "expired"

	broadcastSummaryMaxRunes = 1400
	webhookTitleMaxRunes     = 64
	maxWebhookResponseBytes  = 1 << 20
	broadcastTokenBytes      = 16
)

var (
	reMDBlockLine = regexp.MustCompile(`^(?:#{1,6}\s+|>\s?|\s*(?:[-*+]\s+|\d+\.\s+)|\s*(?:---+|___+|\*\*\*+)\s*$|\s*\|.*\|\s*$)`)
	reMDHeading   = regexp.MustCompile(`^#{1,6}\s+`)
	reMDQuote     = regexp.MustCompile(`^>\s?`)
	reMDFence     = regexp.MustCompile(`^\s*` + "```")
)

// ComputeWebhookSign computes the base64-encoded HMAC-SHA256 signature for DingTalk custom webhooks:
// base64(HMAC-SHA256(secret, timestampMs + "\n" + secret)).
func ComputeWebhookSign(timestampMs, secret string) string {
	stringToSign := timestampMs + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// SignWebhookURL appends DingTalk custom robot `timestamp` and URL-encoded `sign` query parameters
// to webhookURL using HMAC-SHA256. When secret is empty, webhookURL is returned unchanged.
func SignWebhookURL(webhookURL, secret string, now time.Time) (string, error) {
	rawURL := strings.TrimSpace(webhookURL)
	if rawURL == "" {
		return "", errcode.ErrParamMissing.WithMsg("dingtalk webhook URL is empty")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		return "", errcode.ErrParamInvalid.WithMsg("dingtalk webhook URL must be a valid http:// or https:// URL")
	}
	sec := strings.TrimSpace(secret)
	if sec == "" {
		return parsed.String(), nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	sig := ComputeWebhookSign(ts, sec)
	q := parsed.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sig)
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

// VerifyWebhookSignature verifies a raw (URL-decoded) base64 DingTalk webhook signature
// for timestampMs and secret in constant time.
func VerifyWebhookSignature(timestampMs, sign, secret string) bool {
	ts := strings.TrimSpace(timestampMs)
	sec := strings.TrimSpace(secret)
	sig := strings.TrimSpace(sign)
	if ts == "" || sec == "" || sig == "" {
		return false
	}
	expected := ComputeWebhookSign(ts, sec)
	return subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) == 1
}

// VerifyWebhookSignedURL validates a signed DingTalk webhook URL's `timestamp` and `sign` query parameters.
// When maxSkew > 0, timestamps older or newer than maxSkew relative to now are rejected.
func VerifyWebhookSignedURL(signedURL, secret string, now time.Time, maxSkew time.Duration) bool {
	parsed, err := url.Parse(strings.TrimSpace(signedURL))
	if err != nil {
		return false
	}
	q := parsed.Query()
	ts := strings.TrimSpace(q.Get("timestamp"))
	sig := strings.TrimSpace(q.Get("sign"))
	if !VerifyWebhookSignature(ts, sig, secret) {
		return false
	}
	if maxSkew > 0 {
		ms, parseErr := strconv.ParseInt(ts, 10, 64)
		if parseErr != nil {
			return false
		}
		if now.IsZero() {
			now = time.Now().UTC()
		}
		diff := now.Sub(time.UnixMilli(ms))
		if diff < 0 {
			diff = -diff
		}
		if diff > maxSkew {
			return false
		}
	}
	return true
}

// NormalizeWebhookMarkdown normalizes Markdown for DingTalk custom webhook and A2UI rendering.
// It preserves fenced code blocks, separates blockquotes and headings with blank lines,
// and appends hard line breaks between consecutive plain-text lines.
func NormalizeWebhookMarkdown(text string) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	normalized = strings.TrimSpace(normalized)
	if normalized == "" {
		return ""
	}
	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))
	inFence := false

	for i, line := range lines {
		if reMDFence.MatchString(line) {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}

		stripped := strings.TrimSpace(line)
		prevStripped := ""
		if len(out) > 0 {
			prevStripped = strings.TrimSpace(out[len(out)-1])
		}

		if prevStripped != "" && reMDQuote.MatchString(prevStripped) && stripped != "" && !reMDQuote.MatchString(stripped) {
			out = append(out, "")
		} else if prevStripped != "" && stripped != "" && reMDHeading.MatchString(stripped) &&
			!reMDHeading.MatchString(prevStripped) && !reMDQuote.MatchString(prevStripped) {
			out = append(out, "")
		}

		curPlain := stripped != "" && !reMDBlockLine.MatchString(line)
		nextLine := ""
		if i+1 < len(lines) {
			nextLine = lines[i+1]
		}
		nextStripped := strings.TrimSpace(nextLine)
		nextPlain := nextStripped != "" && !reMDFence.MatchString(nextLine) && !reMDBlockLine.MatchString(nextLine)
		if curPlain && nextPlain && !strings.HasSuffix(line, "  ") {
			out = append(out, strings.TrimRight(line, " \t")+"  ")
		} else {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// WebhookMarkdownContent holds the DingTalk custom robot markdown message body.
type WebhookMarkdownContent struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// WebhookAtConfig holds optional DingTalk custom robot @mention targets.
type WebhookAtConfig struct {
	AtUserIDs []string `json:"atUserIds,omitempty"`
	IsAtAll   bool     `json:"isAtAll"`
}

// WebhookMarkdownPayload is the JSON request body sent to a DingTalk custom robot webhook.
type WebhookMarkdownPayload struct {
	MsgType  string                 `json:"msgtype"`
	Markdown WebhookMarkdownContent `json:"markdown"`
	At       *WebhookAtConfig       `json:"at,omitempty"`
}

// BuildWebhookMarkdownPayload constructs a normalized DingTalk custom robot Markdown payload.
func BuildWebhookMarkdownPayload(title, text string, atUserIDs []string) WebhookMarkdownPayload {
	cleanTitle := truncateRunesCount(strings.TrimSpace(title), webhookTitleMaxRunes)
	if cleanTitle == "" {
		cleanTitle = "XTwin Broadcast"
	}
	bodyText := NormalizeWebhookMarkdown(text)

	seen := make(map[string]struct{}, len(atUserIDs))
	cleanAt := make([]string, 0, len(atUserIDs))
	var missingMentions []string
	for _, raw := range atUserIDs {
		uid := strings.TrimSpace(raw)
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		cleanAt = append(cleanAt, uid)
		if !strings.Contains(bodyText, "@"+uid) {
			missingMentions = append(missingMentions, "@"+uid)
		}
	}
	if len(missingMentions) > 0 {
		prefix := strings.Join(missingMentions, " ")
		if bodyText != "" {
			bodyText = prefix + "\n\n" + bodyText
		} else {
			bodyText = prefix
		}
	}

	payload := WebhookMarkdownPayload{
		MsgType: msgFormatMarkdown,
		Markdown: WebhookMarkdownContent{
			Title: cleanTitle,
			Text:  bodyText,
		},
	}
	if len(cleanAt) > 0 {
		payload.At = &WebhookAtConfig{
			AtUserIDs: cleanAt,
			IsAtAll:   false,
		}
	}
	return payload
}

// WebhookDeliverer sends a Markdown message to a named broadcast target.
type WebhookDeliverer interface {
	SendMarkdown(ctx context.Context, targetID, title, text string, atUserIDs []string) error
}

// WebhookRejectedError indicates a definite pre-delivery or remote business rejection
// (as opposed to an ambiguous network/timeout error where delivery state is unknown).
type WebhookRejectedError struct {
	ErrCode int
	ErrMsg  string
}

// Error returns a redacted human-readable rejection message.
func (e *WebhookRejectedError) Error() string {
	return logger.RedactSecrets(fmt.Sprintf("dingtalk webhook rejected (errcode=%d): %s", e.ErrCode, e.ErrMsg))
}

// WebhookSender sends HMAC-SHA256 signed Markdown messages to DingTalk custom robot webhooks
// resolved strictly from runtime configuration and environment variables.
type WebhookSender struct {
	cfg        config.DingTalkBroadcastConfig
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewWebhookSender builds a WebhookSender backed by cfg.
func NewWebhookSender(cfg config.DingTalkBroadcastConfig) *WebhookSender {
	return &WebhookSender{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: cfg.TimeoutDuration()},
		nowFn:      func() time.Time { return time.Now().UTC() },
	}
}

// SetHTTPClient overrides the HTTP client used for outbound webhook delivery (useful in tests).
func (s *WebhookSender) SetHTTPClient(client *http.Client) {
	if s != nil && client != nil {
		s.httpClient = client
	}
}

// SendMarkdown resolves targetID from config/env, signs the webhook URL using HMAC-SHA256,
// and delivers a normalized Markdown payload with fail-closed error classification.
func (s *WebhookSender) SendMarkdown(ctx context.Context, targetID, title, text string, atUserIDs []string) error {
	if s == nil {
		return &WebhookRejectedError{ErrCode: -1, ErrMsg: "webhook sender is nil"}
	}
	webhookURL, secret, _, ok := s.cfg.ResolveTarget(targetID)
	if !ok {
		return &WebhookRejectedError{
			ErrCode: -1,
			ErrMsg:  fmt.Sprintf("no dingtalk webhook configured for target %q", strings.TrimSpace(targetID)),
		}
	}
	now := time.Now().UTC()
	if s.nowFn != nil {
		now = s.nowFn()
	}
	signedURL, err := SignWebhookURL(webhookURL, secret, now)
	if err != nil {
		return &WebhookRejectedError{ErrCode: -1, ErrMsg: logger.RedactSecrets(err.Error())}
	}

	payload := BuildWebhookMarkdownPayload(title, text, atUserIDs)
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return &WebhookRejectedError{ErrCode: -1, ErrMsg: err.Error()}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, signedURL, bytes.NewReader(rawBody))
	if err != nil {
		return &WebhookRejectedError{ErrCode: -1, ErrMsg: logger.RedactSecrets(err.Error())}
	}
	req.Header.Set("Content-Type", "application/json")

	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: s.cfg.TimeoutDuration()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk webhook request failed: %s", logger.RedactSecrets(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWebhookResponseBytes))
	if readErr != nil {
		return fmt.Errorf("failed reading dingtalk webhook response: %s", logger.RedactSecrets(readErr.Error()))
	}

	var parsed struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if jsonErr := json.Unmarshal(respBytes, &parsed); jsonErr != nil {
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return &WebhookRejectedError{ErrCode: resp.StatusCode, ErrMsg: fmt.Sprintf("http %d", resp.StatusCode)}
		}
		return fmt.Errorf("invalid dingtalk webhook json response (status=%d)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		code := parsed.ErrCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &WebhookRejectedError{ErrCode: code, ErrMsg: nonEmpty(parsed.ErrMsg, fmt.Sprintf("http %d", resp.StatusCode))}
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("dingtalk webhook upstream status %d: %s", resp.StatusCode, logger.RedactSecrets(parsed.ErrMsg))
	}
	if parsed.ErrCode != 0 {
		return &WebhookRejectedError{ErrCode: parsed.ErrCode, ErrMsg: parsed.ErrMsg}
	}
	return nil
}

// BroadcastTargetSpec describes one target group on a multi-group confirmation card.
type BroadcastTargetSpec struct {
	TargetID       string
	GroupName      string
	ConversationID string
	Route          string
	AtUserIDs      []string
}

// BroadcastTarget holds the per-item confirmation state for one target group.
type BroadcastTarget struct {
	Index          int       `json:"index"`
	TargetID       string    `json:"target_id"`
	GroupName      string    `json:"group_name"`
	ConversationID string    `json:"conversation_id,omitempty"`
	Route          string    `json:"route,omitempty"`
	AtUserIDs      []string  `json:"at_user_ids,omitempty"`
	ActionToken    string    `json:"action_token"`
	State          string    `json:"state"`
	ExecutedAt     time.Time `json:"executed_at,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
}

// BroadcastCardSpec defines inputs to create a multi-group confirmation BroadcastCard.
type BroadcastCardSpec struct {
	CardKey   string
	Title     string
	Summary   string
	OwnerID   string
	ExpiresAt time.Time
	Targets   []BroadcastTargetSpec
}

// BroadcastConfirmResult summarizes the card state after a per-item confirmation or refresh action.
type BroadcastConfirmResult struct {
	CardKey    string `json:"card_key"`
	TargetID   string `json:"target_id,omitempty"`
	GroupName  string `json:"group_name,omitempty"`
	State      string `json:"state,omitempty"`
	Revision   int    `json:"revision"`
	SentCount  int    `json:"sent_count"`
	TotalCount int    `json:"total_count"`
	AllSent    bool   `json:"all_sent"`
	Notice     string `json:"notice,omitempty"`
}

// BroadcastCard manages per-item confirmation state and A2UI v1.0 card rendering for
// owner-approved multi-group outbound broadcasts.
type BroadcastCard struct {
	mu           sync.Mutex
	CardKey      string            `json:"card_key"`
	SurfaceID    string            `json:"surface_id"`
	BizID        string            `json:"biz_id,omitempty"`
	Revision     int               `json:"revision"`
	Title        string            `json:"title"`
	Summary      string            `json:"summary"`
	OwnerID      string            `json:"owner_id,omitempty"`
	Dismissed    bool              `json:"dismissed,omitempty"`
	ExpiresAt    time.Time         `json:"expires_at,omitempty"`
	RefreshToken string            `json:"refresh_token"`
	DismissToken string            `json:"dismiss_token"`
	Notice       string            `json:"notice,omitempty"`
	Targets      []BroadcastTarget `json:"targets"`
}

// NewBroadcastCard constructs a multi-group BroadcastCard with cryptographic per-item confirmation tokens.
func NewBroadcastCard(spec BroadcastCardSpec) (*BroadcastCard, error) {
	if len(spec.Targets) == 0 {
		return nil, errcode.ErrParamMissing.WithMsg("broadcast card requires at least one target")
	}
	cardKey := strings.TrimSpace(spec.CardKey)
	if cardKey == "" {
		tok, err := randomTokenHex(8)
		if err != nil {
			return nil, errcode.ErrInternal.Wrap(err)
		}
		cardKey = "bcast-" + tok
	}
	refreshTok, err := randomTokenHex(broadcastTokenBytes)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	dismissTok, err := randomTokenHex(broadcastTokenBytes)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	targets := make([]BroadcastTarget, 0, len(spec.Targets))
	seenIDs := make(map[string]struct{}, len(spec.Targets))
	for i, t := range spec.Targets {
		tid := nonEmpty(strings.TrimSpace(t.TargetID), strings.TrimSpace(t.ConversationID))
		if tid == "" {
			tid = fmt.Sprintf("target-%d", i+1)
		}
		if _, dup := seenIDs[tid]; dup {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("duplicate broadcast target_id %q", tid))
		}
		seenIDs[tid] = struct{}{}

		actTok, tokErr := randomTokenHex(broadcastTokenBytes)
		if tokErr != nil {
			return nil, errcode.ErrInternal.Wrap(tokErr)
		}
		gname := nonEmpty(strings.TrimSpace(t.GroupName), tid)
		targets = append(targets, BroadcastTarget{
			Index:          i,
			TargetID:       tid,
			GroupName:      gname,
			ConversationID: strings.TrimSpace(t.ConversationID),
			Route:          strings.TrimSpace(t.Route),
			AtUserIDs:      append([]string(nil), t.AtUserIDs...),
			ActionToken:    actTok,
			State:          BroadcastStateReady,
		})
	}

	return &BroadcastCard{
		CardKey:      cardKey,
		SurfaceID:    BroadcastSurfacePrefix + sanitizeSurfaceID(cardKey),
		Revision:     1,
		Title:        nonEmpty(strings.TrimSpace(spec.Title), "巡检摘要群同步确认"),
		Summary:      trimBroadcastSummary(spec.Summary),
		OwnerID:      strings.TrimSpace(spec.OwnerID),
		ExpiresAt:    spec.ExpiresAt,
		RefreshToken: refreshTok,
		DismissToken: dismissTok,
		Notice:       "待确认：点击按钮一键同步脱敏摘要到目标群",
		Targets:      targets,
	}, nil
}

// ConfirmTarget validates owner identity, card revision, expiration, and per-item token,
// reserves the target item as running, delivers via sender, and settles its terminal/retryable state.
func (c *BroadcastCard) ConfirmTarget(
	ctx context.Context,
	actorID, targetID, token string,
	revision int,
	sender WebhookDeliverer,
	now time.Time,
) (BroadcastConfirmResult, error) {
	if c == nil {
		return BroadcastConfirmResult{}, errcode.ErrParamMissing.WithMsg("broadcast card is nil")
	}
	if sender == nil {
		return BroadcastConfirmResult{}, errcode.ErrParamMissing.WithMsg("webhook deliverer is nil")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	c.mu.Lock()
	if err := c.checkOwnerLocked(actorID); err != nil {
		c.mu.Unlock()
		return BroadcastConfirmResult{}, err
	}
	if c.Dismissed {
		c.mu.Unlock()
		return BroadcastConfirmResult{}, errcode.ErrGateBlocked.WithMsg("broadcast card has been dismissed")
	}
	if revision > 0 && revision != c.Revision {
		c.mu.Unlock()
		return BroadcastConfirmResult{}, errcode.ErrFingerprintMismatch.WithMsg("stale broadcast card revision")
	}
	if !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
		c.markExpiredLocked()
		c.mu.Unlock()
		return BroadcastConfirmResult{}, errcode.ErrGateBlocked.WithMsg("broadcast card has expired")
	}

	idx := c.findTargetLocked(targetID)
	if idx < 0 {
		c.mu.Unlock()
		return BroadcastConfirmResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("broadcast target %q not found", targetID))
	}
	tgt := &c.Targets[idx]
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(tgt.ActionToken)) != 1 {
		c.mu.Unlock()
		return BroadcastConfirmResult{}, errcode.ErrUnauthorized.WithMsg("invalid broadcast target action token")
	}
	switch tgt.State {
	case BroadcastStateSucceeded, BroadcastStateRunning, BroadcastStateUnknown:
		res := c.resultForLocked(idx)
		errMsg := fmt.Sprintf("broadcast target %q already in state %s", tgt.TargetID, tgt.State)
		c.mu.Unlock()
		return res, errcode.ErrSlotLocked.WithMsg(errMsg)
	case BroadcastStateExpired:
		res := c.resultForLocked(idx)
		c.mu.Unlock()
		return res, errcode.ErrGateBlocked.WithMsg("broadcast target has expired")
	}

	tgt.State = BroadcastStateRunning
	tgt.LastError = ""
	sendTargetID := tgt.TargetID
	sendTitle := c.Title
	sendSummary := c.Summary
	atUserIDs := append([]string(nil), tgt.AtUserIDs...)
	c.mu.Unlock()

	sendErr := sender.SendMarkdown(ctx, sendTargetID, sendTitle, sendSummary, atUserIDs)

	c.mu.Lock()
	defer c.mu.Unlock()

	tgt = &c.Targets[idx]
	c.Revision++
	if sendErr == nil {
		tgt.State = BroadcastStateSucceeded
		tgt.ExecutedAt = now
		tgt.LastError = ""
		c.Notice = fmt.Sprintf("✅ 已同步到 %s", tgt.GroupName)
		return c.resultForLocked(idx), nil
	}

	redacted := logger.RedactSecrets(sendErr.Error())
	tgt.LastError = redacted
	var rejErr *WebhookRejectedError
	if errors.As(sendErr, &rejErr) {
		tgt.State = BroadcastStateFailed
		c.Notice = fmt.Sprintf("⚠️ 同步失败（%s）：%s", tgt.GroupName, redacted)
	} else {
		tgt.State = BroadcastStateUnknown
		c.Notice = fmt.Sprintf("⏳ 待核对（%s）：%s", tgt.GroupName, redacted)
	}
	return c.resultForLocked(idx), sendErr
}

// Dismiss marks the broadcast card as dismissed after verifying owner, token, and revision.
func (c *BroadcastCard) Dismiss(actorID, token string, revision int) error {
	if c == nil {
		return errcode.ErrParamMissing.WithMsg("broadcast card is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkOwnerLocked(actorID); err != nil {
		return err
	}
	if revision > 0 && revision != c.Revision {
		return errcode.ErrFingerprintMismatch.WithMsg("stale broadcast card revision")
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(c.DismissToken)) != 1 {
		return errcode.ErrUnauthorized.WithMsg("invalid broadcast dismiss token")
	}
	c.Dismissed = true
	c.Revision++
	c.Notice = "已暂缓同步"
	return nil
}

// Refresh checks expiration against now and returns the current card summary state.
func (c *BroadcastCard) Refresh(now time.Time) BroadcastConfirmResult {
	if c == nil {
		return BroadcastConfirmResult{}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
		c.markExpiredLocked()
	}
	sent, total, allSent := c.summaryCountsLocked()
	return BroadcastConfirmResult{
		CardKey:    c.CardKey,
		Revision:   c.Revision,
		SentCount:  sent,
		TotalCount: total,
		AllSent:    allSent,
		Notice:     c.Notice,
	}
}

// SummaryCounts returns (sentCount, totalCount, allSent) for all target items.
func (c *BroadcastCard) SummaryCounts() (sentCount, totalCount int, allSent bool) {
	if c == nil {
		return 0, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.summaryCountsLocked()
}

// Snapshot returns a race-safe deep copy of the BroadcastCard state.
func (c *BroadcastCard) Snapshot() BroadcastCard {
	if c == nil {
		return BroadcastCard{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	targets := make([]BroadcastTarget, len(c.Targets))
	for i, t := range c.Targets {
		cp := t
		cp.AtUserIDs = append([]string(nil), t.AtUserIDs...)
		targets[i] = cp
	}
	return BroadcastCard{
		CardKey:      c.CardKey,
		SurfaceID:    c.SurfaceID,
		BizID:        c.BizID,
		Revision:     c.Revision,
		Title:        c.Title,
		Summary:      c.Summary,
		OwnerID:      c.OwnerID,
		Dismissed:    c.Dismissed,
		ExpiresAt:    c.ExpiresAt,
		RefreshToken: c.RefreshToken,
		DismissToken: c.DismissToken,
		Notice:       c.Notice,
		Targets:      targets,
	}
}

// BuildA2UIMessages builds an A2UI v1.0 multi-group confirmation card payload.
// When create is true, createSurface and updateDataModel precede updateComponents.
func (c *BroadcastCard) BuildA2UIMessages(create bool) []map[string]any {
	snap := c.Snapshot()
	sentCount, totalCount, allSent := countTargets(snap.Targets)
	badgeText, badgeTheme := resolveBroadcastBadge(snap.Dismissed, sentCount, totalCount, allSent)

	titleText := strings.TrimSpace(snap.Title)
	if titleText == "" {
		titleText = "巡检摘要群同步确认"
	}
	if !strings.HasPrefix(titleText, "📣") && !strings.HasPrefix(titleText, "📤") &&
		!strings.HasPrefix(titleText, "✅") && !strings.HasPrefix(titleText, "⚠️") {
		titleText = "📣 " + titleText
	}
	summaryMD := NormalizeWebhookMarkdown(trimBroadcastSummary(snap.Summary))
	if summaryMD == "" {
		summaryMD = "（无摘要正文）"
	}

	var specs []CardButtonSpec
	if !snap.Dismissed {
		specs = make([]CardButtonSpec, 0, len(snap.Targets))
		for _, tgt := range snap.Targets {
			specs = append(specs, buttonSpecForTarget(snap.CardKey, snap.Revision, snap.RefreshToken, tgt))
		}
	}

	var btnComps []map[string]any
	var btnChildren []string
	if len(specs) > 0 {
		btnComps, btnChildren = LayoutActionButtons("bcast", specs)
	}

	footerSpecs := []CardButtonSpec{
		{
			Label:   "刷新状态",
			Action:  BroadcastActionRefresh,
			Primary: false,
			Context: map[string]any{
				"card_key": snap.CardKey,
				"revision": snap.Revision,
				"token":    snap.RefreshToken,
			},
		},
	}
	if !allSent && !snap.Dismissed {
		footerSpecs = append(footerSpecs, CardButtonSpec{
			Label:   "暂不同步",
			Action:  BroadcastActionDismiss,
			Primary: false,
			Context: map[string]any{
				"card_key": snap.CardKey,
				"revision": snap.Revision,
				"token":    snap.DismissToken,
			},
		})
	}
	footerComps, footerChildren := LayoutActionButtons("bcast-foot", footerSpecs)

	rootChildren := make([]string, 0, 4+len(btnChildren)+len(footerChildren))
	rootChildren = append(rootChildren, "header", "summary-md")
	rootChildren = append(rootChildren, btnChildren...)
	rootChildren = append(rootChildren, "status")
	rootChildren = append(rootChildren, footerChildren...)

	components := make([]map[string]any, 0, 6+len(btnComps)+len(footerComps))
	components = append(components,
		map[string]any{
			"id":        "root",
			"component": "Column",
			"gap":       8,
			"children":  rootChildren,
		},
		map[string]any{
			"id":        "header",
			"component": "Row",
			"align":     "center",
			"gap":       8,
			"children":  []string{"title", "badge"},
		},
		map[string]any{
			"id":        "title",
			"component": "Text",
			"bold":      true,
			"maxLine":   2,
			"text":      titleText,
		},
		map[string]any{
			"id":        "badge",
			"component": "Tag",
			"text":      badgeText,
			"theme":     badgeTheme,
		},
		map[string]any{
			"id":        "summary-md",
			"component": "Markdown",
			"content":   summaryMD,
		},
	)
	components = append(components, btnComps...)
	components = append(components, map[string]any{
		"id":        "status",
		"component": "Text",
		"variant":   "caption",
		"maxLine":   6,
		"text":      nonEmpty(snap.Notice, "待确认：点击按钮一键同步脱敏摘要到目标群"),
	})
	components = append(components, footerComps...)

	sid := sanitizeSurfaceID(nonEmpty(snap.SurfaceID, BroadcastSurfacePrefix+snap.CardKey))
	msgs := make([]map[string]any, 0, 3)
	if create {
		msgs = append(msgs,
			map[string]any{
				"version": a2uiProtocolVersion,
				"createSurface": map[string]any{
					"surfaceId": sid,
					"catalogId": a2uiPublicCatalogURL,
				},
			},
			map[string]any{
				"version": a2uiProtocolVersion,
				"updateDataModel": map[string]any{
					"surfaceId": sid,
					"path":      "/",
					"value":     map[string]any{},
				},
			},
		)
	}
	msgs = append(msgs, map[string]any{
		"version": a2uiProtocolVersion,
		"updateComponents": map[string]any{
			"surfaceId":  sid,
			"components": components,
		},
	})
	return msgs
}

// EncodeA2UIMessages encodes the card's A2UI v1.0 messages into the string array JSON format
// expected by `dws chat message send-a2ui-card`.
func (c *BroadcastCard) EncodeA2UIMessages(create bool) (string, error) {
	return EncodeA2UIMessages(c.BuildA2UIMessages(create))
}

// CompactGroupShortName produces a concise mobile-friendly display label for a target group.
func CompactGroupShortName(groupName, route string) string {
	short := nonEmpty(strings.TrimSpace(groupName), "目标群")
	if pref := strings.TrimSpace(route); pref != "" && len(short) > len(pref) && strings.EqualFold(short[:len(pref)], pref) {
		rest := strings.TrimLeft(short[len(pref):], " ·-_")
		if rest != "" && hasNonASCII(rest) {
			short = rest
		}
	}
	if hasNonASCII(short) && !strings.HasSuffix(short, "群") && DisplayWidth(short) <= 8 {
		short += "群"
	}
	return short
}

func buttonSpecForTarget(cardKey string, revision int, refreshToken string, tgt BroadcastTarget) CardButtonSpec {
	short := CompactGroupShortName(tgt.GroupName, tgt.Route)
	var label string
	var primary bool
	var locked bool
	switch tgt.State {
	case BroadcastStateSucceeded:
		label = "✅ 已同步" + short
		locked = true
	case BroadcastStateRunning, BroadcastStateUnknown:
		label = "⏳ 待核对" + short
		locked = true
	case BroadcastStateExpired:
		label = "⌛ 已过期" + short
		locked = true
	case BroadcastStateFailed:
		label = "🔁 重试" + short
		primary = true
	default:
		label = "📤 同步" + short
		primary = true
	}

	action := BroadcastActionSend
	tok := tgt.ActionToken
	if locked {
		action = BroadcastActionRefresh
		tok = refreshToken
	}
	return CardButtonSpec{
		Label:   label,
		Action:  action,
		Primary: primary,
		Context: map[string]any{
			"card_key":  cardKey,
			"target_id": tgt.TargetID,
			"revision":  revision,
			"token":     tok,
		},
	}
}

func resolveBroadcastBadge(dismissed bool, sentCount, totalCount int, allSent bool) (text, theme string) {
	if dismissed && !allSent {
		return "已暂缓同步", "gray"
	}
	if allSent {
		return "全部已同步", "green"
	}
	if sentCount > 0 {
		return fmt.Sprintf("已同步 %d/%d", sentCount, totalCount), "blue"
	}
	return "待本人确认", "orange"
}

func (c *BroadcastCard) checkOwnerLocked(actorID string) error {
	if c.OwnerID == "" {
		return nil
	}
	if strings.TrimSpace(actorID) != c.OwnerID {
		return errcode.ErrUnauthorized.WithMsg("only the broadcast card owner may perform this action")
	}
	return nil
}

func (c *BroadcastCard) findTargetLocked(targetID string) int {
	needle := strings.TrimSpace(targetID)
	for i := range c.Targets {
		if c.Targets[i].TargetID == needle {
			return i
		}
	}
	return -1
}

func (c *BroadcastCard) markExpiredLocked() {
	changed := false
	for i := range c.Targets {
		if c.Targets[i].State == BroadcastStateReady || c.Targets[i].State == BroadcastStateFailed {
			c.Targets[i].State = BroadcastStateExpired
			changed = true
		}
	}
	if changed {
		c.Revision++
		c.Notice = "⌛ 卡片已过期"
	}
}

func (c *BroadcastCard) summaryCountsLocked() (sentCount, totalCount int, allSent bool) {
	return countTargets(c.Targets)
}

func (c *BroadcastCard) resultForLocked(idx int) BroadcastConfirmResult {
	sent, total, allSent := c.summaryCountsLocked()
	tgt := c.Targets[idx]
	return BroadcastConfirmResult{
		CardKey:    c.CardKey,
		TargetID:   tgt.TargetID,
		GroupName:  tgt.GroupName,
		State:      tgt.State,
		Revision:   c.Revision,
		SentCount:  sent,
		TotalCount: total,
		AllSent:    allSent,
		Notice:     c.Notice,
	}
}

func countTargets(targets []BroadcastTarget) (sentCount, totalCount int, allSent bool) {
	totalCount = len(targets)
	for _, t := range targets {
		if t.State == BroadcastStateSucceeded {
			sentCount++
		}
	}
	allSent = totalCount > 0 && sentCount == totalCount
	return sentCount, totalCount, allSent
}

func trimBroadcastSummary(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) <= broadcastSummaryMaxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return strings.TrimSpace(string(runes[:broadcastSummaryMaxRunes-1])) + "…"
}

func truncateRunesCount(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}

func randomTokenHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

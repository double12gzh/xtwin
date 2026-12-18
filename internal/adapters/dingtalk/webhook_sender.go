package dingtalk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	webhookTitleMaxRunes    = 64
	maxWebhookResponseBytes = 1 << 20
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

// WebhookMarkdownOptions configures optional @mentions for DingTalk custom robot Markdown payloads.
type WebhookMarkdownOptions struct {
	AtUserIDs []string
	IsAtAll   bool
}

// BuildWebhookMarkdownPayload constructs a normalized DingTalk custom robot Markdown payload.
func BuildWebhookMarkdownPayload(title, text string, atUserIDs []string) WebhookMarkdownPayload {
	return BuildWebhookMarkdownPayloadWithOptions(title, text, WebhookMarkdownOptions{
		AtUserIDs: atUserIDs,
	})
}

// BuildWebhookMarkdownPayloadWithOptions constructs a normalized DingTalk custom robot Markdown payload
// with support for both per-user @mentions and @all (isAtAll).
func BuildWebhookMarkdownPayloadWithOptions(title, text string, opts WebhookMarkdownOptions) WebhookMarkdownPayload {
	cleanTitle := truncateRunesCount(strings.TrimSpace(title), webhookTitleMaxRunes)
	if cleanTitle == "" {
		cleanTitle = "XTwin Broadcast"
	}
	bodyText := NormalizeWebhookMarkdown(text)

	seen := make(map[string]struct{}, len(opts.AtUserIDs))
	cleanAt := make([]string, 0, len(opts.AtUserIDs))
	var missingMentions []string
	if opts.IsAtAll && !strings.Contains(bodyText, "@所有人") {
		missingMentions = append(missingMentions, "@所有人")
	}
	for _, raw := range opts.AtUserIDs {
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
	if len(cleanAt) > 0 || opts.IsAtAll {
		payload.At = &WebhookAtConfig{
			AtUserIDs: cleanAt,
			IsAtAll:   opts.IsAtAll,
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
	return s.SendMarkdownWithOptions(ctx, targetID, title, text, WebhookMarkdownOptions{
		AtUserIDs: atUserIDs,
	})
}

// SendMarkdownWithOptions resolves targetID from config/env, signs the webhook URL using HMAC-SHA256,
// and delivers a normalized Markdown payload configured with opts.
func (s *WebhookSender) SendMarkdownWithOptions(ctx context.Context, targetID, title, text string, opts WebhookMarkdownOptions) error {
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

	payload := BuildWebhookMarkdownPayloadWithOptions(title, text, opts)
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

func truncateRunesCount(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

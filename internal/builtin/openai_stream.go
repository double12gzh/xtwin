package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultOpenAIStreamThrottle = 250 * time.Millisecond
	maxOpenAISSEStreamBytes     = 16 << 20
	maxProgressPreviewBytes     = 1500
	thinkOpenTagPrefix          = "<think"
	thinkCloseTagPrefix         = "</think"
)

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatCompletionUsage struct {
	PromptTokens             int `json:"prompt_tokens"`
	CompletionTokens         int `json:"completion_tokens"`
	TotalTokens              int `json:"total_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	PromptTokensDetails      struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type openAIStreamToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function openAIToolCallFn `json:"function"`
}

type chatCompletionChunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string                 `json:"role,omitempty"`
			Content          string                 `json:"content,omitempty"`
			ReasoningContent string                 `json:"reasoning_content,omitempty"`
			ToolCalls        []openAIStreamToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
		Message      *chatMessage `json:"message,omitempty"`
		FinishReason *string      `json:"finish_reason,omitempty"`
	} `json:"choices"`
	Usage *chatCompletionUsage `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func (o *OpenAIExecutor) effectiveStreamThrottle() time.Duration {
	if o != nil && o.streamThrottle > 0 {
		return o.streamThrottle
	}
	return defaultOpenAIStreamThrottle
}

// streamThinkFilter incrementally strips <think>...</think> blocks across
// arbitrary chunk splits so partial or unclosed think tags never leak into
// live progress callbacks or streamed output.
type streamThinkFilter struct {
	strip   bool
	depth   int
	pending string
}

func newStreamThinkFilter(strip bool) *streamThinkFilter {
	return &streamThinkFilter{strip: strip}
}

func (f *streamThinkFilter) Feed(chunk string) string {
	if f == nil || !f.strip {
		return chunk
	}
	if chunk == "" {
		return ""
	}
	buf := f.pending + chunk
	f.pending = ""

	var out strings.Builder
	i := 0
	for i < len(buf) {
		rel := strings.IndexByte(buf[i:], '<')
		if rel < 0 {
			if f.depth == 0 {
				out.WriteString(buf[i:])
			}
			break
		}
		if rel > 0 {
			if f.depth == 0 {
				out.WriteString(buf[i : i+rel])
			}
			i += rel
		}

		rem := buf[i:]
		switch {
		case len(rem) < len(thinkOpenTagPrefix):
			if hasASCIIPrefixFold(thinkOpenTagPrefix, rem) || (f.depth > 0 && hasASCIIPrefixFold(thinkCloseTagPrefix, rem)) {
				f.pending = rem
				return out.String()
			}
		case hasASCIIPrefixFold(rem, thinkOpenTagPrefix):
			if len(rem) == len(thinkOpenTagPrefix) {
				f.pending = rem
				return out.String()
			}
			next := rem[len(thinkOpenTagPrefix)]
			if next == '>' || isASCIIWhitespace(next) {
				closeRel := strings.IndexByte(rem[len(thinkOpenTagPrefix):], '>')
				if closeRel < 0 {
					f.pending = rem
					return out.String()
				}
				f.depth++
				i += len(thinkOpenTagPrefix) + closeRel + 1
				continue
			}
		case f.depth > 0 && len(rem) < len(thinkCloseTagPrefix):
			if hasASCIIPrefixFold(thinkCloseTagPrefix, rem) {
				f.pending = rem
				return out.String()
			}
		case f.depth > 0 && hasASCIIPrefixFold(rem, thinkCloseTagPrefix):
			if len(rem) == len(thinkCloseTagPrefix) {
				f.pending = rem
				return out.String()
			}
			next := rem[len(thinkCloseTagPrefix)]
			if next == '>' || isASCIIWhitespace(next) {
				closeRel := strings.IndexByte(rem[len(thinkCloseTagPrefix):], '>')
				if closeRel < 0 {
					f.pending = rem
					return out.String()
				}
				f.depth--
				i += len(thinkCloseTagPrefix) + closeRel + 1
				continue
			}
		}

		if f.depth == 0 {
			out.WriteByte('<')
		}
		i++
	}
	return out.String()
}

func (f *streamThinkFilter) Flush() string {
	if f == nil || !f.strip || f.pending == "" {
		if f != nil {
			f.pending = ""
		}
		return ""
	}
	p := f.pending
	f.pending = ""
	if f.depth > 0 {
		return ""
	}
	if hasASCIIPrefixFold(p, thinkOpenTagPrefix) {
		if len(p) == len(thinkOpenTagPrefix) || p[len(thinkOpenTagPrefix)] == '>' || isASCIIWhitespace(p[len(thinkOpenTagPrefix)]) {
			return ""
		}
	}
	return p
}

type streamProgressThrottle struct {
	interval   time.Duration
	lastEmit   time.Time
	lastStatus string
	fn         func(string)
}

func newStreamProgressThrottle(interval time.Duration, fn func(string)) *streamProgressThrottle {
	return &streamProgressThrottle{interval: interval, fn: fn}
}

func (t *streamProgressThrottle) Emit(status string) {
	if t == nil || t.fn == nil {
		return
	}
	trimmed := strings.TrimSpace(status)
	if trimmed == "" || trimmed == t.lastStatus {
		return
	}
	now := time.Now()
	if !t.lastEmit.IsZero() && now.Sub(t.lastEmit) < t.interval {
		return
	}
	t.lastEmit = now
	t.lastStatus = trimmed
	t.fn(trimmed)
}

func (t *streamProgressThrottle) EmitFinal(status string) {
	if t == nil || t.fn == nil || t.lastEmit.IsZero() {
		return
	}
	trimmed := strings.TrimSpace(status)
	if trimmed == "" || trimmed == t.lastStatus {
		return
	}
	t.lastEmit = time.Now()
	t.lastStatus = trimmed
	t.fn(trimmed)
}

func (o *OpenAIExecutor) callCompletionWithStreamTimeout(
	ctx context.Context,
	baseURL string,
	apiKey string,
	timeout time.Duration,
	reqBody chatCompletionReq,
	onProgress func(string),
) (chatCompletionResp, error) {
	if timeout <= 0 {
		timeout = o.cfg.TimeoutDuration()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reqBody.Stream = true
	reqBody.StreamOptions = &streamOptions{IncludeUsage: true}

	resp, err := o.sendCompletionRequest(reqCtx, baseURL, apiKey, reqBody, true)
	if err != nil {
		return chatCompletionResp{}, err
	}

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		raw, readErr := readLimitedBody(resp.Body, 4<<20)
		_ = resp.Body.Close()
		if readErr != nil {
			return chatCompletionResp{}, &upstreamCallError{
				err:       errcode.ErrExecutorFailed.Wrap(readErr),
				transient: isTransientTransportError(ctx, readErr),
			}
		}
		switch {
		case isUnsupportedStreamOptionsError(raw):
			reqBody.StreamOptions = nil
			resp, err = o.sendCompletionRequest(reqCtx, baseURL, apiKey, reqBody, true)
			if err != nil {
				return chatCompletionResp{}, err
			}
			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
				raw2, readErr2 := readLimitedBody(resp.Body, 4<<20)
				_ = resp.Body.Close()
				if readErr2 != nil {
					return chatCompletionResp{}, &upstreamCallError{
						err:       errcode.ErrExecutorFailed.Wrap(readErr2),
						transient: isTransientTransportError(ctx, readErr2),
					}
				}
				if isUnsupportedStreamError(raw2) {
					reqBody.Stream = false
					reqBody.StreamOptions = nil
					return o.callCompletionWithTimeout(ctx, baseURL, apiKey, timeout, reqBody)
				}
				return chatCompletionResp{}, mapUpstreamHTTPErrorWithRetry(resp.StatusCode, baseURL, string(raw2), resp.Header.Get("Retry-After"), o.now())
			}
		case isUnsupportedStreamError(raw):
			reqBody.Stream = false
			reqBody.StreamOptions = nil
			return o.callCompletionWithTimeout(ctx, baseURL, apiKey, timeout, reqBody)
		default:
			return chatCompletionResp{}, mapUpstreamHTTPErrorWithRetry(resp.StatusCode, baseURL, string(raw), resp.Header.Get("Retry-After"), o.now())
		}
	}

	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		raw, readErr := readLimitedBody(resp.Body, 4<<20)
		if readErr != nil {
			return chatCompletionResp{}, &upstreamCallError{
				err:       errcode.ErrExecutorFailed.Wrap(readErr),
				transient: isTransientTransportError(ctx, readErr),
			}
		}
		return chatCompletionResp{}, mapUpstreamHTTPErrorWithRetry(resp.StatusCode, baseURL, string(raw), resp.Header.Get("Retry-After"), o.now())
	}

	ct := resp.Header.Get("Content-Type")
	if isJSONContentType(ct) {
		return decodeJSONCompletionBody(resp.Body)
	}

	br := bufio.NewReaderSize(io.LimitReader(resp.Body, maxOpenAISSEStreamBytes), 64*1024)
	if !isEventStreamContentType(ct) {
		isJSON, pErr := peekIsJSONObject(br)
		if pErr != nil && !errors.Is(pErr, io.EOF) {
			return chatCompletionResp{}, &upstreamCallError{
				err:       errcode.ErrExecutorFailed.Wrap(pErr),
				transient: isTransientTransportError(ctx, pErr),
			}
		}
		if isJSON {
			return decodeJSONCompletionBody(br)
		}
	}

	parsed, streamErr := parseOpenAISSEStream(br, o.cfg.ShouldStripThinkTags(), o.effectiveStreamThrottle(), onProgress)
	if streamErr != nil && ctx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		return chatCompletionResp{}, &upstreamCallError{
			err:       streamErr,
			transient: true,
		}
	}
	return parsed, streamErr
}

func (o *OpenAIExecutor) sendCompletionRequest(
	ctx context.Context,
	baseURL string,
	apiKey string,
	reqBody chatCompletionReq,
	acceptSSE bool,
) (*http.Response, error) {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	endpoint := baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if acceptSSE {
		httpReq.Header.Set("Accept", "text/event-stream, application/json")
	}
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		httpReq.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := o.client.Do(httpReq)
	if err != nil {
		wrapped := errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream request to %s failed: %s", baseURL, logger.RedactSecrets(err.Error()))).
			WithHint("verify executor.base_url and network reachability").
			Wrap(err)
		return nil, &upstreamCallError{
			err:       wrapped,
			transient: isTransportFailure(err),
		}
	}
	return resp, nil
}

func readLimitedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, maxBytes))
}

func decodeJSONCompletionBody(r io.Reader) (chatCompletionResp, error) {
	raw, err := readLimitedBody(r, 4<<20)
	if err != nil {
		return chatCompletionResp{}, errcode.ErrExecutorFailed.Wrap(err)
	}
	var parsed chatCompletionResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return chatCompletionResp{}, errcode.ErrExecutorFailed.WithMsg("invalid JSON response from OpenAI-compatible endpoint").Wrap(err)
	}
	return parsed, nil
}

func parseOpenAISSEStream(
	br *bufio.Reader,
	stripThink bool,
	throttleInterval time.Duration,
	onProgress func(string),
) (chatCompletionResp, error) {
	var (
		out         chatCompletionResp
		hasChoice   bool
		role        string
		rawContent  strings.Builder
		visibleOut  strings.Builder
		thinkFilter = newStreamThinkFilter(stripThink)
		throttle    = newStreamProgressThrottle(throttleInterval, onProgress)
		toolCalls   = make(map[int]*openAIToolCall)
		chunksSeen  int
	)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(strings.TrimRight(string(line), "\r\n"))
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(trimmed[len("data:"):])
				if payload == "[DONE]" {
					break
				}
				if payload != "" {
					var chunk chatCompletionChunk
					if uErr := json.Unmarshal([]byte(payload), &chunk); uErr != nil {
						return chatCompletionResp{}, errcode.ErrExecutorFailed.
							WithMsg("invalid SSE JSON chunk from OpenAI-compatible endpoint").
							Wrap(uErr)
					}
					chunksSeen++
					if chunk.Error != nil && strings.TrimSpace(chunk.Error.Message) != "" {
						return chatCompletionResp{}, errcode.ErrExecutorFailed.
							WithMsg("upstream stream error: " + logger.RedactSecrets(chunk.Error.Message))
					}
					if strings.TrimSpace(chunk.ID) != "" {
						out.ID = strings.TrimSpace(chunk.ID)
					}
					if chunk.Usage != nil {
						out.Usage = *chunk.Usage
					}
					for _, ch := range chunk.Choices {
						if ch.Index != 0 && len(chunk.Choices) > 1 {
							continue
						}
						hasChoice = true
						if r := strings.TrimSpace(ch.Delta.Role); r != "" {
							role = r
						}
						if ch.Delta.Content != "" {
							rawContent.WriteString(ch.Delta.Content)
							if visible := thinkFilter.Feed(ch.Delta.Content); visible != "" {
								visibleOut.WriteString(visible)
								if preview := strings.TrimSpace(visibleOut.String()); preview != "" {
									throttle.Emit(truncateUTF8Bytes(preview, maxProgressPreviewBytes, "..."))
								}
							}
						}
						for _, tc := range ch.Delta.ToolCalls {
							idx := 0
							if tc.Index != nil {
								idx = *tc.Index
							}
							acc, ok := toolCalls[idx]
							if !ok {
								acc = &openAIToolCall{}
								toolCalls[idx] = acc
							}
							if tc.ID != "" {
								acc.ID = tc.ID
							}
							if tc.Type != "" {
								acc.Type = tc.Type
							}
							if tc.Function.Name != "" {
								if acc.Function.Name == "" {
									acc.Function.Name = tc.Function.Name
								} else if acc.Function.Name != tc.Function.Name {
									acc.Function.Name += tc.Function.Name
								}
							}
							if tc.Function.Arguments != "" {
								acc.Function.Arguments += tc.Function.Arguments
							}
						}
						// Fallback for gateways that emit a full message instead of delta in the final SSE frame.
						if ch.Delta.Content == "" && len(ch.Delta.ToolCalls) == 0 && ch.Message != nil {
							if ch.Message.Role != "" && role == "" {
								role = ch.Message.Role
							}
							if ch.Message.Content != "" && rawContent.Len() == 0 {
								rawContent.WriteString(ch.Message.Content)
								if visible := thinkFilter.Feed(ch.Message.Content); visible != "" {
									visibleOut.WriteString(visible)
								}
							}
							if len(ch.Message.ToolCalls) > 0 && len(toolCalls) == 0 {
								for idx, tc := range ch.Message.ToolCalls {
									tcCopy := tc
									toolCalls[idx] = &tcCopy
								}
							}
						}
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return chatCompletionResp{}, errcode.ErrExecutorFailed.Wrap(err)
		}
	}

	if chunksSeen == 0 {
		return chatCompletionResp{}, &upstreamCallError{
			err:       errcode.ErrExecutorFailed.WithMsg("upstream SSE stream produced no completion chunks"),
			transient: true,
		}
	}

	if tail := thinkFilter.Flush(); tail != "" {
		visibleOut.WriteString(tail)
	}

	if !hasChoice {
		return out, nil
	}

	if role == "" {
		role = roleAssistant
	}

	var orderedTools []openAIToolCall
	if len(toolCalls) > 0 {
		indices := make([]int, 0, len(toolCalls))
		for idx := range toolCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		orderedTools = make([]openAIToolCall, 0, len(indices))
		for _, idx := range indices {
			tc := *toolCalls[idx]
			if tc.Type == "" {
				tc.Type = "function"
			}
			orderedTools = append(orderedTools, tc)
		}
	}

	if len(orderedTools) == 0 {
		if finalPreview := strings.TrimSpace(visibleOut.String()); finalPreview != "" {
			throttle.EmitFinal(truncateUTF8Bytes(finalPreview, maxProgressPreviewBytes, "..."))
		}
	}

	out.Choices = []struct {
		Message chatMessage `json:"message"`
	}{
		{
			Message: chatMessage{
				Role:      role,
				Content:   rawContent.String(),
				ToolCalls: orderedTools,
			},
		},
	}
	return out, nil
}

func isJSONContentType(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(header)
	if err != nil {
		lower := strings.ToLower(header)
		return strings.Contains(lower, "application/json")
	}
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

func isEventStreamContentType(header string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(header)
	if err != nil {
		return strings.Contains(strings.ToLower(header), "text/event-stream")
	}
	return mt == "text/event-stream"
}

func peekIsJSONObject(br *bufio.Reader) (bool, error) {
	var skipped bytes.Buffer
	for {
		b, err := br.ReadByte()
		if err != nil {
			return false, err
		}
		if isASCIIWhitespace(b) {
			skipped.WriteByte(b)
			if skipped.Len() > 512 {
				return false, nil
			}
			continue
		}
		_ = br.UnreadByte()
		return b == '{', nil
	}
}

func isUnsupportedStreamOptionsError(raw []byte) bool {
	lower := strings.ToLower(string(raw))
	return strings.Contains(lower, "stream_options") || strings.Contains(lower, "include_usage")
}

func isUnsupportedStreamError(raw []byte) bool {
	lower := strings.ToLower(string(raw))
	if !strings.Contains(lower, "stream") {
		return false
	}
	return strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "not support") ||
		strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "unrecognized") ||
		strings.Contains(lower, "forbidden")
}

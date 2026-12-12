// Package acp implements XTwin's pure-Go generic Agent Client Protocol (ACP) sdk.Executor
// adapter over bidirectional stdio JSON-RPC 2.0 NDJSON streams.
package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/adapters/executil"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ACPProtocolVersion is the core integer protocol version advertised during initialize.
	ACPProtocolVersion = 1

	// Supported ACP dialect labels.
	DialectAuto    = "auto"
	DialectGeneric = "generic"
	DialectClaude  = "claude"
	DialectCodex   = "codex"
	DialectGemini  = "gemini"

	methodInitialize        = "initialize"
	methodAuthenticate      = "authenticate"
	methodSessionNew        = "session/new"
	methodSessionLoad       = "session/load"
	methodSessionSetModel   = "session/set_model"
	methodSessionPrompt     = "session/prompt"
	methodSessionCancel     = "session/cancel"
	methodSessionUpdate     = "session/update"
	methodRequestPermission = "session/request_permission"

	jsonRPCMethodNotFound = -32601
)

// rpcMessage represents a generic JSON-RPC 2.0 frame (request, response, or notification).
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != 0 {
		return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
	}
	return e.Message
}

type rpcOutboundRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcOutboundNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcOutboundResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type initializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientInfo         clientInfo         `json:"clientInfo"`
	ClientCapabilities clientCapabilities `json:"clientCapabilities"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type clientCapabilities struct {
	FS       fsCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

type fsCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type initializeResult struct {
	ProtocolVersion   json.RawMessage   `json:"protocolVersion,omitempty"`
	AgentInfo         *agentInfo        `json:"agentInfo,omitempty"`
	AgentCapabilities agentCapabilities `json:"agentCapabilities,omitempty"`
	AuthMethods       []authMethod      `json:"authMethods,omitempty"`
}

type agentInfo struct {
	Name    string `json:"name,omitempty"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

type agentCapabilities struct {
	LoadSession bool `json:"loadSession,omitempty"`
}

type authMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type authenticateParams struct {
	MethodID string `json:"methodId"`
}

type sessionNewParams struct {
	CWD        string         `json:"cwd"`
	MCPServers []any          `json:"mcpServers"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type sessionLoadParams struct {
	SessionID  string         `json:"sessionId"`
	CWD        string         `json:"cwd"`
	MCPServers []any          `json:"mcpServers"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type sessionResult struct {
	SessionID      string         `json:"sessionId"`
	SessionIDSnake string         `json:"session_id,omitempty"`
	Models         *sessionModels `json:"models,omitempty"`
}

func (r sessionResult) resolvedSessionID() string {
	if s := strings.TrimSpace(r.SessionID); s != "" {
		return s
	}
	return strings.TrimSpace(r.SessionIDSnake)
}

type sessionModels struct {
	CurrentModelID  string           `json:"currentModelId,omitempty"`
	AvailableModels []availableModel `json:"availableModels,omitempty"`
}

type availableModel struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name,omitempty"`
}

type sessionSetModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

type sessionPromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []contentBlock `json:"prompt"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type sessionCancelParams struct {
	SessionID string `json:"sessionId"`
}

type sessionPromptResult struct {
	StopReason      string          `json:"stopReason,omitempty"`
	StopReasonSnake string          `json:"stop_reason,omitempty"`
	Model           string          `json:"model,omitempty"`
	Usage           *rawUsage       `json:"usage,omitempty"`
	Meta            json.RawMessage `json:"_meta,omitempty"`
}

func (r sessionPromptResult) resolvedStopReason() string {
	if s := strings.TrimSpace(r.StopReason); s != "" {
		return s
	}
	return strings.TrimSpace(r.StopReasonSnake)
}

type sessionUpdateEnvelope struct {
	SessionID      string          `json:"sessionId,omitempty"`
	SessionIDSnake string          `json:"session_id,omitempty"`
	Update         json.RawMessage `json:"update,omitempty"`
}

type sessionUpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate,omitempty"`
	Type          string          `json:"type,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolCallSnake string          `json:"tool_call_id,omitempty"`
	Title         string          `json:"title,omitempty"`
	Name          string          `json:"name,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Status        string          `json:"status,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	Model         string          `json:"model,omitempty"`
	Usage         *rawUsage       `json:"usage,omitempty"`
	Cost          *rawCost        `json:"cost,omitempty"`
	Used          int             `json:"used,omitempty"`
	Size          int             `json:"size,omitempty"`
	Meta          json.RawMessage `json:"_meta,omitempty"`

	// Direct usage fields when sessionUpdate == "usage_update" carries flat token counts.
	InputTokens              int     `json:"inputTokens,omitempty"`
	InputTokensSnake         int     `json:"input_tokens,omitempty"`
	OutputTokens             int     `json:"outputTokens,omitempty"`
	OutputTokensSnake        int     `json:"output_tokens,omitempty"`
	PromptTokens             int     `json:"promptTokens,omitempty"`
	PromptTokensSnake        int     `json:"prompt_tokens,omitempty"`
	CompletionTokens         int     `json:"completionTokens,omitempty"`
	CompletionTokensSnake    int     `json:"completion_tokens,omitempty"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens,omitempty"`
	CacheReadInputSnake      int     `json:"cache_read_input_tokens,omitempty"`
	CachedReadTokens         int     `json:"cachedReadTokens,omitempty"`
	CacheReadTokensSnake     int     `json:"cache_read_tokens,omitempty"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens,omitempty"`
	CacheCreationInputSnake  int     `json:"cache_creation_input_tokens,omitempty"`
	CachedWriteTokens        int     `json:"cachedWriteTokens,omitempty"`
	CacheCreationTokensSnake int     `json:"cache_creation_tokens,omitempty"`
	TotalTokens              int     `json:"totalTokens,omitempty"`
	TotalTokensSnake         int     `json:"total_tokens,omitempty"`
	CostUSD                  float64 `json:"costUSD,omitempty"`
	CostUSDSnake             float64 `json:"cost_usd,omitempty"`
	TotalCostUSD             float64 `json:"totalCostUsd,omitempty"`
}

func (u sessionUpdatePayload) kind() string {
	if s := strings.TrimSpace(u.SessionUpdate); s != "" {
		return s
	}
	return strings.TrimSpace(u.Type)
}

func (u sessionUpdatePayload) toolCallID() string {
	if s := strings.TrimSpace(u.ToolCallID); s != "" {
		return s
	}
	return strings.TrimSpace(u.ToolCallSnake)
}

func (u sessionUpdatePayload) toolLabel() string {
	return executil.FirstNonEmpty(u.Title, u.ToolName, u.Name, u.Kind, u.toolCallID())
}

type rawCost struct {
	Amount   float64 `json:"amount"`
	Total    float64 `json:"total"`
	Currency string  `json:"currency,omitempty"`
}

type rawUsage struct {
	InputTokens              int          `json:"inputTokens,omitempty"`
	InputTokensSnake         int          `json:"input_tokens,omitempty"`
	Input                    int          `json:"input,omitempty"`
	OutputTokens             int          `json:"outputTokens,omitempty"`
	OutputTokensSnake        int          `json:"output_tokens,omitempty"`
	Output                   int          `json:"output,omitempty"`
	PromptTokens             int          `json:"promptTokens,omitempty"`
	PromptTokensSnake        int          `json:"prompt_tokens,omitempty"`
	CompletionTokens         int          `json:"completionTokens,omitempty"`
	CompletionTokensSnake    int          `json:"completion_tokens,omitempty"`
	CacheReadInputTokens     int          `json:"cacheReadInputTokens,omitempty"`
	CacheReadInputSnake      int          `json:"cache_read_input_tokens,omitempty"`
	CachedReadTokens         int          `json:"cachedReadTokens,omitempty"`
	CacheReadTokens          int          `json:"cacheReadTokens,omitempty"`
	CacheReadTokensSnake     int          `json:"cache_read_tokens,omitempty"`
	CacheRead                int          `json:"cacheRead,omitempty"`
	CacheCreationInputTokens int          `json:"cacheCreationInputTokens,omitempty"`
	CacheCreationInputSnake  int          `json:"cache_creation_input_tokens,omitempty"`
	CachedWriteTokens        int          `json:"cachedWriteTokens,omitempty"`
	CacheCreationTokens      int          `json:"cacheCreationTokens,omitempty"`
	CacheCreationTokensSnake int          `json:"cache_creation_tokens,omitempty"`
	CacheWrite               int          `json:"cacheWrite,omitempty"`
	TotalTokens              int          `json:"totalTokens,omitempty"`
	TotalTokensSnake         int          `json:"total_tokens,omitempty"`
	CostUSD                  float64      `json:"costUSD,omitempty"`
	CostUSDSnake             float64      `json:"cost_usd,omitempty"`
	TotalCostUSD             float64      `json:"totalCostUsd,omitempty"`
	Cost                     *rawCost     `json:"cost,omitempty"`
	PromptTokensDetails      *tokenDetail `json:"prompt_tokens_details,omitempty"`
	PromptTokensDetailsCamel *tokenDetail `json:"promptTokensDetails,omitempty"`
	InputTokenDetails        *tokenDetail `json:"input_token_details,omitempty"`
	InputTokenDetailsCamel   *tokenDetail `json:"inputTokenDetails,omitempty"`
}

type tokenDetail struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
	CachedCamel  int `json:"cachedTokens,omitempty"`
}

func (u *rawUsage) toSDKUsage() (sdk.UsageMetrics, bool) {
	if u == nil {
		return sdk.UsageMetrics{}, false
	}
	nonCachedInput := firstPositive(u.InputTokens, u.InputTokensSnake, u.Input)
	promptReported := firstPositive(u.PromptTokens, u.PromptTokensSnake)
	completion := firstPositive(u.OutputTokens, u.OutputTokensSnake, u.CompletionTokens, u.CompletionTokensSnake, u.Output)
	cacheRead := firstPositive(
		u.CacheReadInputTokens,
		u.CacheReadInputSnake,
		u.CachedReadTokens,
		u.CacheReadTokens,
		u.CacheReadTokensSnake,
		u.CacheRead,
	)
	if cacheRead == 0 {
		for _, td := range []*tokenDetail{u.PromptTokensDetails, u.PromptTokensDetailsCamel, u.InputTokenDetails, u.InputTokenDetailsCamel} {
			if td != nil {
				cacheRead = firstPositive(td.CachedTokens, td.CachedCamel)
				if cacheRead > 0 {
					break
				}
			}
		}
	}
	cacheWrite := firstPositive(
		u.CacheCreationInputTokens,
		u.CacheCreationInputSnake,
		u.CachedWriteTokens,
		u.CacheCreationTokens,
		u.CacheCreationTokensSnake,
		u.CacheWrite,
	)
	total := firstPositive(u.TotalTokens, u.TotalTokensSnake)

	var promptTotal int
	if promptReported > 0 {
		// OpenAI-style prompt_tokens already includes cached tokens when it is at least cacheRead+cacheWrite.
		if nonCachedInput == 0 && promptReported >= cacheRead+cacheWrite {
			promptTotal = promptReported
		} else {
			promptTotal = promptReported + cacheRead + cacheWrite
		}
	} else {
		promptTotal = nonCachedInput + cacheRead + cacheWrite
	}

	if total == 0 && (promptTotal > 0 || completion > 0) {
		total = promptTotal + completion
	}

	cost := firstPositiveFloat(u.CostUSD, u.CostUSDSnake, u.TotalCostUSD)
	if cost == 0 && u.Cost != nil {
		if u.Cost.Currency == "" || strings.EqualFold(u.Cost.Currency, "USD") {
			cost = firstPositiveFloat(u.Cost.Amount, u.Cost.Total)
		}
	}

	if promptTotal == 0 && completion == 0 && cacheRead == 0 && cacheWrite == 0 && total == 0 && cost == 0 {
		return sdk.UsageMetrics{}, false
	}
	return sdk.UsageMetrics{
		PromptTokens:        promptTotal,
		CompletionTokens:    completion,
		CacheReadTokens:     cacheRead,
		CacheCreationTokens: cacheWrite,
		TotalTokens:         total,
		CostUSD:             cost,
	}, true
}

func extractMetaUsageAndModel(rawMeta json.RawMessage) (*rawUsage, string) {
	trimmed := bytes.TrimSpace(rawMeta)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, ""
	}
	var meta struct {
		Model string    `json:"model,omitempty"`
		Usage *rawUsage `json:"usage,omitempty"`
	}
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return nil, ""
	}
	return meta.Usage, strings.TrimSpace(meta.Model)
}

func (u sessionUpdatePayload) flatUsage() *rawUsage {
	if u.Usage != nil {
		return u.Usage
	}
	hasFlat := u.InputTokens > 0 || u.InputTokensSnake > 0 ||
		u.OutputTokens > 0 || u.OutputTokensSnake > 0 ||
		u.PromptTokens > 0 || u.PromptTokensSnake > 0 ||
		u.CompletionTokens > 0 || u.CompletionTokensSnake > 0 ||
		u.CacheReadInputTokens > 0 || u.CacheReadInputSnake > 0 ||
		u.CachedReadTokens > 0 || u.CacheReadTokensSnake > 0 ||
		u.CacheCreationInputTokens > 0 || u.CacheCreationInputSnake > 0 ||
		u.CachedWriteTokens > 0 || u.CacheCreationTokensSnake > 0 ||
		u.TotalTokens > 0 || u.TotalTokensSnake > 0 ||
		u.CostUSD > 0 || u.CostUSDSnake > 0 || u.TotalCostUSD > 0 ||
		u.Cost != nil
	if !hasFlat {
		return nil
	}
	return &rawUsage{
		InputTokens:              u.InputTokens,
		InputTokensSnake:         u.InputTokensSnake,
		OutputTokens:             u.OutputTokens,
		OutputTokensSnake:        u.OutputTokensSnake,
		PromptTokens:             u.PromptTokens,
		PromptTokensSnake:        u.PromptTokensSnake,
		CompletionTokens:         u.CompletionTokens,
		CompletionTokensSnake:    u.CompletionTokensSnake,
		CacheReadInputTokens:     u.CacheReadInputTokens,
		CacheReadInputSnake:      u.CacheReadInputSnake,
		CachedReadTokens:         u.CachedReadTokens,
		CacheReadTokensSnake:     u.CacheReadTokensSnake,
		CacheCreationInputTokens: u.CacheCreationInputTokens,
		CacheCreationInputSnake:  u.CacheCreationInputSnake,
		CachedWriteTokens:        u.CachedWriteTokens,
		CacheCreationTokensSnake: u.CacheCreationTokensSnake,
		TotalTokens:              u.TotalTokens,
		TotalTokensSnake:         u.TotalTokensSnake,
		CostUSD:                  u.CostUSD,
		CostUSDSnake:             u.CostUSDSnake,
		TotalCostUSD:             u.TotalCostUSD,
		Cost:                     u.Cost,
	}
}

func extractContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	case '{':
		var block contentBlock
		if err := json.Unmarshal(trimmed, &block); err == nil {
			if block.Type == "" || block.Type == "text" {
				return block.Text
			}
		}
	case '[':
		var blocks []contentBlock
		if err := json.Unmarshal(trimmed, &blocks); err == nil {
			var b strings.Builder
			for _, blk := range blocks {
				if (blk.Type == "" || blk.Type == "text") && blk.Text != "" {
					b.WriteString(blk.Text)
				}
			}
			return b.String()
		}
	}
	return ""
}

// streamState aggregates ACP notifications, tool calls, permission denials, and usage across one prompt turn.
type streamState struct {
	mu                sync.Mutex
	SessionID         string
	Model             string
	Output            strings.Builder
	ToolsUsed         []string
	ToolCount         int
	SeenToolCalls     map[string]struct{}
	PermissionDenials []PermissionDenial
	StreamUsage       sdk.UsageMetrics
	HasStreamUsage    bool
	EventsParsed      int
	MalformedLines    int
}

func (s *streamState) sessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.SessionID
}

func (s *streamState) recordParsed() {
	s.mu.Lock()
	s.EventsParsed++
	s.mu.Unlock()
}

func (s *streamState) recordMalformed() {
	s.mu.Lock()
	s.MalformedLines++
	s.mu.Unlock()
}

func (s *streamState) recordPermissionDenial(d PermissionDenial) {
	s.mu.Lock()
	s.PermissionDenials = append(s.PermissionDenials, d)
	s.mu.Unlock()
}

func (s *streamState) applyUpdate(env sessionUpdateEnvelope, onProgress func(string)) {
	var progressMsg string
	s.mu.Lock()
	if sid := executil.FirstNonEmpty(env.SessionID, env.SessionIDSnake); sid != "" {
		s.SessionID = sid
	}
	if len(bytes.TrimSpace(env.Update)) == 0 {
		s.mu.Unlock()
		return
	}
	var upd sessionUpdatePayload
	if err := json.Unmarshal(env.Update, &upd); err != nil {
		s.mu.Unlock()
		return
	}
	if m := strings.TrimSpace(upd.Model); m != "" {
		s.Model = m
	}
	if metaUsage, metaModel := extractMetaUsageAndModel(upd.Meta); metaUsage != nil || metaModel != "" {
		if metaModel != "" {
			s.Model = metaModel
		}
		if normalized, ok := metaUsage.toSDKUsage(); ok {
			s.mergeStreamUsage(normalized)
		}
	}

	switch upd.kind() {
	case "agent_message_chunk", "agent_message":
		if txt := extractContentText(upd.Content); txt != "" {
			s.Output.WriteString(txt)
		}

	case "agent_thought_chunk":
		// Keep internal model thoughts isolated from user-facing output.

	case "tool_call":
		id := upd.toolCallID()
		label := upd.toolLabel()
		if s.SeenToolCalls == nil {
			s.SeenToolCalls = make(map[string]struct{})
		}
		isNew := true
		if id != "" {
			if _, seen := s.SeenToolCalls[id]; seen {
				isNew = false
			} else {
				s.SeenToolCalls[id] = struct{}{}
			}
		}
		if isNew && label != "" {
			s.ToolCount++
			s.ToolsUsed = append(s.ToolsUsed, label)
			progressMsg = fmt.Sprintf("Running tool: %s", label)
		}

	case "tool_call_update":
		id := upd.toolCallID()
		label := upd.toolLabel()
		if id != "" {
			if s.SeenToolCalls == nil {
				s.SeenToolCalls = make(map[string]struct{})
			}
			if _, seen := s.SeenToolCalls[id]; !seen && label != "" {
				s.SeenToolCalls[id] = struct{}{}
				s.ToolCount++
				s.ToolsUsed = append(s.ToolsUsed, label)
			}
		}
		if strings.EqualFold(strings.TrimSpace(upd.Status), "failed") && label != "" {
			progressMsg = fmt.Sprintf("Tool %s failed; continuing...", label)
		}

	case "plan":
		progressMsg = "Updating execution plan..."

	case "usage_update":
		if normalized, ok := upd.flatUsage().toSDKUsage(); ok {
			s.mergeStreamUsage(normalized)
		}
	}
	s.mu.Unlock()

	if progressMsg != "" && onProgress != nil {
		onProgress(progressMsg)
	}
}

func (s *streamState) mergeStreamUsage(u sdk.UsageMetrics) {
	s.HasStreamUsage = true
	if u.PromptTokens > 0 {
		s.StreamUsage.PromptTokens = u.PromptTokens
	}
	if u.CompletionTokens > 0 {
		s.StreamUsage.CompletionTokens = u.CompletionTokens
	}
	if u.CacheReadTokens > 0 {
		s.StreamUsage.CacheReadTokens = u.CacheReadTokens
	}
	if u.CacheCreationTokens > 0 {
		s.StreamUsage.CacheCreationTokens = u.CacheCreationTokens
	}
	if u.TotalTokens > 0 {
		s.StreamUsage.TotalTokens = u.TotalTokens
	}
	if u.CostUSD > 0 {
		s.StreamUsage.CostUSD = u.CostUSD
	}
}

func (s *streamState) finalizeUsage(res sessionPromptResult) (*sdk.UsageMetrics, bool) {
	var final sdk.UsageMetrics
	var hasFinal bool

	if res.Usage != nil {
		if u, ok := res.Usage.toSDKUsage(); ok {
			final = u
			hasFinal = true
		}
	}
	if metaUsage, metaModel := extractMetaUsageAndModel(res.Meta); metaUsage != nil || metaModel != "" {
		if metaModel != "" && s.Model == "" {
			s.Model = metaModel
		}
		if u, ok := metaUsage.toSDKUsage(); ok && !hasFinal {
			final = u
			hasFinal = true
		}
	}

	if !hasFinal && !s.HasStreamUsage {
		return nil, false
	}
	if !hasFinal {
		u := s.StreamUsage
		return &u, true
	}
	// Preserve stream-reported cost or cache breakdown if the final result omitted them.
	if s.HasStreamUsage {
		if final.CostUSD == 0 && s.StreamUsage.CostUSD > 0 {
			final.CostUSD = s.StreamUsage.CostUSD
		}
		if final.CacheReadTokens == 0 && s.StreamUsage.CacheReadTokens > 0 {
			final.CacheReadTokens = s.StreamUsage.CacheReadTokens
		}
		if final.CacheCreationTokens == 0 && s.StreamUsage.CacheCreationTokens > 0 {
			final.CacheCreationTokens = s.StreamUsage.CacheCreationTokens
		}
	}
	return &final, true
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstPositiveFloat(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

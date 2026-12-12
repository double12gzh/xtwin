// Package builtin provides zero-heavy-dependency built-in Executors (echo, OpenAI-compatible HTTP, and local CLI runner)
// so individual users can start XTwin in minutes without external orchestration apps.
package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// DefaultExecutors constructs the standard built-in executors bound to cfg.
func DefaultExecutors(cfg *config.Config) []sdk.Executor {
	return DefaultExecutorsWithTools(cfg, nil)
}

// DefaultExecutorsWithTools constructs built-in executors with an optional ToolProvider (e.g. MCP Manager).
func DefaultExecutorsWithTools(cfg *config.Config, tools sdk.ToolProvider) []sdk.Executor {
	return DefaultExecutorsWithSessions(cfg, tools, nil)
}

// DefaultExecutorsWithSessions constructs built-in executors with optional ToolProvider and SessionStore.
func DefaultExecutorsWithSessions(cfg *config.Config, tools sdk.ToolProvider, sessions SessionStore) []sdk.Executor {
	return []sdk.Executor{
		NewEchoExecutor(cfg),
		NewOpenAIExecutorWithSessions(cfg, tools, sessions),
		NewCLIExecutor(cfg),
	}
}

// EchoExecutor returns a deterministic local preview reply for zero-credential quickstarts and testing.
type EchoExecutor struct {
	replyPrefix string
}

// NewEchoExecutor constructs an EchoExecutor.
func NewEchoExecutor(cfg *config.Config) *EchoExecutor {
	prefix := "[XTwin]"
	if cfg != nil && cfg.Identity.ReplyPrefix != "" {
		prefix = cfg.Identity.ReplyPrefix
	}
	return &EchoExecutor{replyPrefix: prefix}
}

// Compile-time capability contract assertions.
var (
	_ sdk.CapabilityExecutor = (*EchoExecutor)(nil)
	_ sdk.CapabilityExecutor = (*OpenAIExecutor)(nil)
	_ sdk.CapabilityExecutor = (*CLIExecutor)(nil)
)

// Name returns "echo".
func (e *EchoExecutor) Name() string { return "echo" }

// Capabilities declares the runtime capabilities supported by EchoExecutor.
func (e *EchoExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{}
}

// Execute echoes the routed agent and sanitized input back immediately.
func (e *EchoExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	out := fmt.Sprintf("%s (%s) received: %s", e.replyPrefix, req.AgentName, strings.TrimSpace(req.UntrustedContent))
	return sdk.DispatchResult{
		Executor:   e.Name(),
		AgentName:  req.AgentName,
		Output:     out,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Health always reports healthy for EchoExecutor.
func (e *EchoExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{
		Name:   e.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: "built-in zero-dependency local echo executor ready",
	}
}

const (
	maxToolCallRounds = 8
	maxToolOutputLen  = 16384
	roleAssistant     = "assistant"
)

// OpenAIExecutor calls any OpenAI-compatible /chat/completions endpoint
// (OpenAI, DeepSeek, Ollama, vLLM, or LiteLLM) with optional multi-turn MCP Tool Calling,
// per-thread multi-turn session memory with rolling compaction, and ordered multi-provider failover.
type OpenAIExecutor struct {
	cfg            config.ExecutorConfig
	fullCfg        *config.Config
	client         *http.Client
	tools          sdk.ToolProvider
	sessionsMu     sync.RWMutex
	sessions       SessionStore
	auditMu        sync.RWMutex
	auditStore     store.AuditStore
	keyLocksMu     sync.Mutex
	keyLocks       map[string]*sessionKeyLock
	breakersMu     sync.Mutex
	breakers       map[string]*providerBreakerState
	nowFunc        func() time.Time
	streamThrottle time.Duration
}

// NewOpenAIExecutor constructs an OpenAIExecutor from workspace configuration.
func NewOpenAIExecutor(cfg *config.Config) *OpenAIExecutor {
	return NewOpenAIExecutorWithTools(cfg, nil)
}

// NewOpenAIExecutorWithTools constructs an OpenAIExecutor wired with a ToolProvider for MCP tool calling.
func NewOpenAIExecutorWithTools(cfg *config.Config, tools sdk.ToolProvider) *OpenAIExecutor {
	return NewOpenAIExecutorWithSessions(cfg, tools, nil)
}

// NewOpenAIExecutorWithSessions constructs an OpenAIExecutor wired with a ToolProvider and SessionStore.
func NewOpenAIExecutorWithSessions(cfg *config.Config, tools sdk.ToolProvider, sessions SessionStore) *OpenAIExecutor {
	ec := config.ExecutorConfig{}
	if cfg != nil {
		ec = cfg.Executor
	}
	if store.IsNil(sessions) {
		sessions = nil
	}
	return &OpenAIExecutor{
		cfg:      ec,
		fullCfg:  cfg,
		client:   &http.Client{},
		tools:    tools,
		sessions: sessions,
		keyLocks: make(map[string]*sessionKeyLock),
		breakers: make(map[string]*providerBreakerState),
	}
}

// SetSessionStore configures or replaces the SessionStore used for multi-turn memory.
func (o *OpenAIExecutor) SetSessionStore(sessions SessionStore) {
	if o == nil {
		return
	}
	if store.IsNil(sessions) {
		sessions = nil
	}
	o.sessionsMu.Lock()
	o.sessions = sessions
	o.sessionsMu.Unlock()
}

// Name returns "openai".
func (o *OpenAIExecutor) Name() string { return "openai" }

// Capabilities declares the runtime capabilities supported by OpenAIExecutor.
func (o *OpenAIExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      o.cfg.ShouldStream(),
		SupportsToolsAllowlist: true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
	}
}

type openAIToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type openAIToolSpec struct {
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolCallFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function openAIToolCallFn `json:"function"`
}

type chatMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type chatCompletionReq struct {
	Model         string           `json:"model"`
	Messages      []chatMessage    `json:"messages"`
	Tools         []openAIToolSpec `json:"tools,omitempty"`
	Stream        bool             `json:"stream,omitempty"`
	StreamOptions *streamOptions   `json:"stream_options,omitempty"`
}

type chatCompletionResp struct {
	ID      string `json:"id"`
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage chatCompletionUsage `json:"usage"`
}

// Execute invokes the configured OpenAI-compatible Chat Completions endpoint,
// automatically failing over across configured fallback providers on transient errors
// and executing any MCP tool calls in a bounded multi-turn loop.
func (o *OpenAIExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	providers := o.resolveProviderChain(req)
	primary := providers[0]
	if primary.Model == "" {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.WithMsg("executor.model is required when executor.type is openai")
	}
	if len(providers) == 1 && primary.APIKey == "" && !isLocalEndpoint(primary.BaseURL) {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("missing API key in env %s", primary.APIKeyEnv)).
			WithHint(fmt.Sprintf("export %s in your workspace .env file and retry", primary.APIKeyEnv))
	}

	ctx = sdk.WithAgentName(ctx, req.AgentName)
	approvalPatterns := o.resolveRequireApprovalTools(ctx, req.AgentName)
	scopedTools := ScopeToolProviderWithApproval(o.tools, req.ToolsAllowlist, approvalPatterns, guard.ToolApprovalScopeMeta{
		AgentName: req.AgentName,
		Channel:   req.Channel,
		ThreadID:  req.ThreadID,
	})
	toolSpecs := discoverToolSpecs(ctx, scopedTools, req.Tools, req.ToolsAllowlist)

	sessions := o.getSessionStore()
	sessionKey := ""
	if sessions != nil {
		sessionKey = BuildOpenAISessionKey(req)
	}
	if sessionKey != "" {
		unlock := o.lockSessionKey(sessionKey)
		defer unlock()
	}

	totalUsage := &sdk.UsageMetrics{
		Model:    primary.Model,
		Provider: primary.Name,
	}
	instructionsHash := resolveInstructionsHash(ctx, req)
	prep, prepErr := o.prepareSessionMemory(ctx, sessions, sessionKey, req.AgentName, req.RequestID, instructionsHash, primary.BaseURL, primary.APIKey, primary.Model, totalUsage)
	if prepErr != nil {
		return sdk.DispatchResult{}, prepErr
	}
	msgs := o.buildMessagesWithSession(req, prep.memory)
	return o.runToolLoop(
		ctx,
		req,
		providers,
		0,
		primary,
		scopedTools,
		toolSpecs,
		sessions,
		sessionKey,
		prep,
		instructionsHash,
		msgs,
		0,
		nil,
		0,
		totalUsage,
		start,
	)
}

func (o *OpenAIExecutor) runToolLoop(
	ctx context.Context,
	req sdk.DispatchRequest,
	providers []resolvedProvider,
	activeIdx int,
	winning resolvedProvider,
	scopedTools sdk.ToolProvider,
	toolSpecs []openAIToolSpec,
	sessions SessionStore,
	sessionKey string,
	prep preparedSessionState,
	instructionsHash string,
	msgs []chatMessage,
	startRound int,
	toolsUsed []string,
	toolCount int,
	totalUsage *sdk.UsageMetrics,
	start time.Time,
) (sdk.DispatchResult, error) {
	primary := providers[0]
	var (
		allAttempts []providerAttempt
		lastID      string
	)

	for round := startRound; round < maxToolCallRounds; round++ {
		reqBody := chatCompletionReq{
			Model:    winning.Model,
			Messages: msgs,
			Tools:    toolSpecs,
		}
		parsed, winIdx, attempts, err := o.callCompletionWithFailover(ctx, providers, activeIdx, reqBody, func(status string) {
			sdk.ReportProgress(ctx, status)
		})
		allAttempts = append(allAttempts, attempts...)
		if err != nil {
			if len(o.cfg.Fallbacks) > 0 && len(allAttempts) > 0 {
				o.recordFallbackAudit(ctx, req, primary, providers[winIdx], allAttempts, false, start)
			}
			return sdk.DispatchResult{}, err
		}
		activeIdx = winIdx
		winning = providers[winIdx]
		lastID = parsed.ID
		totalUsage.Model = winning.Model
		totalUsage.Provider = winning.Name
		totalUsage.PromptTokens += parsed.Usage.PromptTokens
		totalUsage.CompletionTokens += parsed.Usage.CompletionTokens
		cacheRead := parsed.Usage.PromptTokensDetails.CachedTokens
		if cacheRead == 0 {
			cacheRead = parsed.Usage.CacheReadInputTokens
		}
		totalUsage.CacheReadTokens += cacheRead
		totalUsage.CacheCreationTokens += parsed.Usage.CacheCreationInputTokens
		totalUsage.TotalTokens += parsed.Usage.TotalTokens

		if len(parsed.Choices) == 0 {
			return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg("upstream returned zero completion choices")
		}
		assistantMsg := parsed.Choices[0].Message
		if o.cfg.ShouldStripThinkTags() {
			assistantMsg.Content = StripThinkBlocks(assistantMsg.Content)
		}
		if len(assistantMsg.ToolCalls) == 0 || scopedTools == nil {
			finalOutput := strings.TrimSpace(assistantMsg.Content)
			compacted := false
			if sessionKey != "" && sessions != nil {
				var persistErr error
				compacted, persistErr = o.persistAndCompactSession(
					ctx, sessions, sessionKey, req, finalOutput, lastID, instructionsHash, winning.BaseURL, winning.APIKey, winning.Model, totalUsage,
				)
				if persistErr != nil {
					return sdk.DispatchResult{}, persistErr
				}
			}
			meta := map[string]string{
				"model":    winning.Model,
				"provider": winning.Name,
			}
			if activeIdx != 0 || len(allAttempts) > 1 {
				meta["fallback_used"] = guard.MetaFlagTrue
				meta["primary_model"] = primary.Model
				meta["primary_provider"] = primary.Name
				meta["fallback_attempts"] = fmt.Sprintf("%d", len(allAttempts))
				if trace := formatFallbackTrace(allAttempts); trace != "" {
					meta["fallback_trace"] = trace
				}
				if reason := lastFailureReason(allAttempts); reason != "" {
					meta["fallback_reason"] = reason
				}
				o.recordFallbackAudit(ctx, req, primary, winning, allAttempts, true, start)
			}
			if sessionKey != "" {
				meta["session_key"] = sessionKey
				if instructionsHash != "" {
					meta[sdk.MetaKeyInstructionsHash] = instructionsHash
				}
				if prep.rotatedFromID != "" {
					meta[sdk.MetaKeySessionRotated] = guard.MetaFlagTrue
				}
				if prep.expired {
					meta["session_expired"] = guard.MetaFlagTrue
				}
				if compacted {
					meta["session_compacted"] = guard.MetaFlagTrue
				}
			}
			if toolCount > 0 {
				meta[sdk.MetaKeyToolCallsCount] = fmt.Sprintf("%d", toolCount)
				meta[sdk.MetaKeyToolsUsed] = strings.Join(toolsUsed, ",")
			}
			return sdk.DispatchResult{
				Executor:   o.Name(),
				AgentName:  req.AgentName,
				Output:     finalOutput,
				ExternalID: lastID,
				Metadata:   meta,
				Usage:      totalUsage,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}

		assistantMsg.Role = roleAssistant
		msgs = append(msgs, assistantMsg)

		for idx, tc := range assistantMsg.ToolCalls {
			toolCount++
			sdk.ReportProgress(ctx, fmt.Sprintf("Round %d: running tool %s", round+1, tc.Function.Name))
			callRes, callErr := scopedTools.CallTool(ctx, tc.Function.Name, tc.Function.Arguments)
			var aprErr *guard.ToolApprovalRequiredError
			if errors.As(callErr, &aprErr) {
				return o.buildPendingToolApprovalResult(
					req,
					msgs,
					tc,
					assistantMsg.ToolCalls[idx+1:],
					round,
					toolsUsed,
					toolCount-1,
					instructionsHash,
					lastID,
					winning,
					totalUsage,
					aprErr,
					start,
				)
			}
			toolsUsed = append(toolsUsed, tc.Function.Name)
			toolOut := formatToolCallOutput(callRes, callErr)
			msgs = append(msgs, chatMessage{
				Role:       "tool",
				Name:       tc.Function.Name,
				ToolCallID: tc.ID,
				Content:    toolOut,
			})
		}
	}

	return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
		WithMsg(fmt.Sprintf("exceeded maximum tool calling rounds (%d)", maxToolCallRounds)).
		WithHint("refine the prompt or narrow exposed MCP tools to avoid recursive tool loops")
}

func discoverToolSpecs(ctx context.Context, tools sdk.ToolProvider, preloaded []sdk.ToolDefinition, allowlist []string) []openAIToolSpec {
	var defs []sdk.ToolDefinition
	if len(preloaded) > 0 {
		defs = FilterToolDefinitions(preloaded, allowlist)
	} else if tools != nil {
		if listed, err := tools.ListTools(ctx); err == nil {
			defs = listed
		}
	}
	if len(defs) == 0 {
		return nil
	}
	specs := make([]openAIToolSpec, 0, len(defs))
	for _, d := range defs {
		schema := d.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		specs = append(specs, openAIToolSpec{
			Type: "function",
			Function: openAIToolFunction{
				Name:        d.QualifiedName,
				Description: d.Description,
				Parameters:  schema,
			},
		})
	}
	return specs
}

func (o *OpenAIExecutor) callCompletion(ctx context.Context, baseURL, apiKey string, reqBody chatCompletionReq) (chatCompletionResp, error) {
	return o.callCompletionWithTimeout(ctx, baseURL, apiKey, o.cfg.TimeoutDuration(), reqBody)
}

func (o *OpenAIExecutor) callCompletionWithTimeout(ctx context.Context, baseURL, apiKey string, timeout time.Duration, reqBody chatCompletionReq) (chatCompletionResp, error) {
	if timeout <= 0 {
		timeout = o.cfg.TimeoutDuration()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := o.sendCompletionRequest(reqCtx, baseURL, apiKey, reqBody, false)
	if err != nil {
		return chatCompletionResp{}, err
	}
	defer resp.Body.Close()

	raw, err := readLimitedBody(resp.Body, 4<<20)
	if err != nil {
		return chatCompletionResp{}, &upstreamCallError{
			err:       errcode.ErrExecutorFailed.Wrap(err),
			transient: isTransientTransportError(ctx, err),
		}
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return chatCompletionResp{}, mapUpstreamHTTPErrorWithRetry(resp.StatusCode, baseURL, string(raw), resp.Header.Get("Retry-After"), o.now())
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return chatCompletionResp{}, errcode.ErrExecutorFailed.WithMsg("invalid JSON response from OpenAI-compatible endpoint").Wrap(err)
	}
	return parsed, nil
}

// Health verifies OpenAI-compatible executor configuration without leaking credentials.
func (o *OpenAIExecutor) Health(_ context.Context) sdk.HealthReport {
	baseURL := strings.TrimSpace(o.cfg.BaseURL)
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	if strings.TrimSpace(o.cfg.Model) == "" {
		return sdk.HealthReport{
			Name:       o.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     "executor.model is empty",
			ActionHint: "set executor.model in config.yaml (e.g. gpt-4o-mini or deepseek-chat)",
		}
	}
	if o.resolveAPIKey() == "" && !isLocalEndpoint(baseURL) {
		envName := o.apiKeyEnvName()
		return sdk.HealthReport{
			Name:       o.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("API key env %s is not set for %s", envName, baseURL),
			ActionHint: fmt.Sprintf("set %s in your workspace .env before using executor.type: openai", envName),
		}
	}
	detail := fmt.Sprintf("configured for model=%s base_url=%s", o.cfg.Model, baseURL)
	if len(o.cfg.Fallbacks) > 0 {
		detail = fmt.Sprintf("%s (%d fallback(s))", detail, len(o.cfg.Fallbacks))
	}
	return sdk.HealthReport{
		Name:   o.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: detail,
	}
}

func (o *OpenAIExecutor) apiKeyEnvName() string {
	if s := strings.TrimSpace(o.cfg.APIKeyEnv); s != "" {
		return s
	}
	return "OPENAI_API_KEY"
}

func (o *OpenAIExecutor) resolveAPIKey() string {
	return strings.TrimSpace(os.Getenv(o.apiKeyEnvName()))
}

func isLocalEndpoint(baseURL string) bool {
	lower := strings.ToLower(baseURL)
	return strings.Contains(lower, "://127.0.0.1") || strings.Contains(lower, "://localhost")
}

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	prefix := s[:limit]
	for prefix != "" {
		r, size := utf8.DecodeLastRuneInString(prefix)
		if r == utf8.RuneError && size == 1 {
			prefix = prefix[:len(prefix)-1]
			continue
		}
		break
	}
	return prefix + suffix
}

func mapUpstreamHTTPError(status int, baseURL, rawBody string) error {
	snippet := logger.RedactSecrets(strings.TrimSpace(rawBody))
	if len(snippet) > 240 {
		snippet = truncateUTF8Bytes(snippet, 240, "...")
	}
	switch status {
	case http.StatusUnauthorized:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream rejected API key (HTTP 401): %s", snippet)).
			WithHint("verify the API key in your workspace .env file")
	case http.StatusForbidden:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream denied model access (HTTP 403): %s", snippet)).
			WithHint("confirm your account has permission for executor.model")
	case http.StatusNotFound:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream endpoint or model not found (HTTP 404 at %s): %s", baseURL, snippet)).
			WithHint("verify executor.base_url does not duplicate /chat/completions and executor.model is valid")
	case http.StatusTooManyRequests:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream rate limit or quota exceeded (HTTP 429): %s", snippet)).
			WithHint("wait briefly or check rate limits / budget on your model provider or LLM gateway")
	default:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream HTTP %d: %s", status, snippet)).
			WithHint("check provider status and run 'xtwin doctor'")
	}
}

// StripThinkBlocks removes reasoning <think>...</think> blocks (including
// multiline, nested, case-insensitive tags, and unclosed trailing <think>
// tails) while preserving non-think tags such as <thinking> and orphan </think>
// closers, and trims surrounding whitespace.
func StripThinkBlocks(raw string) string {
	if strings.IndexByte(raw, '<') < 0 {
		return strings.TrimSpace(raw)
	}

	var out strings.Builder
	out.Grow(len(raw))
	depth := 0
	i := 0
	for i < len(raw) {
		rel := strings.IndexByte(raw[i:], '<')
		if rel < 0 {
			if depth == 0 {
				out.WriteString(raw[i:])
			}
			break
		}
		if rel > 0 {
			if depth == 0 {
				out.WriteString(raw[i : i+rel])
			}
			i += rel
		}

		if end, ok := matchThinkTag(raw, i, "<think", true); ok {
			depth++
			i = end
			continue
		}
		if depth > 0 {
			if end, ok := matchThinkTag(raw, i, "</think", false); ok {
				depth--
				i = end
				continue
			}
		}

		if depth == 0 {
			out.WriteByte('<')
		}
		i++
	}
	return strings.TrimSpace(out.String())
}

func matchThinkTag(raw string, start int, lowerPrefix string, allowUnclosed bool) (int, bool) {
	if !hasASCIIPrefixFold(raw[start:], lowerPrefix) {
		return 0, false
	}
	j := start + len(lowerPrefix)
	if j == len(raw) {
		if allowUnclosed {
			return len(raw), true
		}
		return 0, false
	}
	if raw[j] != '>' && !isASCIIWhitespace(raw[j]) {
		return 0, false
	}
	closeRel := strings.IndexByte(raw[j:], '>')
	if closeRel < 0 {
		if allowUnclosed {
			return len(raw), true
		}
		return 0, false
	}
	return j + closeRel + 1, true
}

func hasASCIIPrefixFold(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		b := s[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// NodeTaskExecutionRequest describes a lockdown-validated CLI invocation delegated to a node host.
type NodeTaskExecutionRequest struct {
	NodeName   string
	TaskID     string
	RequestID  string
	Actor      string
	AgentName  string
	Executor   string
	Channel    string
	ThreadID   string
	Title      string
	Command    []string
	CWD        string
	Env        []string
	Stdin      string
	TimeoutSec int
}

// NodeTaskRunner executes a detached CLI task on a configured remote or local-socket node host.
type NodeTaskRunner interface {
	RunDetached(ctx context.Context, req NodeTaskExecutionRequest) (sdk.DispatchResult, error)
}

// CLIExecutor wraps any local CLI agent (e.g. claude, codex, gemini, or a custom shell script)
// by piping the fenced RenderedPrompt to stdin and capturing stdout.
type CLIExecutor struct {
	cfg           config.ExecutorConfig
	workspaceRoot string

	mu         sync.RWMutex
	lockdown   guard.SubprocessLockdownPolicy
	nodeRunner NodeTaskRunner
}

// NewCLIExecutor constructs a CLIExecutor.
func NewCLIExecutor(cfg *config.Config) *CLIExecutor {
	var (
		ec config.ExecutorConfig
		ws string
	)
	if cfg != nil {
		ec = cfg.Executor
		ws = strings.TrimSpace(cfg.WorkspaceRoot)
	}
	return &CLIExecutor{cfg: ec, workspaceRoot: ws}
}

// SetEnvAllowlist configures environment variable names permitted to bypass dangerous-env stripping.
func (c *CLIExecutor) SetEnvAllowlist(keys []string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.lockdown.EnvAllowlist = append([]string(nil), keys...)
	c.mu.Unlock()
}

// SetLockdownPolicy configures pre-launch sandbox constraints for CLIExecutor.
func (c *CLIExecutor) SetLockdownPolicy(policy guard.SubprocessLockdownPolicy) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.lockdown = policy.Clone()
	c.mu.Unlock()
}

func (c *CLIExecutor) getLockdownPolicy() guard.SubprocessLockdownPolicy {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lockdown.Clone()
}

// SetNodeTaskRunner configures an optional detached node host runner for executor.node_host.
func (c *CLIExecutor) SetNodeTaskRunner(runner NodeTaskRunner) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.nodeRunner = runner
	c.mu.Unlock()
}

func (c *CLIExecutor) getNodeTaskRunner() NodeTaskRunner {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodeRunner
}

func (c *CLIExecutor) resolveCWD(reqCWD string) string {
	if s := strings.TrimSpace(reqCWD); s != "" {
		return s
	}
	if c.workspaceRoot != "" {
		return c.workspaceRoot
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return ""
}

// Name returns "cli".
func (c *CLIExecutor) Name() string { return "cli" }

// Capabilities declares the runtime capabilities supported by CLIExecutor.
func (c *CLIExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsCWD:        true,
		RequiresSubprocess: true,
	}
}

// Execute runs the configured local command with RenderedPrompt on stdin.
func (c *CLIExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if len(c.cfg.Command) == 0 || strings.TrimSpace(c.cfg.Command[0]) == "" {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.
			WithMsg("executor.command is required when executor.type is cli").
			WithHint("set executor.command in config.yaml, e.g. [\"claude\", \"-p\"]")
	}
	start := time.Now()
	effectiveCWD := c.resolveCWD(req.CWD)
	workerBinDir := strings.TrimSpace(req.Metadata[config.MetaKeyWorkerBinDir])
	if workerBinDir == "" && c.cfg.Env != nil {
		workerBinDir = strings.TrimSpace(c.cfg.Env[config.EnvWorkerBinDir])
	}
	outboxToken := strings.TrimSpace(req.Metadata[config.MetaKeyOutboxAuthToken])
	policy := c.getLockdownPolicy()

	lockdownRes, lockdownErr := guard.PrepareSubprocessLockdown(guard.SubprocessLockdownSpec{
		ExecutorName:   c.Name(),
		CWD:            effectiveCWD,
		AllowedRoots:   policy.AllowedRoots,
		ReadOnlyRoots:  policy.ReadOnlyRoots,
		ReadOnly:       guard.IsReadOnlyDispatch(req.Metadata),
		ToolsAllowlist: req.ToolsAllowlist,
		ToolBoundary:   policy.ToolBoundary,
		BaseEnv:        os.Environ(),
		ExplicitEnv:    c.cfg.Env,
		ExtraEnv: []string{
			"XTWIN_AGENT=" + req.AgentName,
			"XTWIN_REQUEST_ID=" + req.RequestID,
			"XTWIN_THREAD_ID=" + req.ThreadID,
		},
		EnvAllowlist: policy.EnvAllowlist,
		StripKeys:    []string{config.EnvOutboxAuthToken},
		WorkerBinDir: workerBinDir,
		OutboxToken:  outboxToken,
	})
	if lockdownErr != nil {
		return sdk.DispatchResult{}, lockdownErr
	}

	runCtx, cancel := context.WithTimeout(ctx, c.cfg.TimeoutDuration())
	defer cancel()

	release, acqErr := sdk.AcquireSubprocess(runCtx)
	if acqErr != nil {
		return sdk.DispatchResult{}, acqErr
	}
	defer release()

	binPath := c.cfg.Command[0]
	if workerBinDir != "" && !strings.ContainsAny(binPath, "/\\") {
		shimCandidate := filepath.Join(workerBinDir, binPath)
		if info, statErr := os.Stat(shimCandidate); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			binPath = shimCandidate
		}
	}

	if nodeHost := strings.TrimSpace(c.cfg.NodeHost); nodeHost != "" {
		if runner := c.getNodeTaskRunner(); runner != nil {
			cmdArgs := make([]string, 0, len(c.cfg.Command))
			cmdArgs = append(cmdArgs, binPath)
			cmdArgs = append(cmdArgs, c.cfg.Command[1:]...)
			timeoutSec := 0
			if d := c.cfg.TimeoutDuration(); d > 0 {
				timeoutSec = int(math.Ceil(d.Seconds()))
			}
			title := strings.TrimSpace(req.Metadata["title"])
			if title == "" {
				title = strings.TrimSpace(req.UntrustedContent)
			}
			if title == "" {
				title = strings.TrimSpace(req.Instruction)
			}
			return runner.RunDetached(runCtx, NodeTaskExecutionRequest{
				NodeName:   nodeHost,
				TaskID:     strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID]),
				RequestID:  strings.TrimSpace(req.RequestID),
				Actor:      strings.TrimSpace(req.Metadata[sdk.MetaKeyActorID]),
				AgentName:  strings.TrimSpace(req.AgentName),
				Executor:   c.Name(),
				Channel:    strings.TrimSpace(req.Channel),
				ThreadID:   strings.TrimSpace(req.ThreadID),
				Title:      title,
				Command:    cmdArgs,
				CWD:        lockdownRes.CWD,
				Env:        append([]string(nil), lockdownRes.Env...),
				Stdin:      req.RenderedPrompt,
				TimeoutSec: timeoutSec,
			})
		}
	}

	cmd := exec.CommandContext(runCtx, binPath, c.cfg.Command[1:]...) // #nosec G204 -- user-configured CLI runner
	if lockdownRes.CWD != "" {
		cmd.Dir = lockdownRes.CWD
	}
	cmd.Env = lockdownRes.Env
	cmd.Stdin = strings.NewReader(req.RenderedPrompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := logger.RedactSecrets(strings.TrimSpace(stderr.String()))
		if detail == "" {
			detail = logger.RedactSecrets(err.Error())
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("cli executor %q failed: %s", c.cfg.Command[0], detail)).
			Wrap(err)
	}

	return sdk.DispatchResult{
		Executor:   c.Name(),
		AgentName:  req.AgentName,
		Output:     strings.TrimSpace(stdout.String()),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Health checks whether the configured CLI executable exists in PATH.
func (c *CLIExecutor) Health(_ context.Context) sdk.HealthReport {
	if len(c.cfg.Command) == 0 || strings.TrimSpace(c.cfg.Command[0]) == "" {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthWarning,
			Detail:     "executor.command is not configured",
			ActionHint: "set executor.command in config.yaml when using executor.type: cli",
		}
	}
	bin := c.cfg.Command[0]
	if _, err := exec.LookPath(bin); err != nil {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("command %q not found in PATH", bin),
			ActionHint: fmt.Sprintf("install %q or specify its full path in config.yaml", bin),
		}
	}
	return sdk.HealthReport{
		Name:   c.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("cli runner ready (%s)", bin),
	}
}

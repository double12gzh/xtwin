// Package builtin provides zero-heavy-dependency built-in Executors (echo, OpenAI-compatible HTTP, and local CLI runner)
// so individual users can start XTwin in minutes without external orchestration apps.
package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// DefaultExecutors constructs the standard built-in executors bound to cfg.
func DefaultExecutors(cfg *config.Config) []sdk.Executor {
	return []sdk.Executor{
		NewEchoExecutor(cfg),
		NewOpenAIExecutor(cfg),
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

// Name returns "echo".
func (e *EchoExecutor) Name() string { return "echo" }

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

// OpenAIExecutor calls any OpenAI-compatible /chat/completions endpoint
// (OpenAI, DeepSeek, Ollama, vLLM, LiteLLM, or AIHelms).
type OpenAIExecutor struct {
	cfg    config.ExecutorConfig
	client *http.Client
}

// NewOpenAIExecutor constructs an OpenAIExecutor from workspace configuration.
func NewOpenAIExecutor(cfg *config.Config) *OpenAIExecutor {
	ec := config.ExecutorConfig{}
	if cfg != nil {
		ec = cfg.Executor
	}
	return &OpenAIExecutor{
		cfg:    ec,
		client: &http.Client{Timeout: ec.TimeoutDuration()},
	}
}

// Name returns "openai".
func (o *OpenAIExecutor) Name() string { return "openai" }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionReq struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatCompletionResp struct {
	ID      string `json:"id"`
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// Execute invokes the configured OpenAI-compatible Chat Completions endpoint.
func (o *OpenAIExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	baseURL := strings.TrimRight(strings.TrimSpace(o.cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	model := strings.TrimSpace(o.cfg.Model)
	if model == "" {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.WithMsg("executor.model is required when executor.type is openai")
	}

	apiKey := o.resolveAPIKey()
	if apiKey == "" && !isLocalEndpoint(baseURL) {
		envName := o.apiKeyEnvName()
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("missing API key in env %s", envName)).
			WithHint(fmt.Sprintf("export %s in your workspace .env file and retry", envName))
	}

	msgs := make([]chatMessage, 0, 2)
	if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: sp})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: req.RenderedPrompt})

	body, err := json.Marshal(chatCompletionReq{Model: model, Messages: msgs})
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrInternal.Wrap(err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, o.cfg.TimeoutDuration())
	defer cancel()

	endpoint := baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.Wrap(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		httpReq.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := o.client.Do(httpReq)
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream request to %s failed: %s", baseURL, logger.RedactSecrets(err.Error()))).
			WithHint("verify executor.base_url and network reachability").
			Wrap(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return sdk.DispatchResult{}, mapUpstreamHTTPError(resp.StatusCode, baseURL, string(raw))
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg("invalid JSON response from OpenAI-compatible endpoint").Wrap(err)
	}
	if len(parsed.Choices) == 0 {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg("upstream returned zero completion choices")
	}

	return sdk.DispatchResult{
		Executor:   o.Name(),
		AgentName:  req.AgentName,
		Output:     strings.TrimSpace(parsed.Choices[0].Message.Content),
		ExternalID: parsed.ID,
		Usage: &sdk.UsageMetrics{
			PromptTokens:     parsed.Usage.PromptTokens,
			CompletionTokens: parsed.Usage.CompletionTokens,
			CacheReadTokens:  parsed.Usage.PromptTokensDetails.CachedTokens,
			TotalTokens:      parsed.Usage.TotalTokens,
		},
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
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
	return sdk.HealthReport{
		Name:   o.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for model=%s base_url=%s", o.cfg.Model, baseURL),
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

func mapUpstreamHTTPError(status int, baseURL, rawBody string) error {
	snippet := logger.RedactSecrets(strings.TrimSpace(rawBody))
	if len(snippet) > 240 {
		snippet = snippet[:240] + "..."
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
			WithHint("wait briefly or check rate limits / budget on your model provider or AIHelms gateway")
	default:
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream HTTP %d: %s", status, snippet)).
			WithHint("check provider status and run 'xtwin doctor'")
	}
}

// CLIExecutor wraps any local CLI agent (e.g. claude, codex, gemini, or a custom shell script)
// by piping the fenced RenderedPrompt to stdin and capturing stdout.
type CLIExecutor struct {
	cfg config.ExecutorConfig
}

// NewCLIExecutor constructs a CLIExecutor.
func NewCLIExecutor(cfg *config.Config) *CLIExecutor {
	ec := config.ExecutorConfig{}
	if cfg != nil {
		ec = cfg.Executor
	}
	return &CLIExecutor{cfg: ec}
}

// Name returns "cli".
func (c *CLIExecutor) Name() string { return "cli" }

// Execute runs the configured local command with RenderedPrompt on stdin.
func (c *CLIExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if len(c.cfg.Command) == 0 || strings.TrimSpace(c.cfg.Command[0]) == "" {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.
			WithMsg("executor.command is required when executor.type is cli").
			WithHint("set executor.command in config.yaml, e.g. [\"claude\", \"-p\"]")
	}
	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, c.cfg.TimeoutDuration())
	defer cancel()

	cmd := exec.CommandContext(runCtx, c.cfg.Command[0], c.cfg.Command[1:]...) // #nosec G204 -- user-configured CLI runner
	cmd.Env = append(os.Environ(),
		"XTWIN_AGENT="+req.AgentName,
		"XTWIN_REQUEST_ID="+req.RequestID,
	)
	for k, v := range c.cfg.Env {
		if strings.TrimSpace(k) != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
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

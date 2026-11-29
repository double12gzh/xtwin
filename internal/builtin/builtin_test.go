package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestOpenAIExecutorSuccessAndErrorMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid key sk-secret1234567890"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Hello from mock LLM"}},
			},
			"usage": map[string]any{
				"prompt_tokens":         100,
				"completion_tokens":     20,
				"total_tokens":          120,
				"prompt_tokens_details": map[string]any{"cached_tokens": 40},
			},
		})
	}))
	defer srv.Close()

	t.Setenv("TEST_XTWIN_KEY", "test-key")
	cfg := &config.Config{
		Executor: config.ExecutorConfig{
			Type:      "openai",
			Model:     "gpt-4o-mini",
			BaseURL:   srv.URL,
			APIKeyEnv: "TEST_XTWIN_KEY",
			Timeout:   "5s",
		},
	}
	execImpl := NewOpenAIExecutor(cfg)
	res, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{
		RequestID:      "req-1",
		AgentName:      "assistant",
		SystemPrompt:   "Be concise.",
		RenderedPrompt: "Hi",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Output != "Hello from mock LLM" || res.Usage == nil || res.Usage.CacheReadTokens != 40 {
		t.Fatalf("unexpected result: %#v", res)
	}

	t.Setenv("TEST_XTWIN_KEY", "wrong-key")
	_, err = execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "Hi"})
	if err == nil || strings.Contains(err.Error(), "sk-secret1234567890") {
		t.Fatalf("expected redacted 401 error, got %v", err)
	}
}

func TestCLIExecutor(t *testing.T) {
	cfg := &config.Config{
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"/bin/sh", "-c", "read line; printf 'cli:%s' \"$line\""},
			Timeout: "5s",
		},
	}
	execImpl := NewCLIExecutor(cfg)
	res, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{
		RequestID:      "req-cli",
		AgentName:      "assistant",
		RenderedPrompt: "ping",
	})
	if err != nil {
		t.Fatalf("CLI Execute failed: %v", err)
	}
	if res.Output != "cli:ping" {
		t.Fatalf("unexpected CLI output: %q", res.Output)
	}
}

type mockToolProvider struct{}

func (mockToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return []sdk.ToolDefinition{
		{
			Server:        "notes",
			Name:          "get_weather",
			QualifiedName: "notes__get_weather",
			Description:   "Get weather",
			InputSchema:   map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		},
	}, nil
}

func (mockToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	return sdk.ToolCallResult{Content: qualifiedName + ":" + argsJSON}, nil
}

func (mockToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (mockToolProvider) Close() error                                { return nil }

func TestOpenAIExecutorMultiTurnToolCalling(t *testing.T) {
	round := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		var req chatCompletionReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "notes__get_weather" {
				t.Errorf("expected tool spec on round 1, got %#v", req.Tools)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "call-1",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "tc-1",
									"type": "function",
									"function": map[string]any{
										"name":      "notes__get_weather",
										"arguments": `{"city":"Hangzhou"}`,
									},
								},
							},
						},
					},
				},
				"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10, "total_tokens": 60},
			})
			return
		}
		// Round 2: verify tool response message was appended.
		lastMsg := req.Messages[len(req.Messages)-1]
		if lastMsg.Role != "tool" || !strings.Contains(lastMsg.Content, "Hangzhou") {
			t.Errorf("expected tool message in round 2, got %#v", lastMsg)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "call-2",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Grounded answer for Hangzhou"}},
			},
			"usage": map[string]any{"prompt_tokens": 80, "completion_tokens": 15, "total_tokens": 95},
		})
	}))
	defer srv.Close()

	cfg := &config.Config{
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Timeout: "5s",
		},
	}
	ex := NewOpenAIExecutorWithTools(cfg, mockToolProvider{})
	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		RequestID:      "req-tools-1",
		AgentName:      "assistant",
		RenderedPrompt: "What is the weather?",
	})
	if err != nil {
		t.Fatalf("multi-turn Execute failed: %v", err)
	}
	if res.Output != "Grounded answer for Hangzhou" {
		t.Fatalf("unexpected final output: %q", res.Output)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 155 || res.Metadata["tool_calls_count"] != "1" {
		t.Fatalf("expected aggregated usage 155 & tool_calls_count=1, got usage=%#v meta=%#v", res.Usage, res.Metadata)
	}
}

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

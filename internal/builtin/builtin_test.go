package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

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
		WorkspaceRoot: t.TempDir(),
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

func TestStripThinkBlocks(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "empty string",
			raw:  "",
			want: "",
		},
		{
			name: "whitespace only",
			raw:  "  \n\t  ",
			want: "",
		},
		{
			name: "plain text without tags",
			raw:  "  Plain answer with spaces. \n",
			want: "Plain answer with spaces.",
		},
		{
			name: "non-think tags preserved",
			raw:  "<thinking>keep reasoning</thinking> and <angle>tag</angle> and <thinker>ok</thinker>",
			want: "<thinking>keep reasoning</thinking> and <angle>tag</angle> and <thinker>ok</thinker>",
		},
		{
			name: "single paired think block",
			raw:  "<think>internal step</think>Final answer",
			want: "Final answer",
		},
		{
			name: "multiple paired think blocks",
			raw:  "<think>first</think>Hello <think>second</think>world",
			want: "Hello world",
		},
		{
			name: "multiline case-insensitive think block",
			raw:  "  \n<THINK>\nline 1\nline 2\n</Think>\n\nFinal reply\n  ",
			want: "Final reply",
		},
		{
			name: "tag with trailing whitespace before bracket",
			raw:  "<think\t >secret</THINK >Visible",
			want: "Visible",
		},
		{
			name: "nested think blocks",
			raw:  "<think>outer <think>inner</think> outer</think>\nFinal",
			want: "Final",
		},
		{
			name: "unclosed trailing think block",
			raw:  "Partial answer\n<think>incomplete reasoning tail",
			want: "Partial answer",
		},
		{
			name: "unclosed think tag at eof without closing angle",
			raw:  "Answer ready<think",
			want: "Answer ready",
		},
		{
			name: "think-only content returns empty string",
			raw:  "  <think>\nonly internal thoughts\n</think>  \n",
			want: "",
		},
		{
			name: "unclosed think-only content returns empty string",
			raw:  "  <think>no end ever",
			want: "",
		},
		{
			name: "orphan closing tag preserved safely",
			raw:  "Before </think> After",
			want: "Before </think> After",
		},
		{
			name: "orphan closing tag followed by real think block",
			raw:  "Keep </think> and <think>hide</think>keep",
			want: "Keep </think> and keep",
		},
		{
			name: "cjk and utf8 content around think blocks",
			raw:  "<think>分析问题中…</think>\n结论：已完成。",
			want: "结论：已完成。",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StripThinkBlocks(tc.raw)
			if got != tc.want {
				t.Fatalf("StripThinkBlocks(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestOpenAIExecutorThinkTagsSingleTurn(t *testing.T) {
	const rawReply = "<think>\nreasoning step 1\n</think>\n\nClean answer"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-think-1",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": rawReply}},
			},
		})
	}))
	defer srv.Close()

	boolPtr := func(v bool) *bool { return &v }
	tests := []struct {
		name           string
		stripThinkTags *bool
		want           string
	}{
		{
			name:           "nil defaults to stripping think tags",
			stripThinkTags: nil,
			want:           "Clean answer",
		},
		{
			name:           "explicit true strips think tags",
			stripThinkTags: boolPtr(true),
			want:           "Clean answer",
		},
		{
			name:           "explicit false preserves think tags verbatim",
			stripThinkTags: boolPtr(false),
			want:           rawReply,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Executor: config.ExecutorConfig{
					Type:           "openai",
					Model:          "deepseek-r1",
					BaseURL:        srv.URL,
					Timeout:        "5s",
					StripThinkTags: tc.stripThinkTags,
				},
			}
			ex := NewOpenAIExecutor(cfg)
			res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:      "req-think",
				AgentName:      "assistant",
				RenderedPrompt: "Explain",
			})
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}
			if res.Output != tc.want {
				t.Fatalf("Output = %q, want %q", res.Output, tc.want)
			}
		})
	}
}

func TestOpenAIExecutorThinkTagsMultiTurnToolCalling(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	tests := []struct {
		name               string
		stripThinkTags     *bool
		wantRound2Contains string
		wantRound2Omits    string
		wantFinalOutput    string
	}{
		{
			name:               "default strips think tags across tool rounds and final output",
			stripThinkTags:     nil,
			wantRound2Contains: "Checking weather",
			wantRound2Omits:    "<think>",
			wantFinalOutput:    "Sunny in Hangzhou",
		},
		{
			name:               "explicit false preserves think tags across tool rounds and final output",
			stripThinkTags:     boolPtr(false),
			wantRound2Contains: "<think>need weather</think>\nChecking weather",
			wantFinalOutput:    "<think>final thought</think>\nSunny in Hangzhou",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			round := 0
			var seenRound1Assistant string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				round++
				var req chatCompletionReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if round == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "call-think-1",
						"choices": []map[string]any{
							{
								"message": map[string]any{
									"role":    "assistant",
									"content": "<think>need weather</think>\nChecking weather",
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
					})
					return
				}
				for _, m := range req.Messages {
					if m.Role == "assistant" {
						seenRound1Assistant = m.Content
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "call-think-2",
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"role":    "assistant",
								"content": "<think>final thought</think>\nSunny in Hangzhou",
							},
						},
					},
				})
			}))
			defer srv.Close()

			cfg := &config.Config{
				Executor: config.ExecutorConfig{
					Type:           "openai",
					Model:          "deepseek-r1",
					BaseURL:        srv.URL,
					Timeout:        "5s",
					StripThinkTags: tc.stripThinkTags,
				},
			}
			ex := NewOpenAIExecutorWithTools(cfg, mockToolProvider{})
			res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:      "req-think-tools",
				AgentName:      "assistant",
				RenderedPrompt: "Weather?",
			})
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}
			if !strings.Contains(seenRound1Assistant, tc.wantRound2Contains) {
				t.Fatalf("round 2 assistant message = %q, expected to contain %q", seenRound1Assistant, tc.wantRound2Contains)
			}
			if tc.wantRound2Omits != "" && strings.Contains(seenRound1Assistant, tc.wantRound2Omits) {
				t.Fatalf("round 2 assistant message = %q, expected NOT to contain %q", seenRound1Assistant, tc.wantRound2Omits)
			}
			if res.Output != tc.wantFinalOutput {
				t.Fatalf("final Output = %q, want %q", res.Output, tc.wantFinalOutput)
			}
		})
	}
}

type staticToolProvider struct {
	output string
}

func (s staticToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return []sdk.ToolDefinition{
		{
			Server:        "kb",
			Name:          "read",
			QualifiedName: "kb__read",
			Description:   "Read note",
			InputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}, nil
}

func (s staticToolProvider) CallTool(_ context.Context, _, _ string) (sdk.ToolCallResult, error) {
	return sdk.ToolCallResult{Content: s.output}, nil
}

func (s staticToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (s staticToolProvider) Close() error                                { return nil }

func TestOpenAIExecutorToolOutputUTF8SafeTruncation(t *testing.T) {
	for _, pad := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("cjk_pad_%d", pad), func(t *testing.T) {
			round := 0
			var capturedToolContent string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				round++
				var req chatCompletionReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if round == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "call-utf8-1",
						"choices": []map[string]any{
							{
								"message": map[string]any{
									"role": "assistant",
									"tool_calls": []map[string]any{
										{
											"id":   "tc-utf8",
											"type": "function",
											"function": map[string]any{
												"name":      "kb__read",
												"arguments": `{}`,
											},
										},
									},
								},
							},
						},
					})
					return
				}
				if len(req.Messages) > 0 {
					capturedToolContent = req.Messages[len(req.Messages)-1].Content
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "call-utf8-2",
					"choices": []map[string]any{
						{"message": map[string]any{"role": "assistant", "content": "done"}},
					},
				})
			}))
			defer srv.Close()

			payload := strings.Repeat("a", pad) + strings.Repeat("中", 6000)
			cfg := &config.Config{
				Executor: config.ExecutorConfig{
					Type:    "openai",
					Model:   "gpt-4o-mini",
					BaseURL: srv.URL,
					Timeout: "5s",
				},
			}
			ex := NewOpenAIExecutorWithTools(cfg, staticToolProvider{output: payload})
			res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:      "req-utf8",
				AgentName:      "assistant",
				RenderedPrompt: "Read note",
			})
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}
			if res.Output != "done" {
				t.Fatalf("unexpected Output %q", res.Output)
			}
			if !utf8.ValidString(capturedToolContent) {
				t.Fatalf("captured round-2 tool content is not valid UTF-8")
			}
			if strings.Contains(capturedToolContent, "\ufffd") {
				t.Fatalf("captured round-2 tool content contains U+FFFD replacement char")
			}
			if !strings.HasSuffix(capturedToolContent, "\n...[truncated]") {
				t.Fatalf("expected truncated suffix on round-2 tool content, got tail=%q", capturedToolContent[max(0, len(capturedToolContent)-32):])
			}
			prefix := strings.TrimSuffix(capturedToolContent, "\n...[truncated]")
			if len(prefix) > maxToolOutputLen {
				t.Fatalf("expected truncated prefix len <= %d, got %d", maxToolOutputLen, len(prefix))
			}
		})
	}

	// Verify 4-byte emoji boundary and HTTP error snippet helper.
	emojiOut := truncateUTF8Bytes(strings.Repeat("🚀", 5), 6, "...")
	if !utf8.ValidString(emojiOut) || strings.Contains(emojiOut, "\ufffd") || emojiOut != "🚀..." {
		t.Fatalf("unexpected 4-byte emoji truncation: %q", emojiOut)
	}
	errBody := strings.Repeat("错", 100)
	mapped := mapUpstreamHTTPError(http.StatusInternalServerError, "http://127.0.0.1", errBody)
	if !utf8.ValidString(mapped.Error()) || strings.Contains(mapped.Error(), "\ufffd") {
		t.Fatalf("mapUpstreamHTTPError produced invalid UTF-8: %q", mapped.Error())
	}
}

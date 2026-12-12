package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func writeSSEChunk(w http.ResponseWriter, flusher http.Flusher, payload any) {
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if flusher != nil {
		flusher.Flush()
	}
}

func TestStreamThinkFilterChunkedAndUnclosed(t *testing.T) {
	chunks := []string{
		"<th",
		"ink>internal ",
		"nested <THINK>deep</think> secret</thi",
		"nk>\nVisible ",
		"and <thinking>kept</thinking>",
		" 1 < 2",
		"<think>unclosed tail never closed",
	}
	f := newStreamThinkFilter(true)
	var out strings.Builder
	for _, ch := range chunks {
		out.WriteString(f.Feed(ch))
	}
	out.WriteString(f.Flush())

	got := strings.TrimSpace(out.String())
	want := "Visible and <thinking>kept</thinking> 1 < 2"
	if got != want {
		t.Fatalf("streamThinkFilter output = %q, want %q", got, want)
	}

	// Trailing unclosed "<think" at EOF without '>' must also be dropped.
	f2 := newStreamThinkFilter(true)
	var out2 strings.Builder
	out2.WriteString(f2.Feed("Answer ready"))
	out2.WriteString(f2.Feed("<thi"))
	out2.WriteString(f2.Feed("nk"))
	out2.WriteString(f2.Flush())
	if got2 := strings.TrimSpace(out2.String()); got2 != "Answer ready" {
		t.Fatalf("streamThinkFilter trailing <think = %q, want %q", got2, "Answer ready")
	}
}

func TestOpenAIExecutorSSEStreamingThrottledAndThinkSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !req.Stream || req.StreamOptions == nil || !req.StreamOptions.IncludeUsage {
			t.Errorf("expected stream=true with include_usage=true, got %+v", req)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)

		parts := []string{
			"<th",
			"ink>secret reasoning step 1 ",
			"secret reasoning step 2</thi",
			"nk>\n\n",
			"Hello ",
			"world ",
			"from ",
			"chunk 4 ",
			"chunk 5 ",
			"chunk 6 ",
			"chunk 7 ",
			"chunk 8 ",
			"chunk 9 ",
			"chunk 10",
			"<think>unclosed secret leak",
		}
		for i, p := range parts {
			delta := map[string]any{"content": p}
			if i == 0 {
				delta["role"] = "assistant"
			}
			writeSSEChunk(w, fl, map[string]any{
				"id": "chatcmpl-sse-1",
				"choices": []map[string]any{
					{"index": 0, "delta": delta},
				},
			})
		}
		writeSSEChunk(w, fl, map[string]any{
			"id":      "chatcmpl-sse-1",
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":         42,
				"completion_tokens":     18,
				"total_tokens":          60,
				"prompt_tokens_details": map[string]any{"cached_tokens": 12},
			},
		})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer srv.Close()

	ex := NewOpenAIExecutor(&config.Config{
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "deepseek-r1",
			BaseURL: srv.URL,
			Timeout: "5s",
		},
	})
	ex.streamThrottle = 500 * time.Millisecond

	var (
		mu       sync.Mutex
		progress []string
	)
	ctx := sdk.WithProgressFunc(context.Background(), func(status string) {
		mu.Lock()
		progress = append(progress, status)
		mu.Unlock()
	})

	res, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-sse-1",
		AgentName:      "assistant",
		RenderedPrompt: "Say hello",
	})
	if err != nil {
		t.Fatalf("SSE Execute failed: %v", err)
	}
	wantOut := "Hello world from chunk 4 chunk 5 chunk 6 chunk 7 chunk 8 chunk 9 chunk 10"
	if res.Output != wantOut {
		t.Fatalf("Output = %q, want %q", res.Output, wantOut)
	}
	if res.ExternalID != "chatcmpl-sse-1" {
		t.Fatalf("ExternalID = %q, want chatcmpl-sse-1", res.ExternalID)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 42 || res.Usage.CompletionTokens != 18 || res.Usage.CacheReadTokens != 12 || res.Usage.TotalTokens != 60 {
		t.Fatalf("unexpected SSE usage: %#v", res.Usage)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(progress) == 0 || len(progress) > 3 {
		t.Fatalf("expected throttled progress updates (1..3), got %d: %#v", len(progress), progress)
	}
	for _, p := range progress {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "secret") || strings.Contains(lower, "<think") {
			t.Fatalf("think content leaked into ReportProgress: %q", p)
		}
	}
	if progress[len(progress)-1] != wantOut {
		t.Fatalf("expected final progress %q, got %q", wantOut, progress[len(progress)-1])
	}
}

func TestOpenAIExecutorSSEMultiTurnToolCallingAndProgress(t *testing.T) {
	round := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round++
		var req chatCompletionReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode round %d: %v", round, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)

		if round == 1 {
			writeSSEChunk(w, fl, map[string]any{
				"id": "chatcmpl-tool-r1",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"role":    "assistant",
						"content": "<think>planning tool call</think>",
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "tc-sse-1",
							"type":  "function",
							"function": map[string]any{
								"name":      "notes__get_weather",
								"arguments": "",
							},
						}},
					},
				}},
			})
			writeSSEChunk(w, fl, map[string]any{
				"id": "chatcmpl-tool-r1",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"function": map[string]any{
								"arguments": `{"city":`,
							},
						}},
					},
				}},
			})
			writeSSEChunk(w, fl, map[string]any{
				"id": "chatcmpl-tool-r1",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"function": map[string]any{
								"arguments": `"Hangzhou"}`,
							},
						}},
					},
				}},
			})
			writeSSEChunk(w, fl, map[string]any{
				"id":      "chatcmpl-tool-r1",
				"choices": []any{},
				"usage": map[string]any{
					"prompt_tokens":     50,
					"completion_tokens": 12,
					"total_tokens":      62,
				},
			})
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		// Verify tool output message reached round 2.
		lastMsg := req.Messages[len(req.Messages)-1]
		if lastMsg.Role != "tool" || !strings.Contains(lastMsg.Content, "Hangzhou") {
			t.Errorf("expected tool result in round 2, got %+v", lastMsg)
		}

		writeSSEChunk(w, fl, map[string]any{
			"id": "chatcmpl-tool-r2",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{
					"role":    "assistant",
					"content": "<think>summarizing weather<think>nested</think>",
				},
			}},
		})
		writeSSEChunk(w, fl, map[string]any{
			"id": "chatcmpl-tool-r2",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{
					"content": "</think>Weather in Hangzhou is sunny.<think>unclosed",
				},
			}},
		})
		writeSSEChunk(w, fl, map[string]any{
			"id":      "chatcmpl-tool-r2",
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     85,
				"completion_tokens": 15,
				"total_tokens":      100,
			},
		})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ex := NewOpenAIExecutorWithTools(&config.Config{
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Timeout: "5s",
		},
	}, mockToolProvider{})

	var (
		mu       sync.Mutex
		progress []string
	)
	ctx := sdk.WithProgressFunc(context.Background(), func(status string) {
		mu.Lock()
		progress = append(progress, status)
		mu.Unlock()
	})

	res, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-sse-tools",
		AgentName:      "assistant",
		RenderedPrompt: "Weather in Hangzhou?",
	})
	if err != nil {
		t.Fatalf("SSE multi-turn Execute failed: %v", err)
	}
	if res.Output != "Weather in Hangzhou is sunny." {
		t.Fatalf("Output = %q, want %q", res.Output, "Weather in Hangzhou is sunny.")
	}
	if res.Usage == nil || res.Usage.TotalTokens != 162 || res.Usage.PromptTokens != 135 || res.Usage.CompletionTokens != 27 {
		t.Fatalf("unexpected aggregated SSE usage: %#v", res.Usage)
	}
	if res.Metadata["tool_calls_count"] != "1" || res.Metadata["tools_used"] != "notes__get_weather" {
		t.Fatalf("unexpected tool metadata: %#v", res.Metadata)
	}

	mu.Lock()
	defer mu.Unlock()
	sawToolProgress := false
	sawAnswerProgress := false
	for _, p := range progress {
		if strings.Contains(p, "Round 1") && strings.Contains(p, "notes__get_weather") {
			sawToolProgress = true
		}
		if strings.Contains(p, "Weather in Hangzhou is sunny.") {
			sawAnswerProgress = true
		}
		if strings.Contains(p, "planning tool call") || strings.Contains(p, "summarizing weather") || strings.Contains(p, "unclosed") {
			t.Fatalf("think block leaked into progress: %q", p)
		}
	}
	if !sawToolProgress || !sawAnswerProgress {
		t.Fatalf("expected tool round and final answer progress updates, got %#v", progress)
	}
}

func TestOpenAIExecutorSSEFallbacksAndErrorHandling(t *testing.T) {
	t.Run("ambiguous content-type with JSON body falls back cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(`  {"id":"cmpl-json-fb","choices":[{"message":{"role":"assistant","content":"json fallback ok"}}]} `))
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		})
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res.Output != "json fallback ok" {
			t.Fatalf("expected JSON fallback success, got res=%#v err=%v", res, err)
		}
	})

	t.Run("HTTP 400 rejecting stream_options retries SSE without stream_options", func(t *testing.T) {
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			if attempts == 1 {
				if req.StreamOptions == nil {
					t.Errorf("expected stream_options on first attempt")
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"Extra inputs are not permitted: stream_options"}}`))
				return
			}
			if req.StreamOptions != nil || !req.Stream {
				t.Errorf("expected retry with stream=true and stream_options=nil, got %+v", req)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			// Also omit [DONE] and omit usage frame to test graceful EOF handling.
			writeSSEChunk(w, nil, map[string]any{
				"id":      "cmpl-no-usage",
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": "sse without usage"}}},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		})
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res.Output != "sse without usage" || attempts != 2 {
			t.Fatalf("expected SSE retry success without usage, got attempts=%d res=%#v err=%v", attempts, res, err)
		}
	})

	t.Run("HTTP 400 rejecting stream falls back to non-streaming JSON", func(t *testing.T) {
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Stream {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"stream parameter is unsupported for this model"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-nonstream-fb",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "non-stream ok"}}},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "o1-preview", BaseURL: srv.URL, Timeout: "5s"},
		})
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res.Output != "non-stream ok" || attempts != 2 {
			t.Fatalf("expected non-stream fallback success, got attempts=%d res=%#v err=%v", attempts, res, err)
		}
	})

	t.Run("explicit stream=false disables streaming and updates Capabilities", func(t *testing.T) {
		f := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Stream {
				t.Errorf("expected stream=false when config disables streaming")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-optout",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "opt-out ok"}}},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s", Stream: &f},
		})
		if ex.Capabilities().SupportsStreaming {
			t.Fatal("expected SupportsStreaming=false when stream=false")
		}
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res.Output != "opt-out ok" {
			t.Fatalf("expected opt-out JSON success, got res=%#v err=%v", res, err)
		}
	})

	t.Run("SSE inline error frame redacts secrets", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEChunk(w, nil, map[string]any{
				"error": map[string]any{"message": "bad token sk-secret1234567890"},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		})
		_, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err == nil || strings.Contains(err.Error(), "sk-secret1234567890") {
			t.Fatalf("expected redacted SSE stream error, got %v", err)
		}
	})

	t.Run("explicit strip_think_tags=false preserves think blocks in SSE streaming", func(t *testing.T) {
		f := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSEChunk(w, nil, map[string]any{
				"id": "cmpl-keep-think",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"role": "assistant", "content": "<think>visible thought</think>Answer"},
				}},
			})
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		ex := NewOpenAIExecutor(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "deepseek-r1", BaseURL: srv.URL, Timeout: "5s", StripThinkTags: &f},
		})
		var progress []string
		ctx := sdk.WithProgressFunc(context.Background(), func(status string) {
			progress = append(progress, status)
		})
		res, err := ex.Execute(ctx, sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if res.Output != "<think>visible thought</think>Answer" {
			t.Fatalf("Output = %q, want think tags preserved", res.Output)
		}
		if len(progress) == 0 || !strings.Contains(progress[0], "<think>visible thought</think>") {
			t.Fatalf("expected think tags preserved in progress when strip_think_tags=false, got %#v", progress)
		}
	})
}

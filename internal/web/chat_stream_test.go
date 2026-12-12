package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type webMockToolProvider struct{}

func (webMockToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return []sdk.ToolDefinition{{
		Server:        "kb",
		Name:          "lookup",
		QualifiedName: "kb__lookup",
		Description:   "Lookup note",
		InputSchema:   map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
	}}, nil
}

func (webMockToolProvider) CallTool(_ context.Context, name, args string) (sdk.ToolCallResult, error) {
	return sdk.ToolCallResult{Content: name + ":" + args}, nil
}

func (webMockToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (webMockToolProvider) Close() error                                { return nil }

func setupOpenAIStreamWebServer(t *testing.T, llmURL string, notifyStore *notifyingServerStore) (*Server, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	const tokenEnv = "XTWIN_TEST_CHAT_STREAM_TOKEN"
	const token = "chat-stream-secret-token"
	t.Setenv(tokenEnv, token)

	cfg := &config.Config{
		Version:       "1",
		Preset:        config.PresetSolo,
		WorkspaceRoot: ws,
		Workspace: config.WorkspaceConfig{
			Name:         "test-web-stream",
			TaskIDPrefix: "W",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {Description: "Helper", RoutePrefix: "/ask"},
		},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: llmURL,
			Timeout: "5s",
		},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutorsWithSessions(cfg, webMockToolProvider{}, st)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	var srvStore ServerStore = st
	if notifyStore != nil {
		notifyStore.ServerStore = st
		srvStore = notifyStore
	}
	srv, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: tokenEnv,
		Config:       cfg,
		Store:        srvStore,
		Host:         host,
		Engine:       eng,
		Tools:        webMockToolProvider{},
	})
	if err != nil {
		t.Fatalf("web.New failed: %v", err)
	}
	return srv, st, token
}

func TestChatSSEStreamingWithOpenAIAndThinkStripping(t *testing.T) {
	round := 0
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		writeFrame := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}
		if round == 1 {
			writeFrame(map[string]any{
				"id": "cmpl-web-r1",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"role":    "assistant",
						"content": "<think>secret web reasoning</think>",
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "tc-web-1",
							"type":  "function",
							"function": map[string]any{
								"name":      "kb__lookup",
								"arguments": `{"q":"status"}`,
							},
						}},
					},
				}},
			})
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		writeFrame(map[string]any{
			"id": "cmpl-web-r2",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{
					"role":    "assistant",
					"content": "Final streamed reply",
				},
			}},
		})
		writeFrame(map[string]any{
			"id":      "cmpl-web-r2",
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25},
		})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	srv, _, token := setupOpenAIStreamWebServer(t, llmSrv.URL, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/chat", strings.NewReader(`{"text":"check status","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/chat SSE failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", ct)
	}

	var (
		progressStatuses []string
		sawResult        bool
		resultReply      string
	)
	scanner := bufio.NewScanner(resp.Body)
	var curEvent string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			switch curEvent {
			case "progress":
				var ev ChatProgressEvent
				if err := json.Unmarshal([]byte(raw), &ev); err != nil {
					t.Fatalf("unmarshal progress frame: %v", err)
				}
				progressStatuses = append(progressStatuses, ev.Status)
			case "result":
				var payload struct {
					OK     bool                `json:"ok"`
					Result kernel.HandleResult `json:"result"`
				}
				if err := json.Unmarshal([]byte(raw), &payload); err != nil {
					t.Fatalf("unmarshal result frame: %v", err)
				}
				sawResult = payload.OK
				resultReply = payload.Result.Reply
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE response: %v", err)
	}
	if !sawResult || resultReply != "Final streamed reply" {
		t.Fatalf("expected final streamed reply, got sawResult=%v reply=%q", sawResult, resultReply)
	}
	joined := strings.Join(progressStatuses, "\n")
	if strings.Contains(joined, "secret web reasoning") {
		t.Fatalf("leaked think block into SSE progress: %q", joined)
	}
	if !strings.Contains(joined, "kb__lookup") || !strings.Contains(joined, "Final streamed reply") {
		t.Fatalf("expected tool round & streamed reply in progress frames, got %#v", progressStatuses)
	}
}

func TestChatProgressBroadcastToEventsHub(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b, _ := json.Marshal(map[string]any{
			"id": "cmpl-hub-1",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"role": "assistant", "content": "Hub live progress"},
			}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	defer llmSrv.Close()

	notifyStore := &notifyingServerStore{
		events:  make(chan store.ChangeNotification, 4),
		started: make(chan struct{}),
	}
	srv, _, token := setupOpenAIStreamWebServer(t, llmSrv.URL, notifyStore)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		wg        sync.WaitGroup
		streamRec = httptest.NewRecorder()
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/events/stream", nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token)
		srv.Handler().ServeHTTP(streamRec, r)
	}()

	select {
	case <-notifyStore.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for eventsHub listener")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.eventsHub.mu.Lock()
		nProg := len(srv.eventsHub.progressSubs)
		srv.eventsHub.mu.Unlock()
		if nProg == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Standard JSON POST /api/chat still broadcasts chat_progress to eventsHub subscribers.
	chatReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/chat", bytes.NewReader([]byte(`{"text":"hello hub"}`)))
	chatReq.Header.Set("Authorization", "Bearer "+token)
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/chat, got %d body=%s", chatRec.Code, chatRec.Body.String())
	}

	close(notifyStore.events)
	wg.Wait()

	body := streamRec.Body.String()
	if !strings.Contains(body, "event: chat_progress") || !strings.Contains(body, "Hub live progress") {
		t.Fatalf("expected chat_progress frame on /api/v1/events/stream, got: %s", body)
	}
}

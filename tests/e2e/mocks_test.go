//go:build e2e

package e2e_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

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

type openAIChatMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIChatRequest struct {
	Model    string              `json:"model"`
	Messages []openAIChatMessage `json:"messages"`
	Tools    []openAIToolSpec    `json:"tools,omitempty"`
	Headers  http.Header         `json:"-"`
}

type openAIChatChoice struct {
	Message openAIChatMessage `json:"message"`
}

type openAICachedTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

type openAIUsage struct {
	PromptTokens        int                       `json:"prompt_tokens,omitempty"`
	CompletionTokens    int                       `json:"completion_tokens,omitempty"`
	TotalTokens         int                       `json:"total_tokens,omitempty"`
	PromptTokensDetails openAICachedTokensDetails `json:"prompt_tokens_details,omitempty"`
}

type openAIChatResponse struct {
	ID      string             `json:"id"`
	Choices []openAIChatChoice `json:"choices"`
	Usage   openAIUsage        `json:"usage,omitempty"`
}

type mockOpenAIServer struct {
	Server   *httptest.Server
	URL      string
	mu       sync.Mutex
	requests []openAIChatRequest
	status   int
	delay    time.Duration
}

func (m *mockOpenAIServer) setStatus(code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = code
}

func (m *mockOpenAIServer) setDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delay = d
}

func (m *mockOpenAIServer) Requests() []openAIChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]openAIChatRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func newMockOpenAIServer(t *testing.T, handler func(req openAIChatRequest) openAIChatResponse) *mockOpenAIServer {
	t.Helper()
	mock := &mockOpenAIServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = r.Body.Close()

		var req openAIChatRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.Headers = r.Header.Clone()

		mock.mu.Lock()
		mock.requests = append(mock.requests, req)
		status := mock.status
		delay := mock.delay
		mock.mu.Unlock()

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if status >= http.StatusBadRequest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": fmt.Sprintf("mock openai error %d", status),
					"type":    "mock_error",
				},
			})
			return
		}

		resp := openAIChatResponse{
			ID: "chatcmpl-e2e-1",
			Choices: []openAIChatChoice{
				{Message: openAIChatMessage{Role: "assistant", Content: "ok"}},
			},
			Usage: openAIUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		}
		if handler != nil {
			resp = handler(req)
		}
		if resp.ID == "" {
			resp.ID = "chatcmpl-e2e"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	mock.Server = srv
	mock.URL = srv.URL
	return mock
}

type mockEmbeddingServer struct {
	Server   *httptest.Server
	URL      string
	mu       sync.Mutex
	requests [][]string
}

func (m *mockEmbeddingServer) Requests() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]string, len(m.requests))
	copy(out, m.requests)
	return out
}

func newMockEmbeddingServer(t *testing.T, handler func(input []string) (status int, vecs [][]float32, delay time.Duration)) *mockEmbeddingServer {
	t.Helper()
	mock := &mockEmbeddingServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/v1/embeddings" && r.URL.Path != "/embeddings") {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = r.Body.Close()

		var body struct {
			Model string          `json:"model"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		var inputs []string
		if len(body.Input) > 0 {
			var single string
			if err := json.Unmarshal(body.Input, &single); err == nil {
				inputs = []string{single}
			} else {
				_ = json.Unmarshal(body.Input, &inputs)
			}
		}

		mock.mu.Lock()
		mock.requests = append(mock.requests, inputs)
		mock.mu.Unlock()

		status := http.StatusOK
		var vecs [][]float32
		var delay time.Duration
		if handler != nil {
			status, vecs, delay = handler(inputs)
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if status == 0 {
			status = http.StatusOK
		}
		if status >= http.StatusBadRequest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": fmt.Sprintf("mock embedding error %d", status)})
			return
		}

		type embItem struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		data := make([]embItem, 0, len(inputs))
		for i := range inputs {
			var vec []float32
			if i < len(vecs) {
				vec = vecs[i]
			} else {
				vec = []float32{0.1, 0.2, 0.3, 0.4}
			}
			data = append(data, embItem{Embedding: vec, Index: i})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": body.Model,
			"data":  data,
		})
	}))
	t.Cleanup(srv.Close)
	mock.Server = srv
	mock.URL = srv.URL
	return mock
}

type gitLabMRRecord struct {
	IID             int            `json:"iid"`
	Title           string         `json:"title"`
	Description     string         `json:"description"`
	SourceBranch    string         `json:"source_branch"`
	TargetBranch    string         `json:"target_branch"`
	Draft           bool           `json:"draft"`
	State           string         `json:"state"`
	WebURL          string         `json:"web_url"`
	MergedAt        string         `json:"merged_at,omitempty"`
	MergeCommitSHA  string         `json:"merge_commit_sha,omitempty"`
	SquashCommitSHA string         `json:"squash_commit_sha,omitempty"`
	UpdatedAt       string         `json:"updated_at"`
	ProjectPath     string         `json:"project_path"`
	Raw             map[string]any `json:"-"`
}

type gitLabNoteRecord struct {
	ID        int    `json:"id"`
	Body      string `json:"body"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
}

type mockGitLabServer struct {
	Server        *httptest.Server
	URL           string
	mu            sync.Mutex
	expectedToken string
	nextIID       int
	mrs           []gitLabMRRecord
	notes         map[int][]gitLabNoteRecord
}

func (m *mockGitLabServer) CreatedMRs() []gitLabMRRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]gitLabMRRecord, len(m.mrs))
	copy(out, m.mrs)
	return out
}

func newMockGitLabServer(t *testing.T) *mockGitLabServer {
	t.Helper()
	mock := &mockGitLabServer{
		nextIID: 1,
		notes:   make(map[int][]gitLabNoteRecord),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get("PRIVATE-TOKEN"))
		if token == "" || (mock.expectedToken != "" && token != mock.expectedToken) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "401 Unauthorized"})
			return
		}

		rawTarget := r.RequestURI
		if rawTarget == "" {
			rawTarget = r.URL.EscapedPath()
		} else if qIdx := strings.IndexByte(rawTarget, '?'); qIdx >= 0 {
			rawTarget = rawTarget[:qIdx]
		}
		trimmed := strings.TrimPrefix(rawTarget, "/api/v4")
		if !strings.HasPrefix(trimmed, "/projects/") {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(trimmed, "/projects/")
		projEscaped, tail, ok := strings.Cut(rest, "/merge_requests")
		if !ok || projEscaped == "" || strings.Contains(projEscaped, "/") {
			http.NotFound(w, r)
			return
		}
		projPath, err := url.PathUnescape(projEscaped)
		if err != nil || projPath == "" {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case tail == "" || tail == "/":
			switch r.Method {
			case http.MethodGet:
				stateFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("state")))
				mock.mu.Lock()
				items := make([]gitLabMRRecord, 0, len(mock.mrs))
				for _, mr := range mock.mrs {
					if mr.ProjectPath != projPath {
						continue
					}
					if stateFilter != "" && stateFilter != "all" && strings.ToLower(mr.State) != stateFilter {
						continue
					}
					items = append(items, mr)
				}
				mock.mu.Unlock()
				_ = json.NewEncoder(w).Encode(items)
			case http.MethodPost:
				raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				_ = r.Body.Close()

				var rawMap map[string]any
				if err := json.Unmarshal(raw, &rawMap); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				var reqPayload struct {
					Title        string `json:"title"`
					Description  string `json:"description"`
					SourceBranch string `json:"source_branch"`
					TargetBranch string `json:"target_branch"`
					Draft        bool   `json:"draft"`
				}
				_ = json.Unmarshal(raw, &reqPayload)

				scheme := "http"
				if r.TLS != nil {
					scheme = "https"
				}
				baseURL := scheme + "://" + r.Host

				mock.mu.Lock()
				iid := mock.nextIID
				mock.nextIID++
				rec := gitLabMRRecord{
					IID:          iid,
					Title:        reqPayload.Title,
					Description:  reqPayload.Description,
					SourceBranch: reqPayload.SourceBranch,
					TargetBranch: reqPayload.TargetBranch,
					Draft:        reqPayload.Draft,
					State:        "opened",
					WebURL:       fmt.Sprintf("%s/%s/-/merge_requests/%d", baseURL, projPath, iid),
					UpdatedAt:    time.Now().UTC().Format(time.RFC3339),
					ProjectPath:  projPath,
					Raw:          rawMap,
				}
				mock.mrs = append(mock.mrs, rec)
				mock.mu.Unlock()

				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(rec)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		case strings.HasSuffix(tail, "/notes"):
			iidStr := strings.Trim(strings.TrimSuffix(tail, "/notes"), "/")
			iid, err := strconv.Atoi(iidStr)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			switch r.Method {
			case http.MethodGet:
				mock.mu.Lock()
				list := append([]gitLabNoteRecord(nil), mock.notes[iid]...)
				mock.mu.Unlock()
				type apiNote struct {
					ID        int            `json:"id"`
					Body      string         `json:"body"`
					CreatedAt string         `json:"created_at"`
					Author    map[string]any `json:"author"`
				}
				out := make([]apiNote, 0, len(list))
				for _, n := range list {
					out = append(out, apiNote{
						ID:        n.ID,
						Body:      n.Body,
						CreatedAt: n.CreatedAt,
						Author:    map[string]any{"username": n.Author, "name": n.Author},
					})
				}
				_ = json.NewEncoder(w).Encode(out)
			case http.MethodPost:
				var body struct {
					Body string `json:"body"`
				}
				_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
				_ = r.Body.Close()
				mock.mu.Lock()
				note := gitLabNoteRecord{
					ID:        len(mock.notes[iid]) + 1,
					Body:      body.Body,
					Author:    "e2e-bot",
					CreatedAt: time.Now().UTC().Format(time.RFC3339),
				}
				mock.notes[iid] = append(mock.notes[iid], note)
				mock.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(note)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		default:
			iidStr := strings.Trim(tail, "/")
			iid, err := strconv.Atoi(iidStr)
			if err != nil || r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			mock.mu.Lock()
			var found *gitLabMRRecord
			for i := range mock.mrs {
				if mock.mrs[i].ProjectPath == projPath && mock.mrs[i].IID == iid {
					cp := mock.mrs[i]
					found = &cp
					break
				}
			}
			mock.mu.Unlock()
			if found == nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "404 Not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(found)
		}
	}))
	t.Cleanup(srv.Close)
	mock.Server = srv
	mock.URL = srv.URL
	return mock
}

type webhookRecordedReq struct {
	RequestID string
	Payload   map[string]any
}

type mockWebhookServer struct {
	Server   *httptest.Server
	URL      string
	HookURL  string
	mu       sync.Mutex
	requests []webhookRecordedReq
}

func (m *mockWebhookServer) Requests() []webhookRecordedReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]webhookRecordedReq, len(m.requests))
	copy(out, m.requests)
	return out
}

func newMockWebhookHookServer(t *testing.T, handler func(payload map[string]any, reqID string) map[string]any) *mockWebhookServer {
	t.Helper()
	mock := &mockWebhookServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/hook":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = r.Body.Close()

			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reqID := r.Header.Get("X-Request-Id")

			mock.mu.Lock()
			mock.requests = append(mock.requests, webhookRecordedReq{
				RequestID: reqID,
				Payload:   payload,
			})
			mock.mu.Unlock()

			resp := map[string]any{"allow": true}
			if handler != nil {
				resp = handler(payload, reqID)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	mock.Server = srv
	mock.URL = srv.URL
	mock.HookURL = srv.URL + "/hook"
	return mock
}

type fakeDWSOpts struct {
	CaptureFile       string
	AuthAuthenticated *bool
	Events            []string
	EventDelay        string
}

func writeFakeDWSScript(t *testing.T, opts fakeDWSOpts) string {
	t.Helper()
	captureFile := opts.CaptureFile
	if captureFile == "" {
		captureFile = filepath.Join(t.TempDir(), "dws-capture.log")
	}
	authenticated := true
	if opts.AuthAuthenticated != nil {
		authenticated = *opts.AuthAuthenticated
	}

	var eventsBlock strings.Builder
	for i, ev := range opts.Events {
		if i > 0 && strings.TrimSpace(opts.EventDelay) != "" {
			eventsBlock.WriteString("sleep ")
			eventsBlock.WriteString(shellQuote(strings.TrimSpace(opts.EventDelay)))
			eventsBlock.WriteString("\n")
		}
		eventsBlock.WriteString("printf '%s\\n' ")
		eventsBlock.WriteString(shellQuote(ev))
		eventsBlock.WriteString("\n")
	}

	script := fmt.Sprintf(`#!/bin/sh
set -eu
CAPTURE=%s
STDIN_IS_PIPE=false
if [ -p /dev/fd/0 ]; then
  STDIN_IS_PIPE=true
fi
printf 'CMD=%%s|DWS_DISABLE_KEYCHAIN=%%s|STDIN_IS_PIPE=%%s\n' "$*" "${DWS_DISABLE_KEYCHAIN:-}" "$STDIN_IS_PIPE" >> "$CAPTURE"

case "${1:-}" in
  auth)
    printf '{"success":true,"authenticated":%t}\n'
    exit 0
    ;;
  event)
    SLEEP_PID=""
    trap 'if [ -n "$SLEEP_PID" ]; then kill "$SLEEP_PID" 2>/dev/null || true; fi; exit 0' TERM INT
    printf '[event] ready fake-dws\n' >&2
    %s
    while true; do
      sleep 1 >/dev/null 2>&1 &
      SLEEP_PID=$!
      wait "$SLEEP_PID" || true
      SLEEP_PID=""
    done
    ;;
  chat)
    printf '{"success":true,"messageId":"fake-msg-1"}\n'
    exit 0
    ;;
  *)
    printf '{"success":false,"error":"unexpected command"}\n'
    exit 1
    ;;
esac
`, shellQuote(captureFile), authenticated, eventsBlock.String())

	binPath := filepath.Join(t.TempDir(), "dws")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake dws script: %v", err)
	}
	if err := os.Chmod(binPath, 0o755); err != nil {
		t.Fatalf("chmod fake dws script: %v", err)
	}
	return binPath
}

func writeFakeStdioHookScript(t *testing.T, decisionJSON string, captureFiles ...string) string {
	t.Helper()
	captureLine := ""
	if len(captureFiles) > 0 && captureFiles[0] != "" {
		captureLine = "printf '%s\\n' \"$LINE\" >> " + shellQuote(captureFiles[0]) + "\n"
	}
	finalScript := "#!/bin/sh\nset -eu\nLINE=\"\"\nIFS= read -r LINE || true\n" + captureLine + "REQ_ID=$(printf '%s' \"$LINE\" | sed -n 's/.*\"id\":\"\\([^\"]*\\)\".*/\\1/p')\nif [ -z \"$REQ_ID\" ]; then\n  REQ_ID=\"1\"\nfi\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"%s\",\"result\":%s}\\n' \"$REQ_ID\" " + shellQuote(decisionJSON) + "\n"

	binPath := filepath.Join(t.TempDir(), "stdio-hook")
	if err := os.WriteFile(binPath, []byte(finalScript), 0o755); err != nil {
		t.Fatalf("write fake stdio hook script: %v", err)
	}
	if err := os.Chmod(binPath, 0o755); err != nil {
		t.Fatalf("chmod fake stdio hook script: %v", err)
	}
	return binPath
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

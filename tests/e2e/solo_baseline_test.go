//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBaselineSolo_5MinQuickstart(t *testing.T) {
	t.Parallel()

	env := newXTwinEnv(t)

	// 1. `xtwin version` emits pure JSON (ok: true, code: 0).
	verRes := env.runCLI(t, "version")
	assertJSONOK(t, verRes)
	if binaryName, _ := verRes.RawJSON["binary"].(string); binaryName != "xtwin" {
		t.Fatalf("expected binary=xtwin, got %v", verRes.RawJSON["binary"])
	}

	// 2. `xtwin init --preset solo` scaffolds expected workspace layout.
	initRes := env.runCLI(t, "init", "--preset", "solo", "--dir", env.wsDir)
	assertJSONOK(t, initRes)
	if preset, _ := initRes.RawJSON["preset"].(string); preset != "solo" {
		t.Fatalf("expected preset=solo, got %v", initRes.RawJSON["preset"])
	}

	for _, relDir := range []string{"data", "logs", "plugins"} {
		info, err := os.Stat(filepath.Join(env.wsDir, relDir))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s to exist after solo init: err=%v", relDir, err)
		}
	}
	for _, relFile := range []string{"config.yaml", filepath.Join("agents", "assistant", "SOUL.md")} {
		info, err := os.Stat(filepath.Join(env.wsDir, relFile))
		if err != nil || info.IsDir() {
			t.Fatalf("expected file %s to exist after solo init: err=%v", relFile, err)
		}
	}

	// Re-running init without --force must fail cleanly with ErrParamInvalid (1002, exit 1).
	reinitRes := env.runCLI(t, "init", "--preset", "solo", "--dir", env.wsDir)
	assertJSONError(t, reinitRes, 1002, 1)

	// 3. `xtwin doctor` passes with healthy/non-danger state and echo executor.
	docRes := env.runCLI(t, "doctor")
	assertJSONOK(t, docRes)
	overallState, _ := docRes.RawJSON["overall_state"].(string)
	if overallState == "" || overallState == "danger" {
		t.Fatalf("expected overall_state != danger, got %q\nstdout:\n%s", overallState, docRes.Stdout)
	}
	if execType, _ := docRes.RawJSON["executor_type"].(string); execType != "echo" {
		t.Fatalf("expected executor_type=echo, got %q", execType)
	}

	// 4. `xtwin chat "hello solo"` succeeds with ok: true, status: "ok".
	chatRes := env.runCLI(t, "chat", "hello solo")
	assertJSONOK(t, chatRes)
	if status, _ := chatRes.RawJSON["status"].(string); status != "ok" {
		t.Fatalf("expected chat status=ok, got %q\nstdout:\n%s", status, chatRes.Stdout)
	}
	reply, _ := chatRes.RawJSON["reply"].(string)
	if !strings.Contains(reply, "hello solo") {
		t.Fatalf("expected echo reply to contain %q, got %q", "hello solo", reply)
	}

	// 5. `xtwin serve --web` starts on loopback, checks /healthz and Bearer token auth on /api/overview.
	const webToken = "e2e-solo-secret-token"
	env.env["XTWIN_WEB_TOKEN"] = webToken
	baseURL, stop := env.startServe(t)
	defer stop()

	client := &http.Client{Timeout: 5 * time.Second}

	// /healthz is unauthenticated and returns 200 OK.
	healthCtx, cancelHealth := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelHealth()
	healthReq, err := http.NewRequestWithContext(healthCtx, http.MethodGet, baseURL+"/healthz", http.NoBody)
	if err != nil {
		t.Fatalf("build /healthz request: %v", err)
	}
	healthResp, err := client.Do(healthReq)
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	healthBody, _ := io.ReadAll(healthResp.Body)
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /healthz, got %d (%s)", healthResp.StatusCode, string(healthBody))
	}
	var healthJSON map[string]any
	if err := json.Unmarshal(healthBody, &healthJSON); err != nil {
		t.Fatalf("decode /healthz JSON: %v (%s)", err, string(healthBody))
	}
	if okVal, _ := healthJSON["ok"].(bool); !okVal {
		t.Fatalf("expected /healthz ok=true, got %s", string(healthBody))
	}

	// /api/overview without Bearer token returns 401 Unauthorized.
	unauthCtx, cancelUnauth := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelUnauth()
	unauthReq, err := http.NewRequestWithContext(unauthCtx, http.MethodGet, baseURL+"/api/overview", http.NoBody)
	if err != nil {
		t.Fatalf("build unauthenticated /api/overview request: %v", err)
	}
	unauthResp, err := client.Do(unauthReq)
	if err != nil {
		t.Fatalf("GET /api/overview without token: %v", err)
	}
	unauthBody, _ := io.ReadAll(unauthResp.Body)
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 from /api/overview without Bearer token, got %d (%s)", unauthResp.StatusCode, string(unauthBody))
	}

	// /api/overview with Bearer token returns 200 OK.
	authCtx, cancelAuth := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAuth()
	authReq, err := http.NewRequestWithContext(authCtx, http.MethodGet, baseURL+"/api/overview", http.NoBody)
	if err != nil {
		t.Fatalf("build authenticated /api/overview request: %v", err)
	}
	authReq.Header.Set("Authorization", "Bearer "+webToken)
	authResp, err := client.Do(authReq)
	if err != nil {
		t.Fatalf("GET /api/overview with Bearer token: %v", err)
	}
	authBody, _ := io.ReadAll(authResp.Body)
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/overview with Bearer token, got %d (%s)", authResp.StatusCode, string(authBody))
	}
	var overviewJSON map[string]any
	if err := json.Unmarshal(authBody, &overviewJSON); err != nil {
		t.Fatalf("decode /api/overview JSON: %v (%s)", err, string(authBody))
	}
	if okVal, _ := overviewJSON["ok"].(bool); !okVal {
		t.Fatalf("expected /api/overview ok=true, got %s", string(authBody))
	}
	if preset, _ := overviewJSON["preset"].(string); preset != "solo" {
		t.Fatalf("expected /api/overview preset=solo, got %v", overviewJSON["preset"])
	}
}

func TestBaselineSolo_OpenAIPluginsCLIAndSQLite(t *testing.T) {
	t.Parallel()

	env := newInitializedSoloEnv(t)
	soul := env.readFile(t, filepath.Join("agents", "assistant", "SOUL.md"))
	if !strings.Contains(soul, "SOUL") {
		t.Fatalf("expected assistant SOUL.md content, got %q", soul)
	}

	openAISrv := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
		return openAIChatResponse{
			ID: "chatcmpl-solo-test",
			Choices: []openAIChatChoice{
				{Message: openAIChatMessage{Role: "assistant", Content: "mock-openai-reply:" + req.Model}},
			},
			Usage: openAIUsage{
				PromptTokens:        12,
				CompletionTokens:    4,
				TotalTokens:         16,
				PromptTokensDetails: openAICachedTokensDetails{CachedTokens: 2},
			},
		}
	})

	webhookSrv := newMockWebhookHookServer(t, func(payload map[string]any, _ string) map[string]any {
		return map[string]any{
			"allow":      true,
			"extra_meta": map[string]string{"webhook_checked": "true"},
		}
	})

	stdioCapture := filepath.Join(t.TempDir(), "stdio-hook.log")
	stdioHookBin := writeFakeStdioHookScript(t, `{"allow":true,"extra_meta":{"stdio_checked":"true"}}`, stdioCapture)
	dwsCapture := filepath.Join(t.TempDir(), "dws-health.log")
	dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: dwsCapture})

	env.writeFile(t, filepath.Join("plugins", "wh-guard", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: wh-guard
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_dispatch
timeout: 3s
`, webhookSrv.HookURL))

	env.writeFile(t, filepath.Join("plugins", "stdio-guard", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: stdio-guard
version: 0.1.0
kind: hook
transport: stdio
command:
  - %s
hooks:
  - before_route
timeout: 5s
`, stdioHookBin))

	env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: solo-e2e
  task_id_prefix: T
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: Solo E2E
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: Assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 10s
channels:
  dingtalk:
    enabled: true
    cli_bin: %s
`, openAISrv.URL, dwsBin))

	chatRes := env.runCLI(t, "--request-id", "req-e2e-solo-1", "chat", "ping openai")
	assertJSONOK(t, chatRes)
	reply, _ := chatRes.RawJSON["reply"].(string)
	if !strings.Contains(reply, "mock-openai-reply:gpt-4o-mini") {
		t.Fatalf("expected mock OpenAI reply, got %q", reply)
	}

	aiReqs := openAISrv.Requests()
	if len(aiReqs) != 1 {
		t.Fatalf("expected 1 OpenAI request, got %d", len(aiReqs))
	}
	if len(aiReqs[0].Messages) == 0 {
		t.Fatalf("expected non-empty OpenAI messages")
	}

	whReqs := webhookSrv.Requests()
	if len(whReqs) != 1 {
		t.Fatalf("expected 1 webhook request, got %d", len(whReqs))
	}
	if whReqs[0].RequestID != "req-e2e-solo-1" {
		t.Fatalf("expected webhook X-Request-Id=req-e2e-solo-1, got %q", whReqs[0].RequestID)
	}
	whMeta, _ := whReqs[0].Payload["metadata"].(map[string]any)
	if whMeta["stdio_checked"] != "true" {
		t.Fatalf("expected stdio-guard extra_meta stdio_checked=true in webhook metadata, got %v", whReqs[0].Payload["metadata"])
	}

	stdioCaptureBytes, err := os.ReadFile(stdioCapture)
	if err != nil {
		t.Fatalf("read stdio hook capture log: %v", err)
	}
	stdioCaptureStr := string(stdioCaptureBytes)
	if !strings.Contains(stdioCaptureStr, `"before_route"`) || !strings.Contains(stdioCaptureStr, `"req-e2e-solo-1"`) {
		t.Fatalf("expected stdio-guard capture to record before_route req-e2e-solo-1, got:\n%s", stdioCaptureStr)
	}

	// Verify SQLite inspection helpers against persisted workspace DB.
	auditCount := env.queryScalarInt(t, "SELECT COUNT(*) FROM audit_logs")
	if auditCount < 1 {
		t.Fatalf("expected >= 1 audit_logs row, got %d", auditCount)
	}
	gateMode := env.queryScalarString(t, "SELECT mode FROM gate_state LIMIT 1")
	if gateMode != "AUTO" {
		t.Fatalf("expected gate_state.mode=AUTO, got %q", gateMode)
	}

	// Verify doctor runs fake dws auth health check cleanly.
	docRes := env.runCLI(t, "doctor")
	assertJSONOK(t, docRes)
	captureBytes, err := os.ReadFile(dwsCapture)
	if err != nil {
		t.Fatalf("read dws capture log: %v", err)
	}
	if !strings.Contains(string(captureBytes), "auth status --readonly --format json") {
		t.Fatalf("expected dws health check command in capture log, got:\n%s", string(captureBytes))
	}

	// Verify writeFakeExecutable with baseline CLI executor in an isolated workspace.
	cliEnv := newInitializedSoloEnv(t)
	cliExecBin := cliEnv.writeFakeExecutable(t, "fake-cli-exec", "#!/bin/sh\necho 'cli-exec-ok'\n")
	cliEnv.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: solo-cli-e2e
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: cli
  command:
    - %s
`, cliExecBin))

	cliChatRes := cliEnv.runCLI(t, "chat", "hello cli")
	assertJSONOK(t, cliChatRes)
	if cliReply, _ := cliChatRes.RawJSON["reply"].(string); !strings.Contains(cliReply, "cli-exec-ok") {
		t.Fatalf("expected cli-exec-ok reply, got %q", cliReply)
	}
}

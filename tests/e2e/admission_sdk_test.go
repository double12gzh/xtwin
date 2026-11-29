//go:build e2e

package e2e_test

import (
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTier1_F5_SDKHooks(t *testing.T) {
	t.Parallel()

	t.Run("WebhookBeforeRouteShortCircuitFastReply", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":                true,
				"short_circuit":        true,
				"short_circuit_status": "fast_reply",
				"short_circuit_reply":  "cached",
			}
		})

		env.writeFile(t, filepath.Join("plugins", "fast-hook", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: fast-hook
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "hello fast reply")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "fast_reply" {
			t.Fatalf("expected status=fast_reply, got %q", st)
		}
		if reply, _ := res.RawJSON["reply"].(string); reply != "cached" {
			t.Fatalf("expected reply='cached', got %q", reply)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI requests on short-circuit, got %d", got)
		}
	})

	t.Run("StdioBeforeRouteShortCircuitDefaultsFastReply", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		stdioBin := writeFakeStdioHookScript(t, `{"allow":true,"short_circuit":true,"short_circuit_reply":"stdio-cached"}`)

		env.writeFile(t, filepath.Join("plugins", "stdio-fast", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: stdio-fast
version: 0.1.0
kind: hook
transport: stdio
command:
  - %s
hooks:
  - before_route
timeout: 5s
`, stdioBin))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "stdio short circuit")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "fast_reply" {
			t.Fatalf("expected default short_circuit_status=fast_reply, got %q", st)
		}
		if reply, _ := res.RawJSON["reply"].(string); reply != "stdio-cached" {
			t.Fatalf("expected reply='stdio-cached', got %q", reply)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI requests on stdio short-circuit, got %d", got)
		}
	})

	t.Run("WebhookBeforeRouteOverrideAgentRoutesToSpecialist", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-override",
				Choices: []openAIChatChoice{
					{Message: openAIChatMessage{Role: "assistant", Content: "specialist-handled"}},
				},
			}
		})
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":          true,
				"override_agent": "specialist",
			}
		})

		env.writeFile(t, filepath.Join("agents", "specialist", "SOUL.md"), "# Specialist\nSPECIALIST_SOUL_MARKER\n")
		env.writeFile(t, filepath.Join("plugins", "router-override", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: router-override
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))

		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-override
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: Default assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
  specialist:
    description: Specialist agent
    soul_file: ./agents/specialist/SOUL.md
    route_prefix: /spec
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 5s
`, ai.URL))

		res := env.runCLI(t, "chat", "please route me dynamically")
		assertJSONOK(t, res)

		routeObj, _ := res.RawJSON["route"].(map[string]any)
		if routeObj["agent_name"] != "specialist" {
			t.Fatalf("expected overridden route.agent_name=specialist, got %#v", routeObj)
		}
		reqs := ai.Requests()
		if len(reqs) != 1 || len(reqs[0].Messages) == 0 {
			t.Fatalf("expected 1 OpenAI request with messages, got %#v", reqs)
		}
		if !strings.Contains(reqs[0].Messages[0].Content, "SPECIALIST_SOUL_MARKER") {
			t.Fatalf("expected specialist SOUL.md in system prompt, got %q", reqs[0].Messages[0].Content)
		}
		auditCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE target = 'specialist' OR summary LIKE '%specialist%'`)
		if auditCnt < 1 {
			t.Fatalf("expected audit_logs entry for overridden agent specialist")
		}
	})

	t.Run("WebhookBeforeDispatchShortCircuitSkipsExecutor", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":                true,
				"short_circuit":        true,
				"short_circuit_status": "fast_reply",
				"short_circuit_reply":  "dispatch-short-circuited",
			}
		})

		env.writeFile(t, filepath.Join("plugins", "dispatch-short", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: dispatch-short
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_dispatch
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "trigger before_dispatch")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "fast_reply" {
			t.Fatalf("expected status=fast_reply, got %q", st)
		}
		if reply, _ := res.RawJSON["reply"].(string); reply != "dispatch-short-circuited" {
			t.Fatalf("expected dispatch-short-circuited reply, got %q", reply)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI requests, got %d", got)
		}
		whReqs := wh.Requests()
		if len(whReqs) != 1 || whReqs[0].Payload["stage"] != "before_dispatch" {
			t.Fatalf("expected 1 webhook request with stage=before_dispatch, got %#v", whReqs)
		}
	})

	t.Run("MultiHookOrderingStopsOnFirstShortCircuit", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		whFirst := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":                true,
				"short_circuit":        true,
				"short_circuit_status": "fast_reply",
				"short_circuit_reply":  "first-hook-won",
			}
		})
		whSecond := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{"allow": true}
		})

		env.writeFile(t, filepath.Join("plugins", "01-first", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: 01-first
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, whFirst.HookURL))
		env.writeFile(t, filepath.Join("plugins", "02-second", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: 02-second
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, whSecond.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "check ordering")
		assertJSONOK(t, res)
		if reply, _ := res.RawJSON["reply"].(string); reply != "first-hook-won" {
			t.Fatalf("expected first-hook-won, got %q", reply)
		}
		if len(whFirst.Requests()) != 1 {
			t.Fatalf("expected first hook called once, got %d", len(whFirst.Requests()))
		}
		if len(whSecond.Requests()) != 0 {
			t.Fatalf("expected second hook NOT invoked after short-circuit, got %d", len(whSecond.Requests()))
		}
		if len(ai.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI calls, got %d", len(ai.Requests()))
		}
	})
}

func TestTier2_F5_SDKHooks_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("OverrideAgentNonexistentHandledSafely", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":          true,
				"override_agent": "nonexistent-agent",
			}
		})

		env.writeFile(t, filepath.Join("plugins", "bad-override", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: bad-override
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "override missing agent")
		if res.RawJSON == nil {
			t.Fatalf("expected structured JSON output without panic, got stdout=%q stderr=%q", res.Stdout, res.Stderr)
		}
		if okVal, _ := res.RawJSON["ok"].(bool); okVal {
			// Safe fallback to original configured agent.
			routeObj, _ := res.RawJSON["route"].(map[string]any)
			if routeObj["agent_name"] != "assistant" {
				t.Fatalf("expected safe fallback to assistant when override_agent missing, got %#v", routeObj)
			}
		} else if codeNum, ok := jsonAsInt(res.RawJSON["code"]); !ok || codeNum == 0 {
			t.Fatalf("expected non-zero structured error code, got %#v", res.RawJSON)
		}
	})

	t.Run("AllowFalseWithoutShortCircuitTriggersErrHookDenied", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":       false,
				"deny_reason": "blocked by legacy hook",
			}
		})

		env.writeFile(t, filepath.Join("plugins", "deny-hook", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: deny-hook
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "blocked message")
		assertJSONError(t, res, 2003, 1)
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls when hook denies, got %d", got)
		}
	})

	t.Run("LegacyHookAllowTrueCompatible", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{"allow": true}
		})

		env.writeFile(t, filepath.Join("plugins", "legacy-allow", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: legacy-allow
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
  - before_dispatch
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "legacy allow true")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok, got %q", st)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected 1 OpenAI request, got %d", got)
		}
	})

	t.Run("UnreachableWebhookFailOpenVsFailClosed", func(t *testing.T) {
		t.Parallel()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen temp port: %v", err)
		}
		deadAddr := ln.Addr().String()
		_ = ln.Close()

		// fail_open: true -> proceeds normally.
		envOpen := newInitializedSoloEnv(t)
		aiOpen := newMockOpenAIServer(t, nil)
		envOpen.writeFile(t, filepath.Join("plugins", "dead-open", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: dead-open
version: 0.1.0
kind: hook
transport: webhook
endpoint: http://%s/hook
hooks:
  - before_route
timeout: 1s
fail_open: true
`, deadAddr))
		setupOpenAISoloConfig(t, envOpen, aiOpen.URL, "")
		resOpen := envOpen.runCLI(t, "chat", "fail open test")
		assertJSONOK(t, resOpen)
		if len(aiOpen.Requests()) != 1 {
			t.Fatalf("expected OpenAI called once on fail_open=true")
		}

		// fail_open: false -> ErrPluginFailed (3004, exit 1).
		envClosed := newInitializedSoloEnv(t)
		aiClosed := newMockOpenAIServer(t, nil)
		envClosed.writeFile(t, filepath.Join("plugins", "dead-closed", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: dead-closed
version: 0.1.0
kind: hook
transport: webhook
endpoint: http://%s/hook
hooks:
  - before_route
timeout: 1s
fail_open: false
`, deadAddr))
		setupOpenAISoloConfig(t, envClosed, aiClosed.URL, "")
		resClosed := envClosed.runCLI(t, "chat", "fail closed test")
		assertJSONError(t, resClosed, 3004, 1)
		if len(aiClosed.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI calls on fail_open=false")
		}
	})

	t.Run("ShortCircuitWithEmptyReplyDoesNotError", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(_ map[string]any, _ string) map[string]any {
			return map[string]any{
				"allow":                true,
				"short_circuit":        true,
				"short_circuit_status": "ignored",
			}
		})

		env.writeFile(t, filepath.Join("plugins", "silent-short", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: silent-short
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "silent short circuit")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected status=ignored, got %q", st)
		}
		if len(ai.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI calls, got %d", len(ai.Requests()))
		}
	})
}

func TestTier1_F6_AdmissionAndObserve(t *testing.T) {
	t.Parallel()

	t.Run("PureAcksIgnoredWhenAdmissionEnabled", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "admission:\n  enabled: true\n  filter_pure_ack: true\n")

		for _, ack := range []string{"ok", "收到", "谢谢", "+1", "👍"} {
			res := env.runCLI(t, "chat", ack)
			assertJSONOK(t, res)
			if st, _ := res.RawJSON["status"].(string); st != "ignored" {
				t.Fatalf("expected pure ack %q to be ignored, got status=%q", ack, st)
			}
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls for pure acks, got %d", got)
		}
	})

	t.Run("MinLengthDropsNoisePreservesControlCommands", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "admission:\n  enabled: true\n  min_length: 4\n")

		noiseRes := env.runCLI(t, "chat", "a")
		assertJSONOK(t, noiseRes)
		if st, _ := noiseRes.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected short noise 'a' to be ignored, got %q", st)
		}
		if len(ai.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI calls for min_length drop")
		}

		for _, ctrl := range []string{"/status", "/help", "/gate"} {
			ctrlRes := env.runCLI(t, "chat", ctrl)
			assertJSONOK(t, ctrlRes)
			if st, _ := ctrlRes.RawJSON["status"].(string); st != "control" {
				t.Fatalf("expected control command %q to have status=control, got %q", ctrl, st)
			}
		}
	})

	t.Run("IgnorePatternsDropsBroadcastNotice", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, `admission:
  enabled: true
  ignore_patterns:
    - "(?i)^\\[通知\\]"
    - "(?i)^FYI:"
`)

		b1 := env.runCLI(t, "chat", "[通知] 今晚例行发布")
		assertJSONOK(t, b1)
		if st, _ := b1.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected broadcast [通知] ignored, got %q", st)
		}

		b2 := env.runCLI(t, "chat", "FYI: building maintenance tonight")
		assertJSONOK(t, b2)
		if st, _ := b2.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected broadcast FYI ignored, got %q", st)
		}

		realRes := env.runCLI(t, "chat", "请排查生产报错")
		assertJSONOK(t, realRes)
		if st, _ := realRes.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected real message status=ok, got %q", st)
		}
		if len(ai.Requests()) != 1 {
			t.Fatalf("expected 1 OpenAI call for real message, got %d", len(ai.Requests()))
		}
	})

	t.Run("ObserveModeLogsShadowAuditZeroLLMZeroReply", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-observe
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: Shadow assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
    admission_mode: observe
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 5s
`, ai.URL))

		res := env.runCLI(t, "chat", "shadow mode test incident")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "observe_shadow" {
			t.Fatalf("expected status=observe_shadow, got %q", st)
		}
		if reply, _ := res.RawJSON["reply"].(string); reply != "" {
			t.Fatalf("expected empty reply in observe mode, got %q", reply)
		}
		if len(ai.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI requests in observe mode, got %d", len(ai.Requests()))
		}
		cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.observe_shadow'`)
		if cnt < 1 {
			t.Fatalf("expected audit_logs row with action='event.observe_shadow', got %d", cnt)
		}
	})

	t.Run("AdmissionTestCommandRunsCompletelyOffline", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-admission-test
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: Shadow assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
    admission_mode: observe
admission:
  enabled: true
  filter_pure_ack: true
  min_length: 2
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 5s
`, ai.URL))

		// Seed DB via `doctor` so we can assert zero writes after `admission test`.
		assertJSONOK(t, env.runCLI(t, "doctor"))
		auditBefore := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs`)
		dedupBefore := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup`)

		dropRes := env.runCLI(t, "admission", "test", "ok", "--channel", "cli", "--actor", "cli-user")
		assertJSONOK(t, dropRes)
		if _, hasDecision := dropRes.RawJSON["decision"]; !hasDecision {
			t.Fatalf("expected decision field in admission test output: %#v", dropRes.RawJSON)
		}
		if rule, _ := dropRes.RawJSON["matched_rule"].(string); rule == "" {
			t.Fatalf("expected matched_rule for pure ack 'ok', got %#v", dropRes.RawJSON)
		}

		obsRes := env.runCLI(t, "admission", "test", "investigate latency spike", "--channel", "cli", "--actor", "cli-user")
		assertJSONOK(t, obsRes)
		if target, _ := obsRes.RawJSON["target_agent"].(string); target != "assistant" {
			t.Fatalf("expected target_agent=assistant, got %q", target)
		}
		if shadow, _ := obsRes.RawJSON["observe_shadow"].(bool); !shadow {
			t.Fatalf("expected observe_shadow=true, got %#v", obsRes.RawJSON)
		}
		if _, hasTrunc := obsRes.RawJSON["truncated"]; !hasTrunc {
			t.Fatalf("expected truncated field in admission test output: %#v", obsRes.RawJSON)
		}

		if len(ai.Requests()) != 0 {
			t.Fatalf("expected 0 OpenAI requests during offline admission test")
		}
		if env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs`) != auditBefore {
			t.Fatalf("expected 0 audit_logs writes during offline admission test")
		}
		if env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup`) != dedupBefore {
			t.Fatalf("expected 0 inbound_dedup writes during offline admission test")
		}
	})
}

func TestTier2_F6_AdmissionAndObserve_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("SoloDefaultAdmissionDisabledPassesPureAcks", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		for _, msg := range []string{"ok", "收到"} {
			res := env.runCLI(t, "chat", msg)
			assertJSONOK(t, res)
			if st, _ := res.RawJSON["status"].(string); st != "ok" {
				t.Fatalf("expected solo default to pass %q through (status=ok), got %q", msg, st)
			}
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests in solo default mode, got %d", got)
		}
	})

	t.Run("ExplicitRoutePrefixBypassesMinLengthAndPureAck", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "admission:\n  enabled: true\n  filter_pure_ack: true\n  min_length: 10\n")

		res := env.runCLI(t, "chat", "/ask ok")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected explicit /ask prefix to bypass min_length/pure_ack, got status=%q", st)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected 1 OpenAI call for /ask ok, got %d", got)
		}
	})

	t.Run("OversizedMessageTruncatedSafelyPreservingUTF8", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "admission:\n  enabled: true\n  max_inline_chars: 16384\n")

		// > 16384 multibyte UTF-8 characters.
		bigUTF8 := strings.Repeat("日志异常排查：", 3000)

		testRes := env.runCLI(t, "admission", "test", bigUTF8)
		assertJSONOK(t, testRes)
		if trunc, _ := testRes.RawJSON["truncated"].(bool); !trunc {
			t.Fatalf("expected truncated=true for oversized >16384 message, got %#v", testRes.RawJSON)
		}

		chatRes := env.runCLI(t, "chat", bigUTF8)
		assertJSONOK(t, chatRes)
		reqs := ai.Requests()
		if len(reqs) != 1 || len(reqs[0].Messages) == 0 {
			t.Fatalf("expected 1 OpenAI request")
		}
		prompt := reqs[0].Messages[len(reqs[0].Messages)-1].Content
		if !utf8.ValidString(prompt) {
			t.Fatalf("truncated prompt contains invalid UTF-8 bytes")
		}
		if len([]rune(prompt)) >= len([]rune(bigUTF8)) {
			t.Fatalf("expected truncated prompt shorter than original (%d >= %d)", len([]rune(prompt)), len([]rune(bigUTF8)))
		}
	})

	t.Run("AdmissionTestEmptyTextAndInvalidAdmissionMode", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		emptyRes := env.runCLI(t, "admission", "test", "")
		assertJSONError(t, emptyRes, 1001, 1)

		env.writeConfig(t, `version: "1"
preset: solo
workspace:
  name: bad-mode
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
    admission_mode: invalid_mode
executor:
  type: echo
`)
		badRes := env.runCLI(t, "chat", "hello")
		assertJSONError(t, badRes, 1004, 1)
	})

	t.Run("InvalidNonRE2IgnorePatternRejectedOnConfigLoad", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		env.writeConfig(t, `version: "1"
preset: solo
workspace:
  name: bad-regex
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
admission:
  enabled: true
  ignore_patterns:
    - "(?=lookahead)"
executor:
  type: echo
`)
		res := env.runCLI(t, "chat", "hello")
		assertJSONError(t, res, 1004, 1)
	})
}

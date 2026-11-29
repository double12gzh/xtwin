//go:build e2e

package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func loginWithWebTicket(t *testing.T, env *xtwinEnv, baseURL, secretToken string) (client *http.Client, loginPath, csrfToken string) {
	t.Helper()

	urlRes := env.runCLI(t, "web", "login-url")
	assertJSONOK(t, urlRes)
	if strings.Contains(urlRes.Stdout, secretToken) {
		t.Fatalf("raw web token leaked in login-url output")
	}
	loginPath, _ = extractLoginTicketPath(t, urlRes.RawJSON, secretToken)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookiejar: %v", err)
	}
	client = &http.Client{
		Timeout: 5 * time.Second,
		Jar:     jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	loginResp, loginBody := doHTTPRequest(t, client, http.MethodGet, baseURL+loginPath, nil, nil)
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from %s, got %d (%s)", loginPath, loginResp.StatusCode, loginBody)
	}
	if loc := loginResp.Header.Get("Location"); loc != "/" {
		t.Fatalf("expected redirect Location='/', got %q", loc)
	}

	var sawSessionCookie bool
	for _, ck := range loginResp.Cookies() {
		if ck.HttpOnly && ck.SameSite == http.SameSiteStrictMode {
			sawSessionCookie = true
		}
		if strings.Contains(strings.ToLower(ck.Name), "csrf") && ck.Value != "" {
			csrfToken = ck.Value
		}
	}
	if !sawSessionCookie {
		t.Fatalf("expected HttpOnly; SameSite=Strict session cookie from /console/login, got %#v", loginResp.Cookies())
	}
	if csrfToken == "" {
		t.Fatalf("expected CSRF cookie from /console/login, got %#v", loginResp.Cookies())
	}
	return client, loginPath, csrfToken
}

type promSample struct {
	Name  string
	Line  string
	Value float64
}

func findPrometheusLabelsEnd(s string) int {
	if len(s) == 0 || s[0] != '{' {
		return -1
	}
	inQuotes := false
	for i := 1; i < len(s); i++ {
		if inQuotes {
			switch s[i] {
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case '"':
				inQuotes = false
			}
			continue
		}
		switch s[i] {
		case '"':
			inQuotes = true
		case '}':
			return i
		}
	}
	return -1
}

func parsePrometheusSamples(body string) []promSample {
	var samples []promSample
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		nameEnd := strings.IndexAny(trimmed, "{ \t")
		if nameEnd <= 0 {
			continue
		}
		name := trimmed[:nameEnd]
		rest := trimmed[nameEnd:]
		if strings.HasPrefix(rest, "{") {
			closeBrace := findPrometheusLabelsEnd(rest)
			if closeBrace < 0 {
				continue
			}
			rest = rest[closeBrace+1:]
		}
		valFields := strings.Fields(rest)
		if len(valFields) == 0 {
			continue
		}
		val, err := strconv.ParseFloat(valFields[0], 64)
		if err != nil {
			continue
		}
		samples = append(samples, promSample{
			Name:  name,
			Line:  trimmed,
			Value: val,
		})
	}
	return samples
}

func matchesPrometheusFamily(metricName, family string) bool {
	lowerName := strings.ToLower(metricName)
	lowerFam := strings.ToLower(family)
	if lowerFam == "kb" {
		return strings.Contains(lowerName, "kb_") || strings.Contains(lowerName, "_kb") || lowerName == "kb"
	}
	return strings.Contains(lowerName, lowerFam)
}

func assertPrometheusMetricFamilies(t *testing.T, body string, families ...string) []promSample {
	t.Helper()
	samples := parsePrometheusSamples(body)
	if len(samples) == 0 {
		t.Fatalf("expected non-empty Prometheus metric samples, got:\n%s", body)
	}
	for _, fam := range families {
		found := false
		for _, s := range samples {
			if matchesPrometheusFamily(s.Name, fam) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected Prometheus /metrics to contain family %q, got:\n%s", fam, body)
		}
	}
	return samples
}

func collectOutboxUnknownSamples(samples []promSample) []promSample {
	var out []promSample
	for _, s := range samples {
		lower := strings.ToLower(s.Line)
		if strings.Contains(lower, "outbox") && strings.Contains(lower, "unknown") {
			out = append(out, s)
		}
	}
	return out
}

func assertPrometheusZeroPII(t *testing.T, resp *http.Response, body string, forbidden ...string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /metrics, got %d (%s)", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("expected text/plain Content-Type from /metrics, got %q", ct)
	}
	if !strings.Contains(body, "# TYPE") && !strings.Contains(body, "xtwin_") {
		t.Fatalf("expected Prometheus metrics exposition, got:\n%s", body)
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(body, secret) {
			t.Fatalf("forbidden PII/secret %q leaked in /metrics output:\n%s", secret, body)
		}
	}
}

func assertHTTPJSONOK(t *testing.T, resp *http.Response, body string) map[string]any {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", resp.StatusCode, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("decode JSON response (%v): %s", err, body)
	}
	if okVal, _ := parsed["ok"].(bool); !okVal {
		t.Fatalf("expected ok=true in JSON response, got %s", body)
	}
	return parsed
}

func TestTier3_CrossFeatureCombinations(t *testing.T) {
	t.Parallel()

	t.Run("AdmissionObservePlusPersistentDedup", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-t3-obs-dedup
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

		res1 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-t3-obs-dedup-1", "investigate elevated latency")
		assertJSONOK(t, res1)
		if st, _ := res1.RawJSON["status"].(string); st != "observe_shadow" {
			t.Fatalf("expected first event status=observe_shadow, got %q (%s)", st, res1.Stdout)
		}
		if reply, _ := res1.RawJSON["reply"].(string); reply != "" {
			t.Fatalf("expected empty reply in observe mode, got %q", reply)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls in observe mode, got %d", got)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.observe_shadow'`); cnt != 1 {
			t.Fatalf("expected 1 event.observe_shadow audit row, got %d", cnt)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-t3-obs-dedup-1'`); cnt != 1 {
			t.Fatalf("expected 1 inbound_dedup row, got %d", cnt)
		}

		res2 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-t3-obs-dedup-1", "investigate elevated latency")
		assertJSONOK(t, res2)
		if st, _ := res2.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected second event status=duplicate, got %q (%s)", st, res2.Stdout)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls on duplicate replay, got %d", got)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.observe_shadow'`); cnt != 1 {
			t.Fatalf("expected event.observe_shadow audit NOT duplicated (still 1), got %d", cnt)
		}
	})

	t.Run("AdmissionPureAckWithSDKHookShortCircuit", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		wh := newMockWebhookHookServer(t, func(payload map[string]any, _ string) map[string]any {
			text, _ := payload["text"].(string)
			if strings.TrimSpace(text) == "/ping" {
				return map[string]any{
					"allow":                true,
					"short_circuit":        true,
					"short_circuit_status": "fast_reply",
					"short_circuit_reply":  "pong",
				}
			}
			return map[string]any{"allow": true}
		})

		env.writeFile(t, filepath.Join("plugins", "ping-hook", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: ping-hook
version: 0.1.0
kind: hook
transport: webhook
endpoint: %s
hooks:
  - before_route
timeout: 3s
`, wh.HookURL))
		setupOpenAISoloConfig(t, env, ai.URL, "admission:\n  enabled: true\n  filter_pure_ack: true\n  min_length: 2\n")

		ackRes := env.runCLI(t, "chat", "收到")
		assertJSONOK(t, ackRes)
		if st, _ := ackRes.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected '收到' to be ignored as pure_ack, got %q (%s)", st, ackRes.Stdout)
		}
		if got := len(wh.Requests()); got != 0 {
			t.Fatalf("expected 0 webhook hook calls when Stage-1 admission drops '收到', got %d", got)
		}

		pingRes := env.runCLI(t, "chat", "/ping")
		assertJSONOK(t, pingRes)
		if st, _ := pingRes.RawJSON["status"].(string); st != "fast_reply" {
			t.Fatalf("expected /ping status=fast_reply, got %q (%s)", st, pingRes.Stdout)
		}
		if reply, _ := pingRes.RawJSON["reply"].(string); reply != "pong" {
			t.Fatalf("expected /ping reply='pong', got %q", reply)
		}
		if got := len(wh.Requests()); got != 1 {
			t.Fatalf("expected exactly 1 webhook hook call for /ping, got %d", got)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls for pure_ack + short_circuit, got %d", got)
		}
	})

	t.Run("ApprovalFingerprintPlusOutboxPlusKBPromote", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")

		draftID, aprID, draftRel := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Outbox Promoted Runbook",
			[]string{"ops", "outbox"},
			"Promote via Outbox approval fingerprint",
			"Step 1: confirm idempotency key.",
		)

		oldRelStem := strings.TrimSuffix(filepath.ToSlash(draftRel), ".md")
		env.writeFile(t, filepath.Join("vault", "01-Notes", "hub.md"), fmt.Sprintf(`---
title: Ops Hub
status: published
curation_tier: published
tags: [hub]
---

See [[%s]] for instructions.

`+"```markdown\n[[%s]]\n```\n", oldRelStem, oldRelStem))
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		fp := env.queryScalarString(t, `SELECT target_fingerprint FROM approvals WHERE id = ?`, aprID)
		if fp == "" {
			t.Fatalf("expected non-empty target_fingerprint on approval %s", aprID)
		}

		aprRes1 := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, aprRes1)

		expectedOutboxKey := "approval:" + aprID + ":" + fp
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE idempotency_key = ? AND status = 'succeeded'`, expectedOutboxKey); cnt != 1 {
			t.Fatalf("expected 1 succeeded Outbox effect with key %q, got %d", expectedOutboxKey, cnt)
		}
		if st := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "promoted" {
			t.Fatalf("expected kb_drafts.status=promoted, got %q", st)
		}
		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel))); !os.IsNotExist(err) {
			t.Fatalf("expected draft file %q removed after promote, err=%v", draftRel, err)
		}

		targetRel := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID)
		newRelStem := strings.TrimSuffix(filepath.ToSlash(targetRel), ".md")
		hubMD := env.readFile(t, filepath.Join("vault", "01-Notes", "hub.md"))
		if !strings.Contains(hubMD, "[["+newRelStem+"]]") {
			t.Fatalf("expected prose wikilink rewritten to [[%s]], got:\n%s", newRelStem, hubMD)
		}
		if !strings.Contains(hubMD, "```markdown\n[["+oldRelStem+"]]\n```") {
			t.Fatalf("expected fenced wikilink [[%s]] preserved, got:\n%s", oldRelStem, hubMD)
		}

		aprRes2 := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, aprRes2)
		outcome, _ := aprRes2.RawJSON["outcome"].(map[string]any)
		if outcome["status"] != "already_decided" {
			t.Fatalf("expected already_decided on duplicate approve, got %#v", outcome)
		}
	})

	t.Run("ModeAKBInjectionPlusOpenAIThinkStripper", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-t3-inject-think",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{
						Role:    "assistant",
						Content: "<think>internal trace\nchecking injected snippet</think>Grounded answer",
					},
				}},
			}
		})
		execYAML := fmt.Sprintf(`executor:
  type: openai
  model: deepseek-reasoner
  base_url: %s/v1
  strip_think_tags: true
  timeout: 5s
`, ai.URL)
		injectYAML := `  inject:
    enabled: true
    top_k: 2
    max_chars: 2400
`
		setupKnowledgeSoloConfig(t, env, execYAML, defaultLocalKnowledgeYAML("", injectYAML))

		env.writeFile(t, filepath.Join("vault", "01-Notes", "coredns-loop.md"), `---
title: CoreDNSLoopMarker Troubleshooting
status: published
curation_tier: published
tags: [dns, k8s]
summary: Resolve CoreDNS forwarding loop
---

CoreDNSLoopMarker resolution: verify /etc/resolv.conf does not point back to cluster DNS.
`)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		chatRes := env.runCLI(t, "chat", "how to fix CoreDNSLoopMarker")
		assertJSONOK(t, chatRes)
		if reply, _ := chatRes.RawJSON["reply"].(string); reply != "Grounded answer" {
			t.Fatalf("expected <think> stripped reply 'Grounded answer', got %q", reply)
		}

		reqs := ai.Requests()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 OpenAI request, got %d", len(reqs))
		}
		var sysText, userText strings.Builder
		for _, m := range reqs[0].Messages {
			switch m.Role {
			case "system":
				sysText.WriteString(m.Content)
				sysText.WriteByte('\n')
			case "user":
				userText.WriteString(m.Content)
				userText.WriteByte('\n')
			}
		}
		if strings.Contains(sysText.String(), "CoreDNSLoopMarker") {
			t.Fatalf("expected KB snippet isolated from trusted system prompt, got:\n%s", sysText.String())
		}
		assertUntrustedPayloadFencedWithMinBackticks(t, userText.String(), 3, "CoreDNSLoopMarker", "/etc/resolv.conf")
		if telCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM kb_telemetry WHERE source = 'inject'`); telCnt < 1 {
			t.Fatalf("expected >= 1 kb_telemetry row with source='inject', got %d", telCnt)
		}
	})

	t.Run("WebTicketLoginPlusCSRFPlusV1EffectsReconcile", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-t3-ticket-csrf-tok"
		env.env["XTWIN_WEB_TOKEN"] = token
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-t3-web-1', 'forge.create_pr', 'kt3-1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'req-t3-1', ?, ?)`,
			now, now,
		)

		baseURL, stop := env.startServe(t)
		defer stop()

		cookieClient, loginPath, csrfToken := loginWithWebTicket(t, env, baseURL, token)

		// Second reuse of the same login ticket must be rejected (401/403).
		noRedirectPlain := &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		replayResp, _ := doHTTPRequest(t, noRedirectPlain, http.MethodGet, baseURL+loginPath, nil, nil)
		if replayResp.StatusCode != http.StatusUnauthorized && replayResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 401/403 on replayed login ticket, got %d", replayResp.StatusCode)
		}

		// Missing X-XTwin-CSRF on cookie POST must return 403.
		noCSRFResp, _ := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/effects/EFF-t3-web-1/reconcile",
			[]byte(`{"to":"succeeded","evidence":"missing csrf"}`),
			map[string]string{
				"Content-Type": "application/json",
				"Origin":       baseURL,
			},
		)
		if noCSRFResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 without X-XTwin-CSRF, got %d", noCSRFResp.StatusCode)
		}

		// Valid Origin + X-XTwin-CSRF reconciles effect and records audit_logs.
		recResp, recBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/effects/EFF-t3-web-1/reconcile",
			[]byte(`{"to":"succeeded","evidence":"verified in ops ticket session"}`),
			map[string]string{
				"Content-Type": "application/json",
				"Origin":       baseURL,
				"X-XTwin-CSRF": csrfToken,
			},
		)
		if recResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on authenticated reconcile, got %d: %s", recResp.StatusCode, recBody)
		}
		if st := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-t3-web-1'`); st != "succeeded" {
			t.Fatalf("expected EFF-t3-web-1 reconciled to succeeded, got %q", st)
		}
		if aud := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE target = 'EFF-t3-web-1' OR summary LIKE '%EFF-t3-web-1%'`); aud < 1 {
			t.Fatalf("expected audit_logs entry for EFF-t3-web-1 reconcile, got %d", aud)
		}
	})

	t.Run("WebCookieAuthPlusV1KBSearchSyncLintDrafts", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-t3-kb-cookie-tok"
		env.env["XTWIN_WEB_TOKEN"] = token
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")

		env.writeFile(t, filepath.Join("vault", "01-Notes", "cookie-kb.md"), `---
title: Cookie KB Integration Note
status: published
curation_tier: published
tags: [web, kb]
summary: Cookie authenticated KB API validation
---

WebCookieKBMarker references [[missing-cookie-target]].
`)
		draftID, _, _ := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Cookie Draft Item",
			[]string{"web"},
			"Cookie authenticated drafts check",
			"Draft body for cookie KB endpoint check.",
		)

		baseURL, stop := env.startServe(t)
		defer stop()

		cookieClient, _, csrfToken := loginWithWebTicket(t, env, baseURL, token)
		postHdrs := map[string]string{
			"Content-Type": "application/json",
			"Origin":       baseURL,
			"X-XTwin-CSRF": csrfToken,
		}

		syncResp, syncBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/kb/sync", []byte(`{"vault_id":"default"}`), postHdrs)
		assertHTTPJSONOK(t, syncResp, syncBody)

		searchResp, searchBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/kb/search", []byte(`{"query":"WebCookieKBMarker","top_k":5}`), postHdrs)
		if searchResp.StatusCode != http.StatusOK || !strings.Contains(searchBody, "cookie-kb.md") {
			t.Fatalf("POST /api/v1/kb/search failed (%d): %s", searchResp.StatusCode, searchBody)
		}

		lintResp, lintBody := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+"/api/v1/kb/lint", nil, nil)
		if lintResp.StatusCode != http.StatusOK || !strings.Contains(lintBody, "missing-cookie-target") {
			t.Fatalf("GET /api/v1/kb/lint failed (%d): %s", lintResp.StatusCode, lintBody)
		}

		draftsResp, draftsBody := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+"/api/v1/kb/drafts", nil, nil)
		if draftsResp.StatusCode != http.StatusOK || !strings.Contains(draftsBody, draftID) {
			t.Fatalf("GET /api/v1/kb/drafts failed (%d): %s", draftsResp.StatusCode, draftsBody)
		}
	})

	t.Run("DataRetentionPrunerPlusDoctorOutboxUncertain", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  retention_days: 30\n")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		oldTS := time.Now().UTC().AddDate(0, 0, -45).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-pr-succ', 'channel.send', 'kp1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r1', ?, ?),
			       ('EFF-pr-drop', 'channel.send', 'kp2', 'dropped',   1, 1, '{}', 'err', '[]', '', '', 'r2', ?, ?),
			       ('EFF-pr-unk',  'channel.send', 'kp3', 'unknown',   1, 1, '{}', '',   '[]', '', '', 'r3', ?, ?)`,
			oldTS, oldTS, oldTS, oldTS, oldTS, oldTS,
		)
		env.execSQL(t, `INSERT INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at)
			VALUES ('cli:ev-pr-exp', 'cli', 'ev-pr-exp', 'ok', ?, ?)`, oldTS, oldTS)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-pr-exp', 'cli', 'dp-1', '{"id":"x"}', 'outage', 0, ?, '', ?)`, oldTS, oldTS)

		assertJSONOK(t, env.runCLI(t, "job", "run", "data_retention_pruner"))

		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE id IN ('EFF-pr-succ', 'EFF-pr-drop')`); cnt != 0 {
			t.Fatalf("expected 45d terminal effects pruned, got %d remaining", cnt)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE id = 'EFF-pr-unk'`); cnt != 1 {
			t.Fatalf("expected 45d unknown effect preserved (1), got %d", cnt)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-pr-exp'`); cnt != 0 {
			t.Fatalf("expected expired inbound_dedup pruned, got %d", cnt)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM deferred_events WHERE id = 'DEF-pr-exp'`); cnt != 0 {
			t.Fatalf("expected expired deferred_events pruned, got %d", cnt)
		}

		docRes := env.runCLI(t, "doctor")
		if docRes.RawJSON == nil {
			t.Fatalf("expected JSON from doctor, got %s", docRes.Stdout)
		}
		checks := extractJSONSlice(t, docRes.RawJSON, "checks")
		var sawOutbox bool
		for _, item := range checks {
			cm, _ := item.(map[string]any)
			if cm["name"] == "outbox_uncertain" {
				sawOutbox = true
				st, _ := cm["state"].(string)
				hint, _ := cm["action_hint"].(string)
				if st != "warning" && st != "danger" {
					t.Fatalf("expected warning/danger on outbox_uncertain, got %q", st)
				}
				if !strings.Contains(hint, "effect reconcile") {
					t.Fatalf("expected action_hint referencing effect reconcile, got %q", hint)
				}
			}
		}
		if !sawOutbox {
			t.Fatalf("expected outbox_uncertain card in doctor output:\n%s", docRes.Stdout)
		}
	})

	t.Run("DeferredReplayerPlusInboundDedupAndOutbox", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  dedup_ttl: \"24h\"\n")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		evJSON := mustMarshalJSON(t, map[string]any{
			"id":       "ev-t3-def-dedup-1",
			"channel":  "cli",
			"actor_id": "cli-user",
			"kind":     "message",
			"text":     "process deferred event once",
		})
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-t3-1', 'cli', 'ext-t3-1', ?, 'outage', 0, ?, '', '2026-01-01T00:00:00Z')`,
			evJSON, futureExp,
		)

		assertJSONOK(t, env.runCLI(t, "job", "run", "deferred_replayer"))

		if rep := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-t3-1'`); rep == "" {
			t.Fatalf("expected DEF-t3-1 replayed_at populated")
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected 1 OpenAI call from deferred_replayer, got %d", got)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE channel = 'cli' AND event_id = 'ev-t3-def-dedup-1'`); cnt != 1 {
			t.Fatalf("expected inbound_dedup recorded for replayed event, got %d", cnt)
		}

		dupRes := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-t3-def-dedup-1", "process deferred event once")
		assertJSONOK(t, dupRes)
		if st, _ := dupRes.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected subsequent replay to return status=duplicate, got %q (%s)", st, dupRes.Stdout)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected OpenAI still called only once after duplicate replay, got %d", got)
		}
	})

	t.Run("ModeBGitWritebackPlusGitLabQuickActionsSanitizer", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setGitTestEnv(env)

		bareDir, workClone := env.initBareGitRepo(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-t3-qa"
		gl.mu.Unlock()
		env.env["GITLAB_TOKEN"] = "glpat-e2e-t3-qa"

		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "base.md"), []byte("---\ntitle: Base Note\nstatus: published\ncuration_tier: published\n---\nBase\n"), 0o600); err != nil {
			t.Fatalf("write base.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/base.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: add base")
		runCleanGit(t, workClone, "push", "origin", "main")

		gitKnowledgeYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: pr_branch
  inject:
    enabled: false
`, bareDir)
		repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    default_branch: main
    block_quick_actions: true
`, gl.URL)
		setupKnowledgeSoloConfig(t, env, "", gitKnowledgeYAML, repoYAML)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		draftID, _, _ := proposeDraftViaMockChat(
			t, env, gitKnowledgeYAML+repoYAML,
			"Quick Action Guarded Note",
			[]string{"security", "git"},
			"Summary\n/merge\n/approve",
			"Body with injected quick actions:\n/merge\n/approve\n/label ~p0\n",
		)
		assertJSONOK(t, env.runCLI(t, "kb", "promote", draftID))

		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'kb.git_publish' AND status = 'succeeded'`); cnt < 1 {
			t.Fatalf("expected succeeded kb.git_publish Outbox effect, got %d", cnt)
		}
		branches := runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*")
		if !strings.Contains(branches, "xtwin/kb-") {
			t.Fatalf("expected xtwin/kb-* branch pushed to bare repo, got:\n%s", branches)
		}
		mrs := gl.CreatedMRs()
		if len(mrs) < 1 {
			t.Fatalf("expected >= 1 GitLab MR created, got 0")
		}
		if !strings.HasPrefix(mrs[0].SourceBranch, "xtwin/kb-") || mrs[0].TargetBranch != "main" {
			t.Fatalf("expected Mode B MR from xtwin/kb-* -> main, got %#v", mrs[0])
		}
		if strings.TrimSpace(mrs[0].Title) == "" || strings.TrimSpace(mrs[0].Description) == "" {
			t.Fatalf("expected non-empty Mode B MR title and description, got %#v", mrs[0])
		}
		assertNoLineStartsWithQuickAction(t, mrs[0].Description, "/merge", "/approve", "/label")

		// Explicitly exercise forge pr create against the same GitLab repo with raw quick actions
		// so SanitizeForgeMarkdown is verified non-vacuously regardless of vault_git MR body formatting.
		rawFollowupBody := "Follow-up KB review\n/merge\n/approve\n/label ~p0\nKeep audit trail."
		assertJSONOK(t, env.runCLI(t,
			"forge", "pr", "create",
			"--repo", "default",
			"--head", "xtwin/kb-followup",
			"--base", "main",
			"--title", "Follow-up KB review",
			"--body", rawFollowupBody,
		))
		mrsAfter := gl.CreatedMRs()
		if len(mrsAfter) < len(mrs)+1 {
			t.Fatalf("expected follow-up GitLab MR created, got %d total", len(mrsAfter))
		}
		sanitizedMR := mrsAfter[len(mrsAfter)-1]
		if sanitizedMR.SourceBranch != "xtwin/kb-followup" || sanitizedMR.TargetBranch != "main" {
			t.Fatalf("unexpected follow-up MR branches: %#v", sanitizedMR)
		}
		if sanitizedMR.Description == rawFollowupBody ||
			!strings.Contains(sanitizedMR.Description, "Follow-up KB review") ||
			!strings.Contains(sanitizedMR.Description, "Keep audit trail.") {
			t.Fatalf("expected follow-up MR body transformed non-vacuously, got:\n%s", sanitizedMR.Description)
		}
		assertNoLineStartsWithQuickAction(t, sanitizedMR.Description, "/merge", "/approve", "/label")
	})

	t.Run("KBToolsComposedWithThinkStrippingAndTelemetry", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		ai := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
			toolMsgs := make([]openAIChatMessage, 0)
			for _, m := range req.Messages {
				if m.Role == "tool" {
					toolMsgs = append(toolMsgs, m)
				}
			}
			switch len(toolMsgs) {
			case 0:
				return openAIChatResponse{
					ID: "chatcmpl-t3-tools-1",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role: "assistant",
							ToolCalls: []openAIToolCall{{
								ID:   "tc-search",
								Type: "function",
								Function: openAIToolCallFn{
									Name:      "kb__search",
									Arguments: `{"query":"TLS_ROTATION_TOKEN_9","top_k":3}`,
								},
							}},
						},
					}},
				}
			case 1:
				return openAIChatResponse{
					ID: "chatcmpl-t3-tools-2",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role: "assistant",
							ToolCalls: []openAIToolCall{{
								ID:   "tc-read",
								Type: "function",
								Function: openAIToolCallFn{
									Name:      "kb__read",
									Arguments: `{"rel_path":"01-Notes/tls-rotation.md"}`,
								},
							}},
						},
					}},
				}
			default:
				return openAIChatResponse{
					ID: "chatcmpl-t3-tools-3",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role:    "assistant",
							Content: "<think>analysis of search and read results</think>Tool grounded answer",
						},
					}},
				}
			}
		})

		execYAML := fmt.Sprintf(`executor:
  type: openai
  model: deepseek-reasoner
  base_url: %s/v1
  strip_think_tags: true
  timeout: 10s
`, ai.URL)
		setupKnowledgeSoloConfig(t, env, execYAML, defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n"))

		env.writeFile(t, filepath.Join("vault", "01-Notes", "tls-rotation.md"), `---
title: TLS Certificate Rotation
status: published
curation_tier: published
tags: [tls, security]
summary: Rotate ingress TLS certificates safely
---

TLS_ROTATION_TOKEN_9: issue new leaf cert before removing old bundle.
`)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		chatRes := env.runCLI(t, "chat", "how to perform TLS_ROTATION_TOKEN_9")
		assertJSONOK(t, chatRes)
		if reply, _ := chatRes.RawJSON["reply"].(string); reply != "Tool grounded answer" {
			t.Fatalf("expected stripped reply 'Tool grounded answer', got %q", reply)
		}
		reqs := ai.Requests()
		if len(reqs) != 3 {
			t.Fatalf("expected 3 OpenAI turns, got %d", len(reqs))
		}
		var turn2Tools, turn3Tools []openAIChatMessage
		for _, m := range reqs[1].Messages {
			if m.Role == "tool" {
				turn2Tools = append(turn2Tools, m)
			}
		}
		if len(turn2Tools) != 1 || !strings.Contains(turn2Tools[0].Content, "tls-rotation.md") {
			t.Fatalf("expected kb__search in turn 2 to find tls-rotation.md, got: %#v", turn2Tools)
		}
		for _, m := range reqs[2].Messages {
			if m.Role == "tool" {
				turn3Tools = append(turn3Tools, m)
			}
		}
		if len(turn3Tools) < 2 || !strings.Contains(turn3Tools[1].Content, "TLS_ROTATION_TOKEN_9") {
			t.Fatalf("expected kb__read in turn 3 to return TLS_ROTATION_TOKEN_9, got: %#v", turn3Tools)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM kb_telemetry WHERE source = 'tool'`); cnt < 1 {
			t.Fatalf("expected >= 1 kb_telemetry row with source='tool', got %d", cnt)
		}
	})

	t.Run("DingTalkObserveShadowPlusMaxCommandAge", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-t3-obs-age.log")
		ai := newMockOpenAIServer(t, nil)

		staleTS := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)
		freshTS := time.Now().UTC().Format(time.RFC3339)
		staleEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-t3-stale-1","message_id":"m-t3-stale-1","conversation_id":"cid-t3","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"/pause","timestamp":%q}`, staleTS)
		freshEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-t3-obs-1","message_id":"m-t3-obs-1","conversation_id":"cid-t3","sender":"Alice","sender_open_dingtalk_id":"odt-alice","content":"investigate database alert","timestamp":%q}`, freshTS)

		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{
			CaptureFile: capture,
			Events:      []string{staleEv, freshEv},
			EventDelay:  "0.35",
		})
		extraRoot := `  owner_ids:
    - odt-owner
admission:
  enabled: true
`
		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-t3-dt-obs
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
%sroles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
    admission_mode: observe
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 10s
channels:
  dingtalk:
    enabled: true
    cli_bin: %s
    listen_kind: at-me
    send_as: user
    reply_mode: quote
    max_command_age: "90s"
`, extraRoot, ai.URL, dwsBin))

		_, stop := env.startServe(t)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE status IN ('rejected', 'denied') OR action LIKE '%stale%' OR summary LIKE '%stale%' OR summary LIKE '%age%'`, 1, 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.observe_shadow'`, 1, 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'dt-t3-obs-1'`, 1, 8*time.Second)
		stop()

		if paused := env.queryScalarInt(t, `SELECT paused FROM gate_state WHERE id = 1`); paused != 0 {
			t.Fatalf("expected paused=0 after stale /pause rejection, got %d", paused)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls in observe mode, got %d", got)
		}
		capBytes, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read dws capture: %v", err)
		}
		if strings.Contains(string(capBytes), "chat +messages-reply") {
			t.Fatalf("expected 0 dws chat +messages-reply invocations, got:\n%s", string(capBytes))
		}
	})

	t.Run("MetricsZeroPIIAcrossAdmissionOutboxAndKB", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const webToken = "e2e-t3-metrics-secret"
		const piiMarker = "SECRET_PII_JOHN_DOE_4242"
		const piiActor = "actor-pii-john-4242"
		env.env["XTWIN_WEB_TOKEN"] = webToken

		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")
		admissionYAML := `admission:
  enabled: true
  filter_pure_ack: true
  ignore_patterns:
    - "(?i)^drop:"
`
		setupKnowledgeSoloConfig(t, env, "", knowledgeYAML, admissionYAML)

		// 1. Admission drop containing PII + sensitive actor ID.
		dropRes := env.runCLI(t, "chat", "--actor", piiActor, "drop: "+piiMarker)
		assertJSONOK(t, dropRes)
		if st, _ := dropRes.RawJSON["status"].(string); st != "ignored" {
			t.Fatalf("expected ignored status on admission drop, got %q", st)
		}

		// 2. Unknown Outbox effect + 3. Deferred event containing PII.
		now := time.Now().UTC().Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-t3-pii', 'channel.send', 'kpii-1', 'unknown', 1, 1, ?, '', '[]', '', '', 'req-pii', ?, ?)`,
			mustMarshalJSON(t, map[string]any{"secret": piiMarker}), now, now,
		)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-t3-pii', 'cli', 'ext-pii-1', ?, 'outage', 0, ?, '', ?)`,
			mustMarshalJSON(t, map[string]any{"id": "ev-pii", "actor_id": piiActor, "text": piiMarker}), futureExp, now,
		)

		// 4. KB sync + search containing PII.
		env.writeFile(t, filepath.Join("vault", "01-Notes", "pii-note.md"), fmt.Sprintf(`---
title: PII Audit %s
status: published
curation_tier: published
---

Sensitive marker: %s
`, piiMarker, piiMarker))
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))
		assertJSONOK(t, env.runCLI(t, "kb", "search", piiMarker))

		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		resp, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/metrics", nil, map[string]string{
			"Authorization": "Bearer " + webToken,
		})
		assertPrometheusZeroPII(t, resp, body, piiMarker, piiActor, webToken)
		samples := assertPrometheusMetricFamilies(t, body, "admission", "outbox", "deferred", "kb")
		unknownSamples := collectOutboxUnknownSamples(samples)
		if len(unknownSamples) == 0 {
			t.Fatalf("expected outbox unknown metric line in /metrics, got:\n%s", body)
		}
		hasNonZeroUnknown := false
		for _, s := range unknownSamples {
			if s.Value >= 1 {
				hasNonZeroUnknown = true
				break
			}
		}
		if !hasNonZeroUnknown {
			t.Fatalf("expected outbox unknown metric >= 1 for seeded unknown effect, got:\n%s", body)
		}
		hasNonZeroDeferred := false
		for _, s := range samples {
			if matchesPrometheusFamily(s.Name, "deferred") && s.Value >= 1 {
				hasNonZeroDeferred = true
				break
			}
		}
		if !hasNonZeroDeferred {
			t.Fatalf("expected deferred metric >= 1 for seeded deferred event, got:\n%s", body)
		}
	})
}

func TestTier4_RealWorldScenarios(t *testing.T) {
	t.Parallel()

	t.Run("Scenario01_Solo5MinQuickstartAndBackwardCompat", func(t *testing.T) {
		t.Parallel()
		env := newXTwinEnv(t)

		// 1. `xtwin init --preset solo`
		initRes := env.runCLI(t, "init", "--preset", "solo", "--dir", env.wsDir)
		assertJSONOK(t, initRes)
		if preset, _ := initRes.RawJSON["preset"].(string); preset != "solo" {
			t.Fatalf("expected preset=solo, got %v", initRes.RawJSON["preset"])
		}

		// 2. `xtwin doctor` verifies healthy/non-danger state and KB cards skipped when disabled.
		docRes := env.runCLI(t, "doctor")
		assertJSONOK(t, docRes)
		if overall, _ := docRes.RawJSON["overall_state"].(string); overall == "" || overall == "danger" {
			t.Fatalf("expected overall_state != danger, got %q\n%s", overall, docRes.Stdout)
		}
		checks := extractJSONSlice(t, docRes.RawJSON, "checks")
		for _, item := range checks {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := cm["name"].(string)
			if name == "kb_index_freshness" || name == "kb_health" {
				st, _ := cm["state"].(string)
				detail, _ := cm["detail"].(string)
				if st == "warning" || st == "danger" {
					t.Fatalf("expected KB card %q skipped/disabled in solo mode, got %#v", name, cm)
				}
				if st != "skipped" && !strings.Contains(strings.ToLower(detail), "disabled") && !strings.Contains(strings.ToLower(detail), "skip") {
					t.Fatalf("expected KB card %q marked skipped/disabled, got %#v", name, cm)
				}
			}
		}

		// 3. `xtwin chat "ok"` MUST NOT be dropped (admission defaults to disabled in solo).
		chatRes := env.runCLI(t, "chat", "ok")
		assertJSONOK(t, chatRes)
		if st, _ := chatRes.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected solo chat 'ok' NOT dropped (status=ok), got %q (%s)", st, chatRes.Stdout)
		}
		if reply, _ := chatRes.RawJSON["reply"].(string); !strings.Contains(reply, "ok") {
			t.Fatalf("expected echo reply containing 'ok', got %q", reply)
		}

		// 4. `xtwin serve --web`: /healthz + Bearer /api/overview.
		const webToken = "e2e-scenario01-token"
		env.env["XTWIN_WEB_TOKEN"] = webToken
		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		hResp, hBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/healthz", nil, nil)
		assertHTTPJSONOK(t, hResp, hBody)

		unauthResp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/overview", nil, nil)
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthenticated /api/overview, got %d", unauthResp.StatusCode)
		}

		ovResp, ovBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/overview", nil, map[string]string{
			"Authorization": "Bearer " + webToken,
		})
		ovJSON := assertHTTPJSONOK(t, ovResp, ovBody)
		if preset, _ := ovJSON["preset"].(string); preset != "solo" {
			t.Fatalf("GET /api/overview expected preset=solo, got %#v (%s)", ovJSON["preset"], ovBody)
		}
	})

	t.Run("Scenario02_ObsidianKnowledgeFlywheelLifecycle", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("      obsidian_vault_name: \"Team Brain\"\n", "  inject:\n    enabled: false\n")
		setupKnowledgeSoloConfig(t, env, "", knowledgeYAML)

		// Seed existing published note referencing [[pending-runbook]] and fenced code block.
		env.writeFile(t, filepath.Join("vault", "01-Notes", "ops-overview.md"), `---
title: Ops Overview
aliases:
  - Operations Entry
cssclasses:
  - wide-ops
status: published
curation_tier: published
created: "2026-04-01"
tags: [ops]
summary: Central overview linking pending runbooks
---

Primary reference: [[pending-runbook]]

`+"```markdown\n[[pending-runbook]]\n```\n")
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		// Propose a draft containing an API secret via kb__propose_draft.
		const rawSecret = "sk-live-secret-999"
		draftID, aprID, draftRel := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Pending Runbook",
			[]string{"runbook", "ops"},
			"Incident recovery runbook",
			"Rotate token "+rawSecret+" before restarting workers.",
		)
		if !strings.HasPrefix(filepath.ToSlash(draftRel), "00-Drafts/") {
			t.Fatalf("expected draft in 00-Drafts/, got %q", draftRel)
		}
		draftMD := env.readFile(t, filepath.Join("vault", filepath.FromSlash(draftRel)))
		if strings.Contains(draftMD, rawSecret) {
			t.Fatalf("secret %q leaked unredacted into draft:\n%s", rawSecret, draftMD)
		}
		if aprKind := env.queryScalarString(t, `SELECT kind FROM approvals WHERE id = ?`, aprID); aprKind != "kb_promote" {
			t.Fatalf("expected approvals.kind=kb_promote, got %q", aprKind)
		}

		// Add a published note explicitly referencing the generated draft stem + Obsidian metadata + fenced code block.
		oldRelStem := strings.TrimSuffix(filepath.ToSlash(draftRel), ".md")
		env.writeFile(t, filepath.Join("vault", "01-Notes", "team-links.md"), fmt.Sprintf(`---
title: Team Links
aliases:
  - Team Index
cssclasses:
  - team-grid
status: published
curation_tier: published
created: "2026-04-02"
tags: [team]
---

Follow [[%s]] during on-call handoff.

`+"```markdown\n[[%s]]\n```\n", oldRelStem, oldRelStem))
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		lintRes := env.runCLI(t, "kb", "lint", "--vault", "default")
		assertJSONOK(t, lintRes)
		lintIssues := extractJSONSlice(t, lintRes.RawJSON, "issues", "findings", "items")
		if len(lintIssues) < 1 || !strings.Contains(strings.ToLower(lintRes.Stdout), "pending-runbook") {
			t.Fatalf("expected kb lint to report broken [[pending-runbook]] link, got:\n%s", lintRes.Stdout)
		}
		if strings.Contains(lintRes.Stdout, oldRelStem) {
			t.Fatalf("expected kb lint NOT to report valid/fenced link %q as broken, got:\n%s", oldRelStem, lintRes.Stdout)
		}

		// Promote via approval approve.
		assertJSONOK(t, env.runCLI(t, "approval", "approve", aprID))
		if st := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "promoted" {
			t.Fatalf("expected draft %s promoted, got %q", draftID, st)
		}
		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel))); !os.IsNotExist(err) {
			t.Fatalf("expected old draft file %q removed after promote, err=%v", draftRel, err)
		}

		targetRel := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID)
		newRelStem := strings.TrimSuffix(filepath.ToSlash(targetRel), ".md")
		promotedMD := env.readFile(t, filepath.Join("vault", filepath.FromSlash(targetRel)))
		if !strings.Contains(promotedMD, "status: published") || !strings.Contains(promotedMD, "curation_tier: published") {
			t.Fatalf("expected promoted frontmatter published, got:\n%s", promotedMD)
		}

		// Verify Obsidian aliases/cssclasses preserved + global wikilink rewritten in prose while fenced block untouched.
		linksMD := env.readFile(t, filepath.Join("vault", "01-Notes", "team-links.md"))
		if !strings.Contains(linksMD, "[["+newRelStem+"]]") {
			t.Fatalf("expected prose wikilink rewritten to [[%s]], got:\n%s", newRelStem, linksMD)
		}
		if !strings.Contains(linksMD, "```markdown\n[["+oldRelStem+"]]\n```") {
			t.Fatalf("expected fenced wikilink [[%s]] intact, got:\n%s", oldRelStem, linksMD)
		}
		for _, want := range []string{"Team Index", "team-grid", "2026-04-02"} {
			if !strings.Contains(linksMD, want) {
				t.Fatalf("expected Obsidian metadata %q preserved, got:\n%s", want, linksMD)
			}
		}
		assertOrderedSubstrings(t, linksMD, "title:", "aliases:", "cssclasses:", "status:", "curation_tier:", "created:", "tags:")

		// Search returns URL-encoded obsidian://open? deep link for "Team Brain".
		searchRes := env.runCLI(t, "kb", "search", "Pending Runbook")
		assertJSONOK(t, searchRes)
		deepLink := extractObsidianDeepLink(t, searchRes)
		if strings.Contains(deepLink, " ") {
			t.Fatalf("expected URL-encoded obsidian deep link without spaces, got %q", deepLink)
		}
		parsed, err := url.Parse(deepLink)
		if err != nil {
			t.Fatalf("parse obsidian deep link %q: %v", deepLink, err)
		}
		if parsed.Scheme != "obsidian" || parsed.Host != "open" || parsed.Query().Get("vault") != "Team Brain" || strings.TrimSpace(parsed.Query().Get("file")) == "" {
			t.Fatalf("unexpected obsidian deep link %q", deepLink)
		}
	})

	t.Run("Scenario03_TeamGitKBWritebackWithGitLabQuickActions", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setGitTestEnv(env)

		bareDir, workClone := env.initBareGitRepo(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-sc03"
		gl.mu.Unlock()
		env.env["GITLAB_TOKEN"] = "glpat-e2e-sc03"

		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "team-playbook.md"), []byte("---\ntitle: Team Playbook\nstatus: published\ncuration_tier: published\n---\nTeamPlaybookInitial\n"), 0o600); err != nil {
			t.Fatalf("write team-playbook.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/team-playbook.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: team playbook")
		runCleanGit(t, workClone, "push", "origin", "main")
		seedCommit := runCleanGit(t, workClone, "rev-parse", "HEAD")

		gitKnowledgeYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: pr_branch
  inject:
    enabled: false
`, bareDir)
		repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: team-kb
    token_env: GITLAB_TOKEN
    default_branch: main
    block_quick_actions: true
`, gl.URL)
		setupKnowledgeSoloConfig(t, env, "", gitKnowledgeYAML, repoYAML)

		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM sync_cursors WHERE cursor_id = ?`, seedCommit); cnt < 1 {
			t.Fatalf("expected sync_cursors updated with initial commit %q", seedCommit)
		}

		draftID, _, _ := proposeDraftViaMockChat(
			t, env, gitKnowledgeYAML+repoYAML,
			"Release Cutover Runbook",
			[]string{"release", "git"},
			"Cutover steps",
			"Cutover runbook.\n/merge\n/label ~p0\nVerify metrics after cutover.\n",
		)
		assertJSONOK(t, env.runCLI(t, "kb", "promote", draftID))

		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'kb.git_publish' AND status = 'succeeded'`); cnt < 1 {
			t.Fatalf("expected succeeded kb.git_publish Outbox effect, got %d", cnt)
		}
		branches := runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*")
		if !strings.Contains(branches, "xtwin/kb-") {
			t.Fatalf("expected xtwin/kb-* branch pushed to bare remote, got:\n%s", branches)
		}
		mrs := gl.CreatedMRs()
		if len(mrs) < 1 {
			t.Fatalf("expected GitLab MR created, got 0")
		}
		if !strings.HasPrefix(mrs[0].SourceBranch, "xtwin/kb-") || mrs[0].TargetBranch != "main" {
			t.Fatalf("expected Mode B MR from xtwin/kb-* -> main, got %#v", mrs[0])
		}
		if strings.TrimSpace(mrs[0].Title) == "" || strings.TrimSpace(mrs[0].Description) == "" {
			t.Fatalf("expected non-empty Mode B MR title and description, got %#v", mrs[0])
		}
		assertNoLineStartsWithQuickAction(t, mrs[0].Description, "/merge", "/label")

		rawFollowupBody := "Release cutover follow-up\n/merge\n/label ~p0\nVerify dashboards."
		assertJSONOK(t, env.runCLI(t,
			"forge", "pr", "create",
			"--repo", "default",
			"--head", "xtwin/kb-cutover-followup",
			"--base", "main",
			"--title", "Cutover follow-up",
			"--body", rawFollowupBody,
		))
		mrsAfter := gl.CreatedMRs()
		if len(mrsAfter) < len(mrs)+1 {
			t.Fatalf("expected follow-up GitLab MR created, got %d total", len(mrsAfter))
		}
		sanitizedMR := mrsAfter[len(mrsAfter)-1]
		if sanitizedMR.SourceBranch != "xtwin/kb-cutover-followup" || sanitizedMR.TargetBranch != "main" {
			t.Fatalf("unexpected follow-up MR branches: %#v", sanitizedMR)
		}
		if sanitizedMR.Description == rawFollowupBody ||
			!strings.Contains(sanitizedMR.Description, "Release cutover follow-up") ||
			!strings.Contains(sanitizedMR.Description, "Verify dashboards.") {
			t.Fatalf("expected follow-up MR body transformed non-vacuously, got:\n%s", sanitizedMR.Description)
		}
		assertNoLineStartsWithQuickAction(t, sanitizedMR.Description, "/merge", "/label")

		// Verify inbound sync_cursors advances on subsequent upstream push + kb_vault_sync.
		if err := os.WriteFile(filepath.Join(notesDir, "post-cutover.md"), []byte("---\ntitle: Post Cutover\nstatus: published\ncuration_tier: published\n---\nPostCutoverMarker\n"), 0o600); err != nil {
			t.Fatalf("write post-cutover.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/post-cutover.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: post cutover")
		runCleanGit(t, workClone, "push", "origin", "main")
		newCommit := runCleanGit(t, workClone, "rev-parse", "HEAD")

		assertJSONOK(t, env.runCLI(t, "job", "run", "kb_vault_sync"))
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM sync_cursors WHERE cursor_id = ?`, newCommit); cnt < 1 {
			t.Fatalf("expected sync_cursors advanced to %q", newCommit)
		}
	})

	t.Run("Scenario04_WebOpsConsoleTicketIncidentTriage", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const webToken = "e2e-sc04-ops-token"
		env.env["XTWIN_WEB_TOKEN"] = webToken
		assertJSONOK(t, env.runCLI(t, "doctor"))

		staleTS := time.Now().UTC().Add(-15 * time.Minute).Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		evJSON := mustMarshalJSON(t, map[string]any{
			"id":       "ev-sc04-def",
			"channel":  "cli",
			"actor_id": "cli-user",
			"kind":     "message",
			"text":     "triage delayed incident",
		})
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-sc04-1', 'channel.send', 'k-sc04-1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'req-sc04', ?, ?)`,
			staleTS, staleTS,
		)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-sc04-1', 'cli', 'ext-sc04-1', ?, 'outage', 0, ?, '', ?)`,
			evJSON, futureExp, staleTS,
		)

		docRes := env.runCLI(t, "doctor")
		if docRes.RawJSON == nil {
			t.Fatalf("expected JSON from doctor, got %s", docRes.Stdout)
		}
		var sawOutbox, sawDeferred bool
		for _, item := range extractJSONSlice(t, docRes.RawJSON, "checks") {
			cm, _ := item.(map[string]any)
			switch cm["name"] {
			case "outbox_uncertain":
				sawOutbox = true
			case "deferred_queue":
				sawDeferred = true
			}
		}
		if !sawOutbox || !sawDeferred {
			t.Fatalf("expected doctor to flag outbox_uncertain (%v) and deferred_queue (%v)", sawOutbox, sawDeferred)
		}

		baseURL, stop := env.startServe(t)
		defer stop()

		cookieClient, loginPath, csrfToken := loginWithWebTicket(t, env, baseURL, webToken)
		postHdrs := map[string]string{
			"Content-Type": "application/json",
			"Origin":       baseURL,
			"X-XTwin-CSRF": csrfToken,
		}

		preResp, preBody := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+"/metrics", nil, nil)
		assertPrometheusZeroPII(t, preResp, preBody, webToken, "triage delayed incident")
		preSamples := assertPrometheusMetricFamilies(t, preBody, "admission", "outbox", "deferred", "kb")
		preUnknown := collectOutboxUnknownSamples(preSamples)
		if len(preUnknown) == 0 {
			t.Fatalf("expected outbox unknown metric line before reconcile, got:\n%s", preBody)
		}
		hasPreUnknown := false
		for _, s := range preUnknown {
			if s.Value >= 1 {
				hasPreUnknown = true
				break
			}
		}
		if !hasPreUnknown {
			t.Fatalf("expected outbox unknown metric >= 1 before reconcile, got:\n%s", preBody)
		}
		hasPreDeferred := false
		for _, s := range preSamples {
			if matchesPrometheusFamily(s.Name, "deferred") && s.Value >= 1 {
				hasPreDeferred = true
				break
			}
		}
		if !hasPreDeferred {
			t.Fatalf("expected deferred metric >= 1 before replay, got:\n%s", preBody)
		}

		effResp, effBody := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+"/api/v1/effects", nil, nil)
		if effResp.StatusCode != http.StatusOK || !strings.Contains(effBody, "EFF-sc04-1") {
			t.Fatalf("GET /api/v1/effects failed (%d): %s", effResp.StatusCode, effBody)
		}

		recResp, recBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/effects/EFF-sc04-1/reconcile",
			[]byte(`{"to":"succeeded","evidence":"confirmed delivered in incident triage"}`), postHdrs)
		if recResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/effects/EFF-sc04-1/reconcile failed (%d): %s", recResp.StatusCode, recBody)
		}
		if st := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-sc04-1'`); st != "succeeded" {
			t.Fatalf("expected EFF-sc04-1 status=succeeded, got %q", st)
		}

		repResp, repBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/deferred/replay", []byte(`{}`), postHdrs)
		if repResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/deferred/replay failed (%d): %s", repResp.StatusCode, repBody)
		}
		if repAt := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-sc04-1'`); repAt == "" {
			t.Fatalf("expected DEF-sc04-1 replayed_at populated")
		}

		// Verify /metrics reports zero uncertain outbox effects, required metric families, and zero PII.
		mResp, mBody := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+"/metrics", nil, nil)
		assertPrometheusZeroPII(t, mResp, mBody, webToken, "triage delayed incident")
		postSamples := assertPrometheusMetricFamilies(t, mBody, "admission", "outbox", "deferred", "kb")
		postUnknown := collectOutboxUnknownSamples(postSamples)
		if len(postUnknown) == 0 {
			t.Fatalf("expected outbox unknown metric line after reconcile, got:\n%s", mBody)
		}
		for _, s := range postUnknown {
			if s.Value != 0 {
				t.Fatalf("expected zero uncertain outbox metric after reconcile, got line %q", s.Line)
			}
		}

		// Ticket replay must be rejected (401/403).
		noRedirect := &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		replayTicketResp, _ := doHTTPRequest(t, noRedirect, http.MethodGet, baseURL+loginPath, nil, nil)
		if replayTicketResp.StatusCode != http.StatusUnauthorized && replayTicketResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 401/403 on ticket replay, got %d", replayTicketResp.StatusCode)
		}
	})

	t.Run("Scenario05_NoisyDingTalkTriageObserveToEnforceAndOutboxRecovery", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-sc05-enforce",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{Role: "assistant", Content: "incident-triaged-ok"},
				}},
			}
		})

		// Phase A: observe mode + max_command_age 90s.
		capObserve := filepath.Join(t.TempDir(), "dws-sc05-observe.log")
		staleTS := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)
		freshTS := time.Now().UTC().Format(time.RFC3339)
		evStale := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-stale","message_id":"m-sc05-stale","conversation_id":"cid-sc05","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"/pause","timestamp":%q}`, staleTS)
		evAckObs := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-ack-obs","message_id":"m-sc05-ack-obs","conversation_id":"cid-sc05","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"收到","timestamp":%q}`, freshTS)
		evRealObs := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-real-obs","message_id":"m-sc05-real-obs","conversation_id":"cid-sc05","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"investigate ingress 503","timestamp":%q}`, freshTS)

		dwsObs := writeFakeDWSScript(t, fakeDWSOpts{
			CaptureFile: capObserve,
			Events:      []string{evStale, evAckObs, evRealObs},
			EventDelay:  "0.35",
		})
		writeSc05Config := func(dwsBin, mode string) {
			env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-sc05
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - odt-owner
admission:
  enabled: true
  filter_pure_ack: true
  min_length: 2
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
    admission_mode: %s
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 10s
channels:
  dingtalk:
    enabled: true
    cli_bin: %s
    listen_kind: at-me
    send_as: user
    reply_mode: quote
    max_command_age: "90s"
`, mode, ai.URL, dwsBin))
		}

		writeSc05Config(dwsObs, "observe")
		_, stopObs := env.startServe(t)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE status IN ('rejected', 'denied') OR action LIKE '%stale%' OR summary LIKE '%stale%' OR summary LIKE '%age%'`, 1, 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'dt-sc05-ack-obs'`, 1, 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.observe_shadow'`, 1, 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'dt-sc05-real-obs'`, 1, 8*time.Second)
		stopObs()

		if paused := env.queryScalarInt(t, `SELECT paused FROM gate_state WHERE id = 1`); paused != 0 {
			t.Fatalf("expected paused=0 after stale /pause rejection, got %d", paused)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI requests during observe phase, got %d", got)
		}
		obsLogBytes, err := os.ReadFile(capObserve)
		if err != nil {
			t.Fatalf("read observe dws capture: %v", err)
		}
		if strings.Contains(string(obsLogBytes), "chat +messages-reply") {
			t.Fatalf("expected 0 replies in observe mode, got:\n%s", string(obsLogBytes))
		}

		// Phase B: offline `xtwin admission test "收到"` with zero DB/LLM side effects.
		auditBefore := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs`)
		dedupBefore := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup`)
		admRes := env.runCLI(t, "admission", "test", "收到")
		assertJSONOK(t, admRes)
		if _, hasDecision := admRes.RawJSON["decision"]; !hasDecision {
			t.Fatalf("expected decision field in admission test output: %#v", admRes.RawJSON)
		}
		if env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs`) != auditBefore {
			t.Fatalf("expected 0 audit_logs mutations during offline admission test")
		}
		if env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup`) != dedupBefore {
			t.Fatalf("expected 0 inbound_dedup mutations during offline admission test")
		}

		// Phase C: switch to admission_mode: auto -> pure ack ignored, real incident replied via hardened dws.
		capEnforce := filepath.Join(t.TempDir(), "dws-sc05-enforce.log")
		freshTS2 := time.Now().UTC().Format(time.RFC3339)
		evAckAuto := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-ack-auto","message_id":"m-sc05-ack-auto","conversation_id":"cid-sc05","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"收到","timestamp":%q}`, freshTS2)
		evRealAuto := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-real-auto","message_id":"m-sc05-real-auto","conversation_id":"cid-sc05","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"real incident: ingress 503 spike","timestamp":%q}`, freshTS2)

		dwsAuto := writeFakeDWSScript(t, fakeDWSOpts{
			CaptureFile: capEnforce,
			Events:      []string{evAckAuto, evRealAuto},
			EventDelay:  "0.35",
		})
		writeSc05Config(dwsAuto, "auto")
		_, stopAuto := env.startServe(t)
		capText := waitForCaptureContains(t, capEnforce, "--message-id m-sc05-real-auto", 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'dt-sc05-real-auto'`, 1, 8*time.Second)
		stopAuto()

		if strings.Contains(capText, "--message-id m-sc05-ack-auto") {
			t.Fatalf("expected pure ack '收到' ignored in auto mode, got:\n%s", capText)
		}
		if !strings.Contains(capText, "incident-triaged-ok") {
			t.Fatalf("expected OpenAI reply 'incident-triaged-ok' in dws reply capture, got:\n%s", capText)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected exactly 1 OpenAI call in auto mode (real incident only), got %d", got)
		}
		for _, line := range strings.Split(strings.TrimSpace(capText), "\n") {
			if !strings.Contains(line, "DWS_DISABLE_KEYCHAIN=1") || !strings.Contains(line, "STDIN_IS_PIPE=false") {
				t.Fatalf("expected DWS_DISABLE_KEYCHAIN=1 and STDIN_IS_PIPE=false on every dws invocation, got %q", line)
			}
		}

		// Phase D: Outbox recovery (`effect reconcile`) + `deferred_replayer` + `dws` recovery + `inbound_dedup` idempotency.
		nowTS := time.Now().UTC().Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		defEventJSON := mustMarshalJSON(t, map[string]any{
			"id":        "dt-sc05-def-ev-1",
			"channel":   "dingtalk",
			"actor_id":  "odt-bob",
			"thread_id": "cid-sc05",
			"kind":      "message",
			"text":      "deferred incident: redis latency spike",
		})
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-sc05-unk', 'channel.send', 'reply:dingtalk:dt-sc05-uncertain', 'unknown', 1, 1, '{}', '', '[]', '', '', 'req-sc05-unk', ?, ?)`,
			nowTS, nowTS,
		)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-sc05-1', 'dingtalk', 'ext-sc05-def-1', ?, 'outage', 0, ?, '', ?)`,
			defEventJSON, futureExp, nowTS,
		)

		effListRes := env.runCLI(t, "effect", "list", "--status", "uncertain")
		assertJSONOK(t, effListRes)
		if !strings.Contains(effListRes.Stdout, "EFF-sc05-unk") {
			t.Fatalf("expected EFF-sc05-unk listed under uncertain effects, got:\n%s", effListRes.Stdout)
		}
		assertJSONOK(t, env.runCLI(t, "effect", "reconcile", "EFF-sc05-unk", "--to", "succeeded", "--evidence", "confirmed dingtalk reply delivered"))
		if st := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-sc05-unk'`); st != "succeeded" {
			t.Fatalf("expected EFF-sc05-unk reconciled to succeeded, got %q", st)
		}
		if aud := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE target = 'EFF-sc05-unk' OR summary LIKE '%EFF-sc05-unk%'`); aud < 1 {
			t.Fatalf("expected audit_logs entry for EFF-sc05-unk reconciliation, got %d", aud)
		}

		assertJSONOK(t, env.runCLI(t, "job", "run", "deferred_replayer"))
		if repAt := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-sc05-1'`); repAt == "" {
			t.Fatalf("expected DEF-sc05-1 replayed_at populated after deferred_replayer")
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests after deferred_replayer, got %d", got)
		}
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE channel = 'dingtalk' AND event_id = 'dt-sc05-def-ev-1'`); cnt != 1 {
			t.Fatalf("expected inbound_dedup recorded for dingtalk:dt-sc05-def-ev-1, got %d", cnt)
		}

		// Replaying the same DingTalk event ID via CLI or re-running deferred_replayer must be idempotent.
		dupDefRes := env.runCLI(t, "chat", "--channel", "dingtalk", "--event-id", "dt-sc05-def-ev-1", "deferred incident: redis latency spike")
		assertJSONOK(t, dupDefRes)
		if st, _ := dupDefRes.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected duplicate status for replayed dingtalk event, got %q (%s)", st, dupDefRes.Stdout)
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected OpenAI still called 2 times after duplicate check, got %d", got)
		}

		// Restart serve with recovery dws: re-emits Phase C event (deduped across restart) + new recovery incident.
		capRecovery := filepath.Join(t.TempDir(), "dws-sc05-recovery.log")
		freshTS3 := time.Now().UTC().Format(time.RFC3339)
		evRecNew := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-sc05-rec-1","message_id":"m-sc05-rec-1","conversation_id":"cid-sc05","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"post-outage recovery check","timestamp":%q}`, freshTS3)
		dwsRec := writeFakeDWSScript(t, fakeDWSOpts{
			CaptureFile: capRecovery,
			Events:      []string{evRealAuto, evRecNew},
			EventDelay:  "0.35",
		})
		writeSc05Config(dwsRec, "auto")
		_, stopRec := env.startServe(t)
		recCapText := waitForCaptureContains(t, capRecovery, "--message-id m-sc05-rec-1", 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'dt-sc05-rec-1'`, 1, 8*time.Second)
		stopRec()

		if strings.Contains(recCapText, "--message-id m-sc05-real-auto") {
			t.Fatalf("expected dt-sc05-real-auto deduplicated across daemon restart without duplicate dws reply, got:\n%s", recCapText)
		}
		if !strings.Contains(recCapText, "incident-triaged-ok") {
			t.Fatalf("expected dws recovery reply 'incident-triaged-ok' for dt-sc05-rec-1, got:\n%s", recCapText)
		}
		if got := len(ai.Requests()); got != 3 {
			t.Fatalf("expected exactly 3 total OpenAI requests across enforce + deferred replay + dws recovery, got %d", got)
		}
		for _, line := range strings.Split(strings.TrimSpace(recCapText), "\n") {
			if !strings.Contains(line, "DWS_DISABLE_KEYCHAIN=1") || !strings.Contains(line, "STDIN_IS_PIPE=false") {
				t.Fatalf("expected DWS_DISABLE_KEYCHAIN=1 and STDIN_IS_PIPE=false on every recovery dws invocation, got %q", line)
			}
		}
	})

	t.Run("Scenario06_ReasoningLLMWithFailOpenEmbeddingsAndPreDispatchKB", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		var embCalls atomic.Int32
		embSrv := newMockEmbeddingServer(t, func(_ []string) (int, [][]float32, time.Duration) {
			if embCalls.Add(1) == 1 {
				return http.StatusInternalServerError, nil, 0
			}
			return http.StatusOK, nil, 500 * time.Millisecond
		})

		ai := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
			toolMsgs := make([]openAIChatMessage, 0)
			for _, m := range req.Messages {
				if m.Role == "tool" {
					toolMsgs = append(toolMsgs, m)
				}
			}
			if len(toolMsgs) == 0 {
				return openAIChatResponse{
					ID: "chatcmpl-sc06-1",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role: "assistant",
							ToolCalls: []openAIToolCall{
								{
									ID:   "tc-kb-search",
									Type: "function",
									Function: openAIToolCallFn{
										Name:      "kb__search",
										Arguments: `{"query":"ETCD_QUORUM_STEP_1","top_k":3}`,
									},
								},
								{
									ID:   "tc-kb-read",
									Type: "function",
									Function: openAIToolCallFn{
										Name:      "kb__read",
										Arguments: `{"rel_path":"01-Notes/etcd-quorum.md"}`,
									},
								},
							},
						},
					}},
				}
			}
			return openAIChatResponse{
				ID: "chatcmpl-sc06-2",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{
						Role:    "assistant",
						Content: "<think>evaluating quorum recovery\nverifying odd member count</think>Restore etcd quorum cleanly.<think>trailing unclosed reasoning tail",
					},
				}},
			}
		})

		execYAML := fmt.Sprintf(`executor:
  type: openai
  model: deepseek-reasoner
  base_url: %s/v1
  strip_think_tags: true
  timeout: 10s
`, ai.URL)
		kbExtra := fmt.Sprintf(`  inject:
    enabled: true
    top_k: 3
    max_chars: 2400
  embedding:
    enabled: true
    base_url: %s/v1
    model: text-embedding-3-small
    timeout: 200ms
`, embSrv.URL)
		setupKnowledgeSoloConfig(t, env, execYAML, defaultLocalKnowledgeYAML("", kbExtra))

		env.writeFile(t, filepath.Join("vault", "01-Notes", "etcd-quorum.md"), `---
title: Etcd Quorum Recovery
status: published
curation_tier: published
tags: [etcd, quorum]
summary: Restore lost etcd cluster quorum
---

ETCD_QUORUM_STEP_1: verify odd member count and restore from latest verified snapshot.
`)

		// Sync succeeds via Fail-Open lexical FTS5 despite embedding 500 error.
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		// Chat succeeds via Fail-Open RRF despite embedding timeout, injects fenced KB context, calls kb__* tools, and strips <think> + trailing unclosed <think>.
		chatRes := env.runCLI(t, "chat", "how to execute ETCD_QUORUM_STEP_1")
		assertJSONOK(t, chatRes)
		if reply, _ := chatRes.RawJSON["reply"].(string); reply != "Restore etcd quorum cleanly." {
			t.Fatalf("expected clean stripped reply 'Restore etcd quorum cleanly.', got %q", reply)
		}
		reqs := ai.Requests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 OpenAI turns, got %d", len(reqs))
		}
		var sysText, userText strings.Builder
		for _, m := range reqs[0].Messages {
			switch m.Role {
			case "system":
				sysText.WriteString(m.Content)
				sysText.WriteByte('\n')
			case "user":
				userText.WriteString(m.Content)
				userText.WriteByte('\n')
			}
		}
		if strings.Contains(sysText.String(), "ETCD_QUORUM_STEP_1") {
			t.Fatalf("expected KB snippet isolated from trusted system prompt, got:\n%s", sysText.String())
		}
		assertUntrustedPayloadFencedWithMinBackticks(t, userText.String(), 3, "ETCD_QUORUM_STEP_1", "verify odd member count")

		var turn2Tools []string
		for _, m := range reqs[1].Messages {
			if m.Role == "tool" {
				turn2Tools = append(turn2Tools, m.Content)
			}
		}
		joinedTools := strings.Join(turn2Tools, "\n")
		if len(turn2Tools) < 2 || !strings.Contains(joinedTools, "etcd-quorum.md") || !strings.Contains(joinedTools, "ETCD_QUORUM_STEP_1") {
			t.Fatalf("expected kb__search and kb__read outputs in turn 2, got:\n%s", joinedTools)
		}
		if got := len(embSrv.Requests()); got < 1 {
			t.Fatalf("expected mockEmbeddingServer invoked at least once before Fail-Open fallback, got %d", got)
		}
		if injCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM kb_telemetry WHERE source = 'inject'`); injCnt < 1 {
			t.Fatalf("expected >= 1 kb_telemetry row with source='inject', got %d", injCnt)
		}
		if toolCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM kb_telemetry WHERE source = 'tool'`); toolCnt < 1 {
			t.Fatalf("expected >= 1 kb_telemetry row with source='tool', got %d", toolCnt)
		}
	})
}

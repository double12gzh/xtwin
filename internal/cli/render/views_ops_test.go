package render

import (
	"bytes"
	"strings"
	"testing"
)

func TestRenderVersionEffectDeferredJobSkillViews(t *testing.T) {
	verPayload := map[string]any{
		"ok":         true,
		"request_id": "cli-ver-9",
		"binary":     "xtwin",
		"version": map[string]any{
			"version":    "v0.1.0-test",
			"git_commit": "deadbeef",
			"git_tag":    "v0.1.0",
			"platform":   "darwin/arm64",
			"go_version": "go1.26.3",
			"build_time": "2026-12-13T00:00:00Z",
			"build_user": "builder",
		},
	}
	var verBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin version", Detail: true, Color: false}).RenderOK(&verBuf, verPayload); err != nil {
		t.Fatalf("version detail failed: %v", err)
	}
	for _, want := range []string{"XTwin Version", "v0.1.0-test", "darwin/arm64", "cli-ver-9"} {
		if !strings.Contains(verBuf.String(), want) {
			t.Fatalf("version output missing %q:\n%s", want, verBuf.String())
		}
	}

	effPayload := map[string]any{
		"ok":     true,
		"status": "uncertain",
		"count":  1,
		"items": []any{
			map[string]any{
				"id":                 "EFF-001",
				"status":             "unknown",
				"effect_kind":        "feishu.send_card",
				"attempt_count":      2,
				"max_attempts":       3,
				"idempotency_key":    "idem-123",
				"reconcile_evidence": "verified manually",
				"updated_at":         "2026-12-12T12:00:00Z",
			},
		},
	}
	var effBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin effect list", Detail: true, Color: false}).RenderOK(&effBuf, effPayload); err != nil {
		t.Fatalf("effect list failed: %v", err)
	}
	for _, want := range []string{"XTwin Outbox Effects", "EFF-001", "2/3", "idem-123"} {
		if !strings.Contains(effBuf.String(), want) {
			t.Fatalf("effect output missing %q:\n%s", want, effBuf.String())
		}
	}

	defPayload := map[string]any{
		"ok":     true,
		"status": "pending",
		"count":  1,
		"items": []any{
			map[string]any{
				"id":           "DEF-1",
				"status":       "pending",
				"source":       "feishu",
				"attempts":     1,
				"max_attempts": 5,
				"expires_at":   "2026-12-14T00:00:00Z",
				"defer_reason": "rate_limited",
			},
		},
	}
	var defBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin deferred list", Detail: false, Color: false}).RenderOK(&defBuf, defPayload); err != nil {
		t.Fatalf("deferred list failed: %v", err)
	}
	for _, want := range []string{"XTwin Deferred Events", "DEF-1", "1/5", "rate_limited"} {
		if !strings.Contains(defBuf.String(), want) {
			t.Fatalf("deferred output missing %q:\n%s", want, defBuf.String())
		}
	}

	jobPayload := map[string]any{
		"ok":                true,
		"scheduler_enabled": true,
		"count":             1,
		"jobs": []any{
			map[string]any{"name": "health_watchdog", "interval": "5m0s", "cron": "", "timezone": "UTC"},
		},
	}
	var jobBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin job list", Detail: false, Color: false}).RenderOK(&jobBuf, jobPayload); err != nil {
		t.Fatalf("job list failed: %v", err)
	}
	for _, want := range []string{"XTwin Background Jobs", "scheduler=enabled", "health_watchdog", "5m0s"} {
		if !strings.Contains(jobBuf.String(), want) {
			t.Fatalf("job list missing %q:\n%s", want, jobBuf.String())
		}
	}

	saPayload := map[string]any{
		"ok":    true,
		"count": 1,
		"items": []any{
			map[string]any{
				"id":                "SCH-001",
				"status":            "pending",
				"target_agent":      "pm",
				"run_at":            "2026-12-13T08:00:00Z",
				"post_check_status": "none",
				"prompt":            "check open PRs",
			},
		},
	}
	var saBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin job scheduled", Detail: false, Color: false}).RenderOK(&saBuf, saPayload); err != nil {
		t.Fatalf("job scheduled failed: %v", err)
	}
	for _, want := range []string{"XTwin Scheduled Actions", "SCH-001", "check open PRs"} {
		if !strings.Contains(saBuf.String(), want) {
			t.Fatalf("job scheduled missing %q:\n%s", want, saBuf.String())
		}
	}

	skillListPayload := map[string]any{
		"ok":    true,
		"count": 1,
		"skills": []any{
			map[string]any{
				"name":        "xtwin-ops",
				"files":       5,
				"digest":      strings.Repeat("a", 64),
				"description": "Day-2 operations guide",
			},
		},
	}
	var slBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin skill list", Detail: false, Color: false}).RenderOK(&slBuf, skillListPayload); err != nil {
		t.Fatalf("skill list failed: %v", err)
	}
	for _, want := range []string{"XTwin Bundled Skills", "xtwin-ops", "aaaaaaaaaaaa"} {
		if !strings.Contains(slBuf.String(), want) {
			t.Fatalf("skill list missing %q:\n%s", want, slBuf.String())
		}
	}

	skillStatusPayload := map[string]any{
		"ok":         true,
		"target_dir": "/home/u/.agents/skills",
		"count":      1,
		"items": []any{
			map[string]any{
				"name":             "xtwin-setup",
				"status":           "up_to_date",
				"bundled_digest":   strings.Repeat("b", 64),
				"installed_digest": strings.Repeat("b", 64),
				"path":             "/home/u/.agents/skills/xtwin-setup",
			},
		},
	}
	var ssBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin skill status", Detail: false, Color: false}).RenderOK(&ssBuf, skillStatusPayload); err != nil {
		t.Fatalf("skill status failed: %v", err)
	}
	for _, want := range []string{"XTwin Skill Status", "up_to_date", "xtwin-setup"} {
		if !strings.Contains(ssBuf.String(), want) {
			t.Fatalf("skill status missing %q:\n%s", want, ssBuf.String())
		}
	}
}

func TestRenderChannelPluginMCPRouteEvalViews(t *testing.T) {
	chPayload := map[string]any{
		"ok":    true,
		"count": 1,
		"channels": []any{
			map[string]any{"name": "feishu", "state": "warning", "detail": "token expires soon", "action_hint": "re-auth lark-cli"},
		},
	}
	var chBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin channel list", Detail: false, Color: false}).RenderOK(&chBuf, chPayload); err != nil {
		t.Fatalf("channel list failed: %v", err)
	}
	for _, want := range []string{"XTwin Channels", "feishu", "Action Hints:", "re-auth lark-cli"} {
		if !strings.Contains(chBuf.String(), want) {
			t.Fatalf("channel output missing %q:\n%s", want, chBuf.String())
		}
	}

	plPayload := map[string]any{
		"ok":          true,
		"plugins_dir": "/ws/plugins",
		"count":       1,
		"plugins": []any{
			map[string]any{"name": "feishu", "kind": "channel", "transport": "builtin", "version": "1.0.0", "audit_status": "passed", "source": "internal"},
		},
	}
	var plBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin plugin list", Detail: false, Color: false}).RenderOK(&plBuf, plPayload); err != nil {
		t.Fatalf("plugin list failed: %v", err)
	}
	for _, want := range []string{"XTwin Plugins", "/ws/plugins", "feishu", "passed"} {
		if !strings.Contains(plBuf.String(), want) {
			t.Fatalf("plugin output missing %q:\n%s", want, plBuf.String())
		}
	}

	mcpPayload := map[string]any{
		"ok":           true,
		"server_count": 1,
		"tool_count":   1,
		"tools": []any{
			map[string]any{
				"server":         "kb",
				"name":           "search",
				"qualified_name": "kb__search",
				"description":    "Search vault notes",
				"input_schema":   map[string]any{"properties": map[string]any{"query": map[string]any{"type": "string"}}},
			},
		},
	}
	var mcpBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin mcp list", Detail: true, Color: false}).RenderOK(&mcpBuf, mcpPayload); err != nil {
		t.Fatalf("mcp list failed: %v", err)
	}
	for _, want := range []string{"XTwin MCP Tools", "kb__search", "params: query"} {
		if !strings.Contains(mcpBuf.String(), want) {
			t.Fatalf("mcp output missing %q:\n%s", want, mcpBuf.String())
		}
	}

	evalPayload := map[string]any{
		"ok":              true,
		"total":           2,
		"passed":          1,
		"failed":          1,
		"pass_rate":       0.5,
		"live_classifier": false,
		"latency_p50_us":  120,
		"latency_p95_us":  300,
		"per_agent": map[string]any{
			"pm": map[string]any{"tp": 1, "fp": 0, "fn": 1, "precision": 1.0, "recall": 0.5, "f1": 0.667},
		},
		"per_decision": map[string]any{
			"allow": map[string]any{"tp": 1, "fp": 1, "fn": 0, "precision": 0.5, "recall": 1.0, "f1": 0.667},
		},
		"cases": []any{
			map[string]any{"id": "c1", "pass": true, "decision": "allow", "target_agent": "pm", "mode": "AUTO", "latency_us": 120},
			map[string]any{"id": "c2", "pass": false, "decision": "allow", "target_agent": "coder", "mode": "AUTO", "latency_us": 300, "mismatches": []any{"expected agent pm"}},
		},
	}
	var evalCompact bytes.Buffer
	if err := New(Options{CommandPath: "xtwin route eval", Detail: false, Color: false}).RenderOK(&evalCompact, evalPayload); err != nil {
		t.Fatalf("route eval compact failed: %v", err)
	}
	if !strings.Contains(evalCompact.String(), "c2") || strings.Contains(evalCompact.String(), "Per-Agent Metrics") {
		t.Fatalf("compact route eval should show failing case only:\n%s", evalCompact.String())
	}

	var evalDetail bytes.Buffer
	if err := New(Options{CommandPath: "xtwin route eval", Detail: true, Color: false}).RenderOK(&evalDetail, evalPayload); err != nil {
		t.Fatalf("route eval detail failed: %v", err)
	}
	for _, want := range []string{"Per-Agent Metrics", "Per-Decision Metrics", "0.667"} {
		if !strings.Contains(evalDetail.String(), want) {
			t.Fatalf("detail route eval missing %q:\n%s", want, evalDetail.String())
		}
	}
}

package render

import (
	"bytes"
	"strings"
	"testing"
)

func TestRenderApprovalAndTaskAndAuditViews(t *testing.T) {
	aprPayload := map[string]any{
		"ok":         true,
		"request_id": "cli-apr-1",
		"count":      1,
		"items": []any{
			map[string]any{
				"id":           "APR-044",
				"status":       "pending",
				"kind":         "draft_reply",
				"target_agent": "12345678-1234-1234-1234-1234567890ab",
				"channel":      "feishu",
				"subject":      "[架构契约] ZX-005 zhangxun_rec /version 增加只读字段",
				"updated_at":   "2026-12-12T15:12:24Z",
				"payload_json": `{"question":"确认发布方案？","options":["📤 发送","🛠️ 转交修复"],"draft_reply":"## Stage 1 摘要\n详细内容","source_url":"https://example.com/doc/1","metadata":{"external_id":"ZHANGXUN-27"}}`,
			},
		},
	}

	var aprCompact bytes.Buffer
	if err := New(Options{CommandPath: "xtwin approval list", Detail: false, Color: false}).RenderOK(&aprCompact, aprPayload); err != nil {
		t.Fatalf("approval list compact failed: %v", err)
	}
	aprOut := aprCompact.String()
	for _, want := range []string{"XTwin Approvals", "1 pending", "APR-044", "12345678", "feishu"} {
		if !strings.Contains(aprOut, want) {
			t.Fatalf("approval compact missing %q:\n%s", want, aprOut)
		}
	}

	var aprDetail bytes.Buffer
	if err := New(Options{CommandPath: "xtwin approval list", Detail: true, Color: false}).RenderOK(&aprDetail, aprPayload); err != nil {
		t.Fatalf("approval list detail failed: %v", err)
	}
	for _, want := range []string{"ZHANGXUN-27", "确认发布方案？", "📤 发送 | 🛠️ 转交修复", "https://example.com/doc/1", "cli-apr-1"} {
		if !strings.Contains(aprDetail.String(), want) {
			t.Fatalf("approval detail missing %q:\n%s", want, aprDetail.String())
		}
	}

	taskPayload := map[string]any{
		"ok":         true,
		"request_id": "cli-task-1",
		"count":      1,
		"tasks": []any{
			map[string]any{
				"id":         "ZHANGXUN-27",
				"status":     "in_progress",
				"agent_name": "abcdef01-0000-0000-0000-000000000000",
				"repo":       "zhangxun_rec",
				"pr_number":  42,
				"title":      "ZX-005 /version endpoint",
				"updated_at": "2026-12-12T15:00:00Z",
				"worktree":   "/tmp/wt/42",
			},
		},
	}
	var taskBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin task list", Detail: false, Color: false}).RenderOK(&taskBuf, taskPayload); err != nil {
		t.Fatalf("task list compact failed: %v", err)
	}
	for _, want := range []string{"XTwin Tasks", "ZHANGXUN-27", "abcdef01", "zhangxun_rec #42"} {
		if !strings.Contains(taskBuf.String(), want) {
			t.Fatalf("task compact missing %q:\n%s", want, taskBuf.String())
		}
	}

	auditPayload := map[string]any{
		"ok":         true,
		"request_id": "cli-aud-1",
		"count":      1,
		"items": []any{
			map[string]any{
				"id":          101,
				"created_at":  "2026-12-12T17:12:15Z",
				"actor":       "web:console",
				"action":      "approval.ignore_draft",
				"target":      "APR-045",
				"status":      "ok",
				"duration_ms": 12,
				"summary":     "ignored stale draft after QA approval",
				"request_id":  "req-inside-1",
			},
		},
	}
	var audBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin audit list", Detail: true, Color: false}).RenderOK(&audBuf, auditPayload); err != nil {
		t.Fatalf("audit detail failed: %v", err)
	}
	for _, want := range []string{"XTwin Audit Trail", "#101", "approval.ignore_draft", "req-inside-1", "cli-aud-1"} {
		if !strings.Contains(audBuf.String(), want) {
			t.Fatalf("audit detail missing %q:\n%s", want, audBuf.String())
		}
	}
}

func TestRenderUsageAndWhyAndSecurityAndKBViews(t *testing.T) {
	usagePayload := map[string]any{
		"ok":         true,
		"request_id": "cli-usg-1",
		"workspace":  "aiv5",
		"hard_stop":  true,
		"summary": map[string]any{
			"month":               "2026-12",
			"risk_level":          "warning",
			"total_cost_usd":      42.5,
			"monthly_limit_usd":   100.0,
			"projected_month_usd": 85.0,
			"used_percent":        42.5,
			"total_tokens":        12000,
			"prompt_tokens":       8000,
			"cache_read_tokens":   3000,
			"completion_tokens":   1000,
			"calls":               14,
			"by_agent": []any{
				map[string]any{"agent_name": "coder", "calls": 10, "prompt_tokens": 6000, "cache_read_tokens": 2500, "completion_tokens": 800, "total_tokens": 9300, "cost_usd": 31.25},
			},
		},
	}
	var usageBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin usage summary", Detail: false, Color: false}).RenderOK(&usageBuf, usagePayload); err != nil {
		t.Fatalf("usage summary failed: %v", err)
	}
	for _, want := range []string{"XTwin Token Usage", "hard_stop: ON", "42.5%", "coder", "$31.2500"} {
		if !strings.Contains(usageBuf.String(), want) {
			t.Fatalf("usage output missing %q:\n%s", want, usageBuf.String())
		}
	}

	whyPayload := map[string]any{
		"ok":  true,
		"ref": "APR-045",
		"summary": map[string]any{
			"primary_request_id": "req-xyz",
			"task_count":         1,
			"approval_count":     1,
			"total_tokens":       250,
			"total_cost_usd":     0.01,
		},
		"timeline": []any{
			map[string]any{"timestamp": "2026-12-12T10:00:00Z", "kind": "approval", "action": "approval.create", "status": "pending", "ref_id": "APR-045", "actor": "multica", "summary": "created draft reply"},
			map[string]any{"timestamp": "2026-12-12T10:05:00Z", "kind": "audit", "action": "approval.ignore_draft", "status": "ok", "ref_id": "APR-045", "actor": "web", "summary": "owner ignored draft"},
		},
	}
	var whyBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin why", Detail: false, Color: false}).RenderOK(&whyBuf, whyPayload); err != nil {
		t.Fatalf("why trace failed: %v", err)
	}
	for _, want := range []string{"XTwin Why Trace · APR-045", "req=req-xyz", "● ", "│   created draft reply", "└   owner ignored draft"} {
		if !strings.Contains(whyBuf.String(), want) {
			t.Fatalf("why output missing %q:\n%s", want, whyBuf.String())
		}
	}

	secPayload := map[string]any{
		"ok":          false,
		"code":        5001,
		"error":       "security scan detected high-risk redline",
		"action_hint": "review redlines before enabling plugin",
		"report": map[string]any{
			"target_path":  "plugins/bad-pack",
			"verdict":      "high_risk",
			"risk_score":   95,
			"max_severity": "high",
			"stats":        map[string]any{"files_scanned": 3, "files_skipped": 0, "raw_findings": 2, "redline_hits": 1, "denoised_hits": 1},
			"findings": []any{
				map[string]any{"rule_id": "SEC-EXEC-1", "severity": "high", "redline": true, "file": "run.sh", "line": 12, "file_role": "executable", "message": "curl piped to sh"},
				map[string]any{"rule_id": "SEC-DOC-1", "severity": "low", "denoised": true, "denoise_reason": "doc example", "file": "README.md", "line": 4, "file_role": "doc", "message": "example command"},
			},
		},
	}
	var secCompact bytes.Buffer
	if err := New(Options{CommandPath: "xtwin security scan", Detail: false, Color: false}).RenderJSON(&secCompact, secPayload); err != nil {
		t.Fatalf("security scan compact failed: %v", err)
	}
	secOut := secCompact.String()
	for _, want := range []string{"XTwin Security Scan", "high_risk", "[REDLINE]", "Action Hint: review redlines", "1 denoised finding(s) hidden"} {
		if !strings.Contains(secOut, want) {
			t.Fatalf("security compact missing %q:\n%s", want, secOut)
		}
	}
	if strings.Contains(secOut, "SEC-DOC-1") {
		t.Fatalf("compact security scan should hide denoised finding SEC-DOC-1:\n%s", secOut)
	}

	var secDetail bytes.Buffer
	if err := New(Options{CommandPath: "xtwin security scan", Detail: true, Color: false}).RenderJSON(&secDetail, secPayload); err != nil {
		t.Fatalf("security scan detail failed: %v", err)
	}
	if !strings.Contains(secDetail.String(), "SEC-DOC-1") || !strings.Contains(secDetail.String(), "doc example") {
		t.Fatalf("detail security scan should include denoised finding:\n%s", secDetail.String())
	}

	kbSearchPayload := map[string]any{
		"ok":          true,
		"query":       "healthz",
		"total":       1,
		"vector_used": true,
		"hits": []any{
			map[string]any{"title": "Health Check Contract", "status": "published", "vault_id": "vault-main", "rel_path": "architecture/health.md", "score": 0.912, "snippet": "GET /healthz returns 200 OK"},
		},
	}
	var kbSearchBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin kb search", Detail: false, Color: false}).RenderOK(&kbSearchBuf, kbSearchPayload); err != nil {
		t.Fatalf("kb search failed: %v", err)
	}
	for _, want := range []string{"XTwin Knowledge Search", "vector=used", "Health Check Contract", "vault-main/architecture/health.md"} {
		if !strings.Contains(kbSearchBuf.String(), want) {
			t.Fatalf("kb search missing %q:\n%s", want, kbSearchBuf.String())
		}
	}

	kbLintPayload := map[string]any{
		"ok":          true,
		"vault_count": 1,
		"scanned":     17,
		"issue_count": 1,
		"duration_ms": 8,
		"summary":     map[string]any{"broken_wikilinks": 1, "invalid_frontmatter": 0, "expired_notes": 0, "zombie_notes": 0},
		"issues": []any{
			map[string]any{"severity": "warning", "kind": "broken_wikilink", "vault_id": "vault-main", "rel_path": "index.md", "message": "missing [[missing-note]]", "hint": "create or fix wikilink"},
		},
	}
	var kbLintBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin kb lint", Detail: false, Color: false}).RenderOK(&kbLintBuf, kbLintPayload); err != nil {
		t.Fatalf("kb lint failed: %v", err)
	}
	for _, want := range []string{"XTwin Knowledge Lint", "broken_wikilinks=1", "broken_wikilink", "vault-main/index.md"} {
		if !strings.Contains(kbLintBuf.String(), want) {
			t.Fatalf("kb lint missing %q:\n%s", want, kbLintBuf.String())
		}
	}
}

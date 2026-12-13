package render

import (
	"bytes"
	"strings"
	"testing"
)

func TestResolveFormatAndColor(t *testing.T) {
	cases := []struct {
		name         string
		flagVal      string
		flagExplicit bool
		envVal       string
		isTTY        bool
		want         string
		wantErr      bool
	}{
		{name: "auto_tty_pretty", flagVal: "auto", isTTY: true, want: FormatPretty},
		{name: "auto_pipe_json", flagVal: "auto", isTTY: false, want: FormatJSON},
		{name: "env_overrides_default_auto", flagVal: "auto", envVal: "pretty", isTTY: false, want: FormatPretty},
		{name: "explicit_flag_overrides_env", flagVal: "json", flagExplicit: true, envVal: "pretty", isTTY: true, want: FormatJSON},
		{name: "invalid_flag", flagVal: "yaml", flagExplicit: true, isTTY: true, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveFormat(tc.flagVal, tc.flagExplicit, tc.envVal, tc.isTTY)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (format=%q)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("ResolveFormat() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	if !ShouldUseColor(false, true) {
		t.Fatalf("expected color enabled on normal TTY")
	}
	if ShouldUseColor(true, true) {
		t.Fatalf("expected --no-color to disable ANSI color")
	}
	if ShouldUseColor(false, false) {
		t.Fatalf("expected non-TTY to disable ANSI color")
	}
	t.Setenv("NO_COLOR", "1")
	if ShouldUseColor(false, true) {
		t.Fatalf("expected NO_COLOR env to disable ANSI color")
	}
}

func TestDisplayWidthAndTruncation(t *testing.T) {
	if got := displayWidth("hello"); got != 5 {
		t.Fatalf("displayWidth ASCII = %d, want 5", got)
	}
	if got := displayWidth("中文AB"); got != 6 {
		t.Fatalf("displayWidth CJK = %d, want 6", got)
	}
	colored := "\x1b[32mhealthy\x1b[0m"
	if got := displayWidth(colored); got != 7 {
		t.Fatalf("displayWidth ANSI = %d, want 7", got)
	}
	trunc := truncateWidth("line1\n   line2\tvery long details here", 16)
	if !strings.HasSuffix(trunc, "…") || displayWidth(trunc) > 16 {
		t.Fatalf("unexpected truncateWidth output: %q (width=%d)", trunc, displayWidth(trunc))
	}
}

func TestRenderServicePSCompactAndDetail(t *testing.T) {
	payload := map[string]any{
		"ok":             true,
		"code":           0,
		"request_id":     "cli-ps-1",
		"goos":           "darwin",
		"current_binary": "/usr/local/bin/xtwin",
		"count":          2,
		"running_count":  2,
		"stale_count":    1,
		"conflicts": []any{
			map[string]any{
				"kind":       "web_addr",
				"value":      "127.0.0.1:8090",
				"workspaces": []any{"a", "b"},
				"detail":     "port collision",
			},
		},
		"workspaces": []any{
			map[string]any{
				"alias":         "demo",
				"name":          "xtwin-workspace",
				"preset":        "rd-team",
				"runtime_dir":   "/home/u/.xtwin/demo",
				"source_dir":    "/src/demo",
				"service_label": "io.xtwin.demo",
				"executor":      "multica",
				"channels":      []any{"dingtalk"},
				"gate_mode":     "ALL_MANUAL",
				"overall_state": "healthy",
				"service": map[string]any{
					"installed":    true,
					"running":      true,
					"pid":          1234,
					"binary_stale": true,
					"service_file": "/LaunchAgents/io.xtwin.demo.plist",
					"binary_path":  "/old/xtwin",
					"detail":       "launchd running",
				},
				"web": map[string]any{
					"enabled":    true,
					"addr":       "127.0.0.1:8090",
					"url":        "http://127.0.0.1:8090",
					"healthz_ok": true,
				},
			},
		},
	}

	var compactBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin service ps", Detail: false, Color: false}).RenderOK(&compactBuf, payload); err != nil {
		t.Fatalf("RenderOK compact failed: %v", err)
	}
	compact := compactBuf.String()
	for _, want := range []string{"XTwin Services", "demo", "running (stale)", "1234", "127.0.0.1:8090 (ok)", "Conflicts:", "--detail"} {
		if !strings.Contains(compact, want) {
			t.Fatalf("compact service ps missing %q:\n%s", want, compact)
		}
	}
	if strings.Contains(compact, "/LaunchAgents/io.xtwin.demo.plist") {
		t.Fatalf("compact mode should hide service_file path:\n%s", compact)
	}

	var detailBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin service ps", Detail: true, Color: false}).RenderOK(&detailBuf, payload); err != nil {
		t.Fatalf("RenderOK detail failed: %v", err)
	}
	detailOut := detailBuf.String()
	for _, want := range []string{"/LaunchAgents/io.xtwin.demo.plist", "runtime_dir:", "cli-ps-1", "current_binary:"} {
		if !strings.Contains(detailOut, want) {
			t.Fatalf("detail service ps missing %q:\n%s", want, detailOut)
		}
	}
}

func TestRenderDoctorSortingAndDetail(t *testing.T) {
	longDetail := "14 workspace paths inside TCC:\n" + strings.Repeat("/Users/example/Documents/repo-very-long-name\n", 4)
	payload := map[string]any{
		"ok":            false,
		"exit_code":     1,
		"overall_state": "warning",
		"workspace":     "acme-ops",
		"preset":        "team",
		"executor_type": "multica",
		"gate_mode":     "AUTO_LOW_RISK",
		"paused":        false,
		"plugin_count":  2,
		"mcp_count":     1,
		"checked_at":    "2026-12-13T00:00:00Z",
		"request_id":    "cli-doc-1",
		"checks": []any{
			map[string]any{"name": "workspace_config", "kind": "core", "state": "healthy", "detail": "loaded config.yaml"},
			map[string]any{"name": "macos_tcc_paths", "kind": "host", "state": "warning", "detail": longDetail, "action_hint": "relocate outside Documents"},
		},
	}

	var compactBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin doctor", Detail: false, Color: false}).RenderJSON(&compactBuf, payload); err != nil {
		t.Fatalf("RenderJSON doctor compact failed: %v", err)
	}
	compact := compactBuf.String()
	warnIdx := strings.Index(compact, "macos_tcc_paths")
	okIdx := strings.Index(compact, "workspace_config")
	if warnIdx == -1 || okIdx == -1 || warnIdx > okIdx {
		t.Fatalf("expected warning check sorted before healthy check:\n%s", compact)
	}
	if !strings.Contains(compact, "Action Hints:") || !strings.Contains(compact, "relocate outside Documents") {
		t.Fatalf("expected action hints in doctor compact output:\n%s", compact)
	}

	var detailBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin doctor", Detail: true, Color: false}).RenderJSON(&detailBuf, payload); err != nil {
		t.Fatalf("RenderJSON doctor detail failed: %v", err)
	}
	detailOut := detailBuf.String()
	if !strings.Contains(detailOut, "checked_at:") || strings.Contains(detailOut, "DETAIL  ") {
		t.Fatalf("expected full multi-line check blocks in doctor detail output:\n%s", detailOut)
	}
}

func TestRenderWorkspaceListDeepAndGenericFail(t *testing.T) {
	wsPayload := map[string]any{
		"ok":              true,
		"code":            0,
		"home_dir":        "/home/u",
		"current_binary":  "/usr/local/bin/xtwin",
		"count":           1,
		"running_count":   1,
		"healthy_count":   1,
		"attention_total": 3,
		"workspaces": []any{
			map[string]any{
				"alias":         "acme-ops",
				"name":          "acme-ops",
				"preset":        "team",
				"runtime_dir":   "/home/u/.xtwin/acme-ops",
				"overall_state": "healthy",
				"executor":      "multica",
				"channels":      []any{"feishu"},
				"gate_mode":     "AUTO_LOW_RISK",
				"service":       map[string]any{"installed": true, "running": true},
				"web":           map[string]any{"enabled": true, "addr": "127.0.0.1:8790", "healthz_ok": true},
				"deep": map[string]any{
					"attention_total":   3,
					"pending_approvals": 2,
					"kb_notes":          17,
					"month_spend_usd":   1.25,
				},
			},
		},
	}

	var wsBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin workspace list", Detail: false, Color: false}).RenderOK(&wsBuf, wsPayload); err != nil {
		t.Fatalf("RenderOK workspace list failed: %v", err)
	}
	wsOut := wsBuf.String()
	for _, want := range []string{"ATTENTION", "APPROVALS", "SPEND", "$1.2500", "acme-ops"} {
		if !strings.Contains(wsOut, want) {
			t.Fatalf("workspace list output missing %q:\n%s", want, wsOut)
		}
	}

	var genBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin gate status", Detail: false, Color: false}).RenderOK(&genBuf, map[string]any{
		"ok":         true,
		"code":       0,
		"request_id": "cli-gen-1",
		"mode":       "AUTO_LOW_RISK",
		"items":      []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}},
	}); err != nil {
		t.Fatalf("RenderOK generic failed: %v", err)
	}
	if !strings.Contains(genBuf.String(), "2 item(s)") {
		t.Fatalf("expected summarized item count in generic compact view:\n%s", genBuf.String())
	}

	var failBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin doctor", Detail: true, Color: false}).RenderFail(&failBuf, map[string]any{
		"ok":          false,
		"code":        2001,
		"category":    "CONFIG",
		"error":       "config not found",
		"action_hint": "run xtwin init",
		"request_id":  "cli-fail-1",
	}); err != nil {
		t.Fatalf("RenderFail failed: %v", err)
	}
	failOut := failBuf.String()
	for _, want := range []string{"[2001]", "config not found", "Hint: run xtwin init", "cli-fail-1"} {
		if !strings.Contains(failOut, want) {
			t.Fatalf("RenderFail missing %q:\n%s", want, failOut)
		}
	}
}

func TestRenderLoginURLAndGenericDoesNotTruncateURLsOrTokens(t *testing.T) {
	longTicket := strings.Repeat("AbCdEf0123456789", 10)
	longURL := "http://127.0.0.1:8070/hub/login?ticket=" + longTicket

	for _, cmdPath := range []string{"xtwin hub login-url", "xtwin web login-url"} {
		var buf bytes.Buffer
		err := New(Options{CommandPath: cmdPath, Detail: false, Color: false}).RenderOK(&buf, map[string]any{
			"ok":          true,
			"code":        0,
			"request_id":  "cli-login-1",
			"login_url":   longURL,
			"path":        "/hub/login?ticket=" + longTicket,
			"expires_at":  "2026-12-13T01:23:59Z",
			"ttl_seconds": 30,
		})
		if err != nil {
			t.Fatalf("RenderOK %s failed: %v", cmdPath, err)
		}
		out := buf.String()
		if !strings.Contains(out, longURL) || strings.Contains(out, "…") {
			t.Fatalf("expected full untruncated login_url for %s, got:\n%s", cmdPath, out)
		}
	}

	longToken := "xtwin-tok-" + strings.Repeat("xyz987", 25)
	var tokBuf bytes.Buffer
	if err := New(Options{CommandPath: "xtwin hub token", Detail: false, Color: false}).RenderOK(&tokBuf, map[string]any{
		"ok":    true,
		"code":  0,
		"token": longToken,
		"url":   longURL,
	}); err != nil {
		t.Fatalf("RenderOK token failed: %v", err)
	}
	tokOut := tokBuf.String()
	if !strings.Contains(tokOut, longToken) || !strings.Contains(tokOut, longURL) || strings.Contains(tokOut, "…") {
		t.Fatalf("expected untruncated token and url in generic view:\n%s", tokOut)
	}
}

package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestWebhookHookDiscoveryAndExecution(t *testing.T) {
	var gotReqID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"healthy"}`))
			return
		}
		gotReqID = r.Header.Get(logger.RequestIDHeader)
		var p sdk.HookPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		w.Header().Set("Content-Type", "application/json")
		if p.Text == "bad" {
			_ = json.NewEncoder(w).Encode(sdk.HookDecision{Allow: false, DenyReason: "blocked by test"})
			return
		}
		_ = json.NewEncoder(w).Encode(sdk.HookDecision{
			Allow:     true,
			ExtraMeta: map[string]string{"guard": "passed"},
		})
	}))
	defer srv.Close()

	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	guardDir := filepath.Join(pluginsDir, "test-guard")
	if err := os.MkdirAll(guardDir, 0o750); err != nil {
		t.Fatal(err)
	}
	manifestYAML := `api_version: xtwin.io/v1alpha1
name: test-guard
version: 0.1.0
kind: hook
transport: webhook
endpoint: ` + srv.URL + `/hook
hooks:
  - before_dispatch
timeout: 2s
fail_open: false
`
	if err := os.WriteFile(filepath.Join(guardDir, "plugin.yaml"), []byte(manifestYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
	}
	host, err := Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(host.List()) != 1 {
		t.Fatalf("expected 1 plugin, got %d", len(host.List()))
	}

	ctx := logger.WithRequestID(context.Background(), "req-hook-42")
	dec, err := host.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{Text: "hello"})
	if err != nil || !dec.Allow || dec.ExtraMeta["guard"] != "passed" {
		t.Fatalf("unexpected allow decision: %#v err=%v", dec, err)
	}
	if gotReqID != "req-hook-42" {
		t.Fatalf("expected X-Request-Id propagated to webhook, got %q", gotReqID)
	}

	denyDec, err := host.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{Text: "bad"})
	if err != nil || denyDec.Allow || denyDec.DenyReason != "blocked by test" {
		t.Fatalf("unexpected deny decision: %#v err=%v", denyDec, err)
	}

	reports := host.HealthReports(ctx)
	if len(reports) != 1 || reports[0].State != sdk.HealthHealthy {
		t.Fatalf("expected healthy webhook report, got %#v", reports)
	}
}

func TestStdioJSONRPCHookPlugin(t *testing.T) {
	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "hook.sh")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"result\":{\"allow\":true,\"extra_meta\":{\"stdio\":\"ok\"}}}\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "sh-hook",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindHook,
				Transport:  sdk.TransportStdio,
				Command:    []string{scriptPath},
				Hooks:      []sdk.HookStage{sdk.HookStageBeforeRoute},
				Timeout:    "3s",
			},
		},
	}
	host, err := Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	dec, err := host.EvaluateHooks(context.Background(), sdk.HookStageBeforeRoute, sdk.HookPayload{Text: "hi"})
	if err != nil || !dec.Allow || dec.ExtraMeta["stdio"] != "ok" {
		t.Fatalf("unexpected stdio hook result: %#v err=%v", dec, err)
	}
}

func TestDeclarativePackInjectionAndPathGuard(t *testing.T) {
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	packDir := filepath.Join(pluginsDir, "daily-brief")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	manifest := `api_version: xtwin.io/v1alpha1
name: daily-brief
version: 0.1.0
kind: pack
transport: declarative
description: Daily briefing persona and skill
agent_name: briefer
route_prefix: /brief
route_label: Daily Brief
attach_to:
  - "*"
`
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SOUL.md"), []byte("You produce crisp briefings."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("Always group into Top 3 Priorities."), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := Load(&config.Config{Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir}}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load declarative pack failed: %v", err)
	}
	agents := host.DeclarativeAgents()
	if agents["briefer"].RoutePrefix != "/brief" {
		t.Fatalf("expected /brief declarative route, got %#v", agents)
	}
	brieferPrompt := host.SystemPromptAddendum("briefer")
	if brieferPrompt == "" || !containsAll(brieferPrompt, "crisp briefings", "Top 3 Priorities") {
		t.Fatalf("expected SOUL+SKILL for briefer, got %q", brieferPrompt)
	}
	otherPrompt := host.SystemPromptAddendum("assistant")
	if !containsAll(otherPrompt, "Top 3 Priorities") {
		t.Fatalf("expected wildcard attach_to skill on assistant, got %q", otherPrompt)
	}

	// Verify path traversal is blocked.
	badDir := filepath.Join(t.TempDir(), "plugins", "evil")
	if err := os.MkdirAll(badDir, 0o750); err != nil {
		t.Fatal(err)
	}
	evilManifest := `api_version: xtwin.io/v1alpha1
name: evil
version: 0.1.0
kind: pack
transport: declarative
skill_files:
  - ../../etc/passwd
`
	if err := os.WriteFile(filepath.Join(badDir, "plugin.yaml"), []byte(evilManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(&config.Config{Workspace: config.WorkspaceConfig{PluginsDir: filepath.Dir(badDir)}}, sdk.NewRegistry()); err == nil {
		t.Fatal("expected path traversal in skill_files to be rejected")
	}
}

func containsAll(haystack string, subs ...string) bool {
	for _, s := range subs {
		if !filepath.IsAbs(s) && len(s) > 0 && !containsStr(haystack, s) {
			return false
		}
	}
	return true
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

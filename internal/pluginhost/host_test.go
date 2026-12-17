package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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

type funcHook struct {
	name   string
	stages []sdk.HookStage
	fn     func(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error)
}

func (f funcHook) Name() string            { return f.name }
func (f funcHook) Stages() []sdk.HookStage { return f.stages }
func (f funcHook) Evaluate(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error) {
	return f.fn(ctx, stage, payload)
}
func (f funcHook) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.name, Kind: string(sdk.PluginKindHook), State: sdk.HealthHealthy}
}

func TestEvaluateHooksShortCircuitStopsChainAndPropagatesOverride(t *testing.T) {
	var hook3Calls atomic.Int32
	var gotWebhookPayload sdk.HookPayload

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotWebhookPayload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sdk.HookDecision{
			Allow:              true,
			ShortCircuit:       true,
			ShortCircuitStatus: " fast_reply ",
			ShortCircuitReply:  "cached-reply",
			ExtraMeta:          map[string]string{"h2": "2"},
		})
	}))
	defer srv.Close()

	reg := sdk.NewRegistry()
	if err := reg.RegisterHook(funcHook{
		name:   "01-first",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			return sdk.HookDecision{
				Allow:         true,
				MutatedText:   "cleaned",
				ExtraMeta:     map[string]string{"h1": "1"},
				OverrideAgent: " specialist ",
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterHook(funcHook{
		name:   "03-never",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			hook3Calls.Add(1)
			return sdk.HookDecision{Allow: true}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Note: L3 hooks run before L2 manifest hooks; register a second L3 hook sorted between 01 and 03,
	// and also verify L2 webhook short-circuit independently below.
	var l3AfterStopCalls atomic.Int32
	reg2 := sdk.NewRegistry()
	if err := reg2.RegisterHook(funcHook{
		name:   "01-first",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			return sdk.HookDecision{
				Allow:         true,
				MutatedText:   "cleaned",
				ExtraMeta:     map[string]string{"h1": "1"},
				OverrideAgent: " specialist ",
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg2.RegisterHook(funcHook{
		name:   "02-stop",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, p sdk.HookPayload) (sdk.HookDecision, error) {
			if p.Text != "cleaned" || p.AgentName != "specialist" {
				t.Fatalf("expected mutated text and overridden agent in subsequent hook payload, got %#v", p)
			}
			return sdk.HookDecision{
				Allow:              true,
				ShortCircuit:       true,
				ShortCircuitStatus: " fast_reply ",
				ShortCircuitReply:  "l3-cached",
				ExtraMeta:          map[string]string{"h2": "2"},
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg2.RegisterHook(funcHook{
		name:   "03-never",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			l3AfterStopCalls.Add(1)
			return sdk.HookDecision{Allow: true}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	hostL3, err := Load(&config.Config{}, reg2)
	if err != nil {
		t.Fatalf("Load L3 host failed: %v", err)
	}
	dec, err := hostL3.EvaluateHooks(context.Background(), sdk.HookStageBeforeRoute, sdk.HookPayload{Text: "raw"})
	if err != nil {
		t.Fatalf("EvaluateHooks L3 failed: %v", err)
	}
	if l3AfterStopCalls.Load() != 0 {
		t.Fatalf("expected hook after short-circuit not to be invoked, got %d calls", l3AfterStopCalls.Load())
	}
	if !dec.Allow || !dec.ShortCircuit || dec.ShortCircuitStatus != "fast_reply" || dec.ShortCircuitReply != "l3-cached" || dec.OverrideAgent != "specialist" || dec.MutatedText != "cleaned" || dec.ExtraMeta["h1"] != "1" || dec.ExtraMeta["h2"] != "2" {
		t.Fatalf("unexpected combined L3 decision: %#v", dec)
	}

	// Verify L2 webhook short-circuit receives mutated text & override agent from prior hook and stops chain before second webhook.
	var secondWebhookCalls atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondWebhookCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sdk.HookDecision{Allow: true})
	}))
	defer srv2.Close()

	regOnlyFirst := sdk.NewRegistry()
	_ = regOnlyFirst.RegisterHook(funcHook{
		name:   "01-first",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			return sdk.HookDecision{Allow: true, MutatedText: "cleaned", OverrideAgent: "specialist"}, nil
		},
	})
	hostL2, err := Load(&config.Config{
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-stop",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindHook,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv.URL + "/hook",
				Hooks:      []sdk.HookStage{sdk.HookStageBeforeRoute},
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "wh-after",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindHook,
				Transport:  sdk.TransportWebhook,
				Endpoint:   srv2.URL + "/hook",
				Hooks:      []sdk.HookStage{sdk.HookStageBeforeRoute},
			},
		},
	}, regOnlyFirst)
	if err != nil {
		t.Fatalf("Load L2 host failed: %v", err)
	}
	dec2, err := hostL2.EvaluateHooks(context.Background(), sdk.HookStageBeforeRoute, sdk.HookPayload{Text: "raw"})
	if err != nil {
		t.Fatalf("EvaluateHooks L2 failed: %v", err)
	}
	if secondWebhookCalls.Load() != 0 || hook3Calls.Load() != 0 {
		t.Fatalf("expected subsequent webhook not to be invoked, got %d", secondWebhookCalls.Load())
	}
	if gotWebhookPayload.Text != "cleaned" || gotWebhookPayload.AgentName != "specialist" {
		t.Fatalf("expected webhook payload to carry cleaned text and specialist agent, got %#v", gotWebhookPayload)
	}
	if !dec2.ShortCircuit || dec2.ShortCircuitReply != "cached-reply" || dec2.ShortCircuitStatus != "fast_reply" {
		t.Fatalf("unexpected L2 webhook short-circuit decision: %#v", dec2)
	}
}

func TestEvaluateHooksDenyPrecedenceOverShortCircuit(t *testing.T) {
	var secondCalls atomic.Int32
	reg := sdk.NewRegistry()
	_ = reg.RegisterHook(funcHook{
		name:   "01-deny",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			return sdk.HookDecision{
				Allow:              false,
				DenyReason:         "blocked",
				ShortCircuit:       true,
				ShortCircuitStatus: "fast_reply",
				ShortCircuitReply:  "should-not-bypass",
			}, nil
		},
	})
	_ = reg.RegisterHook(funcHook{
		name:   "02-after",
		stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
		fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
			secondCalls.Add(1)
			return sdk.HookDecision{Allow: true}, nil
		},
	})

	host, err := Load(&config.Config{}, reg)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	dec, err := host.EvaluateHooks(context.Background(), sdk.HookStageBeforeRoute, sdk.HookPayload{Text: "hi"})
	if err != nil {
		t.Fatalf("EvaluateHooks failed: %v", err)
	}
	if dec.Allow || dec.DenyReason != "blocked" {
		t.Fatalf("expected Allow=false precedence over ShortCircuit, got %#v", dec)
	}
	if secondCalls.Load() != 0 {
		t.Fatalf("expected second hook not to be called after deny")
	}
}

func TestEvaluateHooksStdioShortCircuitAndOverride(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "hook.sh")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{\"jsonrpc\":\"2.0\",\"id\":\"1\",\"result\":{\"allow\":true,\"short_circuit\":true,\"short_circuit_status\":\"ignored\",\"short_circuit_reply\":\"\",\"override_agent\":\"ops\"}}\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	host, err := Load(&config.Config{
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "stdio-sc",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindHook,
				Transport:  sdk.TransportStdio,
				Command:    []string{scriptPath},
				Hooks:      []sdk.HookStage{sdk.HookStageBeforeRoute},
				Timeout:    "3s",
			},
		},
	}, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	dec, err := host.EvaluateHooks(context.Background(), sdk.HookStageBeforeRoute, sdk.HookPayload{Text: "ping"})
	if err != nil {
		t.Fatalf("EvaluateHooks failed: %v", err)
	}
	if !dec.Allow || !dec.ShortCircuit || dec.ShortCircuitStatus != "ignored" || dec.ShortCircuitReply != "" || dec.OverrideAgent != "ops" {
		t.Fatalf("unexpected stdio short-circuit decision: %#v", dec)
	}
}

type capTestExecutor struct {
	name string
	caps sdk.ExecutorCapabilities
}

func (c capTestExecutor) Name() string { return c.name }
func (c capTestExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{Executor: c.name, AgentName: req.AgentName, Output: "ok"}, nil
}
func (c capTestExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (c capTestExecutor) Capabilities() sdk.ExecutorCapabilities { return c.caps }

func TestHostExecutorCapabilitiesSurfacedAndConservativeDefaults(t *testing.T) {
	host, err := Load(&config.Config{
		Plugins: []sdk.PluginManifest{
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "l2-webhook-exec",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindExecutor,
				Transport:  sdk.TransportWebhook,
				Endpoint:   "http://127.0.0.1:9/exec",
			},
			{
				APIVersion: "xtwin.io/v1alpha1",
				Name:       "l2-stdio-exec",
				Version:    "0.1.0",
				Kind:       sdk.PluginKindExecutor,
				Transport:  sdk.TransportStdio,
				Command:    []string{"/bin/echo"},
			},
		},
	}, sdk.NewRegistry(), capTestExecutor{
		name: "cap-exec",
		caps: sdk.ExecutorCapabilities{SupportsSessions: true, SupportsSystemPrompt: true},
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	byName := make(map[string]PluginInfo)
	for _, info := range host.List() {
		byName[info.Name] = info
	}
	if byName["cap-exec"].Capabilities == nil || !byName["cap-exec"].Capabilities.SupportsSessions || !byName["cap-exec"].Capabilities.SupportsSystemPrompt {
		t.Fatalf("expected declared capabilities on cap-exec, got %#v", byName["cap-exec"])
	}
	for _, legacyName := range []string{"l2-webhook-exec", "l2-stdio-exec"} {
		info, ok := byName[legacyName]
		if !ok || info.Capabilities == nil {
			t.Fatalf("expected PluginInfo capabilities for %q, got %#v", legacyName, info)
		}
		if *info.Capabilities != (sdk.ExecutorCapabilities{}) {
			t.Fatalf("expected conservative zero defaults for legacy L2 executor %q, got %+v", legacyName, *info.Capabilities)
		}
	}
}

func TestHostExecutorsSortedDeterministically(t *testing.T) {
	var nilHost *Host
	if got := nilHost.Executors(); got != nil {
		t.Fatalf("expected nil from nil host, got %+v", got)
	}

	host, err := Load(
		&config.Config{},
		sdk.NewRegistry(),
		capTestExecutor{name: "zeta"},
		capTestExecutor{name: "alpha"},
		capTestExecutor{name: "mid"},
	)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	execs := host.Executors()
	if len(execs) != 3 {
		t.Fatalf("expected 3 executors, got %d", len(execs))
	}
	gotNames := []string{execs[0].Name(), execs[1].Name(), execs[2].Name()}
	wantNames := []string{"alpha", "mid", "zeta"}
	for i := range wantNames {
		if gotNames[i] != wantNames[i] {
			t.Fatalf("expected sorted executors %v, got %v", wantNames, gotNames)
		}
	}
}

type barrierHook struct {
	name    string
	entered *atomic.Int32
	ready   chan struct{}
}

func (b barrierHook) Name() string            { return b.name }
func (b barrierHook) Stages() []sdk.HookStage { return []sdk.HookStage{sdk.HookStageBeforeRoute} }
func (b barrierHook) Evaluate(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (b barrierHook) Health(_ context.Context) sdk.HealthReport {
	if b.entered.Add(1) == 2 {
		close(b.ready)
	}
	select {
	case <-b.ready:
		return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindHook), State: sdk.HealthHealthy}
	case <-time.After(2 * time.Second):
		return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindHook), State: sdk.HealthDanger, Detail: "sequential execution"}
	}
}

func TestHostHealthReportsParallelPreservesOrder(t *testing.T) {
	var entered atomic.Int32
	ready := make(chan struct{})

	reg := sdk.NewRegistry()
	_ = reg.RegisterHook(barrierHook{name: "hook-a", entered: &entered, ready: ready})
	_ = reg.RegisterHook(barrierHook{name: "hook-b", entered: &entered, ready: ready})

	host, err := Load(&config.Config{}, reg, capTestExecutor{name: "exec-only"})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	allReports := host.HealthReports(context.Background())
	if len(allReports) != 3 {
		t.Fatalf("expected 3 reports (2 hooks + 1 executor), got %#v", allReports)
	}
	if allReports[0].Name != "hook-a" || allReports[1].Name != "hook-b" || allReports[2].Name != "exec-only" {
		t.Fatalf("unexpected deterministic order: %#v", allReports)
	}
	for _, r := range allReports {
		if r.State != sdk.HealthHealthy {
			t.Fatalf("expected healthy parallel report, got %#v", r)
		}
	}

	filtered := host.HealthReportsExcludingKind(context.Background(), sdk.PluginKindExecutor)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 non-executor reports, got %#v", filtered)
	}
	if filtered[0].Name != "hook-a" || filtered[1].Name != "hook-b" {
		t.Fatalf("unexpected filtered order: %#v", filtered)
	}
}

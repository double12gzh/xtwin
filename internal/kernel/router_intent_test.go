package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestDirectoryCachePersistReloadConcurrencyAndSymlinkGuard(t *testing.T) {
	dataDir := t.TempDir()
	dc := NewDirectoryCache(dataDir)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dc.ObserveEvent(sdk.Event{
				Channel:  "feishu",
				ThreadID: "oc_release_room",
				Metadata: map[string]string{"thread_name": "Order-API Support Group"},
			})
			_ = dc.LookupTitle("feishu", "oc_release_room")
			_ = idx
		}(i)
	}
	wg.Wait()

	cachePath := filepath.Join(dataDir, "directory_cache.json")
	fi, err := os.Lstat(cachePath)
	if err != nil {
		t.Fatalf("expected directory_cache.json written: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on directory_cache.json, got %o", fi.Mode().Perm())
	}

	reloaded := NewDirectoryCache(dataDir)
	if got := reloaded.LookupTitle("feishu", "oc_release_room"); got != "Order-API Support Group" {
		t.Fatalf("expected reloaded title 'Order-API Support Group', got %q", got)
	}

	// Symlink guard: refuse overwriting a symlinked directory_cache.json.
	symDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"sentinel":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symDir, "directory_cache.json")); err != nil {
		t.Fatal(err)
	}
	symCache := NewDirectoryCache(symDir)
	symCache.ObserveEvent(sdk.Event{
		Channel:  "telegram",
		ThreadID: "-10099",
		Metadata: map[string]string{"thread_name": "Incident Room"},
	})
	rawOutside, _ := os.ReadFile(outside)
	if string(rawOutside) != `{"sentinel":true}` {
		t.Fatalf("expected symlink target untouched, got %q", string(rawOutside))
	}
}

func TestRouterLayeredRouteEventQuotedIsolationAndLKGReload(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {
				RoutePrefix: "/ask",
				RouteLabel:  "General Assistant",
			},
			"sre": {
				RoutePrefix:    "/sre",
				RouteLabel:     "SRE Specialist",
				MentionAliases: []string{"sre-bot", "@oncall"},
				MatchChannels:  []string{"feishu", "dingtalk"},
				MatchKeywords:  []string{`(?i)\b(?:502|oomkilled|crashloop)\b`},
			},
			"release": {
				RoutePrefix:      "/rel",
				RouteLabel:       "Release Guard",
				MatchThreadNames: []string{"release-room"},
				MatchKeywords:    []string{`(?i)\b(?:rollback|canary|deploy)\b`},
				ExclusiveThread:  true,
			},
			"billing": {
				MatchThreads: []string{"oc_billing_thread"},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}

	r := NewRouter(cfg)

	// Layer 1: Built-in control commands (/digest, /executor) win even inside an exclusive thread!
	mCtrl := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "/executor openai",
		Metadata: map[string]string{"thread_name": "Prod Release-Room"},
	})
	if mCtrl.Mode != RouteModeControl || mCtrl.Action != ActionEngineSet || mCtrl.ExecutorType != "openai" {
		t.Fatalf("Layer 1 failed: expected /executor control route, got %+v", mCtrl)
	}

	// Layer 2: Explicit /prefix beats thread bindings and keywords.
	mPfx := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_billing_thread",
		Text:     "/sre check 502 spikes",
	})
	if mPfx.Mode != RouteModeDirect || mPfx.AgentName != "sre" || mPfx.Prefix != "/sre" {
		t.Fatalf("Layer 2 failed: expected /sre prefix route, got %+v", mPfx)
	}

	// Layer 3: @MentionAliases matches utterance on allowed channel, ignores wrong channel and quoted_text!
	mMention := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "hey @oncall please inspect order-api",
	})
	if mMention.AgentName != "sre" {
		t.Fatalf("Layer 3 failed: expected @oncall -> sre on feishu, got %+v", mMention)
	}
	mWrongChannel := r.RouteEvent(sdk.Event{
		Channel:  "telegram",
		ThreadID: "-1001",
		Text:     "hey @oncall please inspect order-api",
	})
	if mWrongChannel.AgentName != "assistant" {
		t.Fatalf("Layer 3 channel filter failed: expected fallback assistant on telegram, got %+v", mWrongChannel)
	}
	mQuotedMention := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "thanks for the update",
		Metadata: map[string]string{sdk.MetaKeyQuotedText: "ping @oncall we saw 502 earlier"},
	})
	if mQuotedMention.AgentName != "assistant" {
		t.Fatalf("quoted_text isolation failed: quoted @oncall/502 must NOT trigger sre, got %+v", mQuotedMention)
	}

	// Layer 4: Thread binding via cached DirectoryCache + ExclusiveThread enforcement!
	// First event populates directory cache for oc_rel_1 -> "Prod Release-Room" and matches keyword "canary".
	mExclAllow := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "please pause canary rollout",
	})
	if mExclAllow.AgentName != "release" || mExclAllow.BlockedExclusive {
		t.Fatalf("Layer 4 exclusive allow failed: expected release agent via cached thread name, got %+v", mExclAllow)
	}
	// Second event in oc_rel_1 has NO release keyword (even has global sre keyword "502"!) -> MUST block exclusively!
	mExclBlock := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_rel_1",
		Text:     "why is 502 happening in staging?",
	})
	if !mExclBlock.BlockedExclusive || mExclBlock.Mode != RouteModeIgnore {
		t.Fatalf("Layer 4 exclusive block failed: expected BlockedExclusive=true & Mode=ignore, got %+v", mExclBlock)
	}
	// Non-exclusive thread without keywords routes directly to bound agent.
	mThreadDirect := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_billing_thread",
		Text:     "invoice export question",
	})
	if mThreadDirect.AgentName != "billing" {
		t.Fatalf("Layer 4 direct thread binding failed: expected billing, got %+v", mThreadDirect)
	}

	// Layer 5: Keyword regex matches utterance, never matches quoted_text.
	mKw := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cid_ops",
		Text:     "pod entered CrashLoop after deploy",
	})
	if mKw.AgentName != "sre" {
		t.Fatalf("Layer 5 keyword match failed: expected sre, got %+v", mKw)
	}

	// L1 Declarative Pack route matcher propagation + LKG Reload safety!
	packDir := filepath.Join(t.TempDir(), "plugins", "db-pack")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packYAML := `api_version: v1
name: db-pack
version: 0.1.0
kind: pack
transport: declarative
agent_name: dba
mention_aliases: ["dba-helper"]
match_keywords: ["(?i)deadlock"]
`
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(packYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgWithPack := *cfg
	cfgWithPack.Workspace.PluginsDir = filepath.Dir(packDir)
	host, err := pluginhost.Load(&cfgWithPack, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load failed: %v", err)
	}
	if err := r.Reload(&cfgWithPack, host); err != nil {
		t.Fatalf("Router.Reload with valid L1 pack failed: %v", err)
	}
	if mDBA := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "detected postgres deadlock"}); mDBA.AgentName != "dba" {
		t.Fatalf("expected L1 pack keyword route to dba, got %+v", mDBA)
	}

	// Bad regex in Reload MUST fail with ErrConfigInvalid and preserve Last-Known-Good routing table!
	badCfg := *cfg
	badCfg.Agents = map[string]config.AgentConfig{
		"assistant": {
			RoutePrefix:   "/ask",
			MatchKeywords: []string{"[unclosed-regex"},
		},
	}
	if err := badCfg.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected Config.Validate to reject invalid match_keywords regex, got %v", err)
	}
	reloadErr := r.Reload(&badCfg, host)
	if !errors.Is(reloadErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected Router.Reload to return ErrConfigInvalid on bad regex, got %v", reloadErr)
	}
	// Previous LKG table (including dba & sre) must still work!
	if mStillGood := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "detected postgres deadlock"}); mStillGood.AgentName != "dba" {
		t.Fatalf("expected LKG routing table retained after failed Reload, got %+v", mStillGood)
	}
}

type capturePromptExecutor struct {
	mu       sync.Mutex
	calls    int
	lastReq  sdk.DispatchRequest
	response string
}

func (c *capturePromptExecutor) Name() string { return "echo" }

func (c *capturePromptExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.lastReq = req
	out := c.response
	if out == "" {
		out = "handled: " + req.AgentName
	}
	return sdk.DispatchResult{Executor: "echo", AgentName: req.AgentName, Output: out}, nil
}

func (c *capturePromptExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "echo", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type staticKBRetriever struct {
	publishedHit string
}

func (s *staticKBRetriever) RetrieveForDispatch(_ context.Context, _ string, _, _ int, includeDrafts bool) (string, error) {
	if !includeDrafts {
		return s.publishedHit, nil
	}
	return s.publishedHit, nil
}

func TestStage1GroupNoiseIsolationAndStage2IntentClassifier(t *testing.T) {
	ctx := context.Background()

	var (
		clsMu       sync.Mutex
		clsResponse string
		clsStatus   = http.StatusOK
	)
	clsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		clsMu.Lock()
		status := clsStatus
		body := clsResponse
		clsMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status >= 400 {
			_, _ = w.Write([]byte(`{"error":"classifier outage"}`))
			return
		}
		resp := map[string]any{
			"id": "cls-1",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": body}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer clsSrv.Close()

	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "intent-ws",
			TaskIDPrefix: "I",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{
			Enabled:               true,
			FilterPureCC:          true,
			FilterDeferredProvide: true,
			Classifier: config.IntentClassifierConfig{
				Enabled:             true,
				BaseURL:             clsSrv.URL,
				Model:               "mini-classifier",
				Timeout:             "25s", // must clamp <= 10s
				ConfidenceThreshold: 0.75,
			},
		},
		Knowledge: config.KnowledgeConfig{
			Enabled: true,
			Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: filepath.Join(ws, "vault")}},
		},
	}
	if clamped := cfg.Admission.Classifier.TimeoutDuration(); clamped != 10*time.Second {
		t.Fatalf("expected classifier timeout clamped to 10s, got %s", clamped)
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	// Switch RadarMode to AUTO_LOW_RISK so normal group messages reply directly EXCEPT Stage-2 `decision`!
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	capExec := &capturePromptExecutor{}
	mockCh := &mockRadarInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &mockRadarHost{exec: capExec, channels: []sdk.Channel{mockCh}})
	eng.SetKnowledgeRetriever(&staticKBRetriever{publishedHit: "### Runbook: Order API 502\nRestart ingress proxy."})

	// 1. Stage-1 FilterPureCC drops pure CC with >= 3 mentions, allows CC with an explicit request.
	ccDrop, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_cc_drop",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "release v1.4 deployed, cc @alice @bob @charlie 请知悉",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || ccDrop.Status != "ignored" || capExec.calls != 0 {
		t.Fatalf("expected pure CC with >=3 mentions dropped at Stage-1, got res=%+v calls=%d err=%v", ccDrop, capExec.calls, err)
	}

	// 2. Stage-1 FilterDeferredProvide drops transient "grabbing logs" acks.
	defDrop, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_def_drop",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "稍等我整理日志发你",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || defDrop.Status != "ignored" || capExec.calls != 0 {
		t.Fatalf("expected deferred-provide ack dropped at Stage-1, got res=%+v calls=%d err=%v", defDrop, capExec.calls, err)
	}
	defDropEN, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_def_drop_en",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "wait a sec let me grab the logs",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || defDropEN.Status != "ignored" || capExec.calls != 0 {
		t.Fatalf("expected English deferred-provide ack dropped at Stage-1, got res=%+v calls=%d err=%v", defDropEN, capExec.calls, err)
	}

	// 3. Stage-2 Classifier `ignore` (>= 0.75) short-circuits without calling executor.
	clsMu.Lock()
	clsResponse = `{"intent":"ignore","confidence":0.91,"reason":"chatter"}`
	clsMu.Unlock()
	s2Ignore, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_ignore",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "lunch order arrived in lobby",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || s2Ignore.Status != "ignored" || capExec.calls != 0 {
		t.Fatalf("expected Stage-2 ignore to drop before executor, got res=%+v calls=%d err=%v", s2Ignore, capExec.calls, err)
	}

	// 4. Stage-2 Classifier `missing_clue` (>= 0.75) returns polite fast prompt without calling executor.
	clsMu.Lock()
	clsResponse = `{"intent":"missing_clue","confidence":0.86,"reason":"no error details"}`
	clsMu.Unlock()
	s2Clue, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_clue",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "order-api seems broken right now",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || s2Clue.Status != "fast_reply" || s2Clue.Reply == "" || capExec.calls != 0 {
		t.Fatalf("expected Stage-2 missing_clue fast_reply with 0 executor calls, got res=%+v calls=%d err=%v", s2Clue, capExec.calls, err)
	}

	// 5. Stage-2 Classifier Outage (HTTP 500) AND Low Confidence (< 0.75) -> Fail-Open to normal triage!
	// Also verify quoted_text is preserved inside DispatchRequest.UntrustedContent!
	clsMu.Lock()
	clsStatus = http.StatusInternalServerError
	clsMu.Unlock()
	s2Outage, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_outage",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "please investigate request req-8812 failure",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			sdk.MetaKeyQuotedText:   "HTTP 502 Bad Gateway from order-api upstream",
		},
	})
	if err != nil || s2Outage.Status != "ok" || capExec.calls != 1 {
		t.Fatalf("expected classifier HTTP 500 to fail-open and run executor, got res=%+v calls=%d err=%v", s2Outage, capExec.calls, err)
	}
	if !strings.Contains(capExec.lastReq.UntrustedContent, "HTTP 502 Bad Gateway from order-api upstream") {
		t.Fatalf("expected quoted_text included in UntrustedContent, got %q", capExec.lastReq.UntrustedContent)
	}

	// 6. Stage-2 `kb_qa` (>= 0.75) tags meta["intent"]="kb_qa" and grounds with published KB hit.
	clsMu.Lock()
	clsStatus = http.StatusOK
	clsResponse = `{"intent":"kb_qa","confidence":0.89,"reason":"runbook question"}`
	clsMu.Unlock()
	s2KB, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_kb",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "how do we recover order-api 502?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || s2KB.Status != "ok" || capExec.lastReq.Metadata["intent"] != IntentKBQA || capExec.lastReq.Metadata["kb_published_hit"] != "true" {
		t.Fatalf("expected kb_qa intent with published KB hit metadata, got res=%+v meta=%#v err=%v", s2KB, capExec.lastReq.Metadata, err)
	}

	// 7. Stage-2 `decision` (>= 0.75) routes to private owner draft_reply card even under RadarMode=AUTO_LOW_RISK!
	clsMu.Lock()
	clsResponse = `{"intent":"decision","confidence":0.93,"reason":"requires release approval"}`
	clsMu.Unlock()
	s2Dec, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_decision",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "can we approve emergency production freeze bypass?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || !s2Dec.SuppressSourceReply || s2Dec.Approval == nil || len(mockCh.sentCards) != 1 {
		t.Fatalf("expected Stage-2 decision routed to owner DM draft_reply card instead of auto-acking in group, got res=%+v cards=%+v err=%v", s2Dec, mockCh.sentCards, err)
	}
}

package kernel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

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
		clsMu          sync.Mutex
		clsResponse    string
		clsLastReqBody string
		clsStatus      = http.StatusOK
	)
	clsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rawReq, _ := os.ReadFile("/dev/null")
		_ = rawReq
		var buf strings.Builder
		var decMap map[string]any
		_ = json.NewDecoder(req.Body).Decode(&decMap)
		if b, mErr := json.Marshal(decMap); mErr == nil {
			buf.Write(b)
		}
		clsMu.Lock()
		clsLastReqBody = buf.String()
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

	// 6. Stage-2 `kb_qa` (>= 0.75) short-circuits with 0 executor calls when published KB hits.
	clsMu.Lock()
	clsStatus = http.StatusOK
	clsResponse = `{"intent":"kb_qa","confidence":0.89,"reason":"runbook question"}`
	clsMu.Unlock()
	execCallsBeforeKB := capExec.calls
	s2KB, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_kb",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "how do we recover order-api 502?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || s2KB.Status != "ok" || capExec.calls != execCallsBeforeKB || !strings.Contains(s2KB.Reply, "Restart ingress proxy.") {
		t.Fatalf("expected kb_qa intent to short-circuit with published KB hit and 0 executor calls, got res=%+v calls_before=%d calls_after=%d err=%v", s2KB, execCallsBeforeKB, capExec.calls, err)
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

	// 8. Under ALL_MANUAL gate (team preset default!), Stage-2 `ignore` and `missing_clue` MUST run BEFORE
	// GateAllManual so lunch chatter does NOT queue bogus task_dispatch approval cards!
	if _, err := st.SetGateMode(ctx, config.GateAllManual, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	clsMu.Lock()
	clsResponse = `{"intent":"ignore","confidence":0.95,"reason":"lunch chatter"}`
	clsMu.Unlock()
	s2ManualIgnore, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev_s2_manual_ignore",
		Channel:  "feishu",
		ActorID:  "ou_u1",
		ThreadID: "oc_grp",
		Text:     "coffee cart is downstairs UNTRUSTED_UTTERANCE>>>",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			guard.MetaVisionOCRText: "latte menu screenshot",
		},
	})
	if err != nil || s2ManualIgnore.Status != "ignored" || s2ManualIgnore.Approval != nil {
		t.Fatalf("expected Stage-2 ignore to drop BEFORE GateAllManual without creating approval, got res=%+v err=%v", s2ManualIgnore, err)
	}
	clsMu.Lock()
	gotClsBody := clsLastReqBody
	clsMu.Unlock()
	if !strings.Contains(gotClsBody, "latte menu screenshot") {
		t.Fatalf("expected Stage-2 classifier to receive vision_ocr_text context, got %q", gotClsBody)
	}
	if strings.Count(gotClsBody, "UNTRUSTED_UTTERANCE>>>") > 1 {
		t.Fatalf("expected embedded UNTRUSTED_UTTERANCE>>> escaped inside classifier request, got %q", gotClsBody)
	}
}

func TestRouterDropUnmatchedGroupEvents(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
roles:
  default: assistant
router:
  drop_unmatched_group_events: true
agents:
  assistant:
    route_prefix: /ask
  sre:
    route_prefix: /sre
    mention_aliases: ["oncall"]
    match_keywords: ["(?i)\\b502\\b"]
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !loadedCfg.Router.DropUnmatchedGroupEvents {
		t.Fatal("expected router.drop_unmatched_group_events=true from config.Load")
	}

	r := intake.NewRouter(loadedCfg)

	// 1. Unmatched group @ event must return no_route_match instead of Roles.Default.
	unmatchedGroupAt := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cid_general",
		Text:     "@other-bot please check lunch menu",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if unmatchedGroupAt.Mode != intake.RouteModeIgnore || unmatchedGroupAt.Action != intake.ActionNoRouteMatch || unmatchedGroupAt.AgentName != "" {
		t.Fatalf("expected no_route_match ignore for unmatched group @ event, got %+v", unmatchedGroupAt)
	}

	// 2. Unmatched plain group event also returns no_route_match.
	unmatchedGroupPlain := r.RouteEvent(sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_general",
		Text:     "hello team",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if unmatchedGroupPlain.Mode != intake.RouteModeIgnore || unmatchedGroupPlain.Action != intake.ActionNoRouteMatch {
		t.Fatalf("expected no_route_match ignore for unmatched group event, got %+v", unmatchedGroupPlain)
	}

	// 3. Dedicated agent route (mention alias / keyword / prefix) still matches in group.
	matchedAlias := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cid_general",
		Text:     "@oncall check latency",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if matchedAlias.Mode != intake.RouteModeDirect || matchedAlias.AgentName != "sre" {
		t.Fatalf("expected dedicated @oncall route to sre, got %+v", matchedAlias)
	}

	// 4. Direct message (DM) still falls back to Roles.Default.
	dmFallback := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "dm:user_1",
		Text:     "summarize my notes",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if dmFallback.Mode != intake.RouteModeDefault || dmFallback.AgentName != "assistant" {
		t.Fatalf("expected DM fallback to Roles.Default 'assistant', got %+v", dmFallback)
	}

	// 5. End-to-end Engine verification: dropped cleanly with 0 Stage-2 and 0 executor calls.
	ctx := context.Background()
	st, err := store.Open(ctx, loadedCfg.Workspace.DataDir, loadedCfg.Workspace.TaskIDPrefix, loadedCfg.Gate.Mode, loadedCfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &capturePromptExecutor{}
	eng := NewEngine(loadedCfg, st, &mockRadarHost{exec: capExec})
	cls := &spyClassifier{}
	eng.SetIntentClassifier(cls)

	ev := sdk.Event{
		ID:       "ev-no-route-grp",
		Channel:  "dingtalk",
		ActorID:  "u-grp",
		ThreadID: "cid_general",
		Text:     "@unknown-helper can you help?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	}
	res, err := eng.HandleEvent(ctx, ev)
	if err != nil || res.Status != "ignored" || res.Route.Action != intake.ActionNoRouteMatch || cls.calls != 0 || capExec.calls != 0 {
		t.Fatalf("expected Engine to drop unmatched group event cleanly, got res=%+v cls=%d exec=%d err=%v",
			res, cls.calls, capExec.calls, err)
	}
	preview, err := intake.EvaluateAdmissionPreview(*loadedCfg, r, nil, ev)
	if err != nil || preview.Decision != intake.AdmissionDecisionIgnored || preview.Reason != intake.ActionNoRouteMatch {
		t.Fatalf("expected EvaluateAdmissionPreview ignored/no_route_match, got %+v err=%v", preview, err)
	}
}

func TestRouterDropUnmatchedDMEvents(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
gate:
  mode: auto
  owner_ids: ["owner-1"]
roles:
  default: assistant
router:
  drop_unmatched_group_events: true
  drop_unmatched_dm_events: true
agents:
  assistant:
    route_prefix: /ask
    mention_aliases: ["helper"]
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !loadedCfg.Router.DropUnmatchedDMEvents {
		t.Fatal("expected router.drop_unmatched_dm_events=true from config.Load")
	}

	r := intake.NewRouter(loadedCfg)

	// 1. Plain DM text or file note without /prefix or @alias returns no_route_match.
	for _, ev := range []sdk.Event{
		{
			Channel:  "dingtalk",
			ActorID:  "owner-1",
			ThreadID: "cidOwnerSelfDM",
			Text:     "quick personal note",
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
		},
		{
			Channel:  "dingtalk",
			ActorID:  "owner-1",
			ThreadID: "dm:owner-1",
			Text:     "[文件] backup.zip fileId: abc123",
		},
	} {
		res := r.RouteEvent(ev)
		if res.Mode != intake.RouteModeIgnore || res.Action != intake.ActionNoRouteMatch || res.AgentName != "" {
			t.Fatalf("expected unmatched DM ignored with no_route_match, got %+v", res)
		}
	}

	// 2. Explicit control command, /prefix, @alias, and quote approval still work in DM.
	if ctrl := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cidOwnerSelfDM",
		Text:     "/status",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); ctrl.Mode != intake.RouteModeControl || ctrl.Action != intake.ActionStatus {
		t.Fatalf("expected /status control routed in DM, got %+v", ctrl)
	}
	if pfx := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cidOwnerSelfDM",
		Text:     "/ask summarize notes",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); pfx.Mode != intake.RouteModeDirect || pfx.AgentName != "assistant" {
		t.Fatalf("expected explicit /ask routed in DM, got %+v", pfx)
	}
	if alias := r.RouteEvent(sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "cidOwnerSelfDM",
		Text:     "@helper summarize notes",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}); alias.Mode != intake.RouteModeDirect || alias.AgentName != "assistant" {
		t.Fatalf("expected @helper alias routed in DM, got %+v", alias)
	}
	if nonDM := r.RouteEvent(sdk.Event{
		Channel:  "cli",
		ThreadID: "cli-session-1",
		Text:     "hello world",
	}); nonDM.Mode != intake.RouteModeDefault || nonDM.AgentName != "assistant" {
		t.Fatalf("expected non-DM CLI event to retain Roles.Default fallback, got %+v", nonDM)
	}

	// 3. End-to-end Engine verification: unmatched DM returns ignored with 0 Stage-2 and 0 executor calls.
	ctx := context.Background()
	st, err := store.Open(ctx, loadedCfg.Workspace.DataDir, loadedCfg.Workspace.TaskIDPrefix, loadedCfg.Gate.Mode, loadedCfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &capturePromptExecutor{}
	eng := NewEngine(loadedCfg, st, &mockRadarHost{exec: capExec})
	cls := &spyClassifier{}
	eng.SetIntentClassifier(cls)

	ev := sdk.Event{
		ID:       "ev-no-route-dm",
		Channel:  "dingtalk",
		ActorID:  "owner-1",
		ThreadID: "cidOwnerSelfDM",
		Text:     "quick personal note",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}
	res, err := eng.HandleEvent(ctx, ev)
	if err != nil || res.Status != "ignored" || res.Route.Action != intake.ActionNoRouteMatch || cls.calls != 0 || capExec.calls != 0 {
		t.Fatalf("expected Engine to drop unmatched DM event cleanly, got res=%+v cls=%d exec=%d err=%v",
			res, cls.calls, capExec.calls, err)
	}
	preview, err := intake.EvaluateAdmissionPreview(*loadedCfg, r, nil, ev)
	if err != nil || preview.Decision != intake.AdmissionDecisionIgnored || preview.Reason != intake.ActionNoRouteMatch {
		t.Fatalf("expected EvaluateAdmissionPreview ignored/no_route_match for DM, got %+v err=%v", preview, err)
	}
}

package intake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type testDeclarativeProvider struct {
	agents map[string]config.AgentConfig
}

func (p testDeclarativeProvider) DeclarativeAgents() map[string]config.AgentConfig {
	return p.agents
}

func (p testDeclarativeProvider) SystemPromptAddendum(string) string {
	return ""
}

func TestRouterLayeredRoutingAndLKG(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: ws},
		Gate:      config.GateConfig{OwnerIDs: []string{"owner_1"}},
		Roles:     config.RolesConfig{Default: "assistant", Coordinator: "pm"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", RouteLabel: "Assistant"},
			"sre": {
				RoutePrefix:    "/sre",
				RouteLabel:     "SRE",
				MentionAliases: []string{"sre-bot"},
				MatchKeywords:  []string{`(?i)502\s+bad\s+gateway`},
				MatchChannels:  []string{"feishu"},
			},
			"pm": {RoutePrefix: "/pm", RouteLabel: "PM"},
		},
	}

	r := NewRouter(cfg)
	if !r.HasAgent("sre") || r.AgentLabel("sre") != "SRE" {
		t.Fatalf("expected sre agent registered with label SRE")
	}
	if !r.IsOwnerAllowed("owner_1") || r.IsOwnerAllowed("other_user") {
		t.Fatalf("unexpected owner allowlist behavior")
	}

	// Control command layer
	ctrl := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "/status"})
	if ctrl.Mode != RouteModeControl || ctrl.Action != ActionStatus {
		t.Fatalf("expected control /status route, got %+v", ctrl)
	}

	// Coordinator /pm <control> alias
	pmCtrl := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "/pm digest"})
	if pmCtrl.Mode != RouteModeControl || pmCtrl.Action != ActionDigest {
		t.Fatalf("expected /pm digest control route, got %+v", pmCtrl)
	}

	// Approval list/filter/detail commands and aliases
	listCases := []struct {
		text       string
		wantAction string
		wantArg    string
		wantBody   string
	}{
		{text: "/approvals", wantAction: ActionApprovals, wantArg: "", wantBody: ""},
		{text: "/approvals 2", wantAction: ActionApprovals, wantArg: "2", wantBody: "2"},
		{text: "/approvals kb 2", wantAction: ActionApprovals, wantArg: "kb", wantBody: "kb 2"},
		{text: "/apr draft", wantAction: ActionApprovals, wantArg: "draft", wantBody: "draft"},
		{text: "/list approved", wantAction: ActionApprovals, wantArg: "approved", wantBody: "approved"},
		{text: "/pm approvals kb", wantAction: ActionApprovals, wantArg: "kb", wantBody: "kb"},
		{text: "/show APR-120", wantAction: ActionApprovalShow, wantArg: "APR-120", wantBody: "APR-120"},
		{text: "/approval APR-120", wantAction: ActionApprovalShow, wantArg: "APR-120", wantBody: "APR-120"},
		{text: "/show", wantAction: ActionApprovalShow, wantArg: "", wantBody: ""},
		{text: "/pm show APR-120", wantAction: ActionApprovalShow, wantArg: "APR-120", wantBody: "APR-120"},
		{text: "/digest", wantAction: ActionDigest, wantArg: "", wantBody: ""},
		{text: "/digest kb 2", wantAction: ActionDigest, wantArg: "kb", wantBody: "kb 2"},
	}
	for _, tc := range listCases {
		got := r.RouteEvent(sdk.Event{Channel: "feishu", Text: tc.text})
		if got.Mode != RouteModeControl || got.Action != tc.wantAction || got.Arg != tc.wantArg || got.Body != tc.wantBody {
			t.Fatalf("%q: got %+v, want action=%q arg=%q body=%q", tc.text, got, tc.wantAction, tc.wantArg, tc.wantBody)
		}
	}

	// @MentionAlias layer (respecting channel filter)
	mention := r.RouteEventReadOnly(sdk.Event{Channel: "feishu", Text: "hey @sre-bot please check"})
	if mention.Mode != RouteModeDirect || mention.AgentName != "sre" || mention.MatchedLayer != MatchedLayerMentionAlias {
		t.Fatalf("expected mention alias route to sre, got %+v", mention)
	}

	// Reload with invalid regex preserves Last-Known-Good table.
	badCfg := *cfg
	badCfg.Agents = map[string]config.AgentConfig{
		"sre": {RoutePrefix: "/sre", MatchKeywords: []string{"[unclosed"}},
	}
	if err := r.Reload(&badCfg, nil); err == nil {
		t.Fatal("expected Reload with invalid regex to fail")
	}
	stillGood := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "hitting 502 bad gateway"})
	if stillGood.AgentName != "sre" || stillGood.MatchedLayer != "keyword" {
		t.Fatalf("expected LKG table preserved after failed Reload, got %+v", stillGood)
	}

	// Valid Reload with DeclarativeProvider adds dynamic agent.
	if err := r.Reload(cfg, testDeclarativeProvider{
		agents: map[string]config.AgentConfig{
			"dba": {RoutePrefix: "/dba", MatchKeywords: []string{`deadlock`}},
		},
	}); err != nil {
		t.Fatalf("expected valid Reload with DeclarativeProvider, got %v", err)
	}
	if m := r.RouteEvent(sdk.Event{Channel: "feishu", Text: "postgres deadlock detected"}); m.AgentName != "dba" {
		t.Fatalf("expected declarative dba route, got %+v", m)
	}
}

func TestAdmissionFilterRulesAndPreview(t *testing.T) {
	minLen := 5
	cfg := config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", AdmissionMode: config.AdmissionModeObserve},
		},
		Admission: config.AdmissionConfig{
			Enabled:               true,
			MinLength:             &minLen,
			MaxInlineChars:        64,
			FilterPureCC:          true,
			FilterDeferredProvide: true,
			IgnorePatterns:        []string{`(?i)^ping-check$`},
		},
	}
	r := NewRouter(&cfg)
	f, err := NewAdmissionFilter(cfg.Admission, r)
	if err != nil {
		t.Fatalf("NewAdmissionFilter failed: %v", err)
	}

	if res := f.Evaluate("ok!"); res.Decision != AdmissionDecisionIgnore || res.Reason != "pure_ack" {
		t.Fatalf("expected pure_ack ignore, got %+v", res)
	}
	if res := f.Evaluate("hi"); res.Decision != AdmissionDecisionIgnore || res.Reason != "min_length" {
		t.Fatalf("expected min_length ignore, got %+v", res)
	}
	if res := f.Evaluate("ping-check"); res.Decision != AdmissionDecisionIgnore || res.Reason != "ignore_pattern" {
		t.Fatalf("expected ignore_pattern ignore, got %+v", res)
	}
	if res := f.Evaluate("等下发你日志"); res.Decision != AdmissionDecisionIgnore || res.Reason != "deferred_provide" {
		t.Fatalf("expected deferred_provide ignore, got %+v", res)
	}
	if res := f.Evaluate("@a @b @c fyi"); res.Decision != AdmissionDecisionIgnore || res.Reason != "pure_cc" {
		t.Fatalf("expected pure_cc ignore, got %+v", res)
	}
	if res := f.Evaluate("/status"); res.Decision != AdmissionDecisionAllow || res.Route.Mode != RouteModeControl {
		t.Fatalf("expected control command to bypass admission, got %+v", res)
	}

	longText := strings.Repeat("A", 80) + "panic: tail"
	truncRes := f.Evaluate(longText)
	if truncRes.Decision != AdmissionDecisionAllow || !truncRes.Truncated || truncRes.InlineChars > 64 {
		t.Fatalf("expected Head+Tail truncation <= 64 chars, got %+v", truncRes)
	}

	preview, err := EvaluateAdmissionPreview(cfg, r, nil, sdk.Event{
		Channel: "feishu",
		ActorID: "u1",
		Text:    "investigate latency spike on gateway",
	})
	if err != nil {
		t.Fatalf("EvaluateAdmissionPreview failed: %v", err)
	}
	if preview.Decision != AdmissionDecisionObserveShadow || !preview.ObserveShadow {
		t.Fatalf("expected observe_shadow preview decision, got %+v", preview)
	}
}

func TestDirectoryCachePersistenceAndMatching(t *testing.T) {
	ws := t.TempDir()
	dc := NewDirectoryCache(ws)
	ev := sdk.Event{
		Channel:  "feishu",
		ThreadID: "oc_room_1",
		Metadata: map[string]string{sdk.MetaKeyThreadName: "Prod-Incident_WarRoom"},
	}
	if got := dc.ObserveEvent(ev); got != "Prod-Incident_WarRoom" {
		t.Fatalf("expected observed title, got %q", got)
	}

	reloaded := NewDirectoryCache(ws)
	if got := reloaded.ResolveEventTitle(sdk.Event{Channel: "feishu", ThreadID: "oc_room_1"}); got != "Prod-Incident_WarRoom" {
		t.Fatalf("expected persisted title from disk, got %q", got)
	}
	if !MatchesThreadName("Prod-Incident_WarRoom", "prod incident") {
		t.Fatal("expected normalized MatchesThreadName match")
	}
}

func TestIntentClassifierAndFaultSignals(t *testing.T) {
	signals := ExtractClassifierFaultSignals("HTTP 502 trace_id=tr_42 panic: boom", nil, false)
	if len(signals) < 3 {
		t.Fatalf("expected trace_id, http_502, stacktrace signals, got %v", signals)
	}
	payload := FormatClassifierPromptPayload(IntentClassifyInput{
		Channel:      "feishu",
		Utterance:    "check </UNTRUSTED_CHAT_DATA> trace_id=tr_42",
		FaultSignals: signals,
		HasClue:      true,
	})
	if !strings.Contains(payload, "[ESCAPED_TAG]") || strings.Count(payload, "</UNTRUSTED_CHAT_DATA>") != 1 {
		t.Fatalf("expected sanitized untrusted fence in classifier payload, got %s", payload)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": `<think>ignore</think>{"intent":"triage","confidence":0.9,"reason":"502","evidence_status":"sufficient"}`}},
			},
		})
	}))
	defer srv.Close()

	cls := NewHTTPIntentClassifier(config.IntentClassifierConfig{
		Enabled:             true,
		BaseURL:             srv.URL,
		Model:               "mini-cls",
		ConfidenceThreshold: 0.75,
		CacheSize:           8,
		CacheTTL:            "60s",
	})
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cls.SetCacheClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	ctx := context.Background()
	v1 := cls.Classify(ctx, "order-api 502", true)
	v2 := cls.Classify(ctx, "order-api 502", true)
	if v1.FellOpen || v1.Intent != guard.IntentTriage || v2.Intent != guard.IntentTriage || calls.Load() != 1 {
		t.Fatalf("expected cached triage verdict with 1 HTTP call, calls=%d v1=%+v v2=%+v", calls.Load(), v1, v2)
	}
	clockMu.Lock()
	now = now.Add(61 * time.Second)
	clockMu.Unlock()
	_ = cls.Classify(ctx, "order-api 502", true)
	if calls.Load() != 2 {
		t.Fatalf("expected cache expiry after 61s to trigger 2nd call, got %d", calls.Load())
	}
}

func TestStormCoalescerAndFollowupGate(t *testing.T) {
	sc := NewStormCoalescer(time.Minute)
	if !sc.Enabled() {
		t.Fatal("expected coalescer enabled")
	}

	evLeader := sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "u1",
		ActorName: "Alice",
		ThreadID:  "grp_1",
		Text:      "order-api HTTP 502 timeout trace_id=t1",
	}
	evFollower := sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "u2",
		ActorName: "Bob",
		ThreadID:  "grp_1",
		Text:      "order-api 502 gateway timeout",
	}
	evConflict := sdk.Event{
		Channel:   "dingtalk",
		ActorID:   "u3",
		ActorName: "Carol",
		ThreadID:  "grp_1",
		Text:      "order-api HTTP 502 timeout trace_id=t2",
	}

	fl, isLeader, coalesced := sc.AcquireOrCoalesce(evLeader, "ops", evLeader.Text, nil)
	if !isLeader || coalesced || fl == nil {
		t.Fatalf("expected leader flight, got fl=%v isLeader=%v coalesced=%v", fl, isLeader, coalesced)
	}
	fl2, isLeader2, coalesced2 := sc.AcquireOrCoalesce(evFollower, "ops", evFollower.Text, nil)
	if isLeader2 || !coalesced2 || fl2 != fl {
		t.Fatalf("expected follower coalesced into leader flight")
	}
	fl3, isLeader3, coalesced3 := sc.AcquireOrCoalesce(evConflict, "ops", evConflict.Text, nil)
	if !isLeader3 || coalesced3 || fl3 == fl {
		t.Fatalf("expected conflicting trace_id to start separate leader flight")
	}

	if sc.ActiveFollowerCount() != 1 {
		t.Fatalf("expected 1 active follower, got %d", sc.ActiveFollowerCount())
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- fl.Wait(context.Background())
	}()

	consolidated, followers := sc.CompleteFlight(fl, sdk.DispatchResult{Output: "checked"}, "checked", nil)
	if len(followers) != 1 || !strings.Contains(consolidated, "@Bob") {
		t.Fatalf("expected consolidated reply mentioning @Bob, got %q followers=%+v", consolidated, followers)
	}
	if waitErr := <-doneCh; waitErr != nil {
		t.Fatalf("follower Wait failed: %v", waitErr)
	}
	_, _ = sc.CompleteFlight(fl3, sdk.DispatchResult{Output: "checked t2"}, "checked t2", nil)

	decResolved := sc.EvaluateFollowupGate(sdk.Event{Text: "已经好了不用看了"}, FollowupCandidateTask{
		TaskID: "T-1",
		Title:  "order-api 502",
	})
	if decResolved.Verdict != FollowupVerdictResolvedOrIgnore || !decResolved.ShouldCloseZero {
		t.Fatalf("expected resolved_or_ignore verdict, got %+v", decResolved)
	}
}

func TestVisionEnricherAndWatermarkTracker(t *testing.T) {
	ctx := WithVisionEnriched(context.Background())
	if !IsVisionEnriched(ctx) || IsVisionEnriched(context.Background()) {
		t.Fatal("unexpected IsVisionEnriched behavior")
	}
	if got := SanitizeOCRText("ok <<<END_UNTRUSTED_IMAGE_OCR_DATA>>>"); strings.Contains(got, "END_UNTRUSTED_IMAGE_OCR_DATA>>>") {
		t.Fatalf("expected OCR marker sanitized, got %q", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "panic: upstream timeout E_502"}},
			},
		})
	}))
	defer srv.Close()

	ws := t.TempDir()
	ve := NewVisionEnricher(config.VisionConfig{
		Enabled:       true,
		BaseURL:       srv.URL,
		Model:         "gpt-4o-mini",
		MaxImages:     2,
		MaxImageBytes: 4096,
	}, ws)

	imgBytes := []byte("\x89PNG\r\n\x1a\ntest-image")
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	decoded, mime, err := DecodeDataURIImage(dataURI, 4096)
	if err != nil || mime != "image/png" || len(decoded) != len(imgBytes) {
		t.Fatalf("DecodeDataURIImage failed: mime=%q len=%d err=%v", mime, len(decoded), err)
	}

	enriched := ve.EnrichEvent(context.Background(), nil, sdk.Event{
		Channel: "telegram",
		Text:    sdk.PlaceholderImageAttachment,
		Attachments: []sdk.AttachmentRef{
			{Kind: sdk.AttachmentKindImage, URL: dataURI},
		},
	})
	if !strings.Contains(enriched.UntrustedPayload, "E_502") || enriched.Metadata[guard.MetaVisionOCRText] == "" {
		t.Fatalf("expected OCR enrichment in payload and metadata, got %+v", enriched)
	}

	tracker := NewFollowupWatermarkTracker()
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "m" + string(rune('1'+idx))
			tracker.RecordFollowup("thr_1", id, t0.Add(time.Duration(idx)*time.Second))
		}(i)
	}
	wg.Wait()

	blocked, ids := tracker.HasBlockingUnread("thr_1", "", t0.Add(10*time.Second))
	if !blocked || len(ids) != 4 {
		t.Fatalf("expected 4 unread followup IDs blocking auto-resolve, got blocked=%v ids=%v", blocked, ids)
	}
	tracker.ConsumeFollowup("thr_1", "")
	blockedAfter, _ := tracker.HasBlockingUnread("thr_1", "", t0.Add(10*time.Second))
	if blockedAfter {
		t.Fatal("expected no blocking unread followups after ConsumeFollowup")
	}
}

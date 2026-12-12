package sdk

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

type stubExecutor struct{ name string }

func (s stubExecutor) Name() string { return s.name }
func (s stubExecutor) Execute(_ context.Context, req DispatchRequest) (DispatchResult, error) {
	return DispatchResult{Executor: s.name, AgentName: req.AgentName, Output: "ok"}, nil
}
func (s stubExecutor) Health(_ context.Context) HealthReport {
	return HealthReport{Name: s.name, Kind: string(PluginKindExecutor), State: HealthHealthy}
}

type stubHook struct{ name string }

func (s stubHook) Name() string        { return s.name }
func (s stubHook) Stages() []HookStage { return []HookStage{HookStageBeforeDispatch} }
func (s stubHook) Evaluate(_ context.Context, _ HookStage, _ HookPayload) (HookDecision, error) {
	return HookDecision{Allow: true}, nil
}
func (s stubHook) Health(_ context.Context) HealthReport {
	return HealthReport{Name: s.name, Kind: string(PluginKindHook), State: HealthHealthy}
}

func TestRegistryLifecycle(t *testing.T) {
	reg := NewRegistry()
	if err := reg.RegisterExecutor(stubExecutor{name: "custom"}); err != nil {
		t.Fatalf("RegisterExecutor failed: %v", err)
	}
	if err := reg.RegisterExecutor(stubExecutor{name: "custom"}); err == nil {
		t.Fatal("expected duplicate executor registration to fail")
	}
	if _, ok := reg.Executor("CUSTOM"); !ok {
		t.Fatal("expected case-insensitive lookup to succeed")
	}

	if err := reg.RegisterHook(stubHook{name: "b-hook"}); err != nil {
		t.Fatalf("RegisterHook failed: %v", err)
	}
	if err := reg.RegisterHook(stubHook{name: "a-hook"}); err != nil {
		t.Fatalf("RegisterHook failed: %v", err)
	}
	hooks := reg.Hooks()
	if len(hooks) != 2 || hooks[0].Name() != "a-hook" || hooks[1].Name() != "b-hook" {
		t.Fatalf("expected sorted hooks, got %#v", hooks)
	}
}

func TestHookDecisionJSONBackwardCompatibility(t *testing.T) {
	// 1. Legacy allow payload without new fields unmarshals with zero values.
	var legacyAllow HookDecision
	if err := json.Unmarshal([]byte(`{"allow":true,"mutated_text":"hi","extra_meta":{"a":"1"}}`), &legacyAllow); err != nil {
		t.Fatalf("unmarshal legacy allow: %v", err)
	}
	if !legacyAllow.Allow || legacyAllow.MutatedText != "hi" || legacyAllow.ExtraMeta["a"] != "1" {
		t.Fatalf("unexpected legacy allow fields: %#v", legacyAllow)
	}
	if legacyAllow.ShortCircuit || legacyAllow.ShortCircuitStatus != "" || legacyAllow.ShortCircuitReply != "" || legacyAllow.OverrideAgent != "" {
		t.Fatalf("expected zero values for new fields on legacy payload, got %#v", legacyAllow)
	}

	// 2. Legacy deny payload unmarshals identically.
	var legacyDeny HookDecision
	if err := json.Unmarshal([]byte(`{"allow":false,"deny_reason":"nope"}`), &legacyDeny); err != nil {
		t.Fatalf("unmarshal legacy deny: %v", err)
	}
	if legacyDeny.Allow || legacyDeny.DenyReason != "nope" || legacyDeny.ShortCircuit || legacyDeny.OverrideAgent != "" {
		t.Fatalf("unexpected legacy deny decision: %#v", legacyDeny)
	}

	// 3. Marshaling zero-valued new fields omits them via omitempty.
	rawLegacy, err := json.Marshal(HookDecision{Allow: true})
	if err != nil {
		t.Fatalf("marshal legacy HookDecision: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(rawLegacy, &obj); err != nil {
		t.Fatalf("unmarshal rawLegacy map: %v", err)
	}
	for _, key := range []string{"short_circuit", "short_circuit_status", "short_circuit_reply", "override_agent"} {
		if _, exists := obj[key]; exists {
			t.Fatalf("expected %q to be omitted by omitempty, got %s", key, string(rawLegacy))
		}
	}

	// 4. Full round-trip with all new fields populated.
	want := HookDecision{
		Allow:              true,
		MutatedText:        "sanitized",
		ExtraMeta:          map[string]string{"source": "cache"},
		ShortCircuit:       true,
		ShortCircuitStatus: "fast_reply",
		ShortCircuitReply:  "cached answer",
		OverrideAgent:      "specialist",
	}
	rawFull, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal full HookDecision: %v", err)
	}
	var got HookDecision
	if err := json.Unmarshal(rawFull, &got); err != nil {
		t.Fatalf("unmarshal full HookDecision: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}

type stubOrchestrator struct {
	stubExecutor
	followups []FollowupRequest
	handoffs  []HandoffRequest
}

func (s *stubOrchestrator) AppendFollowup(_ context.Context, req FollowupRequest) (FollowupResult, error) {
	s.followups = append(s.followups, req)
	return FollowupResult{ExternalID: req.ExternalID, Status: "queued", Woke: req.Wake}, nil
}

func (s *stubOrchestrator) HandoffTask(_ context.Context, req HandoffRequest) (HandoffResult, error) {
	s.handoffs = append(s.handoffs, req)
	return HandoffResult{ExternalID: req.ExternalID, ToAgent: req.ToAgent, Status: "handed_off"}, nil
}

func TestSessionOrchestratorAndAsyncDispatchContract(t *testing.T) {
	var legacy Executor = stubExecutor{name: "legacy"}
	if _, ok := any(legacy).(SessionOrchestrator); ok {
		t.Fatal("legacy 3-method Executor must not be forced to implement SessionOrchestrator")
	}

	orchExec := &stubOrchestrator{stubExecutor: stubExecutor{name: "orch"}}
	var ex Executor = orchExec
	orch, ok := any(ex).(SessionOrchestrator)
	if !ok {
		t.Fatal("expected stubOrchestrator to implement SessionOrchestrator")
	}

	fRes, err := orch.AppendFollowup(context.Background(), FollowupRequest{
		TaskID:     "T-001",
		ExternalID: "EXT-1",
		Content:    "more logs",
		Wake:       true,
	})
	if err != nil || fRes.ExternalID != "EXT-1" || !fRes.Woke || len(orchExec.followups) != 1 {
		t.Fatalf("unexpected AppendFollowup result: %+v err=%v", fRes, err)
	}

	hRes, err := orch.HandoffTask(context.Background(), HandoffRequest{
		TaskID:     "T-001",
		ExternalID: "EXT-1",
		FromAgent:  "triage",
		ToAgent:    "coder",
		Summary:    "needs fix",
	})
	if err != nil || hRes.ToAgent != "coder" || len(orchExec.handoffs) != 1 {
		t.Fatalf("unexpected HandoffTask result: %+v err=%v", hRes, err)
	}

	// Verify DispatchResult JSON backward compatibility for async_pending omitempty.
	rawLegacy, err := json.Marshal(DispatchResult{Executor: "echo", AgentName: "assistant", Output: "ok"})
	if err != nil {
		t.Fatalf("marshal legacy DispatchResult: %v", err)
	}
	var legacyMap map[string]any
	if err := json.Unmarshal(rawLegacy, &legacyMap); err != nil {
		t.Fatalf("unmarshal legacy DispatchResult map: %v", err)
	}
	if _, exists := legacyMap["async_pending"]; exists {
		t.Fatalf("expected async_pending omitted when false, got %s", string(rawLegacy))
	}

	wantDisp := DispatchResult{
		Executor:     "orch",
		AgentName:    "triage",
		Output:       "dispatched",
		ExternalID:   "EXT-1",
		AsyncPending: true,
		Attention: &Attention{
			Kind:     AttentionKindQuestion,
			Question: "Which namespace should be inspected?",
			Options:  []string{"prod-a", "prod-b"},
			Default:  "prod-a",
		},
	}
	rawAsync, err := json.Marshal(wantDisp)
	if err != nil {
		t.Fatalf("marshal async DispatchResult: %v", err)
	}
	var gotDisp DispatchResult
	if err := json.Unmarshal(rawAsync, &gotDisp); err != nil {
		t.Fatalf("unmarshal async DispatchResult: %v", err)
	}
	if !reflect.DeepEqual(gotDisp, wantDisp) {
		t.Fatalf("DispatchResult round-trip mismatch:\ngot:  %#v\nwant: %#v", gotDisp, wantDisp)
	}

	// Verify TrackerRecord completion report & alert round-trip.
	wantRec := TrackerRecord{
		RecordID:   "rec-1",
		Title:      "Fix auth timeout",
		Status:     "completed",
		TaskID:     "T-001",
		ExternalID: "EXT-1",
		Report: &TrackerCompletionReport{
			Summary:       "Fixed token refresh race",
			DraftReply:    "Root cause was missing mutex.",
			AgentName:     "triage",
			Options:       []string{ApprovalOptionSendReply, ApprovalOptionHandoffFix},
			HandoffTarget: "coder",
		},
		Alert: &AlertNotice{
			Key:      "orch:EXT-1",
			Severity: HealthWarning,
			Title:    "Slow step",
			Body:     "retried once",
		},
		Hash: "h1",
	}
	rawRec, err := json.Marshal(wantRec)
	if err != nil {
		t.Fatalf("marshal TrackerRecord: %v", err)
	}
	var gotRec TrackerRecord
	if err := json.Unmarshal(rawRec, &gotRec); err != nil {
		t.Fatalf("unmarshal TrackerRecord: %v", err)
	}
	if !reflect.DeepEqual(gotRec, wantRec) {
		t.Fatalf("TrackerRecord round-trip mismatch:\ngot:  %#v\nwant: %#v", gotRec, wantRec)
	}

	// Verify draft_reply card with async options projects both buttons + Reject.
	view := BuildApprovalCardView(ApprovalCard{
		ApprovalID: "APR-1",
		Kind:       ApprovalKindDraftReply,
		Subject:    "Auth timeout",
		Summary:    "Root cause was missing mutex.",
		Options:    []string{ApprovalOptionSendReply, ApprovalOptionHandoffFix},
	})
	if len(view.Actions) != 3 || view.Actions[0].Label != ApprovalOptionSendReply || view.Actions[1].Label != ApprovalOptionHandoffFix || view.Actions[2].ID != ApprovalActionReject {
		t.Fatalf("unexpected draft_reply option actions: %#v", view.Actions)
	}
}

type stubCapExecutor struct {
	stubExecutor
	caps ExecutorCapabilities
}

func (s stubCapExecutor) Capabilities() ExecutorCapabilities { return s.caps }

func TestExecutorCapabilitiesContractAndConservativeDefaults(t *testing.T) {
	// 1. Nil executor returns safe zero defaults.
	if got := ResolveExecutorCapabilities(nil); !reflect.DeepEqual(got, ExecutorCapabilities{}) || got.SupportsTaskBinding() {
		t.Fatalf("expected zero defaults for nil executor, got %#v", got)
	}

	// 2. Legacy 3-method Executor is not forced to implement CapabilityExecutor and gets conservative defaults.
	var legacy Executor = stubExecutor{name: "legacy"}
	if _, ok := any(legacy).(CapabilityExecutor); ok {
		t.Fatal("legacy 3-method Executor must not be forced to implement CapabilityExecutor")
	}
	legacyCaps := ResolveExecutorCapabilities(legacy)
	if !reflect.DeepEqual(legacyCaps, ExecutorCapabilities{}) || legacyCaps.SupportsTaskBinding() || len(legacyCaps.EnabledNames()) != 0 {
		t.Fatalf("expected conservative zero defaults for legacy Executor, got %#v", legacyCaps)
	}

	// 3. Legacy SessionOrchestrator without CapabilityExecutor gets AsyncDispatch=true and zero other flags.
	orchExec := &stubOrchestrator{stubExecutor: stubExecutor{name: "legacy-orch"}}
	orchCaps := ResolveExecutorCapabilities(orchExec)
	if !orchCaps.AsyncDispatch || orchCaps.SupportsSessions || orchCaps.SupportsTaskBinding() {
		t.Fatalf("expected AsyncDispatch=true conservative defaults for legacy SessionOrchestrator, got %#v", orchCaps)
	}

	// 4. CapabilityExecutor returns declared capabilities verbatim and projects deterministic labels + JSON round-trip.
	want := ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsSteer:          true,
		SupportsAbort:          true,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
		RequiresSubprocess:     true,
	}
	capExec := stubCapExecutor{stubExecutor: stubExecutor{name: "full-cap"}, caps: want}
	got := ResolveExecutorCapabilities(capExec)
	if !reflect.DeepEqual(got, want) || !got.SupportsTaskBinding() {
		t.Fatalf("ResolveExecutorCapabilities mismatch: got %#v want %#v", got, want)
	}
	wantNames := []string{
		"sessions", "streaming", "steer", "abort",
		"tools_allowlist", "cwd", "system_prompt", "usage_metrics", "subprocess",
	}
	if !reflect.DeepEqual(got.EnabledNames(), wantNames) {
		t.Fatalf("EnabledNames mismatch: got %#v want %#v", got.EnabledNames(), wantNames)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal ExecutorCapabilities: %v", err)
	}
	var roundTrip ExecutorCapabilities
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal ExecutorCapabilities: %v", err)
	}
	if !reflect.DeepEqual(roundTrip, want) {
		t.Fatalf("ExecutorCapabilities JSON round-trip mismatch: got %#v want %#v", roundTrip, want)
	}
}

type stubMinimalChannel struct{ name string }

func (s stubMinimalChannel) Name() string { return s.name }
func (s stubMinimalChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (s stubMinimalChannel) Health(_ context.Context) HealthReport {
	return HealthReport{Name: s.name, Kind: string(PluginKindChannel), State: HealthHealthy}
}

type stubLegacyRichChannel struct{ stubMinimalChannel }

func (s stubLegacyRichChannel) Listen(_ context.Context, _ func(context.Context, Event)) error {
	return nil
}
func (s stubLegacyRichChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	return ownerID, ownerID != ""
}
func (s stubLegacyRichChannel) DefaultThreadID() string { return "default-chat" }
func (s stubLegacyRichChannel) IsStreamConnected() bool { return true }
func (s stubLegacyRichChannel) SendApprovalCard(_ context.Context, _ string, _ ApprovalCard) (string, error) {
	return "card-1", nil
}
func (s stubLegacyRichChannel) UpdateCallbackCard(_ context.Context, _ string, _ ActionOutcome, _ string) error {
	return nil
}
func (s stubLegacyRichChannel) MenuCardContext(_ Event) map[string]string { return nil }
func (s stubLegacyRichChannel) ResolveCallbackRef(ref, _ string) string   { return ref }
func (s stubLegacyRichChannel) StartProgress(_ context.Context, _ Event, _, _ string) (string, error) {
	return "prog-1", nil
}
func (s stubLegacyRichChannel) FinishProgress(_ context.Context, _ Event, _, _ string, _ DispatchResult, _ error) error {
	return nil
}
func (s stubLegacyRichChannel) EnrichEvent(_ context.Context, ev Event) (Event, bool) {
	return ev, true
}
func (s stubLegacyRichChannel) DownloadAttachment(_ context.Context, _ Event, _ AttachmentRef, _ int64) ([]byte, string, error) {
	return nil, "", nil
}
func (s stubLegacyRichChannel) ReplyComment(_ context.Context, _, _, _, _ string) error { return nil }
func (s stubLegacyRichChannel) HasActorActivitySince(_ context.Context, _, _ string, _ time.Time, _ []string) (bool, string, error) {
	return false, "", nil
}

type stubDeclaredCapChannel struct {
	stubMinimalChannel
	caps ChannelCapabilities
}

func (s stubDeclaredCapChannel) ChannelCapabilities() ChannelCapabilities { return s.caps }

func TestChannelCapabilitiesContractAndLegacyInference(t *testing.T) {
	// 1. Nil channel returns safe zero defaults.
	if got := ResolveChannelCapabilities(nil); !reflect.DeepEqual(got, ChannelCapabilities{}) ||
		got.SupportsMessagingDelivery() || got.SupportsCardLifecycle() ||
		got.SupportsMediaEnrichment() || got.SupportsThreadContext() || len(got.EnabledNames()) != 0 {
		t.Fatalf("expected zero defaults for nil channel, got %#v", got)
	}

	// 2. Minimal 3-method Channel is not forced to implement CapabilityChannel and gets zero capabilities.
	var minimal Channel = stubMinimalChannel{name: "minimal"}
	if _, ok := any(minimal).(CapabilityChannel); ok {
		t.Fatal("minimal 3-method Channel must not be forced to implement CapabilityChannel")
	}
	if minCaps := ResolveChannelCapabilities(minimal); !reflect.DeepEqual(minCaps, ChannelCapabilities{}) {
		t.Fatalf("expected zero capabilities for minimal Channel, got %#v", minCaps)
	}

	// 3. Legacy channel implementing optional seams satisfies all 4 orthogonal family interfaces
	//    and ResolveChannelCapabilities derives all flags accurately without requiring CapabilityChannel.
	var legacyRich Channel = stubLegacyRichChannel{stubMinimalChannel{name: "legacy-rich"}}
	if _, ok := any(legacyRich).(MessagingChannel); !ok {
		t.Fatal("expected legacyRich to satisfy MessagingChannel")
	}
	if _, ok := any(legacyRich).(InteractiveCardChannel); !ok {
		t.Fatal("expected legacyRich to satisfy InteractiveCardChannel")
	}
	if _, ok := any(legacyRich).(MediaEnrichmentChannel); !ok {
		t.Fatal("expected legacyRich to satisfy MediaEnrichmentChannel")
	}
	if _, ok := any(legacyRich).(ThreadContextChannel); !ok {
		t.Fatal("expected legacyRich to satisfy ThreadContextChannel")
	}
	wantAll := ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsStreamStatus:     true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsProgressCards:    true,
		SupportsEventEnrichment:  true,
		SupportsAttachments:      true,
		SupportsCommentReplies:   true,
		SupportsThreadActivity:   true,
	}
	if got := ResolveChannelCapabilities(legacyRich); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("ResolveChannelCapabilities legacy inference mismatch:\ngot:  %#v\nwant: %#v", got, wantAll)
	}

	// 4. CapabilityChannel returns declared capabilities verbatim and projects deterministic names + JSON round-trip.
	declared := ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsInteractiveCards: true,
		SupportsAttachments:      true,
		SupportsThreadActivity:   true,
	}
	capCh := stubDeclaredCapChannel{stubMinimalChannel: stubMinimalChannel{name: "declared"}, caps: declared}
	gotDeclared := ResolveChannelCapabilities(capCh)
	if !reflect.DeepEqual(gotDeclared, declared) ||
		!gotDeclared.SupportsMessagingDelivery() ||
		!gotDeclared.SupportsCardLifecycle() ||
		!gotDeclared.SupportsMediaEnrichment() ||
		!gotDeclared.SupportsThreadContext() {
		t.Fatalf("declared ChannelCapabilities mismatch: %#v", gotDeclared)
	}
	wantNames := []string{"inbound_listen", "interactive_cards", "attachments", "thread_activity"}
	if !reflect.DeepEqual(gotDeclared.EnabledNames(), wantNames) {
		t.Fatalf("EnabledNames mismatch: got %#v want %#v", gotDeclared.EnabledNames(), wantNames)
	}

	raw, err := json.Marshal(wantAll)
	if err != nil {
		t.Fatalf("marshal ChannelCapabilities: %v", err)
	}
	var roundTrip ChannelCapabilities
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal ChannelCapabilities: %v", err)
	}
	if !reflect.DeepEqual(roundTrip, wantAll) {
		t.Fatalf("ChannelCapabilities JSON round-trip mismatch: got %#v want %#v", roundTrip, wantAll)
	}
}

type stubApprovalHandler struct{ name string }

func (s stubApprovalHandler) Name() string { return s.name }
func (stubApprovalHandler) PlanAction(context.Context, ApprovalRecord, ActionEvent) (ApprovalPlan, bool, error) {
	return ApprovalPlan{Handled: true, TargetStatus: "approved"}, true, nil
}
func (stubApprovalHandler) ExecuteAction(context.Context, ApprovalExecutionHost, ApprovalRecord, ActionEvent) (ActionOutcome, bool, error) {
	return ActionOutcome{Status: "approved"}, true, nil
}

type stubDispatchPolicy struct{ name string }

func (s stubDispatchPolicy) Name() string { return s.name }
func (stubDispatchPolicy) EvaluatePolicy(context.Context, DispatchPolicyRequest) (DispatchPolicyDecision, error) {
	return DispatchPolicyDecision{Handled: true, EffectiveIntent: "triage"}, nil
}

func TestRegistryApprovalHandlersAndDispatchPoliciesAndNarrowRoles(t *testing.T) {
	reg := NewRegistry()
	if err := reg.RegisterApprovalHandler(nil); err == nil {
		t.Fatal("expected nil ApprovalHandler registration to fail")
	}
	if err := reg.RegisterDispatchPolicy(nil); err == nil {
		t.Fatal("expected nil DispatchPolicy registration to fail")
	}
	if err := reg.RegisterApprovalHandler(stubApprovalHandler{name: "b-handler"}); err != nil {
		t.Fatalf("register b-handler: %v", err)
	}
	if err := reg.RegisterApprovalHandler(stubApprovalHandler{name: "a-handler"}); err != nil {
		t.Fatalf("register a-handler: %v", err)
	}
	if err := reg.RegisterApprovalHandler(stubApprovalHandler{name: "a-handler"}); err == nil {
		t.Fatal("expected duplicate ApprovalHandler registration to fail")
	}
	if err := reg.RegisterDispatchPolicy(stubDispatchPolicy{name: "z-policy"}); err != nil {
		t.Fatalf("register z-policy: %v", err)
	}
	if err := reg.RegisterDispatchPolicy(stubDispatchPolicy{name: "a-policy"}); err != nil {
		t.Fatalf("register a-policy: %v", err)
	}
	if err := reg.RegisterDispatchPolicy(stubDispatchPolicy{name: "a-policy"}); err == nil {
		t.Fatal("expected duplicate DispatchPolicy registration to fail")
	}

	handlers := reg.ApprovalHandlers()
	if len(handlers) != 2 || handlers[0].Name() != "a-handler" || handlers[1].Name() != "b-handler" {
		t.Fatalf("unexpected sorted ApprovalHandlers: %+v", handlers)
	}
	policies := reg.DispatchPolicies()
	if len(policies) != 2 || policies[0].Name() != "a-policy" || policies[1].Name() != "z-policy" {
		t.Fatalf("unexpected sorted DispatchPolicies: %+v", policies)
	}

	// Verify narrow role interfaces are satisfied by existing Channel & ToolProvider contracts.
	var ch Channel = stubMinimalChannel{name: "narrow"}
	var _ ChannelSender = ch
	var _ ExecutorResolver = (*Registry)(nil)
}

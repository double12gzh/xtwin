package sdk

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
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

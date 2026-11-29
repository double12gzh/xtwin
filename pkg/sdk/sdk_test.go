package sdk

import (
	"context"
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

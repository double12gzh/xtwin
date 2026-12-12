package sdk

import (
	"context"
	"errors"
	"testing"
)

type stubSteerableExec struct{}

func (s *stubSteerableExec) Name() string { return "stub-steerable" }
func (s *stubSteerableExec) Execute(_ context.Context, _ DispatchRequest) (DispatchResult, error) {
	return DispatchResult{Executor: s.Name()}, nil
}
func (s *stubSteerableExec) Health(_ context.Context) HealthReport {
	return HealthReport{Name: s.Name(), State: HealthHealthy}
}
func (s *stubSteerableExec) Steer(_ context.Context, sessionKey, _ string) error {
	if sessionKey == "" {
		return ErrNoActiveRun
	}
	return nil
}
func (s *stubSteerableExec) Abort(_ context.Context, sessionKey string) error {
	if sessionKey == "" {
		return ErrNoActiveRun
	}
	return nil
}
func (s *stubSteerableExec) ResolveSessionKey(req DispatchRequest) string {
	return req.Channel + ":" + req.ThreadID + ":" + req.AgentName
}

func TestSteerableExecutorAndSessionKeyResolverContracts(t *testing.T) {
	var ex Executor = &stubSteerableExec{}
	se, ok := ex.(SteerableExecutor)
	if !ok {
		t.Fatal("expected stubSteerableExec to implement SteerableExecutor")
	}
	if err := se.Steer(context.Background(), "", "hello"); !errors.Is(err, ErrNoActiveRun) {
		t.Fatalf("expected ErrNoActiveRun on empty sessionKey, got %v", err)
	}
	if err := se.Abort(context.Background(), ""); !errors.Is(err, ErrNoActiveRun) {
		t.Fatalf("expected ErrNoActiveRun on empty sessionKey abort, got %v", err)
	}
	if err := se.Steer(context.Background(), "s1", "steer"); err != nil {
		t.Fatalf("unexpected Steer error: %v", err)
	}
	if err := se.Abort(context.Background(), "s1"); err != nil {
		t.Fatalf("unexpected Abort error: %v", err)
	}
	skr, ok := ex.(SessionKeyResolver)
	if !ok {
		t.Fatal("expected stubSteerableExec to implement SessionKeyResolver")
	}
	got := skr.ResolveSessionKey(DispatchRequest{Channel: "feishu", ThreadID: "oc_1", AgentName: "dev"})
	if got != "feishu:oc_1:dev" {
		t.Fatalf("unexpected resolved session key: %q", got)
	}
}

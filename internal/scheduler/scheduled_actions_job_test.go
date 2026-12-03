package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type fakeProgressChannel struct {
	mu          sync.Mutex
	name        string
	started     int
	finished    int
	lastCardRef string
	lastResult  sdk.DispatchResult
	lastErr     error
}

func (f *fakeProgressChannel) Name() string { return f.name }
func (f *fakeProgressChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.name, Kind: "channel", State: sdk.HealthHealthy}
}
func (f *fakeProgressChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (f *fakeProgressChannel) StartProgress(_ context.Context, _ sdk.Event, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	return "card-auto-1", nil
}
func (f *fakeProgressChannel) FinishProgress(_ context.Context, _ sdk.Event, cardRef, _ string, res sdk.DispatchResult, execErr error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished++
	f.lastCardRef = cardRef
	f.lastResult = res
	f.lastErr = execErr
	return nil
}

func TestScheduledActionsJobDispatchesOnceAndFlipsPostCheckCard(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Roles:  config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
	}
	progCh := &fakeProgressChannel{name: "dingtalk"}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	actPass, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Channel:           "dingtalk",
		ThreadID:          "chat_ops_1",
		Prompt:            "Roll out order-api config update",
		RunAt:             now.Add(-10 * time.Second).Format(time.RFC3339),
		PostCheckDelaySec: 120,
		CardRef:           "card-pass-1",
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}

	dispatched := 0
	job := NewScheduledActionsJob(cfg, st, []sdk.Channel{progCh}, func(_ context.Context, _ sdk.Event) error {
		dispatched++
		return nil
	})
	job.nowFunc = func() time.Time { return now }
	job.postChecker = func(_ context.Context, a store.ScheduledAction) (string, bool, error) {
		if a.ID == actPass.ID {
			return "post-check healthy: 0 errors", true, nil
		}
		return "error spike detected", false, errors.New("post-check failed")
	}

	// 1. Run at T=0 claims & dispatches actPass once; post-check is still delayed (+120s).
	res1, err := job.Run(ctx, false)
	if err != nil || dispatched != 1 || res1.Changed != 1 {
		t.Fatalf("expected 1 dispatched scheduled action, got dispatched=%d res=%+v err=%v", dispatched, res1, err)
	}
	// Running again at T+30s does NOT re-fire actPass or run post-check early!
	job.nowFunc = func() time.Time { return now.Add(30 * time.Second) }
	if _, err := job.Run(ctx, false); err != nil || dispatched != 1 || progCh.finished != 0 {
		t.Fatalf("expected zero duplicate dispatch and zero early post-check, dispatched=%d finished=%d err=%v", dispatched, progCh.finished, err)
	}

	// 2. At T+125s, post-check runs and flips card-pass-1 to FINISH (lastErr == nil)!
	job.nowFunc = func() time.Time { return now.Add(125 * time.Second) }
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatalf("post-check Run failed: %v", err)
	}
	if progCh.finished != 1 || progCh.lastCardRef != "card-pass-1" || progCh.lastErr != nil {
		t.Fatalf("expected FinishProgress(FINISH) on card-pass-1, got finished=%d ref=%q err=%v", progCh.finished, progCh.lastCardRef, progCh.lastErr)
	}

	// 3. Failing post-check flips card to ERROR (non-nil execErr passed to FinishProgress)!
	actFail, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Channel:           "dingtalk",
		ThreadID:          "chat_ops_1",
		Prompt:            "Apply payment-worker limit",
		RunAt:             now.Add(120 * time.Second).Format(time.RFC3339),
		PostCheckDelaySec: 60,
		CardRef:           "card-fail-2",
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
	job.nowFunc = func() time.Time { return now.Add(200 * time.Second) }
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
	if progCh.finished != 2 || progCh.lastCardRef != "card-fail-2" || progCh.lastErr == nil {
		t.Fatalf("expected FinishProgress(ERROR) on %s, got finished=%d ref=%q err=%v", actFail.ID, progCh.finished, progCh.lastCardRef, progCh.lastErr)
	}
}

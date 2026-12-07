package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

type fakeInteractiveCardChannel struct {
	mu       sync.Mutex
	name     string
	outcomes []sdk.ActionOutcome
	cardRefs []string
}

func (f *fakeInteractiveCardChannel) Name() string { return f.name }
func (f *fakeInteractiveCardChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.name, Kind: "channel", State: sdk.HealthHealthy}
}
func (f *fakeInteractiveCardChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (f *fakeInteractiveCardChannel) SendApprovalCard(_ context.Context, _ string, _ sdk.ApprovalCard) (string, error) {
	return "card-apr-1", nil
}
func (f *fakeInteractiveCardChannel) UpdateCallbackCard(_ context.Context, callbackToken string, outcome sdk.ActionOutcome, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardRefs = append(f.cardRefs, callbackToken)
	f.outcomes = append(f.outcomes, outcome)
	return nil
}

func TestScheduledActionsJobExpiresOverdueActionsWithZeroExecution(t *testing.T) {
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
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	expiredAct, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "ops-bot",
		Prompt:            "Expired release task",
		RunAt:             now.Add(-15 * time.Minute).Format(time.RFC3339),
		ExpiresAt:         now.Add(-5 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 60,
		CreatedBy:         "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}
	validAct, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "ops-bot",
		Prompt:      "Active release task",
		RunAt:       now.Add(-2 * time.Minute).Format(time.RFC3339),
		ExpiresAt:   now.Add(15 * time.Minute).Format(time.RFC3339),
		CreatedBy:   "ops-user",
	})
	if err != nil {
		t.Fatal(err)
	}

	var dispatched []string
	job := NewScheduledActionsJob(cfg, st, nil, func(_ context.Context, ev sdk.Event) error {
		dispatched = append(dispatched, ev.ID)
		return nil
	})
	job.nowFunc = func() time.Time { return now }

	// Dry-run must count expired action without executing or mutating.
	dryRes, err := job.Run(ctx, true)
	if err != nil || !strings.Contains(dryRes.Summary, "1 expired action(s)") {
		t.Fatalf("unexpected dry-run result: %+v err=%v", dryRes, err)
	}
	if len(dispatched) != 0 {
		t.Fatalf("expected 0 executions on dry-run, got %v", dispatched)
	}

	// Real tick (e.g. after daemon restart) expires overdue action with 0 executions and dispatches only validAct.
	res, err := job.Run(ctx, false)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(dispatched) != 1 || dispatched[0] != "sch:"+validAct.ID {
		t.Fatalf("expected only %s dispatched, got %v (res=%+v)", validAct.ID, dispatched, res)
	}
	gotExpired, err := st.GetScheduledAction(ctx, expiredAct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotExpired.Status != store.ScheduledActionStatusExpired || gotExpired.PostCheckStatus != store.PostCheckStatusNone {
		t.Fatalf("expected expired status with post_check_status=none, got %+v", gotExpired)
	}

	// Subsequent tick performs zero extra executions.
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
	if len(dispatched) != 1 {
		t.Fatalf("expected 0 extra dispatches on subsequent tick, got %v", dispatched)
	}
}

func TestScheduledActionsJobCustomPostCheckCLIProbeFlipsCardErrorAndFinish(t *testing.T) {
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
	cardCh := &fakeInteractiveCardChannel{name: "dingtalk"}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	actFail, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "release_deploy",
		TargetAgent:       "ops-bot",
		Channel:           "dingtalk",
		ThreadID:          "cid_release_1",
		Prompt:            "Deploy billing-api",
		PayloadJSON:       `{"post_check_probe":"fail_probe"}`,
		RunAt:             now.Add(-1 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 30,
		CardRef:           "biz-card-fail",
		CreatedBy:         "release-bot",
	})
	if err != nil {
		t.Fatal(err)
	}
	actPass, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "release_deploy",
		TargetAgent:       "ops-bot",
		Channel:           "dingtalk",
		ThreadID:          "cid_release_1",
		Prompt:            "Deploy order-api",
		PayloadJSON:       `{"post_check_probe":"pass_probe"}`,
		RunAt:             now.Add(-1 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 30,
		CardRef:           "biz-card-pass",
		CreatedBy:         "release-bot",
	})
	if err != nil {
		t.Fatal(err)
	}

	job := NewScheduledActionsJob(cfg, st, []sdk.Channel{cardCh}, func(_ context.Context, _ sdk.Event) error {
		return nil
	})
	job.nowFunc = func() time.Time { return now }
	job.SetPostCheckCommands(map[string][]string{
		"fail_probe": {"/bin/sh", "-c", "echo 'loki error rate spike 502' >&2; exit 2"},
		"pass_probe": {"/bin/sh", "-c", "echo 'pods ready 3/3; 0 errors'; exit 0"},
	}, 5*time.Second)

	// 1. Dispatch both actions at T=0.
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	// 2. Advance past post_check_delay_sec=30 and run probes.
	job.nowFunc = func() time.Time { return now.Add(35 * time.Second) }
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	gotFail, err := st.GetScheduledAction(ctx, actFail.ID)
	if err != nil || gotFail.PostCheckStatus != store.PostCheckStatusFailed {
		t.Fatalf("expected failed post_check_status for %s, got %+v err=%v", actFail.ID, gotFail, err)
	}
	gotPass, err := st.GetScheduledAction(ctx, actPass.ID)
	if err != nil || gotPass.PostCheckStatus != store.PostCheckStatusPassed {
		t.Fatalf("expected passed post_check_status for %s, got %+v err=%v", actPass.ID, gotPass, err)
	}

	if len(cardCh.outcomes) != 2 {
		t.Fatalf("expected 2 card updates, got %d", len(cardCh.outcomes))
	}
	var sawError, sawPass bool
	for i, out := range cardCh.outcomes {
		switch cardCh.cardRefs[i] {
		case "biz-card-fail":
			sawError = true
			if out.Status != "error" || out.Theme != "red" || !strings.Contains(out.Title, "ERROR") || !strings.Contains(out.Body, "loki error rate spike 502") {
				t.Fatalf("expected red ERROR card outcome on non-zero probe, got %+v", out)
			}
		case "biz-card-pass":
			sawPass = true
			if out.Status != "approved" || out.Theme != "green" || !strings.Contains(out.Title, "FINISH") || !strings.Contains(out.Body, "pods ready 3/3") {
				t.Fatalf("expected green FINISH card outcome on passing probe, got %+v", out)
			}
		}
	}
	if !sawError || !sawPass {
		t.Fatalf("missing card updates: sawError=%v sawPass=%v", sawError, sawPass)
	}
}

func TestScheduledActionsJobWorkspaceL2HookPostCheck(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	allowProbe := false
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload sdk.HookPayload
		if decErr := json.NewDecoder(r.Body).Decode(&payload); decErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload.Stage != HookStagePostCheck {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if allowProbe {
			_, _ = w.Write([]byte(`{"allow":true,"mutated_text":"l2 hook verified healthy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"allow":false,"deny_reason":"l2 hook detected CrashLoopBackOff"}`))
	}))
	defer hookSrv.Close()

	cfg := &config.Config{
		Roles:  config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
		Plugins: []sdk.PluginManifest{
			{
				Name:      "release-post-check-hook",
				Version:   "0.1.0",
				Kind:      sdk.PluginKindHook,
				Transport: sdk.TransportWebhook,
				Endpoint:  hookSrv.URL,
				Hooks:     []sdk.HookStage{HookStagePostCheck},
				Timeout:   "3s",
			},
		},
	}

	progCh := &fakeProgressChannel{name: "dingtalk"}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	act, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "release_deploy",
		TargetAgent:       "ops-bot",
		Channel:           "dingtalk",
		ThreadID:          "cid_1",
		Prompt:            "Deploy gateway",
		RunAt:             now.Add(-1 * time.Minute).Format(time.RFC3339),
		PostCheckDelaySec: 15,
		CardRef:           "card-hook-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	job := NewScheduledActionsJob(cfg, st, []sdk.Channel{progCh}, func(_ context.Context, _ sdk.Event) error {
		return nil
	})
	job.nowFunc = func() time.Time { return now }
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	job.nowFunc = func() time.Time { return now.Add(20 * time.Second) }
	if _, err := job.Run(ctx, false); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetScheduledAction(ctx, act.ID)
	if err != nil || got.PostCheckStatus != store.PostCheckStatusFailed {
		t.Fatalf("expected failed post-check from L2 webhook hook, got %+v err=%v", got, err)
	}
	if progCh.finished != 1 || progCh.lastErr == nil || !strings.Contains(progCh.lastResult.Output, "CrashLoopBackOff") {
		t.Fatalf("expected FinishProgress(ERROR) with hook reason, got finished=%d err=%v res=%+v", progCh.finished, progCh.lastErr, progCh.lastResult)
	}
}

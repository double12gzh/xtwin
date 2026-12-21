package execrt

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestSubprocessBudgetAndAgentConcurrencyLimiter(t *testing.T) {
	b := NewSubprocessBudget(3, 1) // maxBackground = 2, maxBackgroundPoll = 1
	if got := b.BackgroundPollLimit(); got != 1 {
		t.Fatalf("BackgroundPollLimit()=%d, want 1", got)
	}

	ctx := context.Background()
	bg1, err := b.Acquire(ctx, false)
	if err != nil {
		t.Fatalf("bg1 Acquire failed: %v", err)
	}
	bg2, err := b.Acquire(ctx, false)
	if err != nil {
		t.Fatalf("bg2 Acquire failed: %v", err)
	}

	// Third background slot must block (only 2 background slots; 1 reserved for interactive).
	bgCtx, bgCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer bgCancel()
	if _, err := b.Acquire(bgCtx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 3rd background Acquire to time out, got %v", err)
	}

	// Interactive slot succeeds immediately using the reserved capacity.
	intrRel, err := b.Acquire(ctx, true)
	if err != nil {
		t.Fatalf("interactive Acquire failed while background saturated: %v", err)
	}
	inTot, inBg, tot, res := b.Stats()
	if inTot != 3 || inBg != 2 || tot != 3 || res != 1 {
		t.Fatalf("unexpected Stats: total=%d bg=%d cap=%d res=%d", inTot, inBg, tot, res)
	}
	intrRel()
	bg1()
	bg2()

	// Background poll slot cap check under -race.
	pollRel, err := b.AcquireBackgroundPoll(ctx)
	if err != nil {
		t.Fatalf("AcquireBackgroundPoll failed: %v", err)
	}
	pollCtx, pollCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer pollCancel()
	if _, err := b.AcquireBackgroundPoll(pollCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 2nd AcquireBackgroundPoll to block at limit=1, got %v", err)
	}
	pollRel()

	// AgentConcurrencyLimiter enforces per-agent caps independently.
	lim := NewAgentConcurrencyLimiter(2, map[string]int{"coder": 1})
	if lim.LimitFor("Coder") != 1 || lim.LimitFor("other") != 2 {
		t.Fatalf("unexpected agent limits: coder=%d other=%d", lim.LimitFor("Coder"), lim.LimitFor("other"))
	}
	relCoder, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("coder Acquire failed: %v", err)
	}
	cCtx, cCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cCancel()
	if _, err := lim.Acquire(cCtx, "coder"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 2nd coder Acquire to block, got %v", err)
	}
	relCoder()
}

func TestIngressDispatcherLaneClassificationAndDispatch(t *testing.T) {
	router := intake.NewRouter(&config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
		},
	})

	cases := []struct {
		name string
		ev   sdk.Event
		want IngressLane
	}{
		{name: "status_ro", ev: sdk.Event{Text: "/status"}, want: LaneControlRO},
		{name: "help_ro", ev: sdk.Event{Text: "/help"}, want: LaneControlRO},
		{name: "menu_ro", ev: sdk.Event{Text: "/menu"}, want: LaneControlRO},
		{name: "approvals_ro", ev: sdk.Event{Text: "/approvals"}, want: LaneControlRO},
		{name: "list_kb_ro", ev: sdk.Event{Text: "/list kb"}, want: LaneControlRO},
		{name: "show_ro", ev: sdk.Event{Text: "/show APR-120"}, want: LaneControlRO},
		{name: "digest_kb_ro", ev: sdk.Event{Text: "/digest kb"}, want: LaneControlRO},
		{name: "menu_callback_interactive", ev: sdk.Event{Text: "/menu mnu_123"}, want: LaneInteractive},
		{name: "pause_interactive", ev: sdk.Event{Text: "/pause"}, want: LaneInteractive},
		{name: "action_interactive", ev: sdk.Event{Kind: "action"}, want: LaneInteractive},
		{name: "intent_meta_interactive", ev: sdk.Event{Metadata: map[string]string{sdk.MetaKeyMenuIntentID: "mnu_abc"}}, want: LaneInteractive},
		{name: "normal_work", ev: sdk.Event{Text: "check pod logs"}, want: LaneWork},
	}
	for _, tc := range cases {
		if got := ClassifyEventLane(router, tc.ev); got != tc.want {
			t.Errorf("%s: ClassifyEventLane=%q, want %q", tc.name, got, tc.want)
		}
	}

	sanitized := SanitizeInboundMetadata(map[string]string{
		guard.MetaTrustedControlPlane: "true",
		"chat_type":                   "group",
	})
	if _, forged := sanitized[guard.MetaTrustedControlPlane]; forged || sanitized["chat_type"] != "group" {
		t.Fatalf("SanitizeInboundMetadata failed to strip trusted marker: %+v", sanitized)
	}

	var (
		handled atomic.Int32
		mu      sync.Mutex
		order   []string
	)
	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:       router,
		WorkWorkers:  2,
		EventTimeout: 5 * time.Second,
		Handler: func(ctx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if !IsEventPreEnriched(ctx) {
				t.Errorf("expected IsEventPreEnriched(ctx)=true inside handler")
			}
			mu.Lock()
			order = append(order, ev.Text)
			mu.Unlock()
			handled.Add(1)
			return nil
		},
	})

	ctx := context.Background()
	for _, text := range []string{"/status", "first", "second"} {
		if err := disp.Submit(ctx, nil, sdk.Event{
			Channel:  "cli",
			ThreadID: "th-1",
			Text:     text,
		}); err != nil {
			t.Fatalf("Submit(%q) failed: %v", text, err)
		}
	}

	drainCtx, drainCancel := context.WithTimeout(ctx, 3*time.Second)
	defer drainCancel()
	if err := disp.Drain(drainCtx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	if !disp.IsDraining() {
		t.Fatal("expected IsDraining()=true after Drain")
	}
	if handled.Load() != 3 {
		t.Fatalf("expected 3 handled events, got %d (order=%v)", handled.Load(), order)
	}
}

func TestHandoffCallerTokensAndReviewGate(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.CreateTask(ctx, "Verify handoff gate", "coder", store.TaskStatusInProgress, "cli", "", "req-ex-1")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	key, err := ResolveCallerHMACKey(dataDir)
	if err != nil {
		t.Fatalf("ResolveCallerHMACKey: %v", err)
	}
	coderTok, err := MintCallerToken(key, "coder", task.ID, time.Hour)
	if err != nil {
		t.Fatalf("MintCallerToken(coder): %v", err)
	}
	revTok, err := MintCallerToken(key, "reviewer", task.ID, time.Hour)
	if err != nil {
		t.Fatalf("MintCallerToken(reviewer): %v", err)
	}

	tp := NewTaskHandoffToolProvider(st, st, 3)
	tp.SetDataDir(dataDir)
	tp.SetRequireCallerToken(true)

	// Missing token rejected when requireCallerToken=true.
	if _, err := tp.CallTool(ctx, ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"impl","commit_sha":"sha-1","role":"implement"}`); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without token, got %v", err)
	}

	// Valid implement handoff + distinct reviewer APPROVE passes VerifyTaskReviewGate.
	if _, err := tp.CallTool(WithCallerToken(ctx, coderTok), ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"reviewer","summary":"impl","commit_sha":"sha-1","role":"implement"}`); err != nil {
		t.Fatalf("coder implement handoff failed: %v", err)
	}
	if _, err := tp.CallTool(WithCallerToken(ctx, revTok), ToolNameTaskHandoff, `{"task_id":"`+task.ID+`","to_agent":"release","summary":"lgtm","commit_sha":"sha-1","role":"review","verdict":"APPROVE"}`); err != nil {
		t.Fatalf("reviewer approve handoff failed: %v", err)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if err := VerifyTaskReviewGate(updated, "sha-1"); err != nil {
		t.Fatalf("VerifyTaskReviewGate failed on matching SHA: %v", err)
	}
	if err := VerifyTaskReviewGate(updated, "sha-other"); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked on mismatched SHA, got %v", err)
	}

	if risk := ClassifyReviewRiskTier([]string{"README.md"}); risk.RiskTier != ReviewRiskLow {
		t.Fatalf("expected low risk tier for README.md, got %+v", risk)
	}
	if risk := ClassifyReviewRiskTier([]string{"internal/kernel/execrt/handoff.go"}); risk.RiskTier != ReviewRiskXHigh {
		t.Fatalf("expected xhigh risk tier for handoff.go, got %+v", risk)
	}
}

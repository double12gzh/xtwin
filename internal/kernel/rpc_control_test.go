package kernel

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type mockSteerableExecutor struct {
	name string

	mu         sync.Mutex
	started    chan struct{}
	startOnce  sync.Once
	steers     []string
	aborts     []string
	steerCh    chan string
	abortCh    chan string
	execCount  int
	lastPrompt string
}

func newMockSteerableExecutor(name string) *mockSteerableExecutor {
	return &mockSteerableExecutor{
		name:    name,
		started: make(chan struct{}),
		steerCh: make(chan string, 8),
		abortCh: make(chan string, 4),
	}
}

func (m *mockSteerableExecutor) Name() string { return m.name }

func (m *mockSteerableExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsSteer:          true,
		SupportsAbort:          true,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
	}
}

func (m *mockSteerableExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: m.name, State: sdk.HealthHealthy}
}

func (m *mockSteerableExecutor) ResolveSessionKey(req sdk.DispatchRequest) string {
	if strings.TrimSpace(req.ThreadID) == "" {
		return ""
	}
	return m.name + ":" + req.Channel + ":" + req.ThreadID + ":" + req.AgentName
}

func (m *mockSteerableExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	m.mu.Lock()
	m.execCount++
	m.lastPrompt = req.RenderedPrompt
	m.mu.Unlock()

	m.startOnce.Do(func() {
		close(m.started)
	})

	select {
	case s := <-m.steerCh:
		return sdk.DispatchResult{
			Executor:  m.name,
			AgentName: req.AgentName,
			Output:    "completed with steer: " + s,
		}, nil
	case <-m.abortCh:
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg("run aborted")
	case <-ctx.Done():
		return sdk.DispatchResult{}, ctx.Err()
	}
}

func (m *mockSteerableExecutor) Steer(_ context.Context, sessionKey, text string) error {
	m.mu.Lock()
	m.steers = append(m.steers, sessionKey+"|"+text)
	m.mu.Unlock()
	m.steerCh <- text
	return nil
}

func (m *mockSteerableExecutor) Abort(_ context.Context, sessionKey string) error {
	m.mu.Lock()
	m.aborts = append(m.aborts, sessionKey)
	m.mu.Unlock()
	select {
	case m.abortCh <- sessionKey:
	default:
	}
	return nil
}

var (
	_ sdk.CapabilityExecutor = (*mockSteerableExecutor)(nil)
	_ sdk.SteerableExecutor  = (*mockSteerableExecutor)(nil)
	_ sdk.SessionKeyResolver = (*mockSteerableExecutor)(nil)
)

func newRPCTestEngine(t *testing.T, execImpl sdk.Executor) (*Engine, store.Repository) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, execImpl.Name())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "dev"},
		Agents: map[string]config.AgentConfig{
			"dev": {Executor: execImpl.Name(), RoutePrefix: "/dev"},
		},
		Executor: config.ExecutorConfig{Type: execImpl.Name(), RenderMode: "markdown"},
	}
	eng := NewEngine(cfg, st, &fakeResolver{
		executors: map[string]sdk.Executor{execImpl.Name(): execImpl},
	})
	return eng, st
}

func TestKernelIngressDispatcherMidRunSteerBypassesMailbox(t *testing.T) {
	execImpl := newMockSteerableExecutor("pi")
	eng, _ := newRPCTestEngine(t, execImpl)

	var (
		mu      sync.Mutex
		results []HandleResult
		errs    []error
	)
	m1Done := make(chan struct{})
	m2Done := make(chan struct{})

	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:            eng.Router(),
		WorkWorkers:       1, // Prove mid-run steer does not deadlock on single work worker.
		ThreadBatchWindow: 40 * time.Millisecond,
		CanSteerActiveRun: eng.CanSteerActiveRun,
		EventTimeout:      5 * time.Second,
		Handler: func(hCtx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			res, err := eng.HandleEvent(hCtx, ev)
			mu.Lock()
			results = append(results, res)
			errs = append(errs, err)
			mu.Unlock()
			switch ev.ID {
			case "ev-m1":
				close(m1Done)
			case "ev-m2":
				close(m2Done)
			}
			return err
		},
	})
	defer func() {
		dCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Drain(dCtx)
	}()

	ctx := context.Background()
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "ev-m1",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_thread_steer",
		Kind:     "message",
		Text:     "implement auth refactor",
	}); err != nil {
		t.Fatalf("Submit M1 failed: %v", err)
	}

	select {
	case <-execImpl.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for M1 to enter Execute")
	}

	// M2 arrives while M1 is actively running in the same thread.
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "ev-m2",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_thread_steer",
		Kind:     "message",
		Text:     "also add nil check tests",
	}); err != nil {
		t.Fatalf("Submit M2 failed: %v", err)
	}

	select {
	case <-m2Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for M2 mid-run steer")
	}
	select {
	case <-m1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for M1 to complete after steer")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(errs) != 2 || errs[0] != nil || errs[1] != nil {
		t.Fatalf("unexpected errors: %v", errs)
	}
	var sawSteered, sawOK bool
	for _, r := range results {
		if r.Status == statusSteered {
			sawSteered = true
		}
		if r.Status == "ok" && r.Dispatch != nil && strings.Contains(r.Dispatch.Output, "also add nil check tests") {
			sawOK = true
		}
	}
	if !sawSteered || !sawOK {
		t.Fatalf("expected both steered M2 and steer-enriched M1 completion, got %+v", results)
	}
	if execImpl.execCount != 1 {
		t.Fatalf("expected exactly 1 Execute invocation when M2 steered M1, got %d", execImpl.execCount)
	}
	if !eng.ShouldSkipProgressContext(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_thread_steer",
		Kind:     "message",
		Text:     "idle follow-up",
	}) && eng.CanSteerActiveRun(ctx, sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_thread_steer",
		Kind:     "message",
		Text:     "idle follow-up",
	}) {
		t.Fatal("expected CanSteerActiveRun=false after run completed")
	}
}

func TestKernelAbortControlCancelsActiveRunAndEnforcesAuth(t *testing.T) {
	execImpl := newMockSteerableExecutor("pi")
	eng, _ := newRPCTestEngine(t, execImpl)

	m1Done := make(chan error, 1)
	abortResCh := make(chan HandleResult, 1)
	abortErrCh := make(chan error, 1)

	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:            eng.Router(),
		WorkWorkers:       1,
		CanSteerActiveRun: eng.CanSteerActiveRun,
		EventTimeout:      10 * time.Second,
		Handler: func(hCtx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			res, err := eng.HandleEvent(hCtx, ev)
			switch ev.ID {
			case "ev-long":
				m1Done <- err
			case "ev-abort":
				abortResCh <- res
				abortErrCh <- err
			}
			return err
		},
	})
	defer func() {
		dCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Drain(dCtx)
	}()

	ctx := context.Background()

	// Unauthorized stranger cannot abort.
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-unauth-abort",
		Channel:  "feishu",
		ActorID:  "ou_stranger",
		ThreadID: "oc_abort_thread",
		Kind:     "message",
		Text:     "/abort",
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner /abort, got %v", err)
	}

	// Owner /abort when nothing is running returns friendly notice.
	idleRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-idle-abort",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_abort_thread",
		Kind:     "message",
		Text:     "/abort",
	})
	if err != nil || idleRes.Route.Action != intake.ActionAbort || !strings.Contains(idleRes.Reply, "no active run") {
		t.Fatalf("unexpected idle /abort result: res=%+v err=%v", idleRes, err)
	}

	// Start long-running task.
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "ev-long",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_abort_thread",
		Kind:     "message",
		Text:     "run long migration",
	}); err != nil {
		t.Fatalf("Submit long task failed: %v", err)
	}

	select {
	case <-execImpl.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long task to enter Execute")
	}

	// Submit /abort while long task occupies the sole WorkWorker.
	startAbort := time.Now()
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "ev-abort",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_abort_thread",
		Kind:     "message",
		Text:     "/abort",
	}); err != nil {
		t.Fatalf("Submit /abort failed: %v", err)
	}

	if err := <-abortErrCh; err != nil {
		t.Fatalf("/abort returned error: %v", err)
	}
	abortRes := <-abortResCh
	if !strings.Contains(abortRes.Reply, "aborted 1 active run") {
		t.Fatalf("unexpected /abort reply: %+v", abortRes)
	}
	if execErr := <-m1Done; execErr == nil {
		t.Fatal("expected aborted long task to return error")
	}
	if elapsed := time.Since(startAbort); elapsed > 2*time.Second {
		t.Fatalf("/abort took too long: %v", elapsed)
	}

	execImpl.mu.Lock()
	aborts := append([]string(nil), execImpl.aborts...)
	execImpl.mu.Unlock()
	if len(aborts) != 1 || aborts[0] != "pi:feishu:oc_abort_thread:dev" {
		t.Fatalf("expected Abort called with session key, got %v", aborts)
	}
}

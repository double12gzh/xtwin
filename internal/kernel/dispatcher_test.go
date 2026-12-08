package kernel

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type testSubprocessAwareExecutor struct {
	name string
	isOS bool
}

func (e *testSubprocessAwareExecutor) Name() string { return e.name }
func (e *testSubprocessAwareExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (e *testSubprocessAwareExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	if e.isOS {
		rel, err := sdk.AcquireSubprocess(ctx)
		if err != nil {
			return sdk.DispatchResult{}, err
		}
		defer rel()
	}
	return sdk.DispatchResult{Executor: e.name, AgentName: req.AgentName, Output: "ok:" + e.name}, nil
}

type multiExecHost struct {
	execs map[string]sdk.Executor
}

func (m *multiExecHost) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := m.execs[name]
	return ex, ok
}
func (m *multiExecHost) EvaluateHooks(context.Context, sdk.HookStage, sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}
func (m *multiExecHost) SystemPromptAddendum(string) string { return "" }

func TestEngineSubprocessBudgetSkipsNonSubprocessExecutorsAndPrioritizesDM(t *testing.T) {
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "proc-test", TaskIDPrefix: "P"},
		Gate:      config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:     config.RolesConfig{Default: "http-bot"},
		Agents: map[string]config.AgentConfig{
			"http-bot": {RoutePrefix: "/http", Executor: "custom-http"},
			"cli-bot":  {RoutePrefix: "/cli", Executor: "cli"},
		},
		Executor: config.ExecutorConfig{Type: "custom-http"},
	}
	host := &multiExecHost{
		execs: map[string]sdk.Executor{
			"custom-http": &testSubprocessAwareExecutor{name: "custom-http", isOS: false},
			"cli":         &testSubprocessAwareExecutor{name: "cli", isOS: true},
		},
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "data"), "P", config.GateAuto, "custom-http")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.SetRadarMode(context.Background(), store.RadarModeOff, "owner-1")
	eng := NewEngine(cfg, st, host)
	b := execrt.NewSubprocessBudget(3, 1) // maxBackground = 2, reservedInteractive = 1
	eng.SetSubprocessBudget(b)

	ctx := context.Background()
	relBg1, _ := b.Acquire(ctx, false)
	relBg2, _ := b.Acquire(ctx, false)
	relInt1, _ := b.Acquire(ctx, true)
	defer relBg1()
	defer relBg2()

	// 1. Even with ALL 3/3 subprocess slots held, non-subprocess executor ("custom-http") MUST NOT block!
	httpCtx, httpCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer httpCancel()
	httpRes, err := eng.HandleEvent(httpCtx, sdk.Event{
		ID:       "ev-http-1",
		Channel:  "dingtalk",
		ThreadID: "cid_grp",
		ActorID:  "u-1",
		Text:     "/http ping",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || httpRes.Status != "ok" {
		relInt1()
		t.Fatalf("expected non-subprocess executor not to block on SubprocessBudget, got res=%+v err=%v", httpRes, err)
	}

	// Release the 1 reserved interactive slot while keeping all 2/2 background slots held.
	relInt1()

	// 2. Group message (/cli) is background -> must fail to acquire a background slot within 60ms.
	grpCtx, grpCancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer grpCancel()
	if _, grpErr := eng.HandleEvent(grpCtx, sdk.Event{
		ID:       "ev-cli-grp",
		Channel:  "dingtalk",
		ThreadID: "cid_grp",
		ActorID:  "u-1",
		Text:     "/cli run",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	}); grpErr == nil {
		t.Fatal("expected group CLI execution to block when all background SubprocessBudget slots are held")
	}

	// 3. Direct 1:1 DM message (/cli) is interactive -> MUST immediately acquire the reserved interactive slot!
	dmCtx, dmCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer dmCancel()
	dmRes, dmErr := eng.HandleEvent(dmCtx, sdk.Event{
		ID:       "ev-cli-dm",
		Channel:  "dingtalk",
		ThreadID: "dm:owner-1",
		ActorID:  "owner-1",
		Text:     "/cli run fast",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if dmErr != nil || dmRes.Status != "ok" {
		t.Fatalf("expected direct DM CLI execution to use reserved interactive slot without starving, got res=%+v err=%v", dmRes, dmErr)
	}
}

type fakeServeChannel struct {
	name     string
	enrichFn func(ctx context.Context, ev sdk.Event) (sdk.Event, bool)
}

func (f *fakeServeChannel) Name() string { return f.name }

func (f *fakeServeChannel) Send(context.Context, string, string, map[string]string) error {
	return nil
}

func (f *fakeServeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: f.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (f *fakeServeChannel) Listen(context.Context, func(context.Context, sdk.Event)) error {
	return nil
}

func (f *fakeServeChannel) EnrichEvent(ctx context.Context, ev sdk.Event) (sdk.Event, bool) {
	if f.enrichFn != nil {
		return f.enrichFn(ctx, ev)
	}
	return ev, true
}

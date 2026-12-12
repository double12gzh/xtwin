package kernel

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type blockingStormExecutor struct {
	calls     atomic.Int32
	leaderIn  chan struct{}
	releaseCh chan struct{}
	once      sync.Once
}

func (b *blockingStormExecutor) Name() string { return "storm-exec" }

func (b *blockingStormExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "storm-exec", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (b *blockingStormExecutor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	n := b.calls.Add(1)
	if strings.Contains(req.UntrustedContent, "trace_main_111") {
		b.once.Do(func() { close(b.leaderIn) })
		select {
		case <-b.releaseCh:
		case <-ctx.Done():
			return sdk.DispatchResult{}, ctx.Err()
		}
		return sdk.DispatchResult{
			Executor:  "storm-exec",
			AgentName: req.AgentName,
			Output:    "Root cause: upstream pool exhausted on order-api.",
		}, nil
	}
	return sdk.DispatchResult{
		Executor:  "storm-exec",
		AgentName: req.AgentName,
		Output:    "Distinct trace handled #" + string('0'+n),
	}, nil
}

type stormPluginHost struct {
	exec sdk.Executor
}

func (h *stormPluginHost) ResolveExecutor(name string) (sdk.Executor, bool) {
	if name == h.exec.Name() {
		return h.exec, true
	}
	return nil, false
}

func (h *stormPluginHost) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}

func TestEngineStormCoalescerInFlightBurstAndInstanceConflictVeto(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	dataDir := filepath.Join(wsDir, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "storm-exec")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.SetRadarMode(ctx, store.RadarModeOff, "test")

	exec := &blockingStormExecutor{
		leaderIn:  make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {RoutePrefix: "/ops", Executor: "storm-exec"},
		},
		Executor:  config.ExecutorConfig{Type: "storm-exec", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{Enabled: true, StormWindow: "300s"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: exec})

	var (
		resLeader, resSameThread, resCrossThread, resConflict HandleResult
		errLeader, errSameThread, errCrossThread, errConflict error
		wg                                                    sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		resLeader, errLeader = eng.HandleEvent(ctx, sdk.Event{
			ID:        "ev-storm-1",
			Channel:   "dingtalk",
			ActorID:   "u_alice",
			ActorName: "Alice",
			ThreadID:  "cid_grp_1",
			Kind:      "message",
			Text:      "/ops order-api HTTP 502 gateway timeout trace_id=trace_main_111",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_s1",
			},
		})
	}()

	// Wait until leader is deterministically in-flight inside Execute.
	select {
	case <-exec.leaderIn:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for leader dispatch to enter Execute")
	}

	// Launch 2 coalescing followers + 1 conflicting trace_id event while leader is in-flight.
	wg.Add(3)
	go func() {
		defer wg.Done()
		resSameThread, errSameThread = eng.HandleEvent(ctx, sdk.Event{
			ID:        "ev-storm-2",
			Channel:   "dingtalk",
			ActorID:   "u_bob",
			ActorName: "Bob",
			ThreadID:  "cid_grp_1",
			Kind:      "message",
			Text:      "/ops order-api 502 gateway timeout!",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_s2",
			},
		})
	}()
	go func() {
		defer wg.Done()
		resCrossThread, errCrossThread = eng.HandleEvent(ctx, sdk.Event{
			ID:        "ev-storm-3",
			Channel:   "dingtalk",
			ActorID:   "u_carol",
			ActorName: "Carol",
			ThreadID:  "cid_grp_2",
			Kind:      "message",
			Text:      "/ops order-api HTTP 502 timeout trace_id=trace_main_111",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_s3",
			},
		})
	}()
	go func() {
		defer wg.Done()
		resConflict, errConflict = eng.HandleEvent(ctx, sdk.Event{
			ID:        "ev-storm-conflict",
			Channel:   "dingtalk",
			ActorID:   "u_dave",
			ActorName: "Dave",
			ThreadID:  "cid_grp_1",
			Kind:      "message",
			Text:      "/ops order-api HTTP 502 gateway timeout trace_id=trace_other_999",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_s4",
			},
		})
	}()

	// Wait until both followers have attached to the active flight before releasing the leader.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if eng.StormCoalescer() != nil && eng.StormCoalescer().ActiveFollowerCount() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(exec.releaseCh)
	wg.Wait()

	if errLeader != nil || errSameThread != nil || errCrossThread != nil || errConflict != nil {
		t.Fatalf("unexpected errors: leader=%v same=%v cross=%v conflict=%v", errLeader, errSameThread, errCrossThread, errConflict)
	}
	if got := exec.calls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 executor runs (1 coalesced leader + 1 conflicting trace_id), got %d", got)
	}
	if !strings.Contains(resLeader.Reply, "Root cause: upstream pool exhausted") || !strings.Contains(resLeader.Reply, "@Bob") {
		t.Fatalf("expected leader reply to include diagnosis and mention @Bob, got %q", resLeader.Reply)
	}
	if resSameThread.Status != "coalesced" || !resSameThread.SuppressSourceReply {
		t.Fatalf("expected same-thread follower coalesced with SuppressSourceReply=true, got %+v", resSameThread)
	}
	if resCrossThread.Status != "coalesced" || resCrossThread.SuppressSourceReply || !strings.Contains(resCrossThread.Reply, "@Carol") {
		t.Fatalf("expected cross-thread follower coalesced with fan-out reply mentioning @Carol, got %+v", resCrossThread)
	}
	if !strings.Contains(resConflict.Reply, "Distinct trace handled") {
		t.Fatalf("expected conflicting trace_id event to run independently, got %+v", resConflict)
	}
}

func TestTaskHandbackFollowupToolIdempotentSplit(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	dataDir := filepath.Join(wsDir, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	parent, err := st.CreateTask(ctx, "Investigate order-api 502 outage", "ops-bot", "in_progress", "dingtalk", "msg_root_1", "req_parent")
	if err != nil {
		t.Fatalf("CreateTask parent: %v", err)
	}

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	eng := NewEngine(cfg, st, nil)
	tp := eng.BuiltinToolProvider()
	if tp == nil {
		t.Fatal("expected non-nil BuiltinToolProvider")
	}

	toolDefs, err := tp.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundHandback := false
	for _, td := range toolDefs {
		if td.QualifiedName == intake.ToolNameTaskHandbackFollowup {
			foundHandback = true
		}
	}
	if !foundHandback {
		t.Fatalf("expected %s in BuiltinToolProvider tools: %+v", intake.ToolNameTaskHandbackFollowup, toolDefs)
	}

	argsJSON := `{"parent_task_id":"` + parent.ID + `","followup_text":"payment-worker settlement cron stuck on shard 2","reason":"unrelated batch subsystem"}`

	// Concurrent duplicate calls must idempotently create ONLY ONE split task.
	var wg sync.WaitGroup
	results := make([]sdk.ToolCallResult, 4)
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = tp.CallTool(ctx, intake.ToolNameTaskHandbackFollowup, argsJSON)
		}(i)
	}
	wg.Wait()

	for i, callErr := range errs {
		if callErr != nil || results[i].IsError {
			t.Fatalf("call %d failed: err=%v res=%+v", i, callErr, results[i])
		}
	}

	var parsed struct {
		TaskID       string `json:"task_id"`
		ParentTaskID string `json:"parent_task_id"`
		SourceRef    string `json:"source_ref"`
	}
	if err := json.Unmarshal([]byte(results[0].Content), &parsed); err != nil {
		t.Fatalf("unmarshal handback output: %v (%s)", err, results[0].Content)
	}
	if parsed.ParentTaskID != parent.ID || parsed.SourceRef != "handback:"+parent.ID || parsed.TaskID == "" || parsed.TaskID == parent.ID {
		t.Fatalf("unexpected handback output: %+v", parsed)
	}

	tasks, err := st.ListTasks(ctx, 20)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected exactly 2 tasks (parent + 1 idempotent handback), got %d: %+v", len(tasks), tasks)
	}
	splitTask, err := st.GetTask(ctx, parsed.TaskID)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", parsed.TaskID, err)
	}
	if splitTask.SourceRef != "handback:"+parent.ID || splitTask.AgentName != "ops-bot" {
		t.Fatalf("unexpected split task fields: %+v", splitTask)
	}

	// Edge cases: invalid parent_task_id or empty followup_text must be rejected.
	if _, badErr := tp.CallTool(ctx, intake.ToolNameTaskHandbackFollowup, `{"parent_task_id":"../bad","followup_text":"x"}`); badErr == nil {
		t.Fatal("expected traversal parent_task_id to fail")
	}
	if _, badErr := tp.CallTool(ctx, intake.ToolNameTaskHandbackFollowup, `{"parent_task_id":"T-001","followup_text":"   "}`); badErr == nil {
		t.Fatal("expected empty followup_text to fail")
	}

	// Edge case: storm_window="0s" disables coalescer cleanly.
	disabledCfg := config.AdmissionConfig{StormWindow: "0s"}
	if disabledCfg.StormWindowDuration() != 0 {
		t.Fatalf("expected storm_window=0s to disable window, got %v", disabledCfg.StormWindowDuration())
	}
	scDisabled := intake.NewStormCoalescer(disabledCfg.StormWindowDuration())
	if scDisabled.Enabled() {
		t.Fatal("expected StormCoalescer disabled when window=0")
	}
}

func TestIngressDispatcherSameGroupBurstCoalescesInFlight(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	dataDir := filepath.Join(wsDir, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "storm-exec")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.SetRadarMode(ctx, store.RadarModeOff, "test")

	exec := &blockingStormExecutor{
		leaderIn:  make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops", Executor: "storm-exec"}},
		Executor:  config.ExecutorConfig{Type: "storm-exec", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{Enabled: true, StormWindow: "300s"},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: exec})
	ch := &fakeServeChannel{name: "dingtalk"}

	var (
		mu      sync.Mutex
		results = make(map[string]HandleResult)
	)
	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:       eng.Router(),
		WorkWorkers:  4,
		EventTimeout: 5 * time.Second,
		Handler: func(hCtx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			res, hErr := eng.HandleEvent(hCtx, ev)
			mu.Lock()
			results[ev.ID] = res
			mu.Unlock()
			return hErr
		},
	})

	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:        "disp-storm-1",
		Channel:   "dingtalk",
		ActorID:   "u_alice",
		ActorName: "Alice",
		ThreadID:  "cid_same_grp",
		Kind:      "message",
		Text:      "/ops order-api HTTP 502 gateway timeout trace_id=trace_main_111",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			"message_id":            "msg_g1",
		},
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}

	select {
	case <-exec.leaderIn:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for leader to enter Execute via IngressDispatcher")
	}

	// Second colleague in the SAME group posts identical alert with its own message_id -> must NOT serialize behind leader!
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:        "disp-storm-2",
		Channel:   "dingtalk",
		ActorID:   "u_bob",
		ActorName: "Bob",
		ThreadID:  "cid_same_grp",
		Kind:      "message",
		Text:      "/ops order-api 502 gateway timeout!",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			"message_id":            "msg_g2",
		},
	}); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if eng.StormCoalescer().ActiveFollowerCount() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(exec.releaseCh)
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if got := exec.calls.Load(); got != 1 {
		t.Fatalf("expected 1 LLM execution for same-group storm via IngressDispatcher, got %d", got)
	}
	mu.Lock()
	r2 := results["disp-storm-2"]
	mu.Unlock()
	if r2.Status != "coalesced" {
		t.Fatalf("expected follower status=coalesced via IngressDispatcher, got %+v", r2)
	}
}

func TestIngressDispatcherThreadBatchOrthogonalToStormCoalescer(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	dataDir := filepath.Join(wsDir, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "storm-exec")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.SetRadarMode(ctx, store.RadarModeOff, "test")

	exec := &blockingStormExecutor{
		leaderIn:  make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir, TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops", Executor: "storm-exec"}},
		Executor:  config.ExecutorConfig{Type: "storm-exec", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{
			Enabled:                true,
			StormWindow:            "300s",
			ThreadBatchWindow:      "30ms",
			ThreadBatchMaxMessages: 8,
		},
	}
	eng := NewEngine(cfg, st, &stormPluginHost{exec: exec})
	ch := &fakeServeChannel{name: "dingtalk"}

	var (
		mu      sync.Mutex
		results = make(map[string]HandleResult)
	)
	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:                 eng.Router(),
		WorkWorkers:            4,
		EventTimeout:           5 * time.Second,
		ThreadBatchWindow:      cfg.Admission.ThreadBatchWindowDuration(),
		ThreadBatchMaxMessages: cfg.Admission.ThreadBatchMaxMessagesValue(),
		Handler: func(hCtx context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			res, hErr := eng.HandleEvent(hCtx, ev)
			mu.Lock()
			results[ev.ID] = res
			mu.Unlock()
			return hErr
		},
	})

	// Alice splits one alert across 2 rapid messages; both merge via thread debounce batching.
	for _, ev := range []sdk.Event{
		{
			ID:        "orth-alice-1",
			Channel:   "dingtalk",
			ActorID:   "u_alice",
			ActorName: "Alice",
			ThreadID:  "cid_orth_grp",
			Kind:      "message",
			Text:      "/ops order-api HTTP 502",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_o1",
			},
		},
		{
			ID:        "orth-alice-2",
			Channel:   "dingtalk",
			ActorID:   "u_alice",
			ActorName: "Alice",
			ThreadID:  "cid_orth_grp",
			Kind:      "message",
			Text:      "gateway timeout trace_id=trace_main_111",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed: "true",
				"message_id":            "msg_o2",
			},
		},
	} {
		if err := disp.Submit(ctx, ch, ev); err != nil {
			t.Fatalf("Submit alice %s: %v", ev.ID, err)
		}
	}

	select {
	case <-exec.leaderIn:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Alice's batched leader to enter Execute")
	}

	// Bob posts an identical alert in the same group while Alice is in-flight: must NOT serialize behind Alice,
	// and must coalesce via StormCoalescer orthogonally.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:        "orth-bob-1",
		Channel:   "dingtalk",
		ActorID:   "u_bob",
		ActorName: "Bob",
		ThreadID:  "cid_orth_grp",
		Kind:      "message",
		Text:      "/ops order-api 502 gateway timeout!",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			"message_id":            "msg_o3",
		},
	}); err != nil {
		t.Fatalf("Submit bob: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if eng.StormCoalescer().ActiveFollowerCount() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(exec.releaseCh)
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if got := exec.calls.Load(); got != 1 {
		t.Fatalf("expected 1 LLM execution with thread batching + StormCoalescer, got %d", got)
	}
	mu.Lock()
	rBob := results["orth-bob-1"]
	mu.Unlock()
	if rBob.Status != "coalesced" {
		t.Fatalf("expected Bob's group alert coalesced orthogonally, got %+v", rBob)
	}
}

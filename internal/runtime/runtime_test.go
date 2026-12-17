package runtime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type testEchoExecutor struct{}

func (testEchoExecutor) Name() string { return "test-echo" }
func (testEchoExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{
		Executor:  "test-echo",
		AgentName: req.AgentName,
		Output:    "ok:" + strings.TrimSpace(req.UntrustedContent),
	}, nil
}
func (testEchoExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "test-echo", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type testServeChannel struct {
	name    string
	emitEv  *sdk.Event
	mu      sync.Mutex
	sent    []string
	started chan struct{}
	replied chan struct{}
}

func newTestServeChannel(name string, ev *sdk.Event) *testServeChannel {
	return &testServeChannel{
		name:    name,
		emitEv:  ev,
		started: make(chan struct{}),
		replied: make(chan struct{}),
	}
}

func (c *testServeChannel) Name() string { return c.name }
func (c *testServeChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.sent = append(c.sent, threadID+":"+text)
	first := len(c.sent) == 1
	c.mu.Unlock()
	if first {
		close(c.replied)
	}
	return nil
}
func (c *testServeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *testServeChannel) Listen(ctx context.Context, emit func(context.Context, sdk.Event)) error {
	close(c.started)
	if c.emitEv != nil {
		emit(ctx, *c.emitEv)
	}
	<-ctx.Done()
	return ctx.Err()
}
func (c *testServeChannel) Sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.sent))
	copy(out, c.sent)
	return out
}

type testCustomJob struct {
	name string
}

func (j testCustomJob) Name() string            { return j.name }
func (j testCustomJob) Interval() time.Duration { return time.Minute }
func (j testCustomJob) Run(context.Context, bool) (sdk.JobResult, error) {
	return sdk.JobResult{Checked: 1, Summary: "ok"}, nil
}

type trackingCloser struct {
	closed atomic.Int32
}

func (tc *trackingCloser) Close() error {
	tc.closed.Add(1)
	return nil
}

func waitForGoroutineReturn(t *testing.T, baseline int, tolerance int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+tolerance {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d current=%d", baseline, runtime.NumGoroutine())
}

func writeTestWorkspaceConfig(t *testing.T, ws string, extraYAML string) string {
	t.Helper()
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: runtime-test-ws
  task_id_prefix: RT
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - owner-1
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
  render_mode: markdown
` + extraYAML
	cfgPath := filepath.Join(ws, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestBootstrapAndIdempotentClose(t *testing.T) {
	// Warm up background GC/runtime state before capturing goroutine baseline.
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	ctx := context.Background()
	ws := t.TempDir()
	kbDir := filepath.Join(ws, "kb")
	if err := os.MkdirAll(kbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestWorkspaceConfig(t, ws, `knowledge:
  enabled: true
  vaults:
    - id: default
      kind: local
      root_dir: ./kb
scheduler:
  cron_jobs:
    - name: daily-ping
      schedule: "0 9 * * *"
      prompt: "/ask daily ping"
`)

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(testEchoExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterJob(testCustomJob{name: "custom-sdk-job"}); err != nil {
		t.Fatal(err)
	}

	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	if rt.Config == nil || rt.Store == nil || rt.Host == nil || rt.MCP == nil || rt.Tools == nil || rt.Handoffs == nil {
		t.Fatalf("expected all core runtime components initialized, got %+v", rt)
	}
	if rt.KBRetriever == nil || rt.KBPromoter == nil || rt.KBDraftProposer == nil || rt.KBGraduator == nil {
		t.Fatal("expected knowledge hooks initialized when knowledge.enabled=true")
	}
	if _, ok := rt.Host.ResolveExecutor("test-echo"); !ok {
		t.Fatal("expected L3 registry executor mounted on Host")
	}
	vaults, err := rt.ResolveKBVaults()
	if err != nil || len(vaults) != 1 {
		t.Fatalf("expected 1 KB vault, got %d err=%v", len(vaults), err)
	}

	eng := rt.NewEngine()
	if eng == nil {
		t.Fatal("expected NewEngine to return non-nil Engine")
	}
	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rt-ev-1",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "t-1",
		Kind:     "message",
		Text:     "/ask hello runtime",
	})
	if err != nil {
		t.Fatalf("HandleEvent failed: %v", err)
	}
	if res.Status != "ok" || !strings.Contains(res.Reply, "hello runtime") {
		t.Fatalf("unexpected HandleEvent result: %+v", res)
	}

	runner := rt.BuildScheduler(eng)
	if runner == nil {
		t.Fatal("expected BuildScheduler to return non-nil Runner")
	}
	jobs := runner.List()
	foundCron, foundSDK := false, false
	for _, j := range jobs {
		if j.Name == "daily-ping" {
			foundCron = true
		}
		if j.Name == "custom-sdk-job" {
			foundSDK = true
		}
	}
	if !foundCron || !foundSDK {
		t.Fatalf("expected daily-ping (%v) and custom-sdk-job (%v) registered in %+v", foundCron, foundSDK, jobs)
	}

	disp := rt.NewServeDispatcher(eng)
	if disp == nil {
		t.Fatal("expected NewServeDispatcher to return non-nil dispatcher")
	}
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("dispatcher drain failed: %v", err)
	}

	closerSpy := &trackingCloser{}
	rt.closers = append(rt.closers, closerSpy)

	if err := rt.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if closerSpy.closed.Load() != 1 {
		t.Fatalf("expected idempotent Close to close custom closer once, got %d", closerSpy.closed.Load())
	}
	if _, err := rt.Store.GetGateState(ctx); err == nil {
		t.Fatal("expected Store to be closed after Container.Close()")
	}

	waitForGoroutineReturn(t, baselineGoroutines, 2)
}

func TestBootstrapErrorRollbackCleanup(t *testing.T) {
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()
	ctx := context.Background()

	t.Run("missing config file", func(t *testing.T) {
		ws := t.TempDir()
		_, err := Bootstrap(ctx, Options{
			WorkspaceDir: ws,
			ConfigPath:   filepath.Join(ws, "nonexistent.yaml"),
			SkipLogger:   true,
		})
		if err == nil {
			t.Fatal("expected error for missing config path")
		}
	})

	t.Run("knowledge vault failure rolls back opened store and tools", func(t *testing.T) {
		ws := t.TempDir()
		writeTestWorkspaceConfig(t, ws, `knowledge:
  enabled: true
  vaults:
    - id: dup
      kind: local
      root_dir: ./kb1
    - id: dup
      kind: local
      root_dir: ./kb2
`)
		if _, err := Bootstrap(ctx, Options{
			WorkspaceDir: ws,
			SkipLogger:   true,
			Registry:     sdk.NewRegistry(),
		}); err == nil {
			t.Fatal("expected knowledge.BuildVaults error for duplicate vault ID")
		}
		// SQLite file was opened during bootstrap; verify rollback closed it so reopening/removing succeeds cleanly.
		if err := os.RemoveAll(filepath.Join(ws, "data")); err != nil {
			t.Fatalf("expected rolled-back data dir to be cleanly removable: %v", err)
		}
	})

	t.Run("pluginhost load failure rolls back store and tool providers", func(t *testing.T) {
		ws := t.TempDir()
		pluginDir := filepath.Join(ws, "plugins", "bad-pack")
		if err := os.MkdirAll(pluginDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte("invalid: [yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestWorkspaceConfig(t, ws, "")

		if _, err := Bootstrap(ctx, Options{
			WorkspaceDir: ws,
			SkipLogger:   true,
			Registry:     sdk.NewRegistry(),
		}); err == nil {
			t.Fatal("expected pluginhost.LoadWithContext error for malformed plugin.yaml")
		}
	})

	waitForGoroutineReturn(t, baselineGoroutines, 2)
}

func TestContainerServeLifecycle(t *testing.T) {
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	ws := t.TempDir()
	writeTestWorkspaceConfig(t, ws, "")

	ev := &sdk.Event{
		ID:       "serve-ev-1",
		Channel:  "mock-im",
		ActorID:  "owner-1",
		ThreadID: "thread-1",
		Kind:     "message",
		Text:     "/ask status check",
	}
	ch := newTestServeChannel("mock-im", ev)
	reg := sdk.NewRegistry()
	if err := reg.RegisterChannel(ch); err != nil {
		t.Fatal(err)
	}

	rt, err := Bootstrap(context.Background(), Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	serveCtx, cancel := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- rt.Serve(serveCtx, ServeOptions{
			DrainTimeout: 2 * time.Second,
		})
	}()

	select {
	case <-ch.started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for channel listener to start")
	}

	select {
	case <-ch.replied:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for reply from Serve")
	}

	sent := ch.Sent()
	if len(sent) != 1 || !strings.Contains(sent[0], "status check") {
		t.Fatalf("unexpected channel reply from Serve: %v", sent)
	}

	cancel()
	select {
	case srvErr := <-serveErrCh:
		if srvErr != nil {
			t.Fatalf("Serve returned error on graceful shutdown: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Serve graceful shutdown")
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	waitForGoroutineReturn(t, baselineGoroutines, 2)
}

func TestNilSafetyAndMountHelpers(t *testing.T) {
	var nilContainer *Container
	if err := nilContainer.Close(); err != nil {
		t.Fatalf("nil Container.Close() returned %v", err)
	}
	if nilContainer.NewEngine() != nil || nilContainer.ToolProvider() != nil || nilContainer.BuildScheduler(nil) != nil || nilContainer.NewServeDispatcher(nil) != nil {
		t.Fatal("expected nil Container helper methods to return nil")
	}
	if vaults, err := nilContainer.ResolveKBVaults(); err != nil || vaults != nil {
		t.Fatalf("expected nil Container.ResolveKBVaults() -> nil, nil; got %v, %v", vaults, err)
	}

	if _, err := OpenWorkspaceStore(context.Background(), nil); err == nil {
		t.Fatal("expected OpenWorkspaceStore(nil) to fail")
	}

	if _, ok := ResolvePiMountConfig(nil); ok {
		t.Fatal("expected ResolvePiMountConfig(nil) false")
	}
	if _, ok := ResolveACPMountConfig(nil); ok {
		t.Fatal("expected ResolveACPMountConfig(nil) false")
	}
	piCfg, ok := ResolvePiMountConfig(&config.Config{
		Executor: config.ExecutorConfig{Type: "echo"},
		Agents:   map[string]config.AgentConfig{"coder": {Executor: "pi"}},
	})
	if !ok || !piCfg.Enabled {
		t.Fatalf("expected agent executor=pi to enable Pi mount, got ok=%v cfg=%+v", ok, piCfg)
	}

	owner, repo := parseGitRemoteOwnerRepo("git@github.com:org-a/repo-b.git")
	if owner != "org-a" || repo != "repo-b" {
		t.Fatalf("unexpected SSH owner/repo parse: %q / %q", owner, repo)
	}
	owner, repo = parseGitRemoteOwnerRepo("https://github.com/org-a/repo-b.git")
	if owner != "org-a" || repo != "repo-b" {
		t.Fatalf("unexpected HTTPS owner/repo parse: %q / %q", owner, repo)
	}
	if o, r := parseGitRemoteOwnerRepo("file:///tmp/local-repo"); o != "" || r != "" {
		t.Fatalf("expected file:// URL ignored, got %q/%q", o, r)
	}

	t.Setenv("XTWIN_LOG_CONSOLE", "")
	if !DaemonConsoleLogs() {
		t.Fatal("expected DaemonConsoleLogs default true")
	}
	t.Setenv("XTWIN_LOG_CONSOLE", "false")
	if DaemonConsoleLogs() {
		t.Fatal("expected DaemonConsoleLogs false when XTWIN_LOG_CONSOLE=false")
	}
}

func TestContainerServeOnStartCallback(t *testing.T) {
	ws := t.TempDir()
	writeTestWorkspaceConfig(t, ws, "")

	rt, err := Bootstrap(context.Background(), Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() {
		if closeErr := rt.Close(); closeErr != nil {
			t.Fatalf("Close failed: %v", closeErr)
		}
	}()

	serveCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startCh := make(chan ServeStartInfo, 1)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- rt.Serve(serveCtx, ServeOptions{
			Web:          true,
			WebAddr:      "127.0.0.1:0",
			DrainTimeout: time.Second,
			OnStart: func(info ServeStartInfo) {
				startCh <- info
				cancel()
			},
		})
	}()

	var got ServeStartInfo
	select {
	case got = <-startCh:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for ServeOptions.OnStart")
	}

	if got.WorkspaceName != "runtime-test-ws" {
		t.Fatalf("WorkspaceName = %q, want runtime-test-ws", got.WorkspaceName)
	}
	if got.Preset != "solo" {
		t.Fatalf("Preset = %q, want solo", got.Preset)
	}
	if got.Executor != "echo" {
		t.Fatalf("Executor = %q, want echo", got.Executor)
	}
	if !got.WebEnabled || got.WebAddr == "" {
		t.Fatalf("expected WebEnabled=true with non-empty WebAddr, got enabled=%v addr=%q", got.WebEnabled, got.WebAddr)
	}

	select {
	case srvErr := <-serveErrCh:
		if srvErr != nil {
			t.Fatalf("Serve returned error: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Serve to exit")
	}
}

func TestBuildSchedulerValueDigestRegistration(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	writeTestWorkspaceConfig(t, ws, "")
	rt, err := Bootstrap(ctx, Options{WorkspaceDir: ws, SkipLogger: true})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	// Solo default: value_digest disabled -> NOT registered (zero noise).
	runnerDefault := rt.BuildScheduler(nil)
	for _, j := range runnerDefault.List() {
		if j.Name == scheduler.JobValueDigest {
			t.Fatalf("expected %q to be absent when notifications.value_digest.enabled=false", scheduler.JobValueDigest)
		}
	}

	// Enabled: value_digest MUST be registered.
	rt.Config.Notifications.ValueDigest.Enabled = true
	rt.Config.Notifications.QuietHours = config.QuietHoursConfig{
		Enabled:  true,
		Start:    "23:00",
		End:      "08:00",
		Timezone: "UTC",
	}
	runnerEnabled := rt.BuildScheduler(nil)
	found := false
	for _, j := range runnerEnabled.List() {
		if j.Name == scheduler.JobValueDigest {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q to be registered when notifications.value_digest.enabled=true", scheduler.JobValueDigest)
	}
}

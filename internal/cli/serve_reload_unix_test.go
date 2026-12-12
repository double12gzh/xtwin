//go:build darwin || linux || freebsd || openbsd || netbsd

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/runtime"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type cliSIGHUPChannel struct {
	name        string
	listenCalls atomic.Int32
	started     chan struct{}
	emitCh      chan sdk.Event
	replyCh     chan string
	mu          sync.Mutex
	sent        []string
}

func newCLISIGHUPChannel(name string) *cliSIGHUPChannel {
	return &cliSIGHUPChannel{
		name:    name,
		started: make(chan struct{}),
		emitCh:  make(chan sdk.Event, 8),
		replyCh: make(chan string, 8),
	}
}

func (c *cliSIGHUPChannel) Name() string { return c.name }
func (c *cliSIGHUPChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *cliSIGHUPChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.sent = append(c.sent, threadID+":"+text)
	c.mu.Unlock()
	c.replyCh <- text
	return nil
}
func (c *cliSIGHUPChannel) Listen(ctx context.Context, emit func(context.Context, sdk.Event)) error {
	if c.listenCalls.Add(1) == 1 {
		close(c.started)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-c.emitCh:
			emit(ctx, ev)
		}
	}
}

type cliSIGHUPExecutor struct{}

func (cliSIGHUPExecutor) Name() string { return "echo" }
func (cliSIGHUPExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{SupportsSystemPrompt: true}
}
func (cliSIGHUPExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{
		Executor:  "echo",
		AgentName: req.AgentName,
		Output:    req.AgentName + "|" + req.SystemPrompt,
	}, nil
}
func (cliSIGHUPExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "echo", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func TestServeSIGHUPHotReloadPreservesListenerAndReloadsRoutesAndSoul(t *testing.T) {
	ws := t.TempDir()
	agentsDir := filepath.Join(ws, "agents", "assistant")
	if err := os.MkdirAll(agentsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	soulPath := filepath.Join(agentsDir, "SOUL.md")
	if err := os.WriteFile(soulPath, []byte("CLI-SOUL-V1"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgHeader := `version: "1"
preset: solo
workspace:
  name: cli-sighup-ws
  task_id_prefix: CS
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
    soul_file: ./agents/assistant/SOUL.md
`
	cfgFooter := `executor:
  type: echo
  render_mode: markdown
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgHeader+cfgFooter), 0o600); err != nil {
		t.Fatal(err)
	}

	ch := newCLISIGHUPChannel("sighup-im")
	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(cliSIGHUPExecutor{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterChannel(ch); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rt, err := runtime.Bootstrap(ctx, runtime.Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	reloadSigCh := make(chan os.Signal, 1)
	notifyReloadSignal(reloadSigCh)
	defer stopReloadSignal(reloadSigCh)

	serveCtx, cancel := context.WithCancel(ctx)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- rt.Serve(serveCtx, runtime.ServeOptions{
			DrainTimeout: time.Second,
			ReloadSigCh:  reloadSigCh,
		})
	}()
	defer func() {
		cancel()
		if sErr := <-serveErrCh; sErr != nil {
			t.Errorf("Serve exited with error: %v", sErr)
		}
	}()

	select {
	case <-ch.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for channel listener to start")
	}

	// Update SOUL.md and add /ops route in config.yaml, then send SIGHUP.
	if err := os.WriteFile(soulPath, []byte("CLI-SOUL-V2"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgV2 := cfgHeader + `  ops:
    route_prefix: /ops
    soul_file: ./agents/assistant/SOUL.md
` + cfgFooter
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgV2), 0o600); err != nil {
		t.Fatal(err)
	}

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("failed sending SIGHUP: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := rt.CurrentConfig().Agents["ops"]; ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := rt.CurrentConfig().Agents["ops"]; !ok {
		t.Fatal("expected SIGHUP to reload config with ops agent")
	}
	if ch.listenCalls.Load() != 1 {
		t.Fatalf("expected channel listener to stay connected across SIGHUP (listenCalls=1), got %d", ch.listenCalls.Load())
	}

	ch.emitCh <- sdk.Event{
		ID:       "sighup-ev-2",
		Channel:  "sighup-im",
		ActorID:  "owner-1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "/ops verify sighup",
	}
	select {
	case reply := <-ch.replyCh:
		if !strings.Contains(reply, "ops|CLI-SOUL-V2") {
			t.Fatalf("expected reloaded route /ops and CLI-SOUL-V2, got %q", reply)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reply after SIGHUP reload")
	}
}

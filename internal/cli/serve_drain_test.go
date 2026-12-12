package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type captureServeNoticeChannel struct {
	name string
	mu   sync.Mutex
	sent []string
}

func (c *captureServeNoticeChannel) Name() string { return c.name }
func (c *captureServeNoticeChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.sent = append(c.sent, threadID+":"+text)
	c.mu.Unlock()
	return nil
}
func (c *captureServeNoticeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *captureServeNoticeChannel) Listen(context.Context, func(context.Context, sdk.Event)) error {
	return nil
}
func (c *captureServeNoticeChannel) Sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.sent))
	copy(out, c.sent)
	return out
}

func TestResolveServeDrainTimeout(t *testing.T) {
	if got := resolveServeDrainTimeout(nil, 0); got != defaultServeDrainTimeout {
		t.Fatalf("expected default timeout %s, got %s", defaultServeDrainTimeout, got)
	}
	cfg := &config.Config{Serve: config.ServeConfig{DrainTimeout: "35s"}}
	if got := resolveServeDrainTimeout(cfg, 0); got != 35*time.Second {
		t.Fatalf("expected config drain_timeout 35s, got %s", got)
	}
	if got := resolveServeDrainTimeout(cfg, 12*time.Second); got != 12*time.Second {
		t.Fatalf("expected flag override 12s, got %s", got)
	}
}

func TestServeMaintenanceDrainWindowCompletesInFlightAndDefersNewWork(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "serve-drain-test",
			TaskIDPrefix: "SD",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask"},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Serve:    config.ServeConfig{DrainTimeout: "2s"},
	}

	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var (
		mu       sync.Mutex
		finished []string
	)
	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:        eng.Router(),
		DeferredStore: st,
		WorkWorkers:   1,
		WorkQueueSize: 4,
		EventTimeout:  5 * time.Second,
		OnDrainReject: func(nCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event, deferred bool, msg string) {
			sendServeMaintenanceNotice(nCtx, cfg.Identity.ReplyPrefix, channel, ev, deferred, msg)
		},
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			if ev.ID == "work-inflight" {
				close(inFlightStarted)
				<-releaseInFlight
			}
			mu.Lock()
			finished = append(finished, ev.ID)
			mu.Unlock()
			return nil
		},
	})

	ch := &captureServeNoticeChannel{name: "feishu"}
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "work-inflight",
		Channel:  "feishu",
		ActorID:  "u1",
		ThreadID: "chat-1",
		Kind:     "message",
		Text:     "in flight job",
	}); err != nil {
		t.Fatal(err)
	}
	<-inFlightStarted

	srvCtx, stop := context.WithCancel(ctx)
	defer stop()
	maintSigCh := make(chan os.Signal, 1)
	webDrainCh := make(chan web.DrainTriggerRequest, 1)

	var (
		progMu   sync.Mutex
		progress []string
	)
	recordProgress := func(ev string, _ execrt.DrainStatus) {
		progMu.Lock()
		progress = append(progress, ev)
		progMu.Unlock()
	}

	coordDone := make(chan time.Time, 1)
	go func() {
		coordDone <- waitForServeShutdownOrMaintenance(
			srvCtx,
			stop,
			disp,
			maintSigCh,
			webDrainCh,
			2*time.Second,
			20*time.Millisecond,
			10*time.Millisecond,
			recordProgress,
		)
	}()

	// Trigger maintenance via webDrainCh (portable across all OSes).
	webDrainCh <- web.DrainTriggerRequest{
		Reason:         "web:upgrade",
		DrainTimeout:   2 * time.Second,
		ExitOnComplete: true,
		Actor:          "web:token",
	}

	deadlineWait := time.Now().Add(time.Second)
	for !disp.IsDraining() && time.Now().Before(deadlineWait) {
		time.Sleep(5 * time.Millisecond)
	}
	if !disp.IsDraining() {
		t.Fatal("expected dispatcher to enter maintenance draining mode")
	}

	// Wait enough for at least one structured progress log while in-flight task is still active.
	time.Sleep(60 * time.Millisecond)

	// New LaneWork arriving during maintenance drain is deferred & notified (not dropped).
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "work-during-maint",
		Channel:  "feishu",
		ActorID:  "u2",
		ThreadID: "chat-2",
		Kind:     "message",
		Text:     "new message during maintenance",
	}); err != nil {
		t.Fatalf("expected defer during maintenance, got %v", err)
	}
	// /status remains operational during maintenance drain window.
	if err := disp.Submit(ctx, ch, sdk.Event{
		ID:       "ctrl-status-during-maint",
		Channel:  "feishu",
		ActorID:  "u1",
		ThreadID: "chat-1",
		Kind:     "message",
		Text:     "/status",
	}); err != nil {
		t.Fatalf("expected /status to remain allowed, got %v", err)
	}

	// Complete the in-flight task; coordinator must detect InFlightCount()==0 and cancel srvCtx.
	close(releaseInFlight)
	select {
	case <-coordDone:
	case <-time.After(time.Second):
		t.Fatal("maintenance coordinator did not finish after in-flight task completed")
	}
	if srvCtx.Err() == nil {
		t.Fatal("expected coordinator to call stop() once in-flight tasks drained")
	}

	if err := drainDispatcherWithProgress(context.WithoutCancel(srvCtx), disp, time.Second, 20*time.Millisecond, recordProgress); err != nil {
		t.Fatalf("drainDispatcherWithProgress failed: %v", err)
	}
	if disp.InFlightCount() != 0 {
		t.Fatalf("expected InFlightCount=0 after drain, got %d", disp.InFlightCount())
	}

	pending, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].ExternalEventID != "work-during-maint" {
		t.Fatalf("expected work-during-maint persisted in deferred_events, got %+v err=%v", pending, err)
	}
	if sent := ch.Sent(); len(sent) != 1 || !strings.Contains(sent[0], "[XTwin]") {
		t.Fatalf("expected prefixed maintenance notice on channel, got %v", sent)
	}

	mu.Lock()
	gotFinished := append([]string(nil), finished...)
	mu.Unlock()
	if len(gotFinished) != 2 {
		t.Fatalf("expected work-inflight and ctrl-status-during-maint finished, got %v", gotFinished)
	}

	progMu.Lock()
	gotProgress := append([]string(nil), progress...)
	progMu.Unlock()
	seen := make(map[string]bool, len(gotProgress))
	for _, p := range gotProgress {
		seen[p] = true
	}
	for _, want := range []string{"entered_maintenance", "maintenance_progress", "maintenance_complete", "drain_started", "drain_finished"} {
		if !seen[want] {
			t.Fatalf("expected progress event %q in %v", want, gotProgress)
		}
	}
}

func TestServeMaintenanceDrainTimeoutTriggersShutdown(t *testing.T) {
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	defer close(releaseInFlight)

	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:        nil,
		WorkWorkers:   1,
		WorkQueueSize: 2,
		EventTimeout:  5 * time.Second,
		Handler: func(ctx context.Context, _ sdk.ServeableChannel, _ sdk.Event) error {
			close(inFlightStarted)
			select {
			case <-releaseInFlight:
			case <-ctx.Done():
			}
			return nil
		},
	})

	ctx := context.Background()
	if err := disp.Submit(ctx, nil, sdk.Event{ID: "wedged-1", Channel: "cli", ThreadID: "t1", Kind: "message", Text: "block"}); err != nil {
		t.Fatal(err)
	}
	<-inFlightStarted

	srvCtx, stop := context.WithCancel(ctx)
	defer stop()
	maintSigCh := make(chan os.Signal, 1)
	webDrainCh := make(chan web.DrainTriggerRequest, 1)
	webDrainCh <- web.DrainTriggerRequest{Reason: "timeout-test", DrainTimeout: 50 * time.Millisecond, ExitOnComplete: true}

	waitForServeShutdownOrMaintenance(srvCtx, stop, disp, maintSigCh, webDrainCh, 50*time.Millisecond, 15*time.Millisecond, 10*time.Millisecond, nil)
	if srvCtx.Err() == nil {
		t.Fatal("expected maintenance drain timeout to call stop()")
	}
	if err := drainDispatcherWithProgress(context.WithoutCancel(srvCtx), disp, 30*time.Millisecond, 10*time.Millisecond, nil); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected nil or DeadlineExceeded on wedged drain, got %v", err)
	}
}

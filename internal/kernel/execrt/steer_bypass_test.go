package execrt

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestIngressDispatcherCanSteerActiveRunBypassesThreadMailboxAndBatchWindow(t *testing.T) {
	r := intake.NewRouter(&config.Config{
		Roles:  config.RolesConfig{Default: "dev"},
		Agents: map[string]config.AgentConfig{"dev": {RoutePrefix: "/dev"}},
	})

	var active atomic.Bool
	m1Started := make(chan struct{})
	m1Release := make(chan struct{})
	m2Handled := make(chan struct{})

	disp := NewIngressDispatcher(IngressDispatcherOptions{
		Router:            r,
		WorkWorkers:       1,
		ThreadBatchWindow: 200 * time.Millisecond,
		CanSteerActiveRun: func(_ context.Context, ev sdk.Event) bool {
			return active.Load() && ev.ThreadID == "th-1"
		},
		Handler: func(_ context.Context, _ sdk.ServeableChannel, ev sdk.Event) error {
			switch ev.ID {
			case "m1":
				active.Store(true)
				close(m1Started)
				<-m1Release
				active.Store(false)
			case "m2":
				close(m2Handled)
			}
			return nil
		},
	})
	defer func() {
		dCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Drain(dCtx)
	}()

	ctx := context.Background()
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "m1",
		Channel:  "feishu",
		ActorID:  "u1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "start long run",
	}); err != nil {
		t.Fatalf("Submit m1 failed: %v", err)
	}

	// Wait until m1 holds both the sole WorkWorker and thread mailbox.
	select {
	case <-m1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m1 to start")
	}

	// m2 must bypass both threadMailbox and 200ms ThreadBatchWindow to steer m1 immediately.
	startSteer := time.Now()
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "m2",
		Channel:  "feishu",
		ActorID:  "u1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "steer immediately",
	}); err != nil {
		t.Fatalf("Submit m2 failed: %v", err)
	}

	select {
	case <-m2Handled:
	case <-time.After(1 * time.Second):
		close(m1Release)
		t.Fatal("m2 blocked behind m1 instead of bypassing mailbox")
	}
	if elapsed := time.Since(startSteer); elapsed >= 180*time.Millisecond {
		close(m1Release)
		t.Fatalf("expected steer bypass faster than batch window, took %v", elapsed)
	}
	close(m1Release)
}

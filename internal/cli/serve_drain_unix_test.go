//go:build darwin || linux || freebsd || openbsd || netbsd

package cli

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestServeMaintenanceSignalSIGUSR1EntersDrainAndExits(t *testing.T) {
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})

	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		WorkWorkers:   1,
		WorkQueueSize: 2,
		EventTimeout:  5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, _ sdk.Event) error {
			close(inFlightStarted)
			<-releaseInFlight
			return nil
		},
	})

	ctx := context.Background()
	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "sigusr1-job",
		Channel:  "cli",
		ThreadID: "t1",
		Kind:     "message",
		Text:     "running job",
	}); err != nil {
		t.Fatal(err)
	}
	<-inFlightStarted

	srvCtx, stop := context.WithCancel(ctx)
	defer stop()
	maintSigCh := make(chan os.Signal, 1)
	notifyMaintenanceSignal(maintSigCh)
	defer stopMaintenanceSignal(maintSigCh)
	webDrainCh := make(chan web.DrainTriggerRequest, 1)

	done := make(chan struct{})
	go func() {
		waitForServeShutdownOrMaintenance(srvCtx, stop, disp, maintSigCh, webDrainCh, time.Second, 20*time.Millisecond, 10*time.Millisecond, nil)
		close(done)
	}()

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Signal(syscall.SIGUSR1); err != nil {
		t.Fatalf("failed sending SIGUSR1: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for !disp.IsDraining() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !disp.IsDraining() {
		t.Fatal("expected SIGUSR1 to put dispatcher into draining mode")
	}

	close(releaseInFlight)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("coordinator did not complete after SIGUSR1 in-flight drain")
	}
	if err := drainDispatcherWithProgress(context.WithoutCancel(srvCtx), disp, time.Second, 20*time.Millisecond, nil); err != nil {
		t.Fatalf("drainDispatcherWithProgress failed: %v", err)
	}
}

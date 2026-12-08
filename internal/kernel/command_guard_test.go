package kernel

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	piadapter "github.com/double12gzh/xtwin/internal/adapters/pi"
	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func writeFakeRealBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, name+".invocations.log")
	binPath := filepath.Join(dir, name)
	script := fmt.Sprintf("#!/bin/sh\nset -eu\nprintf 'args=%%s|tok=%%s|keychain=%%s\\n' \"$*\" \"${XTWIN_OUTBOX_AUTH_TOKEN:-}\" \"${DWS_DISABLE_KEYCHAIN:-}\" >> %q\nprintf 'REAL_OK:%%s\\n' \"$*\"\n", logFile)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return logFile
}

func TestEngineCommandGuardIntegrationWithCLIExecutor(t *testing.T) {
	ws := t.TempDir()
	realBin := filepath.Join(ws, "real-bin")
	_ = writeFakeRealBinary(t, realBin, "dws")
	t.Setenv("PATH", realBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(config.EnvOutboxAuthToken, "ambient-parent-token-must-be-stripped")

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{
			Name:         "guard-ws",
			TaskIDPrefix: "G",
			DataDir:      filepath.Join(ws, "data"),
		},
		Gate:  config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles: config.RolesConfig{Default: "cli-worker"},
		Agents: map[string]config.AgentConfig{
			"cli-worker": {RoutePrefix: "/cli", Executor: "cli"},
		},
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"dws", "chat", "+messages-send", "--text", "hello"},
			Timeout: "5s",
		},
	}

	st, err := store.Open(context.Background(), cfg.Workspace.DataDir, "G", config.GateAuto, "cli")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cliExec := builtin.NewCLIExecutor(cfg)
	eng := NewEngine(cfg, st, &multiExecHost{
		execs: map[string]sdk.Executor{"cli": cliExec},
	})

	// Unauthorized dispatch (even with ambient env var set!) MUST fail with exit 126 via shim.
	_, err = eng.executeWithSubprocessBudget(context.Background(), cliExec, sdk.DispatchRequest{
		RequestID:      "req-cli-unauth",
		AgentName:      "cli-worker",
		RenderedPrompt: "send",
	}, true)
	if err == nil || !strings.Contains(err.Error(), "BLOCKED") {
		t.Fatalf("expected shimmed CLIExecutor to block unauthorized dws chat send, got err=%v", err)
	}

	// Authorized kernel Outbox context mints one-time token and passes through to real binary.
	authCtx := guard.WithOutboxCommandAuthorization(context.Background())
	res, err := eng.executeWithSubprocessBudget(authCtx, cliExec, sdk.DispatchRequest{
		RequestID:      "req-cli-auth",
		AgentName:      "cli-worker",
		RenderedPrompt: "send",
	}, true)
	if err != nil || !strings.Contains(res.Output, "REAL_OK:") {
		t.Fatalf("expected authorized kernel Outbox execution to pass through, got res=%+v err=%v", res, err)
	}
}

type blockingPiRunner struct {
	mu      sync.Mutex
	started int
	entered chan struct{}
	release chan struct{}
}

func (r *blockingPiRunner) Run(ctx context.Context, _ piadapter.RunSpec, consume func(stdout io.Reader) error) (string, error) {
	r.mu.Lock()
	r.started++
	r.mu.Unlock()
	r.entered <- struct{}{}
	select {
	case <-r.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	stream := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"pi ok"}]}}` + "\n" + `{"type":"agent_settled","aborted":false}`
	return "", consume(strings.NewReader(stream))
}

func TestFourConcurrentPiSessionsDoNotStarveDWSSubprocessBudget(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{
			Name:         "pi-decoupled-ws",
			TaskIDPrefix: "P",
			DataDir:      filepath.Join(ws, "data"),
		},
		Gate:  config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles: config.RolesConfig{Default: "coder"},
		Agents: map[string]config.AgentConfig{
			"coder": {RoutePrefix: "/code", Executor: "pi"},
		},
		Executor: config.ExecutorConfig{Type: "pi"},
	}
	st, err := store.Open(context.Background(), cfg.Workspace.DataDir, "P", config.GateAuto, "pi")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	piExec := piadapter.New(config.PiExecutorConfig{CLIBin: "sh", Timeout: "10s"}, ws, st)
	runner := &blockingPiRunner{
		entered: make(chan struct{}, 8),
		release: make(chan struct{}),
	}
	piExec.SetRunner(runner)

	eng := NewEngine(cfg, st, &multiExecHost{
		execs: map[string]sdk.Executor{"pi": piExec},
	})
	// Small leaf SubprocessBudget (total=4, reservedInteractive=1 => maxBackground=3).
	// If 4 pi sessions touched SubprocessBudget, every single slot would be exhausted!
	budget := execrt.NewSubprocessBudget(4, 1)
	eng.SetSubprocessBudget(budget)

	ctx := context.Background()
	var piWG sync.WaitGroup
	piErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		piWG.Add(1)
		go func(idx int) {
			defer piWG.Done()
			_, execErr := eng.executeWithSubprocessBudget(ctx, piExec, sdk.DispatchRequest{
				RequestID:      fmt.Sprintf("req-pi-%d", idx),
				AgentName:      "coder",
				Channel:        "dingtalk",
				ThreadID:       fmt.Sprintf("cid_grp_%d", idx),
				RenderedPrompt: "implement feature",
			}, false)
			piErrs <- execErr
		}(i)
	}

	// Wait until all 4 pi sessions are actively running in parallel.
	for i := 0; i < 4; i++ {
		select {
		case <-runner.entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for pi session %d/4 to start", i+1)
		}
	}

	// Leaf SubprocessBudget must still have 0/4 slots used!
	inTot, inBg, _, _ := budget.Stats()
	if inTot != 0 || inBg != 0 {
		close(runner.release)
		piWG.Wait()
		t.Fatalf("expected 4 concurrent pi sessions to consume 0 leaf SubprocessBudget slots, got total=%d bg=%d", inTot, inBg)
	}

	// Short leaf dws AcquireSubprocess calls (both background & interactive) and Health checks must succeed immediately.
	shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer shortCancel()
	for i := 0; i < 3; i++ {
		rel, acqErr := sdk.AcquireSubprocess(eng.AttachSubprocessContext(shortCtx, sdk.Event{
			Channel:  "dingtalk",
			ThreadID: "cid_grp",
			Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
		}))
		if acqErr != nil {
			close(runner.release)
			piWG.Wait()
			t.Fatalf("short background dws AcquireSubprocess #%d starved while 4 pi sessions active: %v", i, acqErr)
		}
		rel()
	}
	relInt, intErr := sdk.AcquireSubprocess(eng.AttachSubprocessContext(shortCtx, sdk.Event{
		Channel:  "dingtalk",
		ThreadID: "dm:owner-1",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	}))
	if intErr != nil {
		close(runner.release)
		piWG.Wait()
		t.Fatalf("short interactive dws AcquireSubprocess starved while 4 pi sessions active: %v", intErr)
	}
	relInt()

	if rep := piExec.Health(shortCtx); rep.State != sdk.HealthHealthy {
		close(runner.release)
		piWG.Wait()
		t.Fatalf("expected pi Health check healthy while 4 sessions active, got %+v", rep)
	}

	close(runner.release)
	piWG.Wait()
	close(piErrs)
	for execErr := range piErrs {
		if execErr != nil {
			t.Fatalf("pi execution failed: %v", execErr)
		}
	}
}

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func startRuntimeTestNodeSocketServer(t *testing.T, allowedRoot string) string {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "xtns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sockDir)
	})
	sockPath := filepath.Join(sockDir, "n.sock")
	if len(sockPath) >= 104 {
		t.Fatalf("unix socket path %q exceeds 104-byte sun_path limit (%d)", sockPath, len(sockPath))
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- node.ServeUnixSocket(ctx, sockPath, node.ServerOptions{
			AllowedRoot: allowedRoot,
		})
	}()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			cli, cErr := node.NewClient("probe", config.RemoteNodeConfig{UnixSocket: sockPath})
			if cErr == nil {
				pCtx, pCancel := context.WithTimeout(context.Background(), time.Second)
				_, pErr := cli.Ping(pCtx)
				pCancel()
				_ = cli.Close()
				if pErr == nil {
					ready = true
					break
				}
			}
		}
		select {
		case srvErr := <-errCh:
			cancel()
			t.Fatalf("ServeUnixSocket exited early: %v", srvErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !ready {
		cancel()
		t.Fatalf("timed out waiting for Unix socket server at %s", sockPath)
	}

	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for node socket server shutdown")
		}
	})
	return sockPath
}

func TestNodeTaskDetachAndServeReattachEndToEnd(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	workRoot, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(workRoot, "data")
	sockPath := startRuntimeTestNodeSocketServer(t, workRoot)

	scriptPath := filepath.Join(workRoot, "run_detached.sh")
	scriptBody := `#!/bin/sh
sleep 0.4
echo "detached-node-output"
echo '{"type":"usage","model":"gpt-4o","usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}'
`
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	cfgYAML := `version: "1"
preset: solo
workspace:
  name: node-reattach-ws
  task_id_prefix: NR
  data_dir: ` + dataDir + `
  log_dir: ` + filepath.Join(workRoot, "logs") + `
  plugins_dir: ` + filepath.Join(workRoot, "plugins") + `
gate:
  mode: AUTO
roles:
  default: coder
agents:
  coder:
    description: Coder
    executor: cli
executor:
  type: cli
  command: ["` + scriptPath + `"]
  node_host: local
  timeout: 15s
remote_nodes:
  local:
    unix_socket: ` + sockPath + `
`
	cfgPath := filepath.Join(workRoot, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Container #1: launches the CLI task on the local Unix socket node, detaches on short ctx cancel, and closes.
	c1, err := Bootstrap(ctx, Options{
		WorkspaceDir: workRoot,
		ConfigPath:   cfgPath,
		SkipLogger:   true,
		Registry:     sdk.NewRegistry(),
	})
	if err != nil {
		t.Fatalf("Bootstrap Container #1 failed: %v", err)
	}
	if c1.NodeTasks == nil {
		_ = c1.Close()
		t.Fatal("expected Container #1 NodeTasks to be initialized")
	}

	cliExec, ok := c1.Host.ResolveExecutor("cli")
	if !ok {
		_ = c1.Close()
		t.Fatal("expected cli executor resolved on Container #1")
	}

	shortCtx, cancelShort := context.WithTimeout(ctx, 100*time.Millisecond)
	_, execErr := cliExec.Execute(shortCtx, sdk.DispatchRequest{
		RequestID:        "req-e2e-detach-1",
		AgentName:        "coder",
		Channel:          "mockch",
		ThreadID:         "thread-e2e-1",
		CWD:              workRoot,
		UntrustedContent: "run detached node job",
		RenderedPrompt:   "hello",
		Metadata: map[string]string{
			sdk.MetaKeyActorID: "owner-1",
		},
	})
	cancelShort()
	if !errors.Is(execErr, execrt.ErrNodeTaskDetached) {
		_ = c1.Close()
		t.Fatalf("expected ErrNodeTaskDetached on short ctx cancel, got %v", execErr)
	}

	pendingBefore, err := c1.NodeTasks.ListPendingBindings(ctx)
	if err != nil || len(pendingBefore) != 1 {
		_ = c1.Close()
		t.Fatalf("expected 1 persisted pending binding before close, got len=%d err=%v", len(pendingBefore), err)
	}
	taskID := pendingBefore[0].TaskID
	if taskID == "" {
		_ = c1.Close()
		t.Fatal("expected detached NodeTaskBinding to have non-empty TaskID")
	}
	if err := c1.Close(); err != nil {
		t.Fatalf("Container #1 Close failed: %v", err)
	}

	// Container #2: boots against the same SQLite data_dir & Unix socket with a mock ServeableChannel,
	// runs Serve, reattaches the running node task, marks it done, cleans up agent_sessions, and delivers via Outbox.
	mockCh := newTestServeChannel("mockch", nil)
	reg2 := sdk.NewRegistry()
	if err := reg2.RegisterChannel(mockCh); err != nil {
		t.Fatalf("RegisterChannel failed: %v", err)
	}
	c2, err := Bootstrap(ctx, Options{
		WorkspaceDir: workRoot,
		ConfigPath:   cfgPath,
		SkipLogger:   true,
		Registry:     reg2,
	})
	if err != nil {
		t.Fatalf("Bootstrap Container #2 failed: %v", err)
	}
	defer func() { _ = c2.Close() }()

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- c2.Serve(serveCtx, ServeOptions{})
	}()

	select {
	case <-mockCh.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mock channel Listen")
	}

	select {
	case <-mockCh.replied:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reattached node task reply on mock channel")
	}

	// Wait briefly for ReattachPending finalizeCompletedTask / Outbox cleanup if needed, then verify DB state.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		taskRow, getErr := c2.Store.GetTask(ctx, taskID)
		pendingAfter, pendErr := c2.NodeTasks.ListPendingBindings(ctx)
		if getErr == nil && taskRow.Status == "done" && pendErr == nil && len(pendingAfter) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	taskRow, err := c2.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask(%q): %v", taskID, err)
	}
	if taskRow.Status != "done" {
		t.Fatalf("expected task %s status=done after reattach, got %q", taskID, taskRow.Status)
	}

	pendingAfter, err := c2.NodeTasks.ListPendingBindings(ctx)
	if err != nil {
		t.Fatalf("ListPendingBindings: %v", err)
	}
	if len(pendingAfter) != 0 {
		t.Fatalf("expected NodeTaskBinding cleaned up from agent_sessions, still found %+v", pendingAfter)
	}

	sent := mockCh.Sent()
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "thread-e2e-1:") || !strings.Contains(sent[0], "detached-node-output") {
		t.Fatalf("unexpected delivered channel replies: %v", sent)
	}

	cancelServe()
	select {
	case sErr := <-serveErrCh:
		if sErr != nil {
			t.Fatalf("Container #2 Serve returned error: %v", sErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Container #2 Serve shutdown")
	}
}

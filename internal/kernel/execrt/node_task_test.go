package execrt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestHelperProcessExecrtNodeTask(t *testing.T) {
	if os.Getenv("XTWIN_EXECRT_NODE_HELPER") != "1" {
		return
	}
	proceedFile := os.Getenv("XTWIN_EXECRT_PROCEED_FILE")
	_, _ = fmt.Fprintln(os.Stdout, "execrt-phase-1")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if proceedFile == "" {
			break
		}
		if _, err := os.Stat(proceedFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, _ = fmt.Fprintln(os.Stdout, "execrt-phase-2")
	_, _ = fmt.Fprintln(os.Stdout, `{"type":"usage","model":"gpt-4o","usage":{"prompt_tokens":1000,"completion_tokens":500,"cache_read_tokens":200,"total_tokens":1500}}`)
	os.Exit(0)
}

func startTestNodeSocketHost(t *testing.T, allowedRoot string) string {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "xte-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sockDir)
	})
	sockPath := filepath.Join(sockDir, "host.sock")

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- node.ServeUnixSocket(ctx, sockPath, node.ServerOptions{
			AllowedRoot: allowedRoot,
		})
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			cli, cErr := node.NewClient("probe", config.RemoteNodeConfig{UnixSocket: sockPath})
			if cErr == nil {
				pCtx, pCancel := context.WithTimeout(context.Background(), time.Second)
				_, pErr := cli.Ping(pCtx)
				pCancel()
				_ = cli.Close()
				if pErr == nil {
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

func TestNodeTaskManagerDisconnectRestartReattachAndUsageLogs(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	workRoot := t.TempDir()
	proceedFile := filepath.Join(workRoot, "proceed.flag")
	sockPath := startTestNodeSocketHost(t, workRoot)

	st1, err := store.Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}

	nodesCfg := map[string]config.RemoteNodeConfig{
		"local-host": {UnixSocket: sockPath},
	}
	budgetCfg := config.BudgetConfig{
		Pricing: map[string]config.ModelPricing{
			"gpt-4o": {
				InputPer1M:     2.5,
				OutputPer1M:    10.0,
				CacheReadPer1M: 1.25,
			},
		},
	}

	mgr1 := NewNodeTaskManager(NodeTaskManagerOptions{
		Nodes:        nodesCfg,
		Sessions:     st1,
		Tasks:        st1,
		Usage:        st1,
		Audit:        st1,
		Budget:       budgetCfg,
		AttachWaitMS: 200,
	})

	runCtx1, cancelRun1 := context.WithCancel(ctx)
	var (
		phase1Seen = make(chan struct{})
		phase1Once sync.Once
		startErrCh = make(chan error, 1)
	)
	go func() {
		_, sErr := mgr1.StartAndAttach(runCtx1, NodeTaskStartRequest{
			NodeName:  "local-host",
			RequestID: "req-reattach-1",
			Actor:     "jeffrey",
			AgentName: "coder",
			Executor:  "cli",
			Channel:   "feishu",
			ThreadID:  "oc_thread_1",
			Title:     "Long hosted task",
			Params: node.TaskStartParams{
				Command: os.Args[0],
				Args:    []string{"-test.run=^TestHelperProcessExecrtNodeTask$"},
				CWD:     workRoot,
				Env: map[string]string{
					"XTWIN_EXECRT_NODE_HELPER":  "1",
					"XTWIN_EXECRT_PROCEED_FILE": proceedFile,
				},
			},
			OnChunk: func(ch node.TaskOutputChunk) {
				if strings.Contains(ch.Data, "execrt-phase-1") {
					phase1Once.Do(func() { close(phase1Seen) })
				}
			},
		})
		startErrCh <- sErr
	}()

	select {
	case <-phase1Seen:
	case sErr := <-startErrCh:
		t.Fatalf("StartAndAttach exited before phase-1: %v", sErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for execrt-phase-1")
	}

	// Simulate `xtwin serve` shutdown/restart while the task is still running on the Unix socket host.
	cancelRun1()
	_ = mgr1.Close()

	select {
	case sErr := <-startErrCh:
		if !errors.Is(sErr, ErrNodeTaskDetached) {
			t.Fatalf("expected ErrNodeTaskDetached on client disconnect, got %v", sErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for detached StartAndAttach exit")
	}

	// Verify task binding is persisted in AgentSession, task is still in_progress, and usage_logs is still empty.
	pendingBefore, err := mgr1.ListPendingBindings(ctx)
	if err != nil || len(pendingBefore) != 1 {
		t.Fatalf("expected 1 persisted pending binding before restart, got len=%d err=%v", len(pendingBefore), err)
	}
	taskBefore, err := st1.GetTask(ctx, pendingBefore[0].TaskID)
	if err != nil || taskBefore.Status != "in_progress" {
		t.Fatalf("expected task in_progress while detached, got task=%+v err=%v", taskBefore, err)
	}
	usageBefore, err := st1.MonthlyUsageSummary(ctx, "", 0, 0)
	if err != nil || usageBefore.Calls != 0 {
		t.Fatalf("expected 0 usage calls before completion, got %+v err=%v", usageBefore, err)
	}
	_ = st1.Close()

	// Unblock the detached subprocess while `serve` is down!
	if err := os.WriteFile(proceedFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate restarted `xtwin serve` opening the same store and re-attaching active tasks.
	st2, err := store.Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()

	mgr2 := NewNodeTaskManager(NodeTaskManagerOptions{
		Nodes:        nodesCfg,
		Sessions:     st2,
		Tasks:        st2,
		Usage:        st2,
		Audit:        st2,
		Budget:       budgetCfg,
		AttachWaitMS: 200,
	})
	defer func() { _ = mgr2.Close() }()

	var completedCallbackCount int
	outcomes, err := mgr2.ReattachPending(ctx, nil, func(out NodeTaskOutcome) {
		completedCallbackCount++
	})
	if err != nil {
		t.Fatalf("ReattachPending failed: %v", err)
	}
	if len(outcomes) != 1 || completedCallbackCount != 1 {
		t.Fatalf("expected 1 reattached outcome and callback, got outcomes=%d callbacks=%d", len(outcomes), completedCallbackCount)
	}

	out := outcomes[0]
	if !out.Reattached || out.Status != node.TaskStateSucceeded || out.ExitCode != 0 {
		t.Fatalf("unexpected reattached outcome: %+v", out)
	}
	if !strings.Contains(out.Output, "execrt-phase-1") || !strings.Contains(out.Output, "execrt-phase-2") {
		t.Fatalf("expected full buffered output across restart, got %q", out.Output)
	}
	if out.Usage == nil || out.Usage.PromptTokens != 1000 || out.Usage.CompletionTokens != 500 || out.Usage.CacheReadTokens != 200 {
		t.Fatalf("unexpected usage metrics on outcome: %+v", out.Usage)
	}

	// Verify TaskStore updated to done, usage_logs persisted with calculated cost, and AgentSession cleaned up.
	taskAfter, err := st2.GetTask(ctx, out.TaskID)
	if err != nil || taskAfter.Status != "done" {
		t.Fatalf("expected task status 'done' after reattach completion, got %+v err=%v", taskAfter, err)
	}
	usageAfter, err := st2.MonthlyUsageSummary(ctx, "", 0, 0)
	if err != nil || usageAfter.Calls != 1 || usageAfter.PromptTokens != 1000 || usageAfter.CompletionTokens != 500 || usageAfter.CacheReadTokens != 200 {
		t.Fatalf("expected usage_logs recorded after reattach, got %+v err=%v", usageAfter, err)
	}
	// Billable prompt = 1000 - 200 = 800 * $2.5/1M = $0.002; cache read = 200 * $1.25/1M = $0.00025; output = 500 * $10/1M = $0.005 -> total = $0.00725
	if usageAfter.TotalCostUSD < 0.0072 || usageAfter.TotalCostUSD > 0.0073 {
		t.Fatalf("expected calculated cost ~$0.00725, got %v", usageAfter.TotalCostUSD)
	}

	pendingAfter, err := mgr2.ListPendingBindings(ctx)
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("expected 0 pending bindings after completion cleanup, got %d err=%v", len(pendingAfter), err)
	}
	audits, err := st2.ListAudits(ctx, 10)
	if err != nil || len(audits) == 0 || audits[0].Action != "node_task.complete" {
		t.Fatalf("expected node_task.complete audit entry, got %+v err=%v", audits, err)
	}
}

func TestNodeTaskManagerLostHandleCleansUpBinding(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	workRoot := t.TempDir()
	sockPath := startTestNodeSocketHost(t, workRoot)

	st, err := store.Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.CreateTask(ctx, "Lost remote task", "coder", "in_progress", "cli", "", "req-lost")
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewNodeTaskManager(NodeTaskManagerOptions{
		Nodes:    map[string]config.RemoteNodeConfig{"local": {UnixSocket: sockPath}},
		Sessions: st,
		Tasks:    st,
		Audit:    st,
	})
	defer func() { _ = mgr.Close() }()

	if err := mgr.persistBinding(ctx, NodeTaskBinding{
		NodeName: "local",
		Handle:   "ntask_missing_001",
		TaskID:   task.ID,
		Actor:    "system",
	}); err != nil {
		t.Fatal(err)
	}

	_, reErr := mgr.ReattachPending(ctx, nil, nil)
	if !errors.Is(reErr, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for lost handle, got %v", reErr)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil || updated.Status != "failed" {
		t.Fatalf("expected lost task marked failed, got %+v err=%v", updated, err)
	}
	pending, err := mgr.ListPendingBindings(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected lost binding deleted, got %d err=%v", len(pending), err)
	}
}

func TestNodeTaskManagerSoloDefaultSpawnsZeroExtraDaemons(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	soloBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "presets", "solo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(ws, "config.yaml")
	if err := os.WriteFile(cfgPath, soloBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(ws, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RemoteNodes) != 0 {
		t.Fatalf("expected solo preset to configure 0 remote/unix-socket nodes, got %+v", cfg.RemoteNodes)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	factoryCalled := false
	mgr := NewNodeTaskManager(NodeTaskManagerOptions{
		Nodes:    cfg.RemoteNodes,
		Sessions: st,
		Tasks:    st,
		Usage:    st,
		ClientFactory: func(name string, cfg config.RemoteNodeConfig) (*node.Client, error) {
			factoryCalled = true
			return node.NewClient(name, cfg)
		},
	})
	defer func() { _ = mgr.Close() }()

	outcomes, err := mgr.ReattachPending(ctx, nil, nil)
	if err != nil || len(outcomes) != 0 || factoryCalled {
		t.Fatalf("expected solo default to spawn zero extra daemons or clients, got outcomes=%v err=%v factoryCalled=%v", outcomes, err, factoryCalled)
	}
}

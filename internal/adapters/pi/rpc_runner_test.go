package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_PI_RPC_HELPER") == "1" {
		os.Exit(runPiRPCHelperProcess())
	}
	os.Exit(m.Run())
}

type helperRPCCommand struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

func runPiRPCHelperProcess() int {
	mode := strings.TrimSpace(os.Getenv("PI_RPC_HELPER_MODE"))
	if logFile := strings.TrimSpace(os.Getenv("PI_RPC_HELPER_LAUNCH_LOG")); logFile != "" {
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d|%s\n", os.Getpid(), strings.Join(os.Args[1:], " "))
			_ = f.Close()
		}
	}

	var soulContent string
	for i := 0; i < len(os.Args)-1; i++ {
		if os.Args[i] == "--append-system-prompt" {
			if raw, err := os.ReadFile(os.Args[i+1]); err == nil {
				soulContent = strings.TrimSpace(string(raw))
			}
		}
	}

	sessionID := strings.TrimSpace(os.Getenv("PI_RPC_HELPER_SESSION_ID"))
	if sessionID == "" {
		sessionID = fmt.Sprintf("rpc-sess-%d", os.Getpid())
	}

	emit := func(v any) {
		raw, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(raw, '\n'))
	}

	emit(map[string]any{
		"type":    "session",
		"version": 3,
		"id":      sessionID,
	})

	type ctrlSignal struct {
		kind string
		id   string
		msg  string
	}
	var (
		turnMu     sync.Mutex
		ctrlCh     chan ctrlSignal
		turnCancel context.CancelFunc
	)

	setActiveTurn := func(ch chan ctrlSignal, cancel context.CancelFunc) {
		turnMu.Lock()
		ctrlCh = ch
		turnCancel = cancel
		turnMu.Unlock()
	}

	promptCh := make(chan helperRPCCommand, 4)
	go func() {
		br := bufio.NewReaderSize(os.Stdin, 64*1024)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				var cmd helperRPCCommand
				if jErr := json.Unmarshal(bytesTrimLine(line), &cmd); jErr == nil {
					switch cmd.Type {
					case "prompt":
						promptCh <- cmd
					case "steer":
						turnMu.Lock()
						ch := ctrlCh
						turnMu.Unlock()
						if ch != nil {
							emit(map[string]any{"type": "response", "id": cmd.ID, "command": "steer", "success": true})
							select {
							case ch <- ctrlSignal{kind: "steer", id: cmd.ID, msg: cmd.Message}:
							default:
							}
						} else {
							emit(map[string]any{"type": "response", "id": cmd.ID, "command": "steer", "success": false, "error": "no active turn"})
						}
					case "abort":
						emit(map[string]any{"type": "response", "id": cmd.ID, "command": "abort", "success": true})
						if mode == "ignore_abort" {
							continue
						}
						turnMu.Lock()
						ch := ctrlCh
						cancel := turnCancel
						turnMu.Unlock()
						if ch != nil {
							select {
							case ch <- ctrlSignal{kind: "abort", id: cmd.ID}:
							default:
							}
						}
						if cancel != nil {
							cancel()
						}
					}
				}
			}
			if err != nil {
				close(promptCh)
				return
			}
		}
	}()

	turnSeq := 0
	for cmd := range promptCh {
		turnSeq++
		emit(map[string]any{"type": "response", "id": cmd.ID, "command": "prompt", "success": true})
		emit(map[string]any{"type": "agent_start"})

		if mode == "crash_mid_turn" && turnSeq == 1 {
			emit(map[string]any{"type": "tool_execution_start", "toolCallId": "tc-crash", "toolName": "bash"})
			return 2
		}

		if mode == "reject_prompt" {
			emit(map[string]any{"type": "agent_settled", "aborted": false})
			continue
		}

		ctx, cancel := context.WithCancel(context.Background())
		ch := make(chan ctrlSignal, 8)
		setActiveTurn(ch, cancel)

		emit(map[string]any{"type": "tool_execution_start", "toolCallId": fmt.Sprintf("tc-%d", turnSeq), "toolName": "read"})

		var steers []string
		aborted := false

		switch mode {
		case "wait_for_steer":
			timer := time.NewTimer(5 * time.Second)
		steerLoop:
			for {
				select {
				case sig := <-ch:
					if sig.kind == "steer" {
						steers = append(steers, sig.msg)
						break steerLoop
					}
					if sig.kind == "abort" {
						aborted = true
						break steerLoop
					}
				case <-timer.C:
					break steerLoop
				case <-ctx.Done():
					aborted = true
					break steerLoop
				}
			}
			timer.Stop()
		case "wait_for_abort", "ignore_abort":
			timer := time.NewTimer(30 * time.Second)
			select {
			case sig := <-ch:
				if sig.kind == "abort" {
					aborted = true
				}
			case <-ctx.Done():
				aborted = true
			case <-timer.C:
			}
			timer.Stop()
		default:
			if delayStr := strings.TrimSpace(os.Getenv("PI_RPC_HELPER_STEP_DELAY_MS")); delayStr != "" {
				if ms, err := strconv.Atoi(delayStr); err == nil && ms > 0 {
					timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
					select {
					case sig := <-ch:
						if sig.kind == "steer" {
							steers = append(steers, sig.msg)
						} else if sig.kind == "abort" {
							aborted = true
						}
					case <-ctx.Done():
						aborted = true
					case <-timer.C:
					}
					timer.Stop()
				}
			}
		}

		cancel()
		setActiveTurn(nil, nil)

		if aborted {
			emit(map[string]any{"type": "agent_settled", "aborted": true})
			continue
		}

		out := fmt.Sprintf("pid=%d turn=%d soul=%q prompt=%q steers=%q",
			os.Getpid(), turnSeq, soulContent, strings.TrimSpace(cmd.Message), strings.Join(steers, "|"))
		emit(map[string]any{
			"type": "message_end",
			"message": map[string]any{
				"role":  "assistant",
				"model": "mock-rpc-model",
				"content": []map[string]any{
					{"type": "text", "text": out},
				},
				"usage": map[string]any{
					"input":       20,
					"output":      10,
					"cacheRead":   0,
					"cacheWrite":  0,
					"totalTokens": 30,
					"cost":        map[string]any{"total": 0.001},
				},
			},
		})
		emit(map[string]any{"type": "agent_settled", "aborted": false})
	}
	return 0
}

func bytesTrimLine(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func newRPCTestExecutor(t *testing.T, wsDir string, st SessionStore, mode string, extraEnv map[string]string, opts RPCRunnerOptions) *Executor {
	t.Helper()
	env := map[string]string{
		"GO_WANT_PI_RPC_HELPER": "1",
		"PI_RPC_HELPER_MODE":    mode,
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	return NewWithRPCOptions(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     os.Args[0],
		Mode:       ModeRPC,
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
		Env:        env,
	}, wsDir, st, opts)
}

func readLaunchLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read launch log %s: %v", path, err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			lines = append(lines, s)
		}
	}
	return lines
}

func waitProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		proc, err := os.FindProcess(pid)
		if err != nil {
			return true
		}
		if sigErr := proc.Signal(syscall.Signal(0)); sigErr != nil {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return false
}

func TestPiExecutorRPCCapabilitiesAndModeSwitch(t *testing.T) {
	jsonEx := New(config.PiExecutorConfig{CLIBin: "pi", Mode: ModeJSON}, t.TempDir(), nil)
	jsonCaps := sdk.ResolveExecutorCapabilities(jsonEx)
	if jsonCaps.SupportsSteer || jsonCaps.SupportsAbort {
		t.Fatalf("expected json mode SupportsSteer/SupportsAbort=false, got %+v", jsonCaps)
	}
	if err := jsonEx.Steer(context.Background(), "pi:cli:t1:dev", "hello"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on Steer in json mode, got %v", err)
	}
	if err := jsonEx.Abort(context.Background(), "pi:cli:t1:dev"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on Abort in json mode, got %v", err)
	}

	rpcEx := New(config.PiExecutorConfig{CLIBin: "pi", Mode: ModeRPC}, t.TempDir(), nil)
	defer func() { _ = rpcEx.Close() }()
	rpcCaps := sdk.ResolveExecutorCapabilities(rpcEx)
	if !rpcCaps.SupportsSteer || !rpcCaps.SupportsAbort {
		t.Fatalf("expected rpc mode SupportsSteer/SupportsAbort=true, got %+v", rpcCaps)
	}

	args := rpcEx.buildArgs(DialectPi, sdk.DispatchRequest{AgentName: "dev"}, t.TempDir(), "", "", "")
	if !slices.Contains(args, "--mode") || !slices.Contains(args, ModeRPC) {
		t.Fatalf("expected --mode rpc in args: %v", args)
	}
	if slices.Contains(args, defaultStdinInstruction) {
		t.Fatalf("rpc args must not include positional stdin instruction: %v", args)
	}
}

func TestRPCRunnerPoolReuseAndConfigRotation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	launchLog := filepath.Join(wsDir, "launches.log")
	ex := newRPCTestExecutor(t, wsDir, st, "", map[string]string{
		"PI_RPC_HELPER_LAUNCH_LOG": launchLog,
	}, RPCRunnerOptions{
		MaxProcesses: 4,
		IdleTTL:      5 * time.Second,
	})
	defer func() { _ = ex.Close() }()

	req := sdk.DispatchRequest{
		RequestID:      "req-1",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "oc_pool_1",
		CWD:            wsDir,
		SystemPrompt:   "SOUL v1",
		RenderedPrompt: "turn one prompt",
	}
	res1, err := ex.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Turn 1 Execute failed: %v", err)
	}
	if !strings.Contains(res1.Output, "turn=1") || !strings.Contains(res1.Output, `soul="SOUL v1"`) {
		t.Fatalf("unexpected Turn 1 output: %q", res1.Output)
	}

	// Turn 2 with same session & instructions must reuse the warm pooled subprocess.
	req2 := req
	req2.RequestID = "req-2"
	req2.RenderedPrompt = "turn two prompt"
	res2, err := ex.Execute(ctx, req2)
	if err != nil {
		t.Fatalf("Turn 2 Execute failed: %v", err)
	}
	if !strings.Contains(res2.Output, "turn=2") {
		t.Fatalf("expected Turn 2 to reuse warm process (turn=2), got %q", res2.Output)
	}
	launches := readLaunchLog(t, launchLog)
	if len(launches) != 1 {
		t.Fatalf("expected exactly 1 subprocess launch across 2 turns, got %d (%v)", len(launches), launches)
	}
	pid1Str, _, _ := strings.Cut(launches[0], "|")
	pid1, _ := strconv.Atoi(pid1Str)

	// Turn 3 with updated SOUL.md must evict old subprocess and spawn a new one.
	req3 := req
	req3.RequestID = "req-3"
	req3.SystemPrompt = "SOUL v2"
	req3.RenderedPrompt = "turn three prompt"
	res3, err := ex.Execute(ctx, req3)
	if err != nil {
		t.Fatalf("Turn 3 Execute failed: %v", err)
	}
	if !strings.Contains(res3.Output, "turn=1") || !strings.Contains(res3.Output, `soul="SOUL v2"`) {
		t.Fatalf("expected Turn 3 to launch fresh process with SOUL v2, got %q", res3.Output)
	}
	launches = readLaunchLog(t, launchLog)
	if len(launches) != 2 {
		t.Fatalf("expected 2 subprocess launches after SOUL change, got %d", len(launches))
	}
	if !waitProcessGone(pid1, 2*time.Second) {
		t.Fatalf("expected old process pid=%d to terminate cleanly after rotation", pid1)
	}
}

func TestRPCRunnerMidRunSteer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsDir := t.TempDir()
	ex := newRPCTestExecutor(t, wsDir, nil, "wait_for_steer", nil, RPCRunnerOptions{
		MaxProcesses: 2,
		IdleTTL:      5 * time.Second,
	})
	defer func() { _ = ex.Close() }()

	req := sdk.DispatchRequest{
		RequestID:      "req-steer-1",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "oc_steer_thread",
		CWD:            wsDir,
		RenderedPrompt: "initial task",
	}
	sessionKey := ex.ResolveSessionKey(req)

	// Calling Steer before any run is active must return sdk.ErrNoActiveRun.
	if err := ex.Steer(ctx, sessionKey, "too early"); !errors.Is(err, sdk.ErrNoActiveRun) {
		t.Fatalf("expected ErrNoActiveRun when idle, got %v", err)
	}

	progressCh := make(chan string, 4)
	execCtx := sdk.WithProgressFunc(ctx, func(status string) {
		select {
		case progressCh <- status:
		default:
		}
	})

	type execOut struct {
		res sdk.DispatchResult
		err error
	}
	doneCh := make(chan execOut, 1)
	go func() {
		res, err := ex.Execute(execCtx, req)
		doneCh <- execOut{res: res, err: err}
	}()

	select {
	case <-progressCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subprocess to enter active turn")
	}

	if err := ex.Steer(ctx, sessionKey, "check edge cases"); err != nil {
		t.Fatalf("mid-run Steer failed: %v", err)
	}

	out := <-doneCh
	if out.err != nil {
		t.Fatalf("Execute after Steer failed: %v", out.err)
	}
	if !strings.Contains(out.res.Output, `steers="check edge cases"`) {
		t.Fatalf("expected steered guidance in output, got %q", out.res.Output)
	}
}

func TestRPCRunnerAbortCooperativeAndHungZeroLeaks(t *testing.T) {
	t.Run("cooperative_abort", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		ex := newRPCTestExecutor(t, wsDir, nil, "wait_for_abort", nil, RPCRunnerOptions{
			MaxProcesses: 2,
			IdleTTL:      5 * time.Second,
			AbortTimeout: 1 * time.Second,
		})
		defer func() { _ = ex.Close() }()

		req := sdk.DispatchRequest{
			RequestID:      "req-abort-coop",
			AgentName:      "dev",
			Channel:        "feishu",
			ThreadID:       "oc_abort_coop",
			CWD:            wsDir,
			RenderedPrompt: "long work",
		}
		sessionKey := ex.ResolveSessionKey(req)
		startedCh := make(chan struct{}, 1)
		execCtx := sdk.WithProgressFunc(ctx, func(_ string) {
			select {
			case startedCh <- struct{}{}:
			default:
			}
		})

		errCh := make(chan error, 1)
		go func() {
			_, err := ex.Execute(execCtx, req)
			errCh <- err
		}()

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cooperative abort run to start")
		}

		startAbort := time.Now()
		if err := ex.Abort(ctx, sessionKey); err != nil {
			t.Fatalf("Abort failed: %v", err)
		}
		execErr := <-errCh
		if execErr == nil || !strings.Contains(execErr.Error(), "aborted") {
			t.Fatalf("expected aborted executor error, got %v", execErr)
		}
		if elapsed := time.Since(startAbort); elapsed > 2*time.Second {
			t.Fatalf("cooperative abort took too long: %v", elapsed)
		}
	})

	t.Run("hung_subprocess_force_killed_and_reaped", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		launchLog := filepath.Join(wsDir, "launches.log")
		ex := newRPCTestExecutor(t, wsDir, nil, "ignore_abort", map[string]string{
			"PI_RPC_HELPER_LAUNCH_LOG": launchLog,
		}, RPCRunnerOptions{
			MaxProcesses: 2,
			IdleTTL:      5 * time.Second,
			AbortTimeout: 150 * time.Millisecond,
			CloseGrace:   100 * time.Millisecond,
		})
		defer func() { _ = ex.Close() }()

		req := sdk.DispatchRequest{
			RequestID:      "req-abort-hung",
			AgentName:      "dev",
			Channel:        "feishu",
			ThreadID:       "oc_abort_hung",
			CWD:            wsDir,
			RenderedPrompt: "hung work",
		}
		startedCh := make(chan struct{}, 1)
		execCtx := sdk.WithProgressFunc(ctx, func(_ string) {
			select {
			case startedCh <- struct{}{}:
			default:
			}
		})

		runCtx, runCancel := context.WithCancel(execCtx)
		defer runCancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := ex.Execute(runCtx, req)
			errCh <- err
		}()

		select {
		case <-startedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hung run to start")
		}

		launches := readLaunchLog(t, launchLog)
		pidStr, _, _ := strings.Cut(launches[0], "|")
		pid, _ := strconv.Atoi(pidStr)

		startAbort := time.Now()
		runCancel()
		err := <-errCh
		if err == nil {
			t.Fatal("expected error after force-aborting hung subprocess")
		}
		if elapsed := time.Since(startAbort); elapsed > 2*time.Second {
			t.Fatalf("hung abort took too long: %v", elapsed)
		}
		if !waitProcessGone(pid, 2*time.Second) {
			t.Fatalf("expected hung subprocess pid=%d to be killed and reaped", pid)
		}
		runner := ex.runner.(*rpcRunner)
		if got := runner.poolCount(); got != 0 {
			t.Fatalf("expected broken hung subprocess evicted from pool, got count=%d", got)
		}
	})
}

func TestRPCRunnerBoundedLRUEvictionAndIdleTTLEviction(t *testing.T) {
	ctx := context.Background()

	t.Run("bounded_lru_eviction", func(t *testing.T) {
		wsDir := t.TempDir()
		launchLog := filepath.Join(wsDir, "launches.log")
		ex := newRPCTestExecutor(t, wsDir, nil, "", map[string]string{
			"PI_RPC_HELPER_LAUNCH_LOG": launchLog,
		}, RPCRunnerOptions{
			MaxProcesses: 2,
			IdleTTL:      10 * time.Second,
			ReapInterval: 5 * time.Second,
			CloseGrace:   100 * time.Millisecond,
		})
		defer func() { _ = ex.Close() }()

		for _, th := range []string{"t1", "t2", "t3"} {
			if _, err := ex.Execute(ctx, sdk.DispatchRequest{
				RequestID:      "req-" + th,
				AgentName:      "dev",
				Channel:        "cli",
				ThreadID:       th,
				CWD:            wsDir,
				RenderedPrompt: "hello " + th,
			}); err != nil {
				t.Fatalf("Execute %s failed: %v", th, err)
			}
		}

		runner := ex.runner.(*rpcRunner)
		if got := runner.poolCount(); got != 2 {
			t.Fatalf("expected bounded pool size 2, got %d", got)
		}
		launches := readLaunchLog(t, launchLog)
		if len(launches) != 3 {
			t.Fatalf("expected 3 launches, got %d", len(launches))
		}
		pid1Str, _, _ := strings.Cut(launches[0], "|")
		pid1, _ := strconv.Atoi(pid1Str)
		if !waitProcessGone(pid1, 2*time.Second) {
			t.Fatalf("expected LRU evicted process pid=%d to terminate", pid1)
		}
	})

	t.Run("idle_ttl_eviction", func(t *testing.T) {
		wsDir := t.TempDir()
		launchLog := filepath.Join(wsDir, "launches.log")
		ex := newRPCTestExecutor(t, wsDir, nil, "", map[string]string{
			"PI_RPC_HELPER_LAUNCH_LOG": launchLog,
		}, RPCRunnerOptions{
			MaxProcesses: 4,
			IdleTTL:      80 * time.Millisecond,
			ReapInterval: 20 * time.Millisecond,
			CloseGrace:   100 * time.Millisecond,
		})
		defer func() { _ = ex.Close() }()

		if _, err := ex.Execute(ctx, sdk.DispatchRequest{
			RequestID:      "req-ttl",
			AgentName:      "dev",
			Channel:        "cli",
			ThreadID:       "ttl-thread",
			CWD:            wsDir,
			RenderedPrompt: "hello ttl",
		}); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}

		launches := readLaunchLog(t, launchLog)
		pidStr, _, _ := strings.Cut(launches[0], "|")
		pid, _ := strconv.Atoi(pidStr)

		runner := ex.runner.(*rpcRunner)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && runner.poolCount() > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		if got := runner.poolCount(); got != 0 {
			t.Fatalf("expected idle TTL reaper to empty pool, got count=%d", got)
		}
		if !waitProcessGone(pid, 2*time.Second) {
			t.Fatalf("expected idle TTL evicted subprocess pid=%d to exit cleanly", pid)
		}
	})
}

func TestRPCRunnerAutoEvictsBrokenProcessAndRecovers(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	// Use a small runner directly so Turn 1 crashes and Turn 2 launches a healthy env.
	runner := newRPCRunner(RPCRunnerOptions{
		MaxProcesses: 2,
		IdleTTL:      5 * time.Second,
		CloseGrace:   100 * time.Millisecond,
	})
	defer func() { _ = runner.Close() }()

	_, crashErr := runner.Run(ctx, RunSpec{
		Bin:        os.Args[0],
		Args:       []string{"--mode", "rpc"},
		CWD:        wsDir,
		Env:        append(os.Environ(), "GO_WANT_PI_RPC_HELPER=1", "PI_RPC_HELPER_MODE=crash_mid_turn"),
		Stdin:      "turn 1 crash",
		SessionKey: "pi:cli:crash:dev",
		ConfigHash: "cfg-1",
	}, func(stdout io.Reader) error {
		_, err := parseJSONLStream(stdout, nil)
		return err
	})
	if crashErr == nil {
		t.Fatal("expected error when RPC subprocess crashes mid-turn")
	}
	if got := runner.poolCount(); got != 0 {
		t.Fatalf("expected crashed subprocess auto-evicted from pool, got count=%d", got)
	}

	var parsed parsedStream
	_, okErr := runner.Run(ctx, RunSpec{
		Bin:        os.Args[0],
		Args:       []string{"--mode", "rpc"},
		CWD:        wsDir,
		Env:        append(os.Environ(), "GO_WANT_PI_RPC_HELPER=1", "PI_RPC_HELPER_MODE="),
		Stdin:      "turn 2 recover",
		SessionKey: "pi:cli:crash:dev",
		ConfigHash: "cfg-1",
	}, func(stdout io.Reader) error {
		var err error
		parsed, err = parseJSONLStream(stdout, nil)
		return err
	})
	if okErr != nil {
		t.Fatalf("expected recovery turn to succeed, got %v", okErr)
	}
	if !strings.Contains(parsed.Output, `prompt="turn 2 recover"`) {
		t.Fatalf("unexpected recovery output: %q", parsed.Output)
	}
}

func TestRPCRunnerConcurrentSessionsAndCloseRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsDir := t.TempDir()
	ex := newRPCTestExecutor(t, wsDir, nil, "", map[string]string{
		"PI_RPC_HELPER_STEP_DELAY_MS": "25",
	}, RPCRunnerOptions{
		MaxProcesses: 3,
		IdleTTL:      60 * time.Millisecond,
		ReapInterval: 15 * time.Millisecond,
		CloseGrace:   100 * time.Millisecond,
	})
	defer func() { _ = ex.Close() }()

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			th := fmt.Sprintf("concurrent-%d", idx%4)
			for turn := 0; turn < 2; turn++ {
				_, err := ex.Execute(ctx, sdk.DispatchRequest{
					RequestID:      fmt.Sprintf("req-%d-%d", idx, turn),
					AgentName:      "dev",
					Channel:        "cli",
					ThreadID:       th,
					CWD:            wsDir,
					RenderedPrompt: fmt.Sprintf("work %d-%d", idx, turn),
				})
				if err != nil {
					errCh <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Execute failed: %v", err)
	}
	if err := ex.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestRPCTurnClosesDoneBeforePipeAndPreservesFinishedState(t *testing.T) {
	// 1. finish() must close turn.done before pipeW EOF unblocks the reader, and a late fail() must not overwrite err.
	pipeR, pipeW := io.Pipe()
	turn := newRPCTurn("turn-finish", pipeW)

	readErrCh := make(chan error, 1)
	doneWasClosedAtEOF := make(chan bool, 1)
	readingStarted := make(chan struct{})
	go func() {
		defer func() { _ = pipeR.Close() }()
		close(readingStarted)
		buf := make([]byte, 16)
		_, err := pipeR.Read(buf)
		select {
		case <-turn.done:
			doneWasClosedAtEOF <- true
		default:
			doneWasClosedAtEOF <- false
		}
		readErrCh <- err
	}()

	<-readingStarted
	time.Sleep(5 * time.Millisecond)
	turn.finish()

	if !<-doneWasClosedAtEOF {
		t.Fatal("expected turn.done to already be closed when pipeR.Read observed EOF after finish()")
	}
	if err := <-readErrCh; !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after finish(), got %v", err)
	}
	turn.fail(errors.New("late exit"))
	if got := turn.getErr(); got != nil {
		t.Fatalf("expected late fail() after finish() not to set err, got %v", got)
	}

	// 2. fail(sentinelErr) must also close turn.done and record sentinelErr before pipeW unblocks the reader.
	sentinelErr := errors.New("boom sentinel")
	pipeR2, pipeW2 := io.Pipe()
	turn2 := newRPCTurn("turn-fail", pipeW2)

	readErrCh2 := make(chan error, 1)
	doneWasClosedAtErr := make(chan bool, 1)
	readingStarted2 := make(chan struct{})
	go func() {
		defer func() { _ = pipeR2.Close() }()
		close(readingStarted2)
		buf := make([]byte, 16)
		_, err := pipeR2.Read(buf)
		select {
		case <-turn2.done:
			doneWasClosedAtErr <- true
		default:
			doneWasClosedAtErr <- false
		}
		readErrCh2 <- err
	}()

	<-readingStarted2
	time.Sleep(5 * time.Millisecond)
	turn2.fail(sentinelErr)

	if !<-doneWasClosedAtErr {
		t.Fatal("expected turn.done to already be closed when pipeR.Read returned error after fail()")
	}
	if err := <-readErrCh2; !errors.Is(err, sentinelErr) {
		t.Fatalf("expected sentinelErr from pipeR.Read after fail(), got %v", err)
	}
	if got := turn2.getErr(); !errors.Is(got, sentinelErr) {
		t.Fatalf("expected turn2.getErr() to wrap sentinelErr, got %v", got)
	}
}

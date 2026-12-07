package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piadapter "github.com/double12gzh/xtwin/internal/adapters/pi"
	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func runShimmedCommand(t *testing.T, pathEnv, binary string, extraEnv []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(strings.Split(pathEnv, string(os.PathListSeparator))[0], binary), args...)
	env := []string{
		"PATH=" + pathEnv,
		"HOME=" + t.TempDir(),
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee != nil {
		return ee.ExitCode(), stdout.String(), stderr.String()
	}
	t.Fatalf("unexpected error running %s %v: %v", binary, args, err)
	return -1, "", ""
}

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

func TestCommandGuardShimBlocksUnauthorizedDWSAndAllowsDryRunAndOneTimeToken(t *testing.T) {
	root := t.TempDir()
	workerBin := filepath.Join(root, "worker-bin")
	tokenDir := filepath.Join(root, "worker-tokens")
	realBin := filepath.Join(root, "real-bin")
	logFile := writeFakeRealBinary(t, realBin, "dws")

	mgr, err := NewCommandGuardManager(workerBin, tokenDir, nil)
	if err != nil {
		t.Fatalf("NewCommandGuardManager: %v", err)
	}
	if err := mgr.EnsureShims(); err != nil {
		t.Fatalf("EnsureShims: %v", err)
	}

	shimmedPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + realBin + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"

	// 1. Unauthorized mutating commands must exit 126 with clear stderr and NEVER invoke the real binary.
	blockedCases := [][]string{
		{"chat", "+messages-send", "--chat-id", "cid_1", "--text", "hi"},
		{"chat", "+messages-reply", "--message-id", "m_1", "--text", "hi"},
		{"chat", "+send-to-group", "--chat-id", "cid_1", "--text", "hi"},
		{"chat", "+broadcast", "--text", "hi"},
		{"chat", "message", "send", "--text", "hi"},
		{"chat", "messages", "reply", "--text", "hi"},
		{"--profile", "work", "chat", "+messages-send", "--text", "hi"},
	}
	for _, args := range blockedCases {
		code, stdout, stderr := runShimmedCommand(t, shimmedPath, "dws", nil, args...)
		if code != 126 {
			t.Fatalf("dws %v without auth token: expected exit 126, got %d (stdout=%q stderr=%q)", args, code, stdout, stderr)
		}
		if !strings.Contains(stderr, "BLOCKED") {
			t.Fatalf("dws %v expected BLOCKED stderr message, got %q", args, stderr)
		}
	}
	if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected real dws binary never to be invoked for blocked calls, log exists")
	}

	// 2. Forged / path-traversal tokens must also exit 126.
	for _, badTok := range []string{"1", "forged-token", "../../etc/passwd", strings.Repeat("z", 32)} {
		code, _, stderr := runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + badTok}, "chat", "+messages-send", "--text", "spoof")
		if code != 126 {
			t.Fatalf("expected forged token %q to exit 126, got %d (stderr=%q)", badTok, code, stderr)
		}
	}

	// 3. --dry-run passes through without token.
	code, stdout, stderr := runShimmedCommand(t, shimmedPath, "dws", nil, "chat", "+messages-send", "--dry-run", "--text", "preview")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected --dry-run to pass through, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 4. Read-only commands pass through without token.
	for _, roArgs := range [][]string{
		{"auth", "status", "--readonly"},
		{"chat", "+chat-messages", "--chat-id", "cid_1"},
	} {
		code, stdout, stderr = runShimmedCommand(t, shimmedPath, "dws", nil, roArgs...)
		if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
			t.Fatalf("expected read-only %v to pass through, got code=%d stdout=%q stderr=%q", roArgs, code, stdout, stderr)
		}
	}

	// 5. Valid kernel Outbox one-time token passes through once, strips token before exec, and blocks replay!
	tok, err := mgr.MintOutboxAuthToken()
	if err != nil {
		t.Fatalf("MintOutboxAuthToken: %v", err)
	}
	code, stdout, stderr = runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + tok}, "chat", "+messages-send", "--text", "authorized")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected valid outbox token to pass through, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Replay with the exact same one-time token MUST fail with exit 126!
	code, _, stderr = runShimmedCommand(t, shimmedPath, "dws", []string{config.EnvOutboxAuthToken + "=" + tok}, "chat", "+messages-send", "--text", "replay")
	if code != 126 {
		t.Fatalf("expected replay of consumed one-time token to exit 126, got %d (stderr=%q)", code, stderr)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read invocation log: %v", err)
	}
	if strings.Contains(string(rawLog), tok) {
		t.Fatalf("expected shim to unset %s before exec'ing real binary, log=%q", config.EnvOutboxAuthToken, string(rawLog))
	}
	if !strings.Contains(string(rawLog), "keychain=1") {
		t.Fatalf("expected shim InjectEnv DWS_DISABLE_KEYCHAIN=1 in real binary env, log=%q", string(rawLog))
	}

	// 6. Recursion guard: when real-bin is absent from PATH, shim exits 127 without infinite recursion.
	noRealPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"
	code, _, stderr = runShimmedCommand(t, noRealPath, "dws", nil, "auth", "status")
	if code != 127 || !strings.Contains(stderr, "not found in PATH") {
		t.Fatalf("expected exit 127 when real binary missing, got code=%d stderr=%q", code, stderr)
	}
}

func TestCommandGuardCustomRulesAndDisableOverride(t *testing.T) {
	root := t.TempDir()
	workerBin := filepath.Join(root, "worker-bin")
	tokenDir := filepath.Join(root, "worker-tokens")
	realBin := filepath.Join(root, "real-bin")
	_ = writeFakeRealBinary(t, realBin, "git")

	disabled := false
	mgr, err := NewCommandGuardManager(workerBin, tokenDir, []config.CommandGuardConfig{
		{
			Name:    "dws-chat-write-guard",
			Binary:  "dws",
			Enabled: &disabled,
		},
		{
			Name:          "git-push-guard",
			Binary:        "git",
			BlockedTokens: []string{"push"},
			AllowFlags:    []string{"--dry-run"},
			ExitCode:      126,
			DenyMessage:   "git push requires outbox auth",
		},
	})
	if err != nil {
		t.Fatalf("NewCommandGuardManager: %v", err)
	}
	if err := mgr.EnsureShims(); err != nil {
		t.Fatalf("EnsureShims: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(mgr.WorkerBinDir(), "dws")); !os.IsNotExist(statErr) {
		t.Fatalf("expected disabled dws guard not to emit dws shim")
	}

	shimmedPath := mgr.WorkerBinDir() + string(os.PathListSeparator) + realBin + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"
	code, _, stderr := runShimmedCommand(t, shimmedPath, "git", nil, "push", "origin", "main")
	if code != 126 || !strings.Contains(stderr, "git push requires outbox auth") {
		t.Fatalf("expected custom git push guard exit 126, got code=%d stderr=%q", code, stderr)
	}
	code, stdout, _ := runShimmedCommand(t, shimmedPath, "git", nil, "push", "--dry-run", "origin", "main")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected git push --dry-run to succeed, got code=%d stdout=%q", code, stdout)
	}
	code, stdout, _ = runShimmedCommand(t, shimmedPath, "git", nil, "status")
	if code != 0 || !strings.Contains(stdout, "REAL_OK:") {
		t.Fatalf("expected git status to succeed, got code=%d stdout=%q", code, stdout)
	}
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
	authCtx := WithOutboxCommandAuthorization(context.Background())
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
	budget := NewSubprocessBudget(4, 1)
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

func TestAgentConcurrencyLimiterPerAgentMaxConcurrent(t *testing.T) {
	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"coder":    {MaxConcurrent: 2},
			"reviewer": {}, // falls back to DefaultAgentMaxConcurrent (4)
		},
	}
	lim := NewAgentConcurrencyLimiterFromConfig(cfg)
	if got := lim.LimitFor("coder"); got != 2 {
		t.Fatalf("expected coder limit 2, got %d", got)
	}
	if got := lim.LimitFor("reviewer"); got != config.DefaultAgentMaxConcurrent {
		t.Fatalf("expected reviewer default limit %d, got %d", config.DefaultAgentMaxConcurrent, got)
	}

	ctx := context.Background()
	r1, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	defer r2()

	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := lim.Acquire(shortCtx, "coder"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 3rd coder acquire to block and hit deadline, got %v", err)
	}

	// Unrelated agent "reviewer" must NOT be blocked by "coder" saturation.
	revCtx, revCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer revCancel()
	revRel, err := lim.Acquire(revCtx, "reviewer")
	if err != nil {
		t.Fatalf("expected reviewer acquire to succeed independently, got %v", err)
	}
	revRel()

	// Releasing one coder slot allows the next coder acquire to succeed.
	r1()
	r3, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("expected coder acquire after release to succeed, got %v", err)
	}
	r3()
}

func TestSubprocessBudgetBackgroundPollCapAndCrossProcessFlock(t *testing.T) {
	// Total=6, ReservedInteractive=2 => maxBackground=4 => BackgroundPollLimit = max(1, 4-1) = 3.
	b := NewSubprocessBudget(6, 2)
	if got := b.BackgroundPollLimit(); got != 3 {
		t.Fatalf("expected BackgroundPollLimit=3, got %d", got)
	}
	// Total=2, ReservedInteractive=1 => maxBackground=1 => BackgroundPollLimit = max(1, 1-1) = 1.
	bMin := NewSubprocessBudget(2, 1)
	if got := bMin.BackgroundPollLimit(); got != 1 {
		t.Fatalf("expected BackgroundPollLimit=1 when maxBackground=1, got %d", got)
	}

	ctx := context.Background()
	var pollReleases []func()
	for i := 0; i < 3; i++ {
		rel, err := b.AcquireBackgroundPoll(ctx)
		if err != nil {
			t.Fatalf("AcquireBackgroundPoll %d failed: %v", i, err)
		}
		pollReleases = append(pollReleases, rel)
	}

	// 4th background poller must block even though 1 general background slot + 2 interactive slots remain free!
	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := b.AcquireBackgroundPoll(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 4th background poll to block at cap 3, got %v", err)
	}

	// General background caller (e.g. priority background poll-owner-dm) and interactive callers still get slots!
	availCtx, availCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer availCancel()
	relBg, err := b.Acquire(availCtx, false)
	if err != nil {
		t.Fatalf("expected 1 reserved shared background slot for non-polling caller, got %v", err)
	}
	relInt, err := b.Acquire(availCtx, true)
	if err != nil {
		t.Fatalf("expected interactive slot while background polling saturated, got %v", err)
	}
	relInt()
	relBg()
	for _, r := range pollReleases {
		r()
	}

	// Cross-process flock helper test using a real child process!
	lockPath := filepath.Join(t.TempDir(), "xtwin-budget.lock")
	relLock, err := AcquireCrossProcessLock(ctx, lockPath)
	if err != nil {
		t.Fatalf("AcquireCrossProcessLock: %v", err)
	}

	// Child process must fail to acquire within short timeout while parent holds flock.
	childCmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessLockHelperProcess$")
	childCmd.Env = append(os.Environ(),
		"GO_WANT_XTWIN_LOCK_HELPER=1",
		"XTWIN_TEST_LOCK_PATH="+lockPath,
	)
	if childErr := childCmd.Run(); childErr == nil {
		relLock()
		t.Fatal("expected child process to fail acquiring cross-process lock while parent holds it")
	}

	// Release parent lock; now child process acquires it cleanly!
	relLock()
	childCmd2 := exec.Command(os.Args[0], "-test.run=^TestCrossProcessLockHelperProcess$")
	childCmd2.Env = append(os.Environ(),
		"GO_WANT_XTWIN_LOCK_HELPER=1",
		"XTWIN_TEST_LOCK_PATH="+lockPath,
	)
	if childErr := childCmd2.Run(); childErr != nil {
		t.Fatalf("expected child process to acquire lock after parent release, got %v", childErr)
	}

	// Also verify CrossProcessSlot pool under concurrency.
	slotDir := filepath.Join(t.TempDir(), "slots")
	var (
		wg      sync.WaitGroup
		inSlots atomic.Int32
		maxSeen atomic.Int32
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, slotErr := AcquireCrossProcessSlot(ctx, slotDir, "cli", 2)
			if slotErr != nil {
				t.Errorf("AcquireCrossProcessSlot: %v", slotErr)
				return
			}
			cur := inSlots.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			inSlots.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if maxSeen.Load() > 2 {
		t.Fatalf("expected at most 2 concurrent cross-process slots, saw %d", maxSeen.Load())
	}
}

func TestCrossProcessLockHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_XTWIN_LOCK_HELPER") != "1" {
		return
	}
	lockPath := os.Getenv("XTWIN_TEST_LOCK_PATH")
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	rel, err := AcquireCrossProcessLock(ctx, lockPath)
	if err != nil {
		os.Exit(2)
	}
	rel()
	os.Exit(0)
}

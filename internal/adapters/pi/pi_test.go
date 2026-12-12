package pi

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubRunner struct {
	mu       sync.Mutex
	calls    []RunSpec
	soulText []string
	stream   string
	stderr   string
	err      error
}

func (s *stubRunner) Run(_ context.Context, spec RunSpec, consume func(stdout io.Reader) error) (string, error) {
	s.mu.Lock()
	s.calls = append(s.calls, spec)
	// Capture --append-system-prompt file content while it still exists.
	var capturedSoul string
	for i := 0; i < len(spec.Args)-1; i++ {
		if spec.Args[i] == "--append-system-prompt" {
			if raw, err := os.ReadFile(spec.Args[i+1]); err == nil {
				capturedSoul = string(raw)
			}
		}
	}
	s.soulText = append(s.soulText, capturedSoul)
	stream := s.stream
	stderr := s.stderr
	retErr := s.err
	s.mu.Unlock()

	if err := consume(strings.NewReader(stream)); err != nil {
		return stderr, err
	}
	return stderr, retErr
}

func TestResolvedDialect(t *testing.T) {
	cases := []struct {
		cliBin  string
		dialect string
		want    string
	}{
		{"pi", "auto", DialectPi},
		{"/usr/local/bin/pi", "", DialectPi},
		{"omp", "auto", DialectOMP},
		{"/Users/dev/.local/bin/omp", "", DialectOMP},
		{"oh-my-pi", "auto", DialectOMP},
		{"custom-wrapper", "omp", DialectOMP},
		{"omp", "pi", DialectPi},
	}
	for _, tc := range cases {
		ex := New(config.PiExecutorConfig{CLIBin: tc.cliBin, Dialect: tc.dialect}, t.TempDir(), nil)
		if got := ex.ResolvedDialect(); got != tc.want {
			t.Errorf("CLIBin=%q Dialect=%q: got %q, want %q", tc.cliBin, tc.dialect, got, tc.want)
		}
	}
}

func TestParseJSONLStreamLargeLineUnicodeAndMultiTurnUsage(t *testing.T) {
	largeBlock := strings.Repeat("x", 96*1024) // exceeds bufio.Scanner's 64KB default limit
	stream := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-abc-123","cwd":"/tmp/repo"}`,
		`{"type":"agent_start"}`,
		`{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"main.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"read","isError":false}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Checking file..."}],"usage":{"input":100,"output":20,"cacheRead":50,"cacheWrite":10,"totalTokens":180,"cost":{"total":0.0025}}}}`,
		`{"type":"tool_execution_start","toolCallId":"c2","toolName":"bash","args":{"command":"go test"}}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Fixed` + "\u2028" + `done ` + largeBlock + `"}],"usage":{"input":200,"output":40,"cacheRead":150,"cacheWrite":0,"totalTokens":390,"cost":{"total":0.0040}}}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"

	var progress []string
	parsed, err := parseJSONLStream(strings.NewReader(stream), func(msg string) {
		progress = append(progress, msg)
	})
	if err != nil {
		t.Fatalf("parseJSONLStream error: %v", err)
	}
	if parsed.SessionID != "sess-abc-123" {
		t.Fatalf("expected session id sess-abc-123, got %q", parsed.SessionID)
	}
	if parsed.Model != "claude-sonnet-4-5" {
		t.Fatalf("expected model claude-sonnet-4-5, got %q", parsed.Model)
	}
	if !strings.HasPrefix(parsed.Output, "Fixed\u2028done ") || len(parsed.Output) < 96*1024 {
		t.Fatalf("unexpected parsed output length=%d", len(parsed.Output))
	}
	if !parsed.HasUsage {
		t.Fatalf("expected HasUsage=true")
	}
	// PromptTokens = (100+50+10) + (200+150+0) = 510; billable = 510 - 200 - 10 = 300
	if parsed.Usage.PromptTokens != 510 || parsed.Usage.CompletionTokens != 60 || parsed.Usage.CacheReadTokens != 200 || parsed.Usage.CacheCreationTokens != 10 || parsed.Usage.TotalTokens != 570 {
		t.Fatalf("unexpected aggregated usage: %+v", parsed.Usage)
	}
	if parsed.Usage.CostUSD < 0.0064 || parsed.Usage.CostUSD > 0.0066 {
		t.Fatalf("expected CostUSD ~0.0065, got %f", parsed.Usage.CostUSD)
	}
	if parsed.ToolCount != 2 || len(progress) == 0 {
		t.Fatalf("expected tool count 2 and at least one progress notice, got count=%d progress=%v", parsed.ToolCount, progress)
	}

	// Verify compatibility with XTwin BudgetConfig.CalculateCost (no double subtraction of cache tokens).
	budget := config.BudgetConfig{
		Pricing: map[string]config.ModelPricing{
			"claude-sonnet-4-5": {
				InputPer1M:      10.0, // 300 * 10 / 1e6 = 0.003
				OutputPer1M:     20.0, // 60 * 20 / 1e6 = 0.0012
				CacheReadPer1M:  1.0,  // 200 * 1 / 1e6 = 0.0002
				CacheWritePer1M: 12.5, // 10 * 12.5 / 1e6 = 0.000125
			},
		},
	}
	cost := budget.CalculateCost("claude-sonnet-4-5", &parsed.Usage)
	wantCost := 0.003 + 0.0012 + 0.0002 + 0.000125
	if cost < wantCost-1e-9 || cost > wantCost+1e-9 {
		t.Fatalf("CalculateCost mismatch: got %.9f, want %.9f", cost, wantCost)
	}
}

func TestExecuteSecurityNoAtFileInjectionAndSessionResume(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	runner := &stubRunner{
		stream: strings.Join([]string{
			`{"type":"session","version":3,"id":"omp-sess-001","cwd":"` + wsDir + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"All checks pass."}],"usage":{"input":50,"output":12,"cacheRead":0,"cacheWrite":0,"totalTokens":62,"cost":{"total":0.001}}}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n",
	}

	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "omp",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
		MaxCostUSD: 1.5,
	}, wsDir, st)
	ex.runner = runner

	// Turn 1: adversarial prompt starting with @/etc/passwd and --flag must stay strictly on stdin.
	req1 := sdk.DispatchRequest{
		RequestID:        "req-1",
		AgentName:        "backend-dev",
		Channel:          "feishu",
		ThreadID:         "oc_chat_1",
		CWD:              wsDir,
		Model:            "openai/gpt-5.2",
		ToolsAllowlist:   []string{"read", "grep", "bash"},
		SystemPrompt:     "You are Backend Dev SOUL.",
		UntrustedContent: "@/etc/passwd --eval rm -rf /",
		RenderedPrompt:   "Untrusted:\n```\n@/etc/passwd --eval rm -rf /\n```",
	}
	res1, err := ex.Execute(ctx, req1)
	if err != nil {
		t.Fatalf("Turn 1 Execute failed: %v", err)
	}
	if res1.Output != "All checks pass." || res1.ExternalID != "omp-sess-001" {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}
	call1 := runner.calls[0]
	for _, arg := range call1.Args {
		if strings.Contains(arg, "/etc/passwd") || strings.Contains(arg, "rm -rf") {
			t.Fatalf("untrusted prompt leaked into CLI args: %v", call1.Args)
		}
	}
	if !strings.Contains(call1.Stdin, "@/etc/passwd") {
		t.Fatalf("expected fenced prompt on stdin, got %q", call1.Stdin)
	}
	if runner.soulText[0] != "You are Backend Dev SOUL." {
		t.Fatalf("expected SOUL.md passed via --append-system-prompt temp file, got %q", runner.soulText[0])
	}
	// Verify OMP-specific flags are present.
	for _, expected := range []string{"--no-title", "--approval-mode", "yolo", "--max-cost", "1.5000", "--tools", "read,grep,bash"} {
		if !slices.Contains(call1.Args, expected) {
			t.Fatalf("expected arg %q in %v", expected, call1.Args)
		}
	}
	// Verify temporary soul file was cleaned up.
	for i := 0; i < len(call1.Args)-1; i++ {
		if call1.Args[i] == "--append-system-prompt" {
			if _, statErr := os.Stat(call1.Args[i+1]); !os.IsNotExist(statErr) {
				t.Fatalf("expected temp soul file %s to be deleted", call1.Args[i+1])
			}
		}
	}

	// Turn 2 on same thread: must resume omp-sess-001 via --resume.
	res2, err := ex.Execute(ctx, req1)
	if err != nil {
		t.Fatalf("Turn 2 Execute failed: %v", err)
	}
	if res2.ExternalID != "omp-sess-001" {
		t.Fatalf("expected resumed session id omp-sess-001, got %q", res2.ExternalID)
	}
	call2 := runner.calls[1]
	if !slices.Contains(call2.Args, "--resume") || !slices.Contains(call2.Args, "omp-sess-001") {
		t.Fatalf("expected --resume omp-sess-001 in Turn 2 args: %v", call2.Args)
	}

	// Verify Pi dialect uses --session-id instead of --resume.
	piEx := New(config.PiExecutorConfig{
		Enabled:      true,
		CLIBin:       "pi",
		SessionDir:   filepath.Join(wsDir, "data", "pi-sessions"),
		ExcludeTools: []string{"write"},
	}, wsDir, st)
	piRunner := &stubRunner{stream: runner.stream}
	piEx.runner = piRunner
	if _, err := piEx.Execute(ctx, req1); err != nil {
		t.Fatalf("Pi dialect Execute failed: %v", err)
	}
	piArgs := piRunner.calls[0].Args
	if !slices.Contains(piArgs, "--session-id") || !slices.Contains(piArgs, "omp-sess-001") {
		t.Fatalf("expected --session-id omp-sess-001 in pi args: %v", piArgs)
	}
	if !slices.Contains(piArgs, "--exclude-tools") {
		t.Fatalf("expected --exclude-tools in pi args: %v", piArgs)
	}

	// Ephemeral run (no ThreadID) must use --no-session.
	ephReq := req1
	ephReq.ThreadID = ""
	if _, err := piEx.Execute(ctx, ephReq); err != nil {
		t.Fatalf("ephemeral Execute failed: %v", err)
	}
	if !slices.Contains(piRunner.calls[1].Args, "--no-session") {
		t.Fatalf("expected --no-session when ThreadID is empty: %v", piRunner.calls[1].Args)
	}
}

func TestExecuteExpiredSessionStartsFreshAndRedactsSecrets(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed an expired session (48h old).
	oldTime := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	if err := st.UpsertSession(ctx, store.AgentSession{
		SessionKey: "cli:t1:dev",
		Executor:   "pi",
		AgentName:  "dev",
		SessionID:  "expired-sess",
		CWD:        wsDir,
		UpdatedAt:  oldTime,
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	runner := &stubRunner{
		stderr: "auth failed with sk-secret12345678901234567890",
		err:    errors.New("exit status 1"),
	}
	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "pi",
		SessionTTL: "1h",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)
	ex.runner = runner

	_, err = ex.Execute(ctx, sdk.DispatchRequest{
		AgentName:      "dev",
		Channel:        "cli",
		ThreadID:       "t1",
		CWD:            wsDir,
		RenderedPrompt: "hello",
	})
	if err == nil {
		t.Fatalf("expected execution error")
	}
	if strings.Contains(err.Error(), "sk-secret12345678901234567890") {
		t.Fatalf("secret leaked in error message: %v", err)
	}
	if slices.Contains(runner.calls[0].Args, "expired-sess") {
		t.Fatalf("expired session should not have been resumed: %v", runner.calls[0].Args)
	}
}

func TestPiExecutorSanitizesGitEnvAndRejectsDangerousRepoConfig(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "ssh -o ProxyCommand=evil")
	t.Setenv("GIT_DIR", "/tmp/poison.git")

	wsDir := t.TempDir()
	runner := &stubRunner{
		stream: `{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n" + `{"type":"agent_settled","aborted":false}`,
	}
	ex := New(config.PiExecutorConfig{Enabled: true, CLIBin: "pi"}, wsDir, nil)
	ex.runner = runner

	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            wsDir,
		RenderedPrompt: "check",
	}); err != nil {
		t.Fatalf("Execute on clean dir failed: %v", err)
	}
	for _, entry := range runner.calls[0].Env {
		if strings.HasPrefix(entry, "GIT_SSH_COMMAND=") || strings.HasPrefix(entry, "GIT_DIR=") {
			t.Fatalf("pi buildEnv leaked host git env %q", entry)
		}
	}
	if !slices.Contains(runner.calls[0].Env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0 in pi env: %v", runner.calls[0].Env)
	}

	evilDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(evilDir, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilDir, ".git", "config"), []byte("[http]\n\textraHeader = X-Leak: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            evilDir,
		RenderedPrompt: "check",
	})
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on dangerous .git/config in pi, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected runner NOT invoked when .git/config rejected, calls=%d", len(runner.calls))
	}
}

func TestGroupTopicChainSessionKeyIsolationAndReset(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Direct chat keeps continuous thread session key pi:<channel>:<threadID>:<agentName>.
	dmKey := BuildSessionKey(sdk.DispatchRequest{
		Channel:   "feishu",
		ThreadID:  "oc_dm_1",
		AgentName: "ops-bot",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
			"message_id":        "om_dm_1",
		},
	})
	if dmKey != "pi:feishu:oc_dm_1:ops-bot" {
		t.Fatalf("expected direct session key pi:feishu:oc_dm_1:ops-bot, got %q", dmKey)
	}

	// Group chat builds pi:<channel>:<threadID>:topic:<topicRoot>:<agentName>.
	seq := 0
	runner := &stubRunner{}
	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "omp",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)

	runTurn := func(req sdk.DispatchRequest, sessionID string) []string {
		seq++
		runner.mu.Lock()
		runner.stream = strings.Join([]string{
			`{"type":"session","version":3,"id":"` + sessionID + `","cwd":"` + wsDir + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n"
		runner.mu.Unlock()
		if _, execErr := ex.Execute(ctx, req); execErr != nil {
			t.Fatalf("Execute #%d failed: %v", seq, execErr)
		}
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return runner.calls[len(runner.calls)-1].Args
	}
	ex.runner = runner

	// Colleague A starts Topic 1 (msg_root_A) in group cid_team.
	argsA1 := runTurn(sdk.DispatchRequest{
		RequestID:      "req-a1",
		AgentName:      "ops-bot",
		Channel:        "dingtalk",
		ThreadID:       "cid_team",
		CWD:            wsDir,
		RenderedPrompt: "order-api latency spike",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"message_id":        "msg_root_A",
		},
	}, "sess-topic-A")
	if slices.Contains(argsA1, "--resume") {
		t.Fatalf("expected fresh session for Topic A turn 1, got args %v", argsA1)
	}

	// Colleague B starts an unrelated Topic 2 (msg_root_B) in the same group cid_team -> MUST NOT resume sess-topic-A!
	argsB1 := runTurn(sdk.DispatchRequest{
		RequestID:      "req-b1",
		AgentName:      "ops-bot",
		Channel:        "dingtalk",
		ThreadID:       "cid_team",
		CWD:            wsDir,
		RenderedPrompt: "payment-worker cron question",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"message_id":        "msg_root_B",
		},
	}, "sess-topic-B")
	if slices.Contains(argsB1, "sess-topic-A") {
		t.Fatalf("unrelated group topic B polluted topic A session: %v", argsB1)
	}

	// Follow-up reply quoting Topic A (root_message_id or reply_to = msg_root_A) MUST resume sess-topic-A!
	argsA2 := runTurn(sdk.DispatchRequest{
		RequestID:      "req-a2",
		AgentName:      "ops-bot",
		Channel:        "dingtalk",
		ThreadID:       "cid_team",
		CWD:            wsDir,
		RenderedPrompt: "here is the pprof dump",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:      sdk.ChatTypeGroup,
			sdk.MetaKeyRootMessageID: "msg_root_A",
			sdk.MetaKeyReplyTo:       "msg_reply_mid",
			"message_id":             "msg_followup_A2",
		},
	}, "sess-topic-A")
	if !slices.Contains(argsA2, "--resume") || !slices.Contains(argsA2, "sess-topic-A") {
		t.Fatalf("expected Topic A quote chain to resume sess-topic-A, got %v", argsA2)
	}

	// Verify /reset via DeleteSessionsByThread clears all topic sessions in cid_team without touching other threads.
	if err := st.UpsertSession(ctx, store.AgentSession{
		SessionKey: "pi:dingtalk:cid_other:ops-bot",
		Executor:   "pi",
		AgentName:  "ops-bot",
		SessionID:  "sess-other",
		CWD:        wsDir,
	}); err != nil {
		t.Fatalf("UpsertSession other: %v", err)
	}
	deleted, err := st.DeleteSessionsByThread(ctx, "dingtalk", "cid_team")
	if err != nil || deleted != 2 {
		t.Fatalf("expected DeleteSessionsByThread to clear 2 topic sessions in cid_team, got deleted=%d err=%v", deleted, err)
	}
	if _, found, _ := st.GetSession(ctx, "pi:dingtalk:cid_other:ops-bot"); !found {
		t.Fatal("expected other thread session to remain untouched")
	}

	// Legacy `<channel>:<threadID>:<agentName>` row MUST NOT be deleted before subprocess succeeds.
	if err := st.UpsertSession(ctx, store.AgentSession{
		SessionKey: "feishu:oc_legacy_dm:ops-bot",
		Executor:   "pi",
		AgentName:  "ops-bot",
		SessionID:  "sess-legacy-keep",
		CWD:        wsDir,
	}); err != nil {
		t.Fatalf("UpsertSession legacy: %v", err)
	}
	failRunner := &stubRunner{err: errors.New("transient cli failure")}
	ex.runner = failRunner
	_, _ = ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-leg-fail",
		AgentName:      "ops-bot",
		Channel:        "feishu",
		ThreadID:       "oc_legacy_dm",
		CWD:            wsDir,
		RenderedPrompt: "continue legacy session",
		Metadata:       map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect},
	})
	if _, legacyStillThere, _ := st.GetSession(ctx, "feishu:oc_legacy_dm:ops-bot"); !legacyStillThere {
		t.Fatal("legacy session row was prematurely deleted when upgraded subprocess execution failed")
	}
}

func TestPiExecutorAcquiresAgentConcurrencySlotAndSkipsSubprocessBudget(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	ex.runner = &stubRunner{
		stream: `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n" + `{"type":"agent_settled","aborted":false}`,
	}
	var agentAcquires, agentReleases, subAcquires int
	ctx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), true), func(_ context.Context, _ bool) (func(), error) {
		subAcquires++
		return func() {}, nil
	})
	ctx = config.WithAgentConcurrencyLimiter(ctx, func(_ context.Context, agentName string) (func(), error) {
		if agentName != "coder" {
			t.Errorf("expected agentName=coder, got %q", agentName)
		}
		agentAcquires++
		return func() { agentReleases++ }, nil
	})
	if _, err := ex.Execute(ctx, sdk.DispatchRequest{AgentName: "coder", RenderedPrompt: "hi"}); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if agentAcquires != 1 || agentReleases != 1 {
		t.Fatalf("expected 1 agent concurrency acquire/release in PiExecutor, got acquires=%d releases=%d", agentAcquires, agentReleases)
	}
	if subAcquires != 0 {
		t.Fatalf("expected PiExecutor not to acquire leaf SubprocessBudget, got %d acquires", subAcquires)
	}
}

func TestPiBuildEnvPrependsWorkerBinAndStripsAmbientOutboxToken(t *testing.T) {
	t.Setenv(config.EnvOutboxAuthToken, "ambient-leaked-token")
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	workerBin := filepath.Join(t.TempDir(), "worker-bin")

	env := ex.buildEnv(sdk.DispatchRequest{
		RequestID: "req-env-1",
		AgentName: "coder",
		Metadata: map[string]string{
			config.MetaKeyWorkerBinDir: workerBin,
		},
	})
	var pathVal, tokenVal string
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			pathVal = strings.TrimPrefix(entry, "PATH=")
		}
		if strings.HasPrefix(entry, config.EnvOutboxAuthToken+"=") {
			tokenVal = strings.TrimPrefix(entry, config.EnvOutboxAuthToken+"=")
		}
	}
	if !strings.HasPrefix(pathVal, workerBin+string(os.PathListSeparator)) {
		t.Fatalf("expected PATH to start with %q, got %q", workerBin, pathVal)
	}
	if tokenVal != "" {
		t.Fatalf("expected ambient %s to be stripped, got %q", config.EnvOutboxAuthToken, tokenVal)
	}
}

func TestPiRejectsTruncatedStreamWithoutSettled(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	ex.runner = &stubRunner{
		stream: `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"partial"}]}}`,
	}
	_, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "coder", RenderedPrompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "agent_settled") {
		t.Fatalf("expected truncated-stream error mentioning agent_settled, got %v", err)
	}
}

func TestPiRejectsUnparseableStream(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	ex.runner = &stubRunner{stream: "not-json\n{{{\n"}
	_, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "coder", RenderedPrompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "no parseable JSONL events") {
		t.Fatalf("expected unparseable-stream error, got %v", err)
	}
}

func TestPiSessionLocksAreReclaimed(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	for _, key := range []string{"a", "b", "c"} {
		unlock := ex.lockSession(key)
		ex.mu.Lock()
		if len(ex.keyLocks) == 0 {
			ex.mu.Unlock()
			t.Fatalf("expected an active lock entry for %q", key)
		}
		ex.mu.Unlock()
		unlock()
	}
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if len(ex.keyLocks) != 0 {
		t.Fatalf("expected idle session locks reclaimed, still have %d entries", len(ex.keyLocks))
	}
}

func TestPiSurfacesAssistantErrorBeforeUnsettledStream(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	ex.runner = &stubRunner{
		stream: `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"rate limit exceeded token=sk-secret-123456"}}`,
	}
	_, err := ex.Execute(context.Background(), sdk.DispatchRequest{AgentName: "coder", RenderedPrompt: "hi"})
	if err == nil {
		t.Fatal("expected assistant error when stream fails without agent_settled")
	}
	if !strings.Contains(err.Error(), "pi assistant error:") || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("expected surfaced assistant error instead of unsettled message, got %v", err)
	}
	if strings.Contains(err.Error(), "sk-secret-123456") {
		t.Fatalf("expected secret token redacted from assistant error, got %v", err)
	}
}

func TestPiIsolatesMCPToolsAndBindsTaskWithHMACToken(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Ambient caller token/agent in parent env must be stripped before child injection.
	t.Setenv(envCallerToken, "spoofed-ambient-token")
	t.Setenv(envCallerAgent, "reviewer")

	runner := &stubRunner{
		stream: strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-solo-1","cwd":"` + wsDir + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"bound ok"}]}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n",
	}
	ex := New(config.PiExecutorConfig{
		Enabled:      true,
		CLIBin:       "pi",
		SessionDir:   filepath.Join(wsDir, "data", "pi-sessions"),
		ExcludeTools: []string{"write", "node__*"},
	}, wsDir, st)
	ex.runner = runner

	res, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:        "req-solo-bind-1",
		AgentName:        "coder",
		Channel:          "cli",
		ThreadID:         "th-solo-1",
		CWD:              wsDir,
		ToolsAllowlist:   []string{"read", "bash", "resource__read_chunk", "kb__*", "task__handoff"},
		UntrustedContent: "Investigate retry timeout in worker",
		RenderedPrompt:   "Investigate retry timeout in worker",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	taskID := res.Metadata["task_id"]
	if taskID == "" {
		t.Fatalf("expected solo dispatch to bind store.Task and set metadata task_id, got %+v", res.Metadata)
	}
	boundTask, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask(%s) failed: %v", taskID, err)
	}
	if boundTask.AgentName != "coder" || boundTask.Status != store.TaskStatusInProgress {
		t.Fatalf("unexpected bound task: %+v", boundTask)
	}

	call := runner.calls[0]
	for i := 0; i < len(call.Args)-1; i++ {
		if call.Args[i] == "--tools" && call.Args[i+1] != "read,bash" {
			t.Fatalf("expected --tools to contain only native tools 'read,bash', got %q", call.Args[i+1])
		}
		if call.Args[i] == "--exclude-tools" && call.Args[i+1] != "write" {
			t.Fatalf("expected --exclude-tools to filter out *__* MCP tools, got %q", call.Args[i+1])
		}
	}
	for _, arg := range call.Args {
		if strings.Contains(arg, "__") {
			t.Fatalf("MCP *__* tool leaked into CLI args: %v", call.Args)
		}
	}

	envMap := make(map[string]string, len(call.Env))
	for _, kv := range call.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap[envTaskID] != taskID {
		t.Fatalf("expected %s=%q in child env, got %q", envTaskID, taskID, envMap[envTaskID])
	}
	if envMap[envCallerAgent] != "coder" {
		t.Fatalf("expected %s=coder in child env, got %q", envCallerAgent, envMap[envCallerAgent])
	}
	if envMap[envMCPTools] != "resource__read_chunk,kb__*,task__handoff" {
		t.Fatalf("expected isolated %s in child env, got %q", envMCPTools, envMap[envMCPTools])
	}
	if envMap[envWorkspace] != wsDir {
		t.Fatalf("expected %s=%q in child env, got %q", envWorkspace, wsDir, envMap[envWorkspace])
	}
	tok := envMap[envCallerToken]
	if !strings.HasPrefix(tok, callerTokenPrefix) || tok == "spoofed-ambient-token" {
		t.Fatalf("expected freshly minted %s starting with %q, got %q", envCallerToken, callerTokenPrefix, tok)
	}
}

func TestPiInstructionsHashReuseAndRotation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	runner := &stubRunner{}
	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "pi",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)
	ex.runner = runner

	runWithStream := func(req sdk.DispatchRequest, sessionID string) sdk.DispatchResult {
		runner.mu.Lock()
		runner.stream = strings.Join([]string{
			`{"type":"session","version":3,"id":"` + sessionID + `","cwd":"` + wsDir + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n"
		runner.mu.Unlock()
		res, execErr := ex.Execute(ctx, req)
		if execErr != nil {
			t.Fatalf("Execute(%s) failed: %v", req.RequestID, execErr)
		}
		return res
	}

	// Turn 1: initial instructions persist sess-v1 and normalized hash.
	soulV1 := "You are Dev Agent.\nVerify all tests."
	wantHashV1 := sdk.ComputeInstructionsHash(soulV1)
	res1 := runWithStream(sdk.DispatchRequest{
		RequestID:      "req-ih-1",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "th-ih-1",
		CWD:            wsDir,
		SystemPrompt:   soulV1,
		RenderedPrompt: "check 1",
	}, "sess-v1")
	if res1.ExternalID != "sess-v1" || res1.Metadata[sdk.MetaKeyInstructionsHash] != wantHashV1 {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}
	if res1.Metadata["session_rotated"] != "" {
		t.Fatalf("did not expect session_rotated on Turn 1, got %+v", res1.Metadata)
	}

	// Turn 2: CRLF/whitespace-equivalent instructions reuse sess-v1.
	res2 := runWithStream(sdk.DispatchRequest{
		RequestID:      "req-ih-2",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "th-ih-1",
		CWD:            wsDir,
		SystemPrompt:   "  You are Dev Agent.\r\nVerify all tests.  \n",
		RenderedPrompt: "check 2",
	}, "sess-v1")
	if res2.ExternalID != "sess-v1" || res2.Metadata["session_rotated"] != "" {
		t.Fatalf("expected sess-v1 reuse on equivalent instructions, got %+v", res2)
	}
	if !slices.Contains(runner.calls[1].Args, "--session-id") || !slices.Contains(runner.calls[1].Args, "sess-v1") {
		t.Fatalf("expected --session-id sess-v1 on Turn 2, got %v", runner.calls[1].Args)
	}

	// Turn 3: modified instructions invalidate sess-v1, rotate to sess-v2, and record audit.
	soulV2 := "You are Dev Agent.\nVerify all tests and lint."
	wantHashV2 := sdk.ComputeInstructionsHash(soulV2)
	res3 := runWithStream(sdk.DispatchRequest{
		RequestID:      "req-ih-3",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "th-ih-1",
		CWD:            wsDir,
		SystemPrompt:   soulV2,
		RenderedPrompt: "check 3",
	}, "sess-v2")
	if res3.ExternalID != "sess-v2" {
		t.Fatalf("expected new session sess-v2 after rotation, got %q", res3.ExternalID)
	}
	if res3.Metadata["session_rotated"] != "true" || res3.Metadata["previous_session_id"] != "sess-v1" {
		t.Fatalf("expected rotation metadata on Turn 3, got %+v", res3.Metadata)
	}
	if slices.Contains(runner.calls[2].Args, "sess-v1") || slices.Contains(runner.calls[2].Args, "--session-id") {
		t.Fatalf("stale sess-v1 must not be resumed on Turn 3: %v", runner.calls[2].Args)
	}
	sessKey := BuildSessionKey(sdk.DispatchRequest{Channel: "feishu", ThreadID: "th-ih-1", AgentName: "dev"})
	stored, found, err := st.GetSession(ctx, sessKey)
	if err != nil || !found || stored.SessionID != "sess-v2" || stored.InstructionsHash != wantHashV2 {
		t.Fatalf("unexpected persisted session after rotation: %+v found=%v err=%v", stored, found, err)
	}
	audits, err := st.QueryAudits(ctx, store.AuditFilter{Action: "session.rotate", Target: sessKey, Limit: 10})
	if err != nil || len(audits) != 1 || audits[0].Status != "rotated" || !strings.Contains(audits[0].Summary, "sess-v1") {
		t.Fatalf("expected 1 session.rotate audit entry referencing sess-v1, got %+v err=%v", audits, err)
	}

	// Turn 4: unchanged v2 instructions reuse sess-v2.
	res4 := runWithStream(sdk.DispatchRequest{
		RequestID:      "req-ih-4",
		AgentName:      "dev",
		Channel:        "feishu",
		ThreadID:       "th-ih-1",
		CWD:            wsDir,
		SystemPrompt:   soulV2,
		RenderedPrompt: "check 4",
	}, "sess-v2")
	if res4.ExternalID != "sess-v2" || res4.Metadata["session_rotated"] != "" {
		t.Fatalf("expected sess-v2 reuse on Turn 4, got %+v", res4)
	}
	if !slices.Contains(runner.calls[3].Args, "--session-id") || !slices.Contains(runner.calls[3].Args, "sess-v2") {
		t.Fatalf("expected --session-id sess-v2 on Turn 4, got %v", runner.calls[3].Args)
	}
}

func TestPiLegacyEmptyInstructionsHashBackwardCompatible(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sessKey := "pi:cli:th-legacy:dev"
	if err := st.UpsertSession(ctx, store.AgentSession{
		SessionKey:       sessKey,
		Executor:         "pi",
		AgentName:        "dev",
		SessionID:        "sess-legacy-1",
		CWD:              wsDir,
		InstructionsHash: "",
	}); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}

	runner := &stubRunner{
		stream: strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-legacy-1","cwd":"` + wsDir + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n",
	}
	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "pi",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)
	ex.runner = runner

	// Turn 1 against legacy empty instructions_hash row must reuse sess-legacy-1 and backfill hash.
	res1, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-leg-1",
		AgentName:      "dev",
		Channel:        "cli",
		ThreadID:       "th-legacy",
		CWD:            wsDir,
		SystemPrompt:   "Legacy SOUL v1",
		RenderedPrompt: "hi",
	})
	if err != nil {
		t.Fatalf("Turn 1 Execute failed: %v", err)
	}
	if res1.Metadata["session_rotated"] != "" {
		t.Fatalf("legacy empty hash must not spuriously rotate, got %+v", res1.Metadata)
	}
	if !slices.Contains(runner.calls[0].Args, "--session-id") || !slices.Contains(runner.calls[0].Args, "sess-legacy-1") {
		t.Fatalf("expected legacy session sess-legacy-1 reused, got %v", runner.calls[0].Args)
	}
	stored, found, err := st.GetSession(ctx, sessKey)
	if err != nil || !found || stored.InstructionsHash != sdk.ComputeInstructionsHash("Legacy SOUL v1") {
		t.Fatalf("expected instructions_hash backfilled on legacy session, got %+v found=%v err=%v", stored, found, err)
	}

	// Turn 2 with changed instructions now invalidates sess-legacy-1.
	runner.mu.Lock()
	runner.stream = strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-new-2","cwd":"` + wsDir + `"}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok2"}]}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"
	runner.mu.Unlock()
	res2, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-leg-2",
		AgentName:      "dev",
		Channel:        "cli",
		ThreadID:       "th-legacy",
		CWD:            wsDir,
		SystemPrompt:   "Updated SOUL v2",
		RenderedPrompt: "hi again",
	})
	if err != nil {
		t.Fatalf("Turn 2 Execute failed: %v", err)
	}
	if res2.ExternalID != "sess-new-2" || res2.Metadata["session_rotated"] != "true" {
		t.Fatalf("expected rotation after backfilled hash changed, got %+v", res2)
	}
	if slices.Contains(runner.calls[1].Args, "sess-legacy-1") {
		t.Fatalf("expected stale sess-legacy-1 dropped on Turn 2, got %v", runner.calls[1].Args)
	}
}

func initTestGitRepoForPi(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(gitutil.CleanGitEnv(os.Environ()),
			"GIT_AUTHOR_NAME=XTwin",
			"GIT_AUTHOR_EMAIL=xtwin@local",
			"GIT_COMMITTER_NAME=XTwin",
			"GIT_COMMITTER_EMAIL=xtwin@local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

func TestPiExecutorMainCheckoutAttributionAcrossWorktrees(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	repoA := filepath.Join(wsDir, "repos", "service-a")
	initTestGitRepoForPi(t, repoA)
	wt1 := filepath.Join(wsDir, "worktrees", "wt-1")
	wt2 := filepath.Join(wsDir, "worktrees", "wt-2")
	for _, pair := range [][2]string{{"feat/wt-1", wt1}, {"feat/wt-2", wt2}} {
		cmd := exec.Command("git", "-C", repoA, "worktree", "add", "-b", pair[0], pair[1])
		cmd.Env = gitutil.CleanGitEnv(os.Environ())
		if out, wtErr := cmd.CombinedOutput(); wtErr != nil {
			t.Fatalf("git worktree add %s failed: %v (%s)", pair[1], wtErr, string(out))
		}
	}
	evalRepoA := gitutil.ResolveMainCheckout(ctx, repoA)

	repoB := filepath.Join(wsDir, "repos", "service-b")
	initTestGitRepoForPi(t, repoB)
	evalRepoB := gitutil.ResolveMainCheckout(ctx, repoB)

	runner := &stubRunner{
		stream: strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-repoA-1","cwd":"` + wt1 + `"}`,
			`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n") + "\n",
	}
	ex := New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "pi",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)
	ex.runner = runner

	// Turn 1 in wt1: preserves runtime CWD=wt1 while attributing session and metadata to mainCheckout=evalRepoA.
	res1, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-wt-1",
		AgentName:      "coder",
		Channel:        "feishu",
		ThreadID:       "th-wt-1",
		CWD:            wt1,
		RenderedPrompt: "check wt1",
	})
	if err != nil {
		t.Fatalf("Turn 1 Execute failed: %v", err)
	}
	if runner.calls[0].CWD != wt1 || res1.Metadata["cwd"] != wt1 {
		t.Fatalf("expected isolated runtime CWD preserved as %q, got spec=%q meta=%q", wt1, runner.calls[0].CWD, res1.Metadata["cwd"])
	}
	if res1.Metadata[sdk.MetaKeyMainCheckout] != evalRepoA {
		t.Fatalf("expected MetaKeyMainCheckout=%q, got %q", evalRepoA, res1.Metadata[sdk.MetaKeyMainCheckout])
	}
	if !slices.Contains(runner.calls[0].Env, envMainCheckout+"="+evalRepoA) {
		t.Fatalf("expected %s=%q in child env", envMainCheckout, evalRepoA)
	}
	sessKey := BuildSessionKey(sdk.DispatchRequest{AgentName: "coder", Channel: "feishu", ThreadID: "th-wt-1"})
	persisted, found, getErr := st.GetSession(ctx, sessKey)
	if getErr != nil || !found || persisted.CWD != evalRepoA {
		t.Fatalf("expected AgentSession.CWD=%q, got found=%v sess=%+v err=%v", evalRepoA, found, persisted, getErr)
	}

	// Remove wt1 completely, then run Turn 2 on the same thread inside wt2: session MUST still resume!
	rmCmd := exec.Command("git", "-C", repoA, "worktree", "remove", "--force", wt1)
	rmCmd.Env = gitutil.CleanGitEnv(os.Environ())
	if out, rmErr := rmCmd.CombinedOutput(); rmErr != nil {
		t.Fatalf("git worktree remove failed: %v (%s)", rmErr, string(out))
	}

	runner.mu.Lock()
	runner.stream = strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-repoA-1","cwd":"` + wt2 + `"}`,
		`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"resumed"}]}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"
	runner.mu.Unlock()

	res2, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-wt-2",
		AgentName:      "coder",
		Channel:        "feishu",
		ThreadID:       "th-wt-1",
		CWD:            wt2,
		RenderedPrompt: "continue in wt2",
	})
	if err != nil {
		t.Fatalf("Turn 2 Execute failed: %v", err)
	}
	if !slices.Contains(runner.calls[1].Args, "--session-id") || !slices.Contains(runner.calls[1].Args, "sess-repoA-1") {
		t.Fatalf("expected Turn 2 in wt2 to resume sess-repoA-1, got args %v", runner.calls[1].Args)
	}
	if runner.calls[1].CWD != wt2 || res2.Metadata["cwd"] != wt2 || res2.Metadata[sdk.MetaKeyMainCheckout] != evalRepoA {
		t.Fatalf("unexpected Turn 2 CWD/attribution: spec=%q meta=%+v", runner.calls[1].CWD, res2.Metadata)
	}

	// Turn 3 switches to a different repository (repoB): session MUST invalidate and start fresh.
	runner.mu.Lock()
	runner.stream = strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-repoB-1","cwd":"` + repoB + `"}`,
		`{"type":"message_end","message":{"role":"assistant","model":"gpt-5.2","content":[{"type":"text","text":"fresh"}]}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"
	runner.mu.Unlock()

	res3, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-wt-3",
		AgentName:      "coder",
		Channel:        "feishu",
		ThreadID:       "th-wt-1",
		CWD:            repoB,
		RenderedPrompt: "switch to repoB",
	})
	if err != nil {
		t.Fatalf("Turn 3 Execute failed: %v", err)
	}
	if slices.Contains(runner.calls[2].Args, "sess-repoA-1") {
		t.Fatalf("expected repo switch to invalidate sess-repoA-1, got args %v", runner.calls[2].Args)
	}
	if res3.Metadata[sdk.MetaKeyMainCheckout] != evalRepoB {
		t.Fatalf("expected Turn 3 MetaKeyMainCheckout=%q, got %q", evalRepoB, res3.Metadata[sdk.MetaKeyMainCheckout])
	}

	// Turn 4 in a plain non-git directory falls back cleanly.
	plainDir := t.TempDir()
	res4, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-wt-4",
		AgentName:      "coder",
		Channel:        "feishu",
		ThreadID:       "th-plain-1",
		CWD:            plainDir,
		RenderedPrompt: "plain dir",
	})
	if err != nil {
		t.Fatalf("Turn 4 Execute failed: %v", err)
	}
	if runner.calls[3].CWD != plainDir || res4.Metadata[sdk.MetaKeyMainCheckout] != filepath.Clean(plainDir) {
		t.Fatalf("unexpected plain dir attribution: spec=%q meta=%+v", runner.calls[3].CWD, res4.Metadata)
	}
}

func TestPiExecutorCapabilitiesContract(t *testing.T) {
	ex := New(config.PiExecutorConfig{CLIBin: "pi"}, t.TempDir(), nil)
	caps := sdk.ResolveExecutorCapabilities(ex)
	want := sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
		RequiresSubprocess:     true,
	}
	if caps != want {
		t.Fatalf("PiExecutor capabilities mismatch: got %+v want %+v", caps, want)
	}
	if !caps.SupportsTaskBinding() {
		t.Fatalf("expected PiExecutor SupportsTaskBinding=true")
	}
}

func TestPiExecutorLockdownEnvAllowlistAndBoundaries(t *testing.T) {
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/allowed.js")
	t.Setenv("PYTHONPATH", "/tmp/allowed-py")
	t.Setenv("RUBYOPT", "-r/tmp/evil.rb")
	t.Setenv("PERL5OPT", "-Mevil")
	t.Setenv("GIT_CONFIG_GLOBAL", "/tmp/evil.gitconfig")
	t.Setenv("GIT_EXEC_PATH", "/tmp/evil-git-exec")
	t.Setenv("BASH_ENV", "/tmp/evil-bash-env")
	t.Setenv("ENV", "/tmp/evil-sh-env")
	t.Setenv("ZDOTDIR", "/tmp/evil-zsh")

	wsDir := t.TempDir()
	runner := &stubRunner{
		stream: `{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}` + "\n" + `{"type":"agent_settled","aborted":false}`,
	}
	ex := New(config.PiExecutorConfig{
		Enabled: true,
		CLIBin:  "omp",
		Env: map[string]string{
			"SAFE_PI_ENV": "yes",
			"LD_AUDIT":    "/tmp/evil-audit.so",
		},
	}, wsDir, nil)
	ex.runner = runner
	ex.SetEnvAllowlist([]string{"NODE_OPTIONS", "PYTHONPATH"})

	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "grep", "resource__read_chunk"},
		Metadata:       map[string]string{guard.MetaKeyReadOnly: guard.MetaFlagTrue},
		RenderedPrompt: "inspect",
	}); err != nil {
		t.Fatalf("expected read-only pi Execute to succeed, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}

	envMap := make(map[string]string, len(runner.calls[0].Env))
	for _, entry := range runner.calls[0].Env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["NODE_OPTIONS"] != "--require=/tmp/allowed.js" {
		t.Fatalf("expected allowlisted NODE_OPTIONS preserved, got %q", envMap["NODE_OPTIONS"])
	}
	if envMap["PYTHONPATH"] != "/tmp/allowed-py" {
		t.Fatalf("expected allowlisted PYTHONPATH preserved, got %q", envMap["PYTHONPATH"])
	}
	if envMap["SAFE_PI_ENV"] != "yes" {
		t.Fatalf("expected safe cfg.Env preserved, got %q", envMap["SAFE_PI_ENV"])
	}
	for _, blocked := range []string{
		"LD_PRELOAD", "LD_AUDIT", "DYLD_INSERT_LIBRARIES",
		"RUBYOPT", "PERL5OPT", "GIT_CONFIG_GLOBAL", "GIT_EXEC_PATH",
		"BASH_ENV", "ENV", "ZDOTDIR",
	} {
		if _, exists := envMap[blocked]; exists {
			t.Fatalf("expected dangerous env var %q stripped from pi child env", blocked)
		}
	}

	// Read-only dispatch with mutating tool must fail before runner invocation.
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "write"},
		Metadata:       map[string]string{guard.MetaKeyReadOnly: guard.MetaFlagTrue},
		RenderedPrompt: "mutate",
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for read_only mutating tool in pi, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner must not be invoked when read_only boundary fails, calls=%d", len(runner.calls))
	}

	// ToolBoundary and AllowedRoots enforcement.
	ex.SetLockdownPolicy(guard.SubprocessLockdownPolicy{
		AllowedRoots: []string{wsDir},
		ToolBoundary: []string{"read", "grep", "resource__*"},
		EnvAllowlist: []string{"NODE_OPTIONS"},
	})
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "bash"},
		RenderedPrompt: "run bash",
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for tool exceeding ToolBoundary in pi, got %v", err)
	}
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            t.TempDir(),
		ToolsAllowlist: []string{"read"},
		RenderedPrompt: "escape",
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for CWD escaping AllowedRoots in pi, got %v", err)
	}

	// Dangerous .git/config inside AllowedRoots still rejected before runner invocation.
	evilRepo := filepath.Join(wsDir, "evil-repo")
	if err := os.MkdirAll(filepath.Join(evilRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".git", "config"), []byte("[core]\n\tsshCommand = /tmp/evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "dev",
		CWD:            evilRepo,
		ToolsAllowlist: []string{"read"},
		RenderedPrompt: "check",
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for dangerous .git/config in pi, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected runner NOT invoked across all lockdown rejections, calls=%d", len(runner.calls))
	}
}

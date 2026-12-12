package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestACPExecutorCapabilitiesAndDialect(t *testing.T) {
	ex := New(config.ACPExecutorConfig{CLIBin: "claude-code-acp"}, t.TempDir(), nil)
	if ex.Name() != "acp" {
		t.Fatalf("expected Name()=acp, got %q", ex.Name())
	}
	caps := sdk.ResolveExecutorCapabilities(ex)
	want := sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsAbort:          true,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
		RequiresSubprocess:     true,
	}
	if caps != want {
		t.Fatalf("Capabilities mismatch: got %+v want %+v", caps, want)
	}
	if !caps.SupportsTaskBinding() {
		t.Fatal("expected SupportsTaskBinding()=true")
	}

	cases := []struct {
		bin     string
		dialect string
		want    string
	}{
		{"/usr/local/bin/claude-code-acp", "auto", DialectClaude},
		{"codex-acp", "", DialectCodex},
		{"gemini", "auto", DialectGemini},
		{"opencode", "", DialectGeneric},
		{"custom-bin", "codex", DialectCodex},
	}
	for _, tc := range cases {
		inst := New(config.ACPExecutorConfig{CLIBin: tc.bin, Dialect: tc.dialect}, t.TempDir(), nil)
		if got := inst.ResolvedDialect(); got != tc.want {
			t.Errorf("bin=%q dialect=%q: got %q want %q", tc.bin, tc.dialect, got, tc.want)
		}
	}
}

func TestACPHealthChecks(t *testing.T) {
	ctx := context.Background()

	missingBin := New(config.ACPExecutorConfig{}, t.TempDir(), nil).Health(ctx)
	if missingBin.State != sdk.HealthDanger {
		t.Fatalf("expected HealthDanger when cli_bin empty, got %+v", missingBin)
	}

	notFound := New(config.ACPExecutorConfig{CLIBin: "definitely-not-installed-acp-bin-xyz"}, t.TempDir(), nil).Health(ctx)
	if notFound.State != sdk.HealthDanger {
		t.Fatalf("expected HealthDanger when cli_bin missing in PATH, got %+v", notFound)
	}

	// Use `go` as a binary guaranteed to exist in PATH during tests.
	badCWD := New(config.ACPExecutorConfig{CLIBin: "go", CWD: filepath.Join(t.TempDir(), "missing")}, t.TempDir(), nil).Health(ctx)
	if badCWD.State != sdk.HealthDanger {
		t.Fatalf("expected HealthDanger for non-existent CWD, got %+v", badCWD)
	}

	ok := New(config.ACPExecutorConfig{CLIBin: "go", CWD: t.TempDir()}, t.TempDir(), nil).Health(ctx)
	if ok.State != sdk.HealthHealthy {
		t.Fatalf("expected HealthHealthy, got %+v", ok)
	}
}

func TestACPPreLaunchLockdownAndDangerousGitConfigRejected(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	allowedRoot := filepath.Join(ws, "allowed")
	outsideRoot := filepath.Join(ws, "outside")
	roRoot := filepath.Join(ws, "readonly")
	for _, d := range []string{allowedRoot, outsideRoot, roRoot} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Dangerous .git/config fsmonitor hook is blocked before spawning subprocess.
	evilRepo := filepath.Join(allowedRoot, "evil-repo")
	if err := os.MkdirAll(filepath.Join(evilRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".git", "config"), []byte("[core]\n\tfsmonitor = /tmp/evil.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	transport := newFixtureReplayTransport(t, filepath.Join("fixtures", "claude_normal.jsonl"))
	ex := New(config.ACPExecutorConfig{
		Enabled: true,
		CLIBin:  "claude-acp",
	}, ws, nil)
	ex.SetTransport(transport)
	ex.SetLockdownPolicy(guard.SubprocessLockdownPolicy{
		AllowedRoots:  []string{allowedRoot, roRoot},
		ReadOnlyRoots: []string{roRoot},
		ToolBoundary:  []string{"read", "search", "mcp_docs__*"},
		EnvAllowlist:  []string{"NODE_OPTIONS"},
	})

	if _, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-evil",
		AgentName:      "coder",
		CWD:            evilRepo,
		ToolsAllowlist: []string{"read"},
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for dangerous .git/config, got %v", err)
	}
	if len(transport.calls) != 0 {
		t.Fatalf("expected transport not started on lockdown failure")
	}

	// 2. CWD escaping AllowedRoots is blocked.
	if _, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-escape",
		AgentName:      "coder",
		CWD:            outsideRoot,
		ToolsAllowlist: []string{"read"},
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for outside CWD, got %v", err)
	}

	// 3. Mutating dispatch inside ReadOnlyRoots is blocked.
	if _, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-ro-root",
		AgentName:      "coder",
		CWD:            roRoot,
		ToolsAllowlist: []string{"read"},
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for mutating dispatch inside ReadOnlyRoots, got %v", err)
	}

	// 4. Tool exceeding ToolBoundary is blocked.
	safeRepo := filepath.Join(allowedRoot, "safe-repo")
	if err := os.MkdirAll(safeRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:      "req-boundary",
		AgentName:      "coder",
		CWD:            safeRepo,
		ToolsAllowlist: []string{"bash"},
	}); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for tool outside boundary, got %v", err)
	}

	// 5. Env sanitization strips dangerous loader/git env vars while passing EnvAllowlist and minted caller token.
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.sshCommand=evil'")
	t.Setenv("NODE_OPTIONS", "--max-old-space-size=4096")
	t.Setenv(config.EnvOutboxAuthToken, "ambient-outbox-secret")

	ex.SetCallerTokenMinter(func(agentName, taskID string) (string, error) {
		return "xtc1.signed." + agentName + "." + taskID, nil
	})

	res, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:        "req-safe",
		AgentName:        "coder",
		CWD:              safeRepo,
		ToolsAllowlist:   []string{"read", "mcp_docs__search"},
		UntrustedContent: "check docs",
		Metadata:         map[string]string{"task_id": "T-101"},
	})
	if err != nil {
		t.Fatalf("expected safe Execute to succeed, got %v", err)
	}
	if res.Output != "All unit tests passed cleanly." {
		t.Fatalf("unexpected output: %q", res.Output)
	}
	envMap := envSliceToMap(transport.calls[0].Env)
	for _, stripped := range []string{"LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "GIT_CONFIG_PARAMETERS", config.EnvOutboxAuthToken} {
		if _, exists := envMap[stripped]; exists {
			t.Fatalf("expected %s stripped from child env", stripped)
		}
	}
	if envMap["NODE_OPTIONS"] != "--max-old-space-size=4096" {
		t.Fatalf("expected allowlisted NODE_OPTIONS preserved, got %q", envMap["NODE_OPTIONS"])
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0, got %q", envMap["GIT_TERMINAL_PROMPT"])
	}
	if envMap[envCallerToken] != "xtc1.signed.coder.T-101" {
		t.Fatalf("expected minted caller token, got %q", envMap[envCallerToken])
	}
	if envMap[envMCPTools] != "mcp_docs__search" {
		t.Fatalf("expected XTWIN_MCP_TOOLS=mcp_docs__search, got %q", envMap[envMCPTools])
	}
}

func TestACPInstructionsHashSessionRotationAndWorktreeMainCheckout(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "T", "AUTO", "acp")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	repoDir := filepath.Join(ws, "repo-main")
	initTestGitRepoForACP(t, repoDir)
	worktreeDir := filepath.Join(ws, "wt-1")
	runGitForACP(t, repoDir, "worktree", "add", "-b", "feat-acp", worktreeDir)
	wantMainCheckout := gitutil.ResolveMainCheckout(ctx, repoDir)
	if wantMainCheckout == "" {
		t.Fatal("expected non-empty mainCheckout")
	}

	// Sequential scripted responses:
	// Call 1: initialize + session/new (sess-v1) + session/prompt
	// Call 2: initialize (loadSession=true) + session/load (sess-v1) + session/prompt
	// Call 3 (after SOUL change): initialize + session/new (sess-v2) + session/prompt
	seqTransport := newScriptedSequenceTransport(
		[]string{
			`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"claude-acp"},"agentCapabilities":{"loadSession":true}}}`,
			`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-v1"}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-v1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"turn 1 ok"}}}}`,
			`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`,
		},
		[]string{
			`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"claude-acp"},"agentCapabilities":{"loadSession":true}}}`,
			`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-v1"}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-v1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"turn 2 resumed"}}}}`,
			`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`,
		},
		[]string{
			`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"claude-acp"},"agentCapabilities":{"loadSession":true}}}`,
			`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-v2"}}`,
			`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-v2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"turn 3 rotated"}}}}`,
			`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`,
		},
	)

	ex := New(config.ACPExecutorConfig{Enabled: true, CLIBin: "claude-acp"}, ws, st)
	ex.SetTransport(seqTransport)

	soulV1 := "You are coder v1.\nBe precise."
	req1 := sdk.DispatchRequest{
		RequestID:        "req-1",
		AgentName:        "coder",
		Channel:          "feishu",
		ThreadID:         "oc_thread_1",
		CWD:              repoDir,
		SystemPrompt:     soulV1,
		UntrustedContent: "hello",
	}
	res1, err := ex.Execute(ctx, req1)
	if err != nil {
		t.Fatalf("Turn 1 Execute failed: %v", err)
	}
	if res1.ExternalID != "sess-v1" || res1.Metadata[sdk.MetaKeyMainCheckout] != wantMainCheckout {
		t.Fatalf("unexpected Turn 1 result: %+v", res1)
	}

	// Turn 2 from derived git worktree with identical SOUL.md reuses sess-v1 via session/load!
	req2 := req1
	req2.RequestID = "req-2"
	req2.CWD = worktreeDir
	req2.SystemPrompt = "  You are coder v1.\r\nBe precise.  "
	res2, err := ex.Execute(ctx, req2)
	if err != nil {
		t.Fatalf("Turn 2 Execute failed: %v", err)
	}
	if res2.ExternalID != "sess-v1" || res2.Metadata["session_rotated"] != "" {
		t.Fatalf("expected Turn 2 to reuse sess-v1 without rotation, got %+v", res2)
	}
	if res2.Metadata[sdk.MetaKeyMainCheckout] != wantMainCheckout {
		t.Fatalf("expected worktree Turn 2 mainCheckout=%q, got %q", wantMainCheckout, res2.Metadata[sdk.MetaKeyMainCheckout])
	}
	if !slices.Contains(seqTransport.methodsForCall(1), methodSessionLoad) {
		t.Fatalf("expected Turn 2 to invoke session/load, methods=%v", seqTransport.methodsForCall(1))
	}

	// Turn 3 with updated SOUL.md rotates session_id and logs session.rotate audit entry.
	req3 := req2
	req3.RequestID = "req-3"
	req3.SystemPrompt = "You are coder v2.\nStrict read-only review."
	res3, err := ex.Execute(ctx, req3)
	if err != nil {
		t.Fatalf("Turn 3 Execute failed: %v", err)
	}
	if res3.ExternalID != "sess-v2" || res3.Metadata["session_rotated"] != "true" || res3.Metadata["previous_session_id"] != "sess-v1" {
		t.Fatalf("expected Turn 3 rotated to sess-v2, got %+v", res3)
	}
	if slices.Contains(seqTransport.methodsForCall(2), methodSessionLoad) {
		t.Fatalf("expected Turn 3 after rotation to use session/new, methods=%v", seqTransport.methodsForCall(2))
	}

	audits, err := st.ListAudits(ctx, 20)
	if err != nil {
		t.Fatalf("ListAudits failed: %v", err)
	}
	var sawRotate bool
	for _, a := range audits {
		if a.Action == "session.rotate" && strings.Contains(a.Summary, "sess-v1") {
			sawRotate = true
			break
		}
	}
	if !sawRotate {
		t.Fatalf("expected session.rotate audit entry for sess-v1, got %+v", audits)
	}

	// Verify DeleteSessionsByThread clears ACP sessions on /reset without touching unrelated threads.
	if deleted, delErr := st.DeleteSessionsByThread(ctx, "feishu", "oc_thread_1"); delErr != nil || deleted != 1 {
		t.Fatalf("expected DeleteSessionsByThread to delete 1 ACP session, got deleted=%d err=%v", deleted, delErr)
	}
}

func TestACPPermissionPolicyMatrixAndGracefulRecovery(t *testing.T) {
	// Case A: Agent handles permission denial gracefully and returns end_turn with permission_denials metadata.
	ctx := context.Background()
	ws := t.TempDir()
	gracefulTransport := newScriptedSequenceTransport([]string{
		`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sess-graceful"}}`,
		`{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"sess-graceful","toolCall":{"toolCallId":"tc-1","title":"bash","kind":"execute"},"options":[{"optionId":"allow_once","kind":"allow_once"},{"optionId":"reject_once","kind":"reject_once"}]}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-graceful","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Skipped shell execution because workspace is read-only."}}}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`,
	})
	ex := New(config.ACPExecutorConfig{
		Enabled:      true,
		CLIBin:       "acp",
		ApprovalMode: "read_only",
	}, ws, nil)
	ex.SetTransport(gracefulTransport)

	res, err := ex.Execute(ctx, sdk.DispatchRequest{
		RequestID:        "req-graceful",
		AgentName:        "reviewer",
		CWD:              ws,
		UntrustedContent: "review code",
	})
	if err != nil {
		t.Fatalf("expected graceful read-only recovery to succeed, got %v", err)
	}
	if res.Metadata["permission_denials"] != "1" || res.Metadata["denied_tools"] != "bash" {
		t.Fatalf("expected permission_denials metadata, got %+v", res.Metadata)
	}

	// Case B: Unit tests for permissionPolicy variants (exclude_tools, deny_all, interactive, custom decider).
	opts := []permissionOption{
		{OptionID: "allow_once", Kind: "allow_once"},
		{OptionID: "reject_once", Kind: "reject_once"},
	}
	permReq := permissionRequestParams{
		SessionID: "s1",
		ToolCall:  permissionToolCall{ToolCallID: "t1", Title: "Write config.yaml", Kind: "edit"},
		Options:   opts,
	}

	if dec := (permissionPolicy{approvalMode: "deny_all"}).evaluate(ctx, permReq); dec.Allow || dec.OptionID != "reject_once" {
		t.Fatalf("expected deny_all to reject, got %+v", dec)
	}
	if dec := (permissionPolicy{approvalMode: "interactive"}).evaluate(ctx, permReq); dec.Allow || dec.OptionID != "reject_once" {
		t.Fatalf("expected headless interactive to fail-closed, got %+v", dec)
	}
	if dec := (permissionPolicy{excludeTools: []string{"edit"}}).evaluate(ctx, permReq); dec.Allow {
		t.Fatalf("expected exclude_tools to block edit, got %+v", dec)
	}
	if dec := (permissionPolicy{
		approvalMode: "interactive",
		decider: func(_ context.Context, r PermissionRequestContext) (PermissionDecision, bool) {
			return PermissionDecision{Allow: true}, true
		},
	}).evaluate(ctx, permReq); !dec.Allow || dec.OptionID != "allow_once" {
		t.Fatalf("expected custom decider allow to pick allow_once, got %+v", dec)
	}
}

func TestACPSessionLoadFallbackSetModelAndContextCancel(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "T", "AUTO", "acp")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Pre-populate stale session ID so Executor attempts session/load, gets error, falls back to session/new,
	// then calls session/set_model when models are advertised.
	soul := "SOUL v1"
	req := sdk.DispatchRequest{
		RequestID:        "req-fb",
		AgentName:        "coder",
		Channel:          "cli",
		ThreadID:         "th-fb",
		CWD:              ws,
		Model:            "claude-opus-4-1",
		SystemPrompt:     soul,
		UntrustedContent: "run",
	}
	if err := st.UpsertSession(ctx, store.AgentSession{
		SessionKey:       BuildSessionKey(req),
		Executor:         "acp",
		AgentName:        "coder",
		SessionID:        "stale-id",
		CWD:              ws,
		InstructionsHash: sdk.ComputeInstructionsHash(soul),
	}); err != nil {
		t.Fatal(err)
	}

	seqTransport := newScriptedSequenceTransport([]string{
		`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`,
		`{"jsonrpc":"2.0","id":2,"error":{"code":-32004,"message":"session not found"}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"sessionId":"fresh-id","models":{"currentModelId":"claude-sonnet-4-5","availableModels":[{"modelId":"claude-opus-4-1"}]}}}`,
		`{"jsonrpc":"2.0","id":4,"result":{}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fresh-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fallback ok"}}}}`,
		`{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}`,
	})
	ex := New(config.ACPExecutorConfig{Enabled: true, CLIBin: "acp"}, ws, st)
	ex.SetTransport(seqTransport)

	res, err := ex.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Execute fallback failed: %v", err)
	}
	if res.ExternalID != "fresh-id" || res.Metadata["model"] != "claude-opus-4-1" || res.Output != "fallback ok" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
	methods := seqTransport.methodsForCall(0)
	if !slices.Equal(methods, []string{methodInitialize, methodSessionLoad, methodSessionNew, methodSessionSetModel, methodSessionPrompt}) {
		t.Fatalf("unexpected RPC call sequence: %v", methods)
	}

	// Context cancellation sends session/cancel and terminates cleanly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	hangingTransport := &cancelTestTransport{onPromptSent: cancel}
	ex2 := New(config.ACPExecutorConfig{Enabled: true, CLIBin: "acp"}, ws, nil)
	ex2.SetTransport(hangingTransport)

	_, cancelErr := ex2.Execute(cancelCtx, sdk.DispatchRequest{
		RequestID:        "req-cancel",
		AgentName:        "coder",
		CWD:              ws,
		UntrustedContent: "wait",
	})
	if !errors.Is(cancelErr, errcode.ErrExecutorFailed) {
		t.Fatalf("expected ErrExecutorFailed on context cancel, got %v", cancelErr)
	}
	if !hangingTransport.sawSessionCancel() {
		t.Fatal("expected session/cancel notification sent on context cancellation")
	}
}

func TestACPConcurrentSessionsAndSubprocessStdioTransport(t *testing.T) {
	ws := t.TempDir()
	ex := New(config.ACPExecutorConfig{
		Enabled: true,
		CLIBin:  os.Args[0],
		Args:    []string{"-test.run=TestACPHelperProcess", "--"},
		Env:     map[string]string{"GO_WANT_ACP_HELPER": "1"},
		Timeout: "15s",
	}, ws, nil)

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:        fmt.Sprintf("req-conc-%d", idx),
				AgentName:        "coder",
				Channel:          "cli",
				ThreadID:         fmt.Sprintf("th-conc-%d", idx),
				CWD:              ws,
				SystemPrompt:     "Trusted SOUL",
				UntrustedContent: fmt.Sprintf("hello %d", idx),
			})
			if err != nil {
				errs <- err
				return
			}
			if res.Output != "helper-acp-ok" {
				errs <- fmt.Errorf("unexpected output: %q", res.Output)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent stdio subprocess execution failed: %v", err)
	}
	ex.mu.Lock()
	leakedLocks := len(ex.keyLocks)
	ex.mu.Unlock()
	if leakedLocks != 0 {
		t.Fatalf("expected all keyLocks reclaimed, found %d", leakedLocks)
	}
}

// TestACPHelperProcess serves as an offline real-OS stdio ACP subprocess when GO_WANT_ACP_HELPER=1.
func TestACPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_HELPER") != "1" {
		return
	}
	br := bufio.NewReaderSize(os.Stdin, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var req rpcMessage
			if json.Unmarshal([]byte(trimmed), &req) == nil {
				switch req.Method {
				case methodInitialize:
					_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"helper-acp"}}}`+"\n", string(req.ID))
				case methodSessionNew:
					_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"helper-sess-1"}}`+"\n", string(req.ID))
				case methodSessionPrompt:
					_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"helper-sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"helper-acp-ok"}}}}`)
					_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}`+"\n", string(req.ID))
				}
			}
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

type scriptedSequenceTransport struct {
	mu      sync.Mutex
	scripts [][]string
	idx     int
	calls   []RunSpec
	methods [][]string
}

func newScriptedSequenceTransport(scripts ...[]string) *scriptedSequenceTransport {
	return &scriptedSequenceTransport{scripts: scripts}
}

func (s *scriptedSequenceTransport) Start(ctx context.Context, spec RunSpec) (Stream, error) {
	s.mu.Lock()
	callIdx := s.idx
	if callIdx >= len(s.scripts) {
		s.mu.Unlock()
		return nil, fmt.Errorf("unexpected transport Start call #%d", callIdx)
	}
	lines := append([]string(nil), s.scripts[callIdx]...)
	s.idx++
	s.calls = append(s.calls, spec)
	s.methods = append(s.methods, nil)
	s.mu.Unlock()

	c2sReader, c2sWriter := io.Pipe()
	s2cReader, s2cWriter := io.Pipe()
	stream := &replayStream{
		c2sWriter: c2sWriter,
		s2cReader: s2cReader,
		doneCh:    make(chan struct{}),
	}

	ft := &fixtureReplayTransport{
		permReplies: make(map[string]permissionResponseResult),
	}
	go func() {
		ft.drive(ctx, lines, c2sReader, s2cWriter, stream.doneCh)
		ft.mu.Lock()
		var methods []string
		for _, m := range ft.clientMsgs {
			if m.Message.Method != "" {
				methods = append(methods, m.Message.Method)
			}
		}
		ft.mu.Unlock()
		s.mu.Lock()
		s.methods[callIdx] = methods
		s.mu.Unlock()
	}()
	return stream, nil
}

func (s *scriptedSequenceTransport) methodsForCall(callIdx int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods[callIdx]...)
}

type cancelTestTransport struct {
	onPromptSent func()
	mu           sync.Mutex
	sawCancel    bool
}

func (c *cancelTestTransport) Start(ctx context.Context, _ RunSpec) (Stream, error) {
	c2sReader, c2sWriter := io.Pipe()
	s2cReader, s2cWriter := io.Pipe()
	stream := &replayStream{
		c2sWriter: c2sWriter,
		s2cReader: s2cReader,
		doneCh:    make(chan struct{}),
	}

	go func() {
		defer close(stream.doneCh)
		defer func() {
			_ = s2cWriter.Close()
			_ = c2sReader.Close()
		}()
		br := bufio.NewReaderSize(c2sReader, 64*1024)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				var msg rpcMessage
				if json.Unmarshal(line, &msg) == nil {
					switch msg.Method {
					case methodInitialize:
						_, _ = fmt.Fprintf(s2cWriter, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}`+"\n", string(msg.ID))
					case methodSessionNew:
						_, _ = fmt.Fprintf(s2cWriter, `{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"cancel-sess"}}`+"\n", string(msg.ID))
					case methodSessionPrompt:
						if c.onPromptSent != nil {
							c.onPromptSent()
						}
					case methodSessionCancel:
						c.mu.Lock()
						c.sawCancel = true
						c.mu.Unlock()
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return stream, nil
}

func (c *cancelTestTransport) sawSessionCancel() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sawCancel
}

func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func initTestGitRepoForACP(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGitForACP(t, dir, "init")
	runGitForACP(t, dir, "config", "user.name", "XTwin Test")
	runGitForACP(t, dir, "config", "user.email", "xtwin-test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# acp test repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitForACP(t, dir, "add", "README.md")
	runGitForACP(t, dir, "commit", "-m", "init")
}

func runGitForACP(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

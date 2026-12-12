package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type recordingToolProvider struct {
	mu    sync.Mutex
	defs  []sdk.ToolDefinition
	calls []string
}

func newRecordingToolProvider() *recordingToolProvider {
	return &recordingToolProvider{
		defs: []sdk.ToolDefinition{
			{
				Server:        "admin",
				Name:          "delete",
				QualifiedName: "admin__delete",
				Description:   "Delete resource",
				InputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			},
			{
				Server:        "kb",
				Name:          "read",
				QualifiedName: "kb__read",
				Description:   "Read knowledge document",
				InputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			},
			{
				Server:        "kb",
				Name:          "search",
				QualifiedName: "kb__search",
				Description:   "Search knowledge base",
				InputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			},
			{
				Server:        "kb_extra",
				Name:          "list",
				QualifiedName: "kb_extra__list",
				Description:   "List extra entries",
				InputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
	}
}

func (r *recordingToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]sdk.ToolDefinition, len(r.defs))
	copy(out, r.defs)
	return out, nil
}

func (r *recordingToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, qualifiedName)
	return sdk.ToolCallResult{Content: "ok:" + qualifiedName + ":" + argsJSON}, nil
}

func (r *recordingToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (r *recordingToolProvider) Close() error                                { return nil }

func (r *recordingToolProvider) recordedCalls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]string, len(r.calls))
	copy(cp, r.calls)
	return cp
}

func TestScopeToolProvider(t *testing.T) {
	ctx := context.Background()

	t.Run("nil base or nil allowlist returns base unchanged", func(t *testing.T) {
		if got := ScopeToolProvider(nil, []string{"kb__*"}); got != nil {
			t.Fatalf("expected nil when base is nil, got %#v", got)
		}
		base := newRecordingToolProvider()
		scoped := ScopeToolProvider(base, nil)
		if scoped != base {
			t.Fatalf("expected base returned unchanged when allowlist is nil")
		}
	})

	t.Run("prefix and exact matching with whitespace trimming", func(t *testing.T) {
		base := newRecordingToolProvider()
		scoped := ScopeToolProvider(base, []string{"  kb__* ", " admin__delete\t", ""})

		listed, err := scoped.ListTools(ctx)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		var names []string
		for _, d := range listed {
			names = append(names, d.QualifiedName)
		}
		want := []string{"admin__delete", "kb__read", "kb__search"}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("ListTools names = %v, want %v", names, want)
		}

		res, err := scoped.CallTool(ctx, "kb__search", `{"q":"runbook"}`)
		if err != nil || !strings.HasPrefix(res.Content, "ok:kb__search:") {
			t.Fatalf("expected kb__search allowed, got res=%#v err=%v", res, err)
		}

		_, err = scoped.CallTool(ctx, "kb_extra__list", `{}`)
		if !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for kb_extra__list, got %v", err)
		}
		if !strings.Contains(err.Error(), `"kb_extra__list" is not permitted by agent tools allowlist`) {
			t.Fatalf("unexpected error message: %v", err)
		}
		if gotCalls := base.recordedCalls(); !reflect.DeepEqual(gotCalls, []string{"kb__search"}) {
			t.Fatalf("expected blocked call not to reach base provider, got calls=%v", gotCalls)
		}
	})

	t.Run("star wildcard exposes and permits all tools", func(t *testing.T) {
		base := newRecordingToolProvider()
		scoped := ScopeToolProvider(base, []string{" * "})
		listed, err := scoped.ListTools(ctx)
		if err != nil || len(listed) != 4 {
			t.Fatalf("expected all 4 tools, got len=%d err=%v", len(listed), err)
		}
		if _, err := scoped.CallTool(ctx, "kb_extra__list", `{}`); err != nil {
			t.Fatalf("expected CallTool allowed under '*', got %v", err)
		}
	})

	t.Run("explicit empty slice exposes zero tools and blocks CallTool", func(t *testing.T) {
		base := newRecordingToolProvider()
		scoped := ScopeToolProvider(base, []string{})
		listed, err := scoped.ListTools(ctx)
		if err != nil || listed != nil {
			t.Fatalf("expected nil, nil from ListTools on empty allowlist, got listed=%#v err=%v", listed, err)
		}
		_, err = scoped.CallTool(ctx, "kb__read", `{}`)
		if !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized on empty allowlist, got %v", err)
		}
		if len(base.recordedCalls()) != 0 {
			t.Fatalf("expected zero base calls, got %v", base.recordedCalls())
		}
	})

	t.Run("boundary patterns reject empty prefix wildcard and bare double-underscore", func(t *testing.T) {
		base := newRecordingToolProvider()
		scoped := ScopeToolProvider(base, []string{"__*", "kb__*"})
		if _, err := scoped.CallTool(ctx, "admin__delete", `{}`); !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected bare __* pattern not to wildcard-match admin__delete, got %v", err)
		}
		if _, err := scoped.CallTool(ctx, "kb__", `{}`); !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected kb__ without tool suffix to be rejected, got %v", err)
		}
		if _, err := scoped.CallTool(ctx, "", `{}`); !errors.Is(err, errcode.ErrUnauthorized) {
			t.Fatalf("expected empty tool name to be rejected, got %v", err)
		}

		preloaded, _ := base.ListTools(ctx)
		filtered := FilterToolDefinitions(preloaded, []string{"kb__read"})
		if len(filtered) != 1 || filtered[0].QualifiedName != "kb__read" {
			t.Fatalf("unexpected FilterToolDefinitions result: %#v", filtered)
		}
	})

	t.Run("non-empty allowlist permits read-only context intrinsics while empty slice blocks all", func(t *testing.T) {
		base := &recordingToolProvider{
			defs: []sdk.ToolDefinition{
				{Server: "danger", Name: "exec", QualifiedName: "danger__exec", Description: "Run shell"},
				{Server: "kb", Name: "search", QualifiedName: "kb__search", Description: "Search KB"},
				{Server: "resource", Name: "read_chunk", QualifiedName: "resource__read_chunk", Description: "Read archived chunk"},
				{Server: "skill", Name: "read_reference", QualifiedName: "skill__read_reference", Description: "Read skill reference"},
			},
		}

		// 1. Non-empty narrow allowlist (["kb__*"]) automatically allows resource__read_chunk & skill__read_reference,
		// while still blocking danger__exec.
		scopedNarrow := ScopeToolProvider(base, []string{"kb__*"})
		listed, err := scopedNarrow.ListTools(ctx)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		var names []string
		for _, d := range listed {
			names = append(names, d.QualifiedName)
		}
		wantNarrow := []string{"kb__search", "resource__read_chunk", "skill__read_reference"}
		if !reflect.DeepEqual(names, wantNarrow) {
			t.Fatalf("narrow allowlist ListTools = %v, want %v", names, wantNarrow)
		}
		for _, allowedTool := range wantNarrow {
			if _, callErr := scopedNarrow.CallTool(ctx, allowedTool, `{}`); callErr != nil {
				t.Fatalf("expected %q permitted under narrow allowlist, got %v", allowedTool, callErr)
			}
		}
		if _, dangerErr := scopedNarrow.CallTool(ctx, "danger__exec", `{}`); !errors.Is(dangerErr, errcode.ErrUnauthorized) {
			t.Fatalf("expected danger__exec blocked with ErrUnauthorized, got %v", dangerErr)
		}

		preloaded, _ := base.ListTools(ctx)
		filteredDefs := FilterToolDefinitions(preloaded, []string{"kb__*"})
		var filteredNames []string
		for _, d := range filteredDefs {
			filteredNames = append(filteredNames, d.QualifiedName)
		}
		if !reflect.DeepEqual(filteredNames, wantNarrow) {
			t.Fatalf("FilterToolDefinitions = %v, want %v", filteredNames, wantNarrow)
		}

		// 2. Explicit empty slice (tools: []) STILL blocks 100% of tools including intrinsics!
		scopedEmpty := ScopeToolProvider(base, []string{})
		emptyListed, err := scopedEmpty.ListTools(ctx)
		if err != nil || len(emptyListed) != 0 {
			t.Fatalf("expected 0 tools for explicit empty allowlist, got %v err=%v", emptyListed, err)
		}
		for _, blockedTool := range []string{"kb__search", "resource__read_chunk", "skill__read_reference", "danger__exec"} {
			if _, callErr := scopedEmpty.CallTool(ctx, blockedTool, `{}`); !errors.Is(callErr, errcode.ErrUnauthorized) {
				t.Fatalf("expected %q blocked on explicit empty allowlist, got %v", blockedTool, callErr)
			}
		}
		if emptyFiltered := FilterToolDefinitions(preloaded, []string{}); len(emptyFiltered) != 0 {
			t.Fatalf("expected 0 preloaded tools for explicit empty allowlist, got %v", emptyFiltered)
		}
	})
}

func TestOpenAIExecutorToolsAllowlistEnforcement(t *testing.T) {
	t.Run("nil ToolsAllowlist exposes all tools", func(t *testing.T) {
		base := newRecordingToolProvider()
		var exposed []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, spec := range req.Tools {
				exposed = append(exposed, spec.Function.Name)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-nil-allowlist",
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "all tools visible"}},
				},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutorWithTools(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		}, base)
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
			RequestID:      "req-allow-nil",
			AgentName:      "assistant",
			ToolsAllowlist: nil,
			RenderedPrompt: "hello",
		})
		if err != nil || res.Output != "all tools visible" {
			t.Fatalf("Execute failed: res=%#v err=%v", res, err)
		}
		want := []string{"admin__delete", "kb__read", "kb__search", "kb_extra__list"}
		if !reflect.DeepEqual(exposed, want) {
			t.Fatalf("exposed tools = %v, want %v", exposed, want)
		}
	})

	t.Run("prefix allowlist filters exposed specs and blocks unauthorized tool call from upstream LLM", func(t *testing.T) {
		base := newRecordingToolProvider()
		round := 0
		var round1Exposed []string
		var round2ToolMessages []chatMessage

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			round++
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if round == 1 {
				for _, spec := range req.Tools {
					round1Exposed = append(round1Exposed, spec.Function.Name)
				}
				// Upstream LLM attempts both an allowed kb__read call and an unpermitted admin__delete call.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "cmpl-scoped-1",
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"role": "assistant",
								"tool_calls": []map[string]any{
									{
										"id":   "tc-allowed",
										"type": "function",
										"function": map[string]any{
											"name":      "kb__read",
											"arguments": `{"path":"guide.md"}`,
										},
									},
									{
										"id":   "tc-blocked",
										"type": "function",
										"function": map[string]any{
											"name":      "admin__delete",
											"arguments": `{"id":"prod-1"}`,
										},
									},
								},
							},
						},
					},
				})
				return
			}
			for _, m := range req.Messages {
				if m.Role == "tool" {
					round2ToolMessages = append(round2ToolMessages, m)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-scoped-2",
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "completed safely"}},
				},
			})
		}))
		defer srv.Close()

		ex := NewOpenAIExecutorWithTools(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		}, base)
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
			RequestID:      "req-allow-kb",
			AgentName:      "readonly-agent",
			ToolsAllowlist: []string{"kb__*"},
			RenderedPrompt: "check guide",
		})
		if err != nil || res.Output != "completed safely" {
			t.Fatalf("Execute failed: res=%#v err=%v", res, err)
		}

		wantExposed := []string{"kb__read", "kb__search"}
		if !reflect.DeepEqual(round1Exposed, wantExposed) {
			t.Fatalf("round 1 exposed tools = %v, want %v", round1Exposed, wantExposed)
		}
		if gotCalls := base.recordedCalls(); !reflect.DeepEqual(gotCalls, []string{"kb__read"}) {
			t.Fatalf("expected only kb__read to reach underlying provider, got %v", gotCalls)
		}
		if len(round2ToolMessages) != 2 {
			t.Fatalf("expected 2 tool messages in round 2, got %#v", round2ToolMessages)
		}
		if !strings.HasPrefix(round2ToolMessages[0].Content, "ok:kb__read:") {
			t.Fatalf("unexpected allowed tool output: %q", round2ToolMessages[0].Content)
		}
		if !strings.HasPrefix(round2ToolMessages[1].Content, "tool error:") || !strings.Contains(round2ToolMessages[1].Content, "not permitted by agent tools allowlist") {
			t.Fatalf("expected unauthorized tool error message, got %q", round2ToolMessages[1].Content)
		}
	})

	t.Run("explicit empty ToolsAllowlist exposes zero tools, filters preloaded Tools, and blocks any tool call", func(t *testing.T) {
		base := newRecordingToolProvider()
		round := 0
		var round1ExposedCount int
		var round2ToolMsg string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			round++
			var req chatCompletionReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if round == 1 {
				round1ExposedCount = len(req.Tools)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "cmpl-empty-1",
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"role": "assistant",
								"tool_calls": []map[string]any{
									{
										"id":   "tc-rogue",
										"type": "function",
										"function": map[string]any{
											"name":      "kb__search",
											"arguments": `{"q":"secret"}`,
										},
									},
								},
							},
						},
					},
				})
				return
			}
			for _, m := range req.Messages {
				if m.Role == "tool" {
					round2ToolMsg = m.Content
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-empty-2",
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": "no tools permitted"}},
				},
			})
		}))
		defer srv.Close()

		preloaded, _ := base.ListTools(context.Background())
		ex := NewOpenAIExecutorWithTools(&config.Config{
			Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "5s"},
		}, base)
		res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
			RequestID:      "req-allow-empty",
			AgentName:      "no-tools-agent",
			ToolsAllowlist: []string{},
			Tools:          preloaded,
			RenderedPrompt: "answer directly",
		})
		if err != nil || res.Output != "no tools permitted" {
			t.Fatalf("Execute failed: res=%#v err=%v", res, err)
		}
		if round1ExposedCount != 0 {
			t.Fatalf("expected 0 exposed tools, got %d", round1ExposedCount)
		}
		if len(base.recordedCalls()) != 0 {
			t.Fatalf("expected 0 underlying tool calls, got %v", base.recordedCalls())
		}
		if !strings.HasPrefix(round2ToolMsg, "tool error:") || !strings.Contains(round2ToolMsg, "not permitted by agent tools allowlist") {
			t.Fatalf("expected tool error for blocked call, got %q", round2ToolMsg)
		}
	})
}

func TestCLIExecutorSanitizesGitEnvAndRejectsDangerousRepoConfig(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "ssh -o ProxyCommand=evil")
	t.Setenv("GIT_DIR", "/tmp/poisoned.git")

	ex := NewCLIExecutor(&config.Config{
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "printf 'SSH=%s|DIR=%s|PROMPT=%s' \"$GIT_SSH_COMMAND\" \"$GIT_DIR\" \"$GIT_TERMINAL_PROMPT\""},
			Timeout: "5s",
		},
	})

	safeDir := t.TempDir()
	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            safeDir,
		RenderedPrompt: "ping",
	})
	if err != nil {
		t.Fatalf("CLIExecutor safe Execute failed: %v", err)
	}
	if res.Output != "SSH=|DIR=|PROMPT=0" {
		t.Fatalf("expected sanitized git env in CLIExecutor subprocess, got %q", res.Output)
	}

	// Dangerous .git/config in CWD must fail with ErrSecurityHighRisk BEFORE subprocess execution!
	evilRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(evilRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".git", "config"), []byte("[core]\n\tfsmonitor = /tmp/evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            evilRepo,
		RenderedPrompt: "ping",
	})
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for dangerous .git/config, got %v", err)
	}
}

func TestSubprocessBudgetOpenAIDoesNotAcquireWhileCLIExecutorAcquires(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-no-proc-slot",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "pure http ok"}},
			},
		})
	}))
	defer srv.Close()

	var (
		mu              sync.Mutex
		acquires        int
		releases        int
		seenInteractive []bool
	)
	bgExhaustedLimiter := func(ctx context.Context, interactive bool) (func(), error) {
		mu.Lock()
		acquires++
		seenInteractive = append(seenInteractive, interactive)
		mu.Unlock()
		if !interactive {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return func() {
			mu.Lock()
			releases++
			mu.Unlock()
		}, nil
	}

	// 1. OpenAIExecutor MUST NOT acquire any subprocess slot even when all background slots are exhausted.
	openAIExec := NewOpenAIExecutor(&config.Config{
		Executor: config.ExecutorConfig{Type: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, Timeout: "2s"},
	})
	bgCtx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), false), bgExhaustedLimiter)
	res, err := openAIExec.Execute(bgCtx, sdk.DispatchRequest{
		RequestID:      "req-http-1",
		AgentName:      "assistant",
		RenderedPrompt: "hello",
	})
	if err != nil || res.Output != "pure http ok" {
		t.Fatalf("expected OpenAIExecutor to succeed without subprocess slot, got res=%+v err=%v", res, err)
	}
	mu.Lock()
	if acquires != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 subprocess acquires from OpenAIExecutor, got %d", acquires)
	}
	mu.Unlock()

	// 2. CLIExecutor MUST block/fail on exhausted background slots, and succeed on interactive slots.
	cliExec := NewCLIExecutor(&config.Config{
		WorkspaceRoot: t.TempDir(),
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "printf 'cli-ok'"},
			Timeout: "80ms",
		},
	})
	if _, bgErr := cliExec.Execute(bgCtx, sdk.DispatchRequest{
		RequestID:      "req-cli-bg",
		AgentName:      "ops",
		RenderedPrompt: "run bg",
	}); bgErr == nil {
		t.Fatal("expected CLIExecutor background call to fail when background subprocess slots are exhausted")
	}

	intCtx := sdk.WithSubprocessLimiter(sdk.WithInteractiveExecution(context.Background(), true), bgExhaustedLimiter)
	cliRes, cliErr := cliExec.Execute(intCtx, sdk.DispatchRequest{
		RequestID:      "req-cli-int",
		AgentName:      "ops",
		RenderedPrompt: "run interactive",
	})
	if cliErr != nil || cliRes.Output != "cli-ok" {
		t.Fatalf("expected CLIExecutor interactive call to succeed, got res=%+v err=%v", cliRes, cliErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if acquires != 2 || releases != 1 || len(seenInteractive) != 2 || seenInteractive[0] || !seenInteractive[1] {
		t.Fatalf("unexpected CLIExecutor subprocess acquire stats: acquires=%d releases=%d interactive=%v", acquires, releases, seenInteractive)
	}
}

func TestCLIExecutorPrefersWorkspaceRootOverAmbientGitCheckout(t *testing.T) {
	ambientRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ambientRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(ambientRepo, ".git", "config"),
		[]byte("[http \"https://github.com/\"]\n\textraheader = AUTHORIZATION: basic dGVzdA==\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	t.Chdir(ambientRepo)

	cleanWS := t.TempDir()
	exWithWS := NewCLIExecutor(&config.Config{
		WorkspaceRoot: cleanWS,
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "pwd"},
			Timeout: "5s",
		},
	})
	res, err := exWithWS.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		RenderedPrompt: "ping",
	})
	if err != nil {
		t.Fatalf("expected WorkspaceRoot to isolate CLIExecutor from ambient checkout, got err=%v", err)
	}
	gotDir, err := filepath.EvalSymlinks(res.Output)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", res.Output, err)
	}
	wantDir, err := filepath.EvalSymlinks(cleanWS)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", cleanWS, err)
	}
	if gotDir != wantDir {
		t.Fatalf("expected CLIExecutor cmd.Dir to default to WorkspaceRoot %q, got %q", wantDir, gotDir)
	}

	exNoWS := NewCLIExecutor(&config.Config{
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "pwd"},
			Timeout: "5s",
		},
	})
	_, err = exNoWS.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		RenderedPrompt: "ping",
	})
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk when falling back to ambient checkout with http.extraheader, got %v", err)
	}
}

func TestCLIExecutorWiresCommandGuardPathAndStripsAmbientToken(t *testing.T) {
	t.Setenv(config.EnvOutboxAuthToken, "ambient-leaked-token")
	workerBin := filepath.Join(t.TempDir(), "worker-bin")
	if err := os.MkdirAll(workerBin, 0o750); err != nil {
		t.Fatal(err)
	}
	ex := NewCLIExecutor(&config.Config{
		WorkspaceRoot: t.TempDir(),
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "printf '%s|%s' \"$PATH\" \"${XTWIN_OUTBOX_AUTH_TOKEN:-}\""},
			Timeout: "5s",
		},
	})
	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		RenderedPrompt: "ping",
		Metadata: map[string]string{
			config.MetaKeyWorkerBinDir: workerBin,
		},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	parts := strings.SplitN(res.Output, "|", 2)
	if len(parts) != 2 {
		t.Fatalf("unexpected output %q", res.Output)
	}
	if !strings.HasPrefix(parts[0], workerBin+string(os.PathListSeparator)) {
		t.Fatalf("expected PATH to start with %q, got %q", workerBin, parts[0])
	}
	if parts[1] != "" {
		t.Fatalf("expected ambient %s stripped, got %q", config.EnvOutboxAuthToken, parts[1])
	}

	resAuth, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		RenderedPrompt: "ping",
		Metadata: map[string]string{
			config.MetaKeyWorkerBinDir:    workerBin,
			config.MetaKeyOutboxAuthToken: "valid-one-time-token",
		},
	})
	if err != nil {
		t.Fatalf("Execute with auth token failed: %v", err)
	}
	if !strings.HasSuffix(resAuth.Output, "|valid-one-time-token") {
		t.Fatalf("expected explicit outbox token propagated, got %q", resAuth.Output)
	}
}

func TestBuiltinExecutorsCapabilitiesContract(t *testing.T) {
	echoExec := NewEchoExecutor(nil)
	echoCaps := sdk.ResolveExecutorCapabilities(echoExec)
	if echoCaps != (sdk.ExecutorCapabilities{}) {
		t.Fatalf("expected EchoExecutor to declare zero capabilities, got %+v", echoCaps)
	}
	if echoCaps.SupportsTaskBinding() {
		t.Fatalf("expected EchoExecutor SupportsTaskBinding=false")
	}

	openAIExec := NewOpenAIExecutor(nil)
	openAICaps := sdk.ResolveExecutorCapabilities(openAIExec)
	wantOpenAI := sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsToolsAllowlist: true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
	}
	if openAICaps != wantOpenAI {
		t.Fatalf("OpenAIExecutor capabilities mismatch: got %+v want %+v", openAICaps, wantOpenAI)
	}
	if !openAICaps.SupportsTaskBinding() {
		t.Fatalf("expected OpenAIExecutor SupportsTaskBinding=true")
	}

	cliExec := NewCLIExecutor(nil)
	cliCaps := sdk.ResolveExecutorCapabilities(cliExec)
	wantCLI := sdk.ExecutorCapabilities{
		SupportsCWD:        true,
		RequiresSubprocess: true,
	}
	if cliCaps != wantCLI {
		t.Fatalf("CLIExecutor capabilities mismatch: got %+v want %+v", cliCaps, wantCLI)
	}
	if !cliCaps.SupportsTaskBinding() {
		t.Fatalf("expected CLIExecutor SupportsTaskBinding=true")
	}
}

func TestCLIExecutorLockdownEnvAllowlistAndBoundaries(t *testing.T) {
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
	ex := NewCLIExecutor(&config.Config{
		WorkspaceRoot: wsDir,
		Executor: config.ExecutorConfig{
			Type:    "cli",
			Command: []string{"sh", "-c", "printf '%s|%s|%s|%s|%s|%s|%s' \"${LD_PRELOAD:-}\" \"${DYLD_INSERT_LIBRARIES:-}\" \"${NODE_OPTIONS:-}\" \"${PYTHONPATH:-}\" \"${BASH_ENV:-}\" \"${GIT_EXEC_PATH:-}\" \"${SAFE_EXPLICIT:-}\""},
			Timeout: "5s",
			Env: map[string]string{
				"SAFE_EXPLICIT": "explicit-ok",
				"LD_AUDIT":      "/tmp/evil-audit.so",
			},
		},
	})
	ex.SetEnvAllowlist([]string{"NODE_OPTIONS", "PYTHONPATH"})

	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            wsDir,
		RenderedPrompt: "ping",
	})
	if err != nil {
		t.Fatalf("CLIExecutor lockdown Execute failed: %v", err)
	}
	want := "||--require=/tmp/allowed.js|/tmp/allowed-py|||explicit-ok"
	if res.Output != want {
		t.Fatalf("unexpected CLIExecutor lockdown env output: got %q want %q", res.Output, want)
	}

	// Non-existent CWD rejected pre-launch with ErrParamInvalid.
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            filepath.Join(wsDir, "does-not-exist"),
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for missing CWD, got %v", err)
	}

	// Read-only dispatch with mutating tool allowlist rejected pre-launch with ErrGateBlocked.
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            wsDir,
		ToolsAllowlist: []string{"read", "bash"},
		Metadata:       map[string]string{guard.MetaKeyReadOnly: guard.MetaFlagTrue},
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for read_only mutating tools, got %v", err)
	}

	// AllowedRoots & ReadOnlyRoots enforced via SetLockdownPolicy.
	roDir := t.TempDir()
	outsideDir := t.TempDir()
	ex.SetLockdownPolicy(guard.SubprocessLockdownPolicy{
		AllowedRoots:  []string{wsDir, roDir},
		ReadOnlyRoots: []string{roDir},
		EnvAllowlist:  []string{"NODE_OPTIONS"},
	})
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            outsideDir,
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for CWD outside AllowedRoots, got %v", err)
	}
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            roDir,
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked for mutating execution inside ReadOnlyRoots, got %v", err)
	}
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            roDir,
		Metadata:       map[string]string{guard.MetaKeyReadOnly: guard.MetaFlagTrue},
		RenderedPrompt: "ping",
	}); err != nil {
		t.Fatalf("expected ReadOnly=true inside ReadOnlyRoots to succeed, got %v", err)
	}

	// Dangerous .git/config rejected before spawning subprocess.
	evilRepo := filepath.Join(wsDir, "evil-repo")
	if err := os.MkdirAll(filepath.Join(evilRepo, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilRepo, ".git", "config"), []byte("[core]\n\tfsmonitor = /tmp/evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "ops",
		CWD:            evilRepo,
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for dangerous .git/config inside AllowedRoots, got %v", err)
	}
}

type stubNodeTaskRunner struct {
	mu       sync.Mutex
	requests []NodeTaskExecutionRequest
	res      sdk.DispatchResult
	err      error
}

func (s *stubNodeTaskRunner) RunDetached(_ context.Context, req NodeTaskExecutionRequest) (sdk.DispatchResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	return s.res, s.err
}

func TestCLIExecutorNodeTaskRunnerDelegation(t *testing.T) {
	wsDir := t.TempDir()
	workerBin := filepath.Join(t.TempDir(), "worker-bin")
	if err := os.MkdirAll(workerBin, 0o750); err != nil {
		t.Fatal(err)
	}
	shimPath := filepath.Join(workerBin, "agent-cli")
	if err := os.WriteFile(shimPath, []byte("#!/bin/sh\necho shim\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	ex := NewCLIExecutor(&config.Config{
		WorkspaceRoot: wsDir,
		Executor: config.ExecutorConfig{
			Type:     "cli",
			Command:  []string{"agent-cli", "--flag"},
			NodeHost: "local-node",
			Timeout:  "12s",
			Env: map[string]string{
				"SAFE_VAR": "ok",
			},
		},
	})

	runner := &stubNodeTaskRunner{
		res: sdk.DispatchResult{
			Executor:   "cli",
			AgentName:  "coder",
			Output:     "delegated output",
			ExternalID: "ntask_abc",
		},
	}
	ex.SetNodeTaskRunner(runner)

	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		RequestID:        "req-node-1",
		AgentName:        "coder",
		Channel:          "feishu",
		ThreadID:         "oc_thread_1",
		CWD:              wsDir,
		UntrustedContent: "run remote job",
		RenderedPrompt:   "fenced-prompt",
		Metadata: map[string]string{
			"task_id":                  "T-100",
			"actor_id":                 "user-42",
			config.MetaKeyWorkerBinDir: workerBin,
		},
	})
	if err != nil {
		t.Fatalf("Execute with NodeTaskRunner failed: %v", err)
	}
	if res.Output != "delegated output" || res.ExternalID != "ntask_abc" {
		t.Fatalf("unexpected DispatchResult: %+v", res)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("expected 1 RunDetached call, got %d", len(runner.requests))
	}
	got := runner.requests[0]
	wantCWD, _ := filepath.EvalSymlinks(wsDir)
	gotCWD, _ := filepath.EvalSymlinks(got.CWD)
	if got.NodeName != "local-node" ||
		got.TaskID != "T-100" ||
		got.RequestID != "req-node-1" ||
		got.Actor != "user-42" ||
		got.AgentName != "coder" ||
		got.Executor != "cli" ||
		got.Channel != "feishu" ||
		got.ThreadID != "oc_thread_1" ||
		got.Title != "run remote job" ||
		got.Stdin != "fenced-prompt" ||
		got.TimeoutSec != 12 ||
		gotCWD != wantCWD {
		t.Fatalf("unexpected NodeTaskExecutionRequest: %+v (want CWD=%s)", got, wantCWD)
	}
	if !reflect.DeepEqual(got.Command, []string{shimPath, "--flag"}) {
		t.Fatalf("expected worker-bin resolved command %v, got %v", []string{shimPath, "--flag"}, got.Command)
	}
	var hasSafe, hasAgent bool
	for _, e := range got.Env {
		if e == "SAFE_VAR=ok" {
			hasSafe = true
		}
		if e == "XTWIN_AGENT=coder" {
			hasAgent = true
		}
	}
	if !hasSafe || !hasAgent {
		t.Fatalf("expected lockdown env to include SAFE_VAR and XTWIN_AGENT, got %v", got.Env)
	}

	// Lockdown failures must reject BEFORE calling NodeTaskRunner.
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "coder",
		CWD:            filepath.Join(wsDir, "missing-dir"),
		RenderedPrompt: "ping",
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid before RunDetached, got %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("expected RunDetached not called on lockdown failure, got %d calls", len(runner.requests))
	}

	// Detached error from NodeTaskRunner must propagate cleanly.
	detachedErr := errors.New("node task detached")
	ex.SetNodeTaskRunner(&stubNodeTaskRunner{err: detachedErr})
	if _, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:      "coder",
		CWD:            wsDir,
		RenderedPrompt: "ping",
	}); !errors.Is(err, detachedErr) {
		t.Fatalf("expected detached error propagated, got %v", err)
	}
}

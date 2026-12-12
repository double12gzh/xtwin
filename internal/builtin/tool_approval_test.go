package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type gatedRecordingToolProvider struct {
	mu    sync.Mutex
	defs  []sdk.ToolDefinition
	calls []string
}

func (p *gatedRecordingToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	return p.defs, nil
}

func (p *gatedRecordingToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, qualifiedName+":"+argsJSON)
	p.mu.Unlock()
	return sdk.ToolCallResult{Content: "executed:" + qualifiedName + ":" + argsJSON}, nil
}

func (p *gatedRecordingToolProvider) Health(_ context.Context) []sdk.HealthReport { return nil }
func (p *gatedRecordingToolProvider) Close() error                                { return nil }

func (p *gatedRecordingToolProvider) recordedCalls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := make([]string, len(p.calls))
	copy(cp, p.calls)
	return cp
}

func TestScopeToolProviderWithApproval(t *testing.T) {
	ctx := context.Background()
	base := &gatedRecordingToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "kb", Name: "search", QualifiedName: "kb__search"},
			{Server: "mcp", Name: "write_file", QualifiedName: "mcp__write_file"},
			{Server: "node", Name: "git_fetch", QualifiedName: "node__git_fetch"},
		},
	}
	scopeMeta := guard.ToolApprovalScopeMeta{
		AgentName: "ops",
		Channel:   "cli",
		ThreadID:  "th-1",
	}
	scoped := ScopeToolProviderWithApproval(
		base,
		[]string{"kb__*", "mcp__write_file"},
		[]string{"mcp__write*", "node__*"},
		scopeMeta,
	)

	// 1. ListTools keeps guarded allowed tools visible.
	listed, err := scoped.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 allowed tools visible (kb__search, mcp__write_file), got %#v", listed)
	}

	// 2. Allowlist check still wins over approval requirement.
	_, err = scoped.CallTool(ctx, "node__git_fetch", `{"repo":"api"}`)
	if !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for tool outside allowlist, got %v", err)
	}

	// 3. Unguarded allowed tool executes without grant.
	res, err := scoped.CallTool(ctx, "kb__search", `{"q":"status"}`)
	if err != nil || res.Content != `executed:kb__search:{"q":"status"}` {
		t.Fatalf("expected unguarded tool to run, got res=%+v err=%v", res, err)
	}

	// 4. Guarded tool without grant returns ErrToolApprovalRequired and does not execute.
	_, err = scoped.CallTool(ctx, "mcp__write_file", `{"path":"a.txt","content":"hi"}`)
	if !errors.Is(err, ErrToolApprovalRequired) {
		t.Fatalf("expected ErrToolApprovalRequired, got %v", err)
	}
	var aprErr *ToolApprovalRequiredError
	if !errors.As(err, &aprErr) || aprErr.ToolName != "mcp__write_file" || aprErr.TargetFingerprint == "" {
		t.Fatalf("expected structured ToolApprovalRequiredError, got %#v", aprErr)
	}
	if len(base.recordedCalls()) != 1 {
		t.Fatalf("expected guarded tool not to execute before grant, got %v", base.recordedCalls())
	}

	// 5. Mismatched args grant is rejected.
	wrongArgsCtx := guard.WithToolApprovalGrant(ctx, guard.ToolApprovalGrant{
		ApprovalID:        "APR-001",
		ToolName:          "mcp__write_file",
		ArgsJSON:          `{"path":"other.txt","content":"hi"}`,
		TargetFingerprint: aprErr.TargetFingerprint,
		AgentName:         "ops",
		Channel:           "cli",
		ThreadID:          "th-1",
	})
	if _, err := scoped.CallTool(wrongArgsCtx, "mcp__write_file", `{"path":"a.txt","content":"hi"}`); !errors.Is(err, ErrToolApprovalRequired) {
		t.Fatalf("expected mismatched args grant to be rejected, got %v", err)
	}

	// 6. Canonical JSON equivalence (key order & spacing) matches grant and executes once.
	validCtx := guard.WithToolApprovalGrant(ctx, guard.ToolApprovalGrant{
		ApprovalID:        "APR-001",
		ToolName:          "mcp__write_file",
		ArgsJSON:          `{"content": "hi", "path": "a.txt"}`,
		TargetFingerprint: aprErr.TargetFingerprint,
		AgentName:         "ops",
		Channel:           "cli",
		ThreadID:          "th-1",
	})
	res, err = scoped.CallTool(validCtx, "mcp__write_file", `{"path":"a.txt","content":"hi"}`)
	if err != nil || res.Content == "" {
		t.Fatalf("expected valid grant to authorize tool execution, got res=%+v err=%v", res, err)
	}
	if len(base.recordedCalls()) != 2 {
		t.Fatalf("expected 2 total tool calls, got %v", base.recordedCalls())
	}
}

func TestOpenAIExecutorToolApprovalInterceptAndResume(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "openai")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var llmRound atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round := llmRound.Add(1)
		var req chatCompletionReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if round == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-round-1",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "tc-safe-1",
									"type": "function",
									"function": map[string]any{
										"name":      "kb__search",
										"arguments": `{"q":"deploy"}`,
									},
								},
								{
									"id":   "tc-sens-2",
									"type": "function",
									"function": map[string]any{
										"name":      "mcp__write_file",
										"arguments": `{"path":"deploy.yaml","content":"v2"}`,
									},
								},
								{
									"id":   "tc-safe-3",
									"type": "function",
									"function": map[string]any{
										"name":      "kb__search",
										"arguments": `{"q":"verify"}`,
									},
								},
							},
						},
					},
				},
				"usage": map[string]any{"prompt_tokens": 40, "completion_tokens": 15, "total_tokens": 55},
			})
			return
		}
		// Verify round 2 carries tool responses for all 3 tool calls before replying.
		toolMsgCount := 0
		for _, m := range req.Messages {
			if m.Role == "tool" {
				toolMsgCount++
			}
		}
		if toolMsgCount != 3 {
			t.Errorf("expected 3 tool responses on resumed round, got %d (%#v)", toolMsgCount, req.Messages)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-round-2",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Deployment file updated and verified."}},
			},
			"usage": map[string]any{"prompt_tokens": 60, "completion_tokens": 12, "total_tokens": 72},
		})
	}))
	defer srv.Close()

	tools := &gatedRecordingToolProvider{
		defs: []sdk.ToolDefinition{
			{Server: "kb", Name: "search", QualifiedName: "kb__search"},
			{Server: "mcp", Name: "write_file", QualifiedName: "mcp__write_file"},
		},
	}
	streamFalse := false
	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"ops": {RequireApprovalTools: []string{"mcp__write*"}},
		},
		Executor: config.ExecutorConfig{
			Type:    "openai",
			Model:   "gpt-4o-mini",
			BaseURL: srv.URL,
			Stream:  &streamFalse,
			Timeout: "5s",
		},
	}
	ex := NewOpenAIExecutorWithSessions(cfg, tools, st)

	dispReq := sdk.DispatchRequest{
		RequestID:        "req-1",
		AgentName:        "ops",
		Channel:          "cli",
		ThreadID:         "th-approval-1",
		SystemPrompt:     "You are ops.",
		UntrustedContent: "Update deploy.yaml",
		RenderedPrompt:   "Update deploy.yaml",
	}
	pendingRes, execErr := ex.Execute(ctx, dispReq)
	if !errors.Is(execErr, ErrToolApprovalRequired) {
		t.Fatalf("expected ErrToolApprovalRequired, got res=%+v err=%v", pendingRes, execErr)
	}
	var aprErr *ToolApprovalRequiredError
	if !errors.As(execErr, &aprErr) {
		t.Fatalf("expected *ToolApprovalRequiredError, got %T", execErr)
	}
	if aprErr.ToolName != "mcp__write_file" || aprErr.TargetFingerprint == "" || aprErr.ContinuationJSON == "" {
		t.Fatalf("incomplete ToolApprovalRequiredError: %+v", aprErr)
	}
	if pendingRes.Metadata[guard.MetaKeyToolApprovalRequired] != guard.MetaFlagTrue || pendingRes.Attention == nil {
		t.Fatalf("expected structured DispatchResult metadata & Attention, got %+v", pendingRes)
	}
	// Only tc-safe-1 should have executed before interception.
	callsBefore := tools.recordedCalls()
	if len(callsBefore) != 1 || callsBefore[0] != `kb__search:{"q":"deploy"}` {
		t.Fatalf("expected only tc-safe-1 before approval, got %v", callsBefore)
	}
	// Session memory should not contain an incomplete assistant tool-call turn.
	memBefore, err := st.GetSessionMemory(ctx, BuildOpenAISessionKey(dispReq), 20)
	if err != nil || len(memBefore.Messages) != 0 {
		t.Fatalf("expected clean session memory before approval, got %+v err=%v", memBefore, err)
	}

	// Mismatched fingerprint is rejected on resume.
	if _, fpErr := ex.ResumeApprovedTool(ctx, guard.ToolApprovalResumeRequest{
		ApprovalID:        "APR-001",
		TargetFingerprint: "00000000000000000000000000000000",
		AgentName:         "ops",
		Channel:           "cli",
		ThreadID:          "th-approval-1",
		ToolName:          aprErr.ToolName,
		ArgsJSON:          aprErr.ArgsJSON,
		ToolCallID:        aprErr.ToolCallID,
		ContinuationJSON:  aprErr.ContinuationJSON,
	}); !errors.Is(fpErr, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch on bad fingerprint, got %v", fpErr)
	}

	// Valid resume executes mcp__write_file once, runs tc-safe-3, finishes LLM round 2, and persists session.
	resumeRes, resErr := ex.ResumeApprovedTool(ctx, guard.ToolApprovalResumeRequest{
		ApprovalID:        "APR-001",
		TargetFingerprint: aprErr.TargetFingerprint,
		AgentName:         "ops",
		Channel:           "cli",
		ThreadID:          "th-approval-1",
		ToolName:          aprErr.ToolName,
		ArgsJSON:          aprErr.ArgsJSON,
		ToolCallID:        aprErr.ToolCallID,
		ContinuationJSON:  aprErr.ContinuationJSON,
	})
	if resErr != nil {
		t.Fatalf("ResumeApprovedTool failed: %v", resErr)
	}
	if !resumeRes.Resumed || resumeRes.Dispatch.Output != "Deployment file updated and verified." {
		t.Fatalf("unexpected ResumeApprovedTool result: %+v", resumeRes)
	}
	callsAfter := tools.recordedCalls()
	if len(callsAfter) != 3 {
		t.Fatalf("expected all 3 tool calls executed once each, got %v", callsAfter)
	}
	memAfter, err := st.GetSessionMemory(ctx, BuildOpenAISessionKey(dispReq), 20)
	if err != nil || len(memAfter.Messages) != 2 || memAfter.Messages[1].Content != "Deployment file updated and verified." {
		t.Fatalf("expected persisted session turn after resume, got %+v err=%v", memAfter, err)
	}
}

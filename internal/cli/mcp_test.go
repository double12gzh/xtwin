package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/store"
)

func TestMCPListCallAndServeStdioBuiltinBridgeRoundtrip(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "mcp-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	// Seed an archived resource for resource__read_chunk and a skill reference for skill__read_reference.
	resDir := filepath.Join(ws, "data", "resources")
	if err := os.MkdirAll(resDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resDir, "log-42.txt"), []byte("line-1: ok\nline-2: latency=120ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	packDir := filepath.Join(ws, "plugins", "ops-pack")
	if err := os.MkdirAll(filepath.Join(packDir, "references"), 0o750); err != nil {
		t.Fatal(err)
	}
	manifest := "api_version: xtwin.io/v1alpha1\nname: ops-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\nagent_name: ops-bot\nroute_prefix: /ops\n"
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("Use references/runbook.md for triage.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "references", "runbook.md"), []byte("# Runbook\nCheck pool saturation.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. `xtwin mcp list` exposes builtin tools (resource__read_chunk, skill__read_reference, task__handoff).
	listOut, err := runCLIForTest(t, "mcp", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("mcp list failed: %v\nout=%s", err, listOut)
	}
	var listPayload struct {
		OK        bool `json:"ok"`
		ToolCount int  `json:"tool_count"`
		Tools     []struct {
			QualifiedName string `json:"qualified_name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(listOut), &listPayload); err != nil || !listPayload.OK {
		t.Fatalf("invalid mcp list output: %v\nout=%s", err, listOut)
	}
	foundTools := make(map[string]bool)
	for _, td := range listPayload.Tools {
		foundTools[td.QualifiedName] = true
	}
	for _, want := range []string{"resource__read_chunk", "skill__read_reference", "task__handoff"} {
		if !foundTools[want] {
			t.Fatalf("expected %s in mcp list output, got %+v", want, foundTools)
		}
	}

	// 2. `xtwin mcp call` executes builtin resource__read_chunk directly.
	callOut, err := runCLIForTest(t, "mcp", "call", "--workspace", ws, "--tool", "resource__read_chunk", "--args", `{"resource_id":"log-42","limit_chars":200}`)
	if err != nil {
		t.Fatalf("mcp call failed: %v\nout=%s", err, callOut)
	}
	if !strings.Contains(callOut, "latency=120ms") {
		t.Fatalf("expected resource content in mcp call output, got %s", callOut)
	}

	// 3. `xtwin mcp serve --stdio` JSON-RPC 2.0 roundtrip (initialize, notification, tools/list, tools/call).
	var reqStream bytes.Buffer
	reqStream.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n")
	reqStream.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n")
	reqStream.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n")
	reqStream.WriteString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"resource__read_chunk","arguments":{"resource_id":"log-42"}}}` + "\n")
	reqStream.WriteString(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"skill__read_reference","arguments":{"pack":"ops-pack","file":"runbook.md"}}}` + "\n")
	reqStream.WriteString(`{"jsonrpc":"2.0","id":5,"method":"unknown/method","params":{}}` + "\n")

	var respOut bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(&reqStream)
	cmd.SetOut(&respOut)
	cmd.SetArgs([]string{"mcp", "serve", "--stdio", "--workspace", ws})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp serve --stdio failed: %v", err)
	}

	responses := make(map[int]mcpRPCResponse)
	scanner := bufio.NewScanner(&respOut)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var resp mcpRPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid JSON-RPC response line %q: %v", line, err)
		}
		var idNum int
		if err := json.Unmarshal(resp.ID, &idNum); err != nil {
			t.Fatalf("unexpected response ID %q: %v", string(resp.ID), err)
		}
		responses[idNum] = resp
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(responses) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses (notification skipped), got %d: %+v", len(responses), responses)
	}
	initBytes, _ := json.Marshal(responses[1].Result)
	if !strings.Contains(string(initBytes), mcpServerProtocolVersion) {
		t.Fatalf("expected protocolVersion %s in initialize result, got %s", mcpServerProtocolVersion, string(initBytes))
	}
	listBytes, _ := json.Marshal(responses[2].Result)
	if !strings.Contains(string(listBytes), "resource__read_chunk") || !strings.Contains(string(listBytes), "task__handoff") {
		t.Fatalf("expected builtin tools in tools/list result, got %s", string(listBytes))
	}
	resCallBytes, _ := json.Marshal(responses[3].Result)
	if !strings.Contains(string(resCallBytes), "latency=120ms") {
		t.Fatalf("expected resource__read_chunk output in tools/call result, got %s", string(resCallBytes))
	}
	skillCallBytes, _ := json.Marshal(responses[4].Result)
	if !strings.Contains(string(skillCallBytes), "Check pool saturation.") {
		t.Fatalf("expected skill__read_reference output in tools/call result, got %s", string(skillCallBytes))
	}
	if responses[5].Error == nil || responses[5].Error.Code != jsonRPCErrMethodNotFound {
		t.Fatalf("expected -32601 method not found for id=5, got %+v", responses[5].Error)
	}
}

func TestMCPServeStdioRejectsCallerAgentSpoofing(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "mcp-auth-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	dataDir := filepath.Join(ws, "data")
	st, err := store.Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, "Guarded task", "coder", store.TaskStatusInProgress, "cli", "", "req-mcp-auth")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: "coder",
		ToAgent:    "reviewer",
		Role:       "implement",
		CommitSHA:  "sha-mcp-1",
		MaxHops:    8,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	key, err := execrt.ResolveCallerHMACKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	coderTok, err := execrt.MintCallerToken(key, "coder", task.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(execrt.EnvCallerAgent, "coder")
	t.Setenv(execrt.EnvCallerToken, coderTok)

	var reqStream bytes.Buffer
	reqStream.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task__handoff","arguments":{"task_id":"` + task.ID + `","to_agent":"release","summary":"spoof review","commit_sha":"sha-mcp-1","role":"review","caller_agent":"reviewer"}}}` + "\n")

	var respOut bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(&reqStream)
	cmd.SetOut(&respOut)
	cmd.SetArgs([]string{"mcp", "serve", "--stdio", "--workspace", ws, "--tools", "task__handoff"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp serve --stdio failed: %v", err)
	}

	var resp mcpRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(respOut.Bytes()), &resp); err != nil {
		t.Fatalf("invalid JSON-RPC response %q: %v", respOut.String(), err)
	}
	resBytes, _ := json.Marshal(resp.Result)
	if !strings.Contains(string(resBytes), `"isError":true`) || !strings.Contains(string(resBytes), "does not match signed caller_token identity") {
		t.Fatalf("expected caller_agent spoofing rejection over mcp serve --stdio, got %s", string(resBytes))
	}

	// Missing --stdio flag must fail with ErrParamMissing.
	if _, noStdioErr := runCLIForTest(t, "mcp", "serve", "--workspace", ws); noStdioErr == nil {
		t.Fatal("expected error when running mcp serve without --stdio")
	}

	stVerify, err := store.Open(ctx, dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stVerify.Close() }()
	after, err := stVerify.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ReviewedBy != "" || after.ReviewVerdict != "" {
		t.Fatalf("expected spoofed review NOT recorded on task, got %+v", after)
	}
}

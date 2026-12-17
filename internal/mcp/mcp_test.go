package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestStdioAndHTTPMCPManager(t *testing.T) {
	// 1. Minimal stdlib Python MCP stdio server.
	scriptPath := filepath.Join(t.TempDir(), "fake_mcp.py")
	pyServer := `import json, sys
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    method = req.get("method")
    if rid is None:
        continue
    if method == "initialize":
        res = {"protocolVersion": "2024-11-05", "capabilities": {"tools": {}}, "serverInfo": {"name": "fake", "version": "0.1"}}
    elif method == "tools/list":
        res = {"tools": [{"name": "echo_note", "description": "Echo a note", "inputSchema": {"type": "object", "properties": {"msg": {"type": "string"}}}}]}
    elif method == "tools/call":
        msg = req["params"]["arguments"].get("msg", "")
        res = {"content": [{"type": "text", "text": "stdio:" + msg}]}
    else:
        res = {}
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "result": res}) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(scriptPath, []byte(pyServer), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Minimal Streamable HTTP MCP server returning SSE for tools/call and JSON for initialize/tools/list.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Mcp-Session-Id", "sess-1")
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05"}})
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "ping", "description": "Ping remote"}},
				},
			})
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "http-sse:pong"}}},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(b) + "\n\n"))
		}
	}))
	defer httpSrv.Close()

	mgr := NewManager([]config.MCPServerConfig{
		{Name: "notes", Transport: "stdio", Command: []string{"python3", scriptPath}},
		{Name: "remote", Transport: "http", URL: httpSrv.URL},
	})
	defer mgr.Close()

	ctx := context.Background()
	tools, err := mgr.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools across stdio+http servers, got %#v", tools)
	}

	res1, err := mgr.CallTool(ctx, "notes__echo_note", `{"msg":"hello-mcp"}`)
	if err != nil || res1.Content != "stdio:hello-mcp" {
		t.Fatalf("unexpected stdio tool call result: %#v err=%v", res1, err)
	}

	res2, err := mgr.CallTool(ctx, "remote__ping", `{}`)
	if err != nil || res2.Content != "http-sse:pong" {
		t.Fatalf("unexpected http sse tool call result: %#v err=%v", res2, err)
	}

	reports := mgr.Health(ctx)
	if len(reports) != 2 || reports[0].State != sdk.HealthHealthy || reports[1].State != sdk.HealthHealthy {
		t.Fatalf("expected 2 healthy MCP reports, got %#v", reports)
	}
	if !strings.Contains(reports[0].Detail, "1 tool(s)") {
		t.Fatalf("unexpected health detail: %#v", reports[0])
	}
}

type stubToolProvider struct {
	name      string
	tools     []sdk.ToolDefinition
	listErr   error
	callErr   error
	health    []sdk.HealthReport
	closeErr  error
	closed    bool
	callCount int
	mu        sync.Mutex
}

func (s *stubToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.tools, nil
}

func (s *stubToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	s.mu.Lock()
	s.callCount++
	s.mu.Unlock()
	if s.callErr != nil {
		return sdk.ToolCallResult{}, s.callErr
	}
	return sdk.ToolCallResult{Content: s.name + ":" + qualifiedName + ":" + argsJSON}, nil
}

func (s *stubToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return s.health
}

func (s *stubToolProvider) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.closeErr
}

func TestCompositeToolProvider_SortDedupPartialFailureAndConcurrency(t *testing.T) {
	ctx := context.Background()

	p1 := &stubToolProvider{
		name: "p1",
		tools: []sdk.ToolDefinition{
			{Server: "notes", Name: "zebra", QualifiedName: "notes__zebra"},
			{Server: "shared", Name: "dup", QualifiedName: "shared__dup"},
		},
		health: []sdk.HealthReport{{Name: "p1", Kind: "mcp", State: sdk.HealthHealthy}},
	}
	p2 := &stubToolProvider{
		name: "p2",
		tools: []sdk.ToolDefinition{
			{Server: "kb", Name: "alpha", QualifiedName: "kb__alpha"},
			{Server: "shared", Name: "dup", QualifiedName: "shared__dup"},
		},
		health:   []sdk.HealthReport{{Name: "p2", Kind: "knowledge", State: sdk.HealthHealthy}},
		closeErr: errors.New("close-err"),
	}

	comp := NewCompositeToolProvider(nil, p1, p2)

	// Lazy CallTool before ListTools should discover and route to p1 (first wins for shared__dup).
	resDup, err := comp.CallTool(ctx, "shared__dup", `{"k":1}`)
	if err != nil {
		t.Fatalf("lazy CallTool failed: %v", err)
	}
	if resDup.Content != `p1:shared__dup:{"k":1}` {
		t.Fatalf("expected first provider to win dedup, got %q", resDup.Content)
	}

	tools, err := comp.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("expected 3 deduplicated tools, got %#v", tools)
	}
	wantOrder := []string{"kb__alpha", "notes__zebra", "shared__dup"}
	for i, w := range wantOrder {
		if tools[i].QualifiedName != w {
			t.Fatalf("expected tools[%d] == %q, got %q", i, w, tools[i].QualifiedName)
		}
	}

	// Unknown tool returns ErrParamInvalid.
	if _, err := comp.CallTool(ctx, "missing__tool", `{}`); err == nil {
		t.Fatalf("expected error for unknown tool")
	}

	// Health aggregates all reports.
	reps := comp.Health(ctx)
	if len(reps) != 2 {
		t.Fatalf("expected 2 health reports, got %#v", reps)
	}

	// Concurrent ListTools and CallTool under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := comp.ListTools(ctx); err != nil {
				t.Errorf("concurrent ListTools failed: %v", err)
			}
			if _, err := comp.CallTool(ctx, "kb__alpha", `{}`); err != nil {
				t.Errorf("concurrent CallTool failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// Partial failure tolerance: one provider fails ListTools, healthy provider still works.
	failing := &stubToolProvider{name: "bad", listErr: errors.New("boom")}
	partial := NewCompositeToolProvider(failing, p2)
	partialTools, err := partial.ListTools(ctx)
	if err != nil || len(partialTools) != 2 {
		t.Fatalf("expected partial ListTools success with 2 tools, got tools=%#v err=%v", partialTools, err)
	}
	resKB, err := partial.CallTool(ctx, "kb__alpha", `{}`)
	if err != nil || !strings.HasPrefix(resKB.Content, "p2:kb__alpha") {
		t.Fatalf("expected partial CallTool to succeed, got %#v err=%v", resKB, err)
	}

	// All failing returns error.
	allFail := NewCompositeToolProvider(failing)
	if _, err := allFail.ListTools(ctx); err == nil {
		t.Fatalf("expected error when all providers fail ListTools")
	}
	if _, err := allFail.CallTool(ctx, "kb__alpha", `{}`); err == nil {
		t.Fatalf("expected error when all providers fail CallTool")
	}

	// Close closes every provider and returns first error.
	if err := comp.Close(); err == nil || err.Error() != "close-err" {
		t.Fatalf("expected close-err from Close(), got %v", err)
	}
	if !p1.closed || !p2.closed {
		t.Fatalf("expected all sub-providers closed, p1=%v p2=%v", p1.closed, p2.closed)
	}
}

type slowHealthProvider struct {
	stubToolProvider
	entered *atomic.Int32
	ready   chan struct{}
}

func (s *slowHealthProvider) Health(_ context.Context) []sdk.HealthReport {
	if s.entered.Add(1) == 2 {
		close(s.ready)
	}
	select {
	case <-s.ready:
		return s.health
	case <-time.After(2 * time.Second):
		return []sdk.HealthReport{{Name: s.name, Kind: "mcp", State: sdk.HealthDanger, Detail: "sequential execution"}}
	}
}

func TestCompositeToolProviderHealthParallelPreservesOrder(t *testing.T) {
	var entered atomic.Int32
	ready := make(chan struct{})
	p1 := &slowHealthProvider{
		stubToolProvider: stubToolProvider{
			name:   "p1",
			health: []sdk.HealthReport{{Name: "first", Kind: "mcp", State: sdk.HealthHealthy}},
		},
		entered: &entered,
		ready:   ready,
	}
	p2 := &slowHealthProvider{
		stubToolProvider: stubToolProvider{
			name:   "p2",
			health: []sdk.HealthReport{{Name: "second", Kind: "remote_node", State: sdk.HealthHealthy}},
		},
		entered: &entered,
		ready:   ready,
	}

	comp := NewCompositeToolProvider(nil, p1, p2)
	reps := comp.Health(context.Background())
	if len(reps) != 2 {
		t.Fatalf("expected 2 reports, got %#v", reps)
	}
	if reps[0].Name != "first" || reps[1].Name != "second" {
		t.Fatalf("expected preserved provider order, got %#v", reps)
	}
	if reps[0].State != sdk.HealthHealthy || reps[1].State != sdk.HealthHealthy {
		t.Fatalf("expected concurrent health probes to succeed, got %#v", reps)
	}
}

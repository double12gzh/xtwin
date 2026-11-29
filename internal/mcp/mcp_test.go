package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

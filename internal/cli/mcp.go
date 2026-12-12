package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	mcpServerProtocolVersion = "2024-11-05"

	jsonRPCErrParseError     = -32700
	jsonRPCErrInvalidRequest = -32600
	jsonRPCErrMethodNotFound = -32601
	jsonRPCErrInvalidParams  = -32602
)

func (a *app) newMCPCmd() *cobra.Command {
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Inspect, call, and serve tools exposed by XTwin builtin providers and workspace MCP servers",
	}

	var listToolsFilter string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List all discovered builtin and configured MCP server tools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			provider := scopeProviderFromFlags(deps.toolProvider(), listToolsFilter, "")
			tools, err := provider.ListTools(ctx)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"server_count": len(deps.cfg.MCPServers),
				"tool_count":   len(tools),
				"tools":        tools,
			})
		},
	}
	listCmd.Flags().StringVar(&listToolsFilter, "tools", "", "Optional comma-separated tool allowlist (e.g. resource__read_chunk,kb__*)")
	mcpCmd.AddCommand(listCmd)

	var (
		toolName string
		argsJSON string
	)
	callCmd := &cobra.Command{
		Use:   "call",
		Short: "Invoke a qualified tool (<server>__<tool>) directly for testing",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			callCtx := attachCallerContextFromEnv(ctx, deps)
			res, err := deps.toolProvider().CallTool(callCtx, toolName, argsJSON)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"tool":     toolName,
				"is_error": res.IsError,
				"content":  res.Content,
			})
		},
	}
	callCmd.Flags().StringVar(&toolName, "tool", "", "Qualified tool name (<server>__<tool>)")
	callCmd.Flags().StringVar(&argsJSON, "args", "{}", "JSON object of tool arguments")
	_ = callCmd.MarkFlagRequired("tool")
	mcpCmd.AddCommand(callCmd)

	var (
		stdioFlag       bool
		serveToolsAllow string
	)
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run XTwin builtin MCP bridge over stdio JSON-RPC 2.0 (--stdio)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdioFlag {
				return errcode.ErrParamMissing.
					WithMsg("xtwin mcp serve requires --stdio").
					WithHint("invoke 'xtwin mcp serve --stdio --workspace <dir>'")
			}
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			serveCtx := attachCallerContextFromEnv(ctx, deps)
			provider := scopeProviderFromFlags(deps.toolProvider(), serveToolsAllow, os.Getenv(execrt.EnvMCPTools))
			return serveMCPStdio(serveCtx, cmd.InOrStdin(), cmd.OutOrStdout(), provider)
		},
	}
	serveCmd.Flags().BoolVar(&stdioFlag, "stdio", false, "Serve JSON-RPC 2.0 MCP protocol over stdin/stdout")
	serveCmd.Flags().StringVar(&serveToolsAllow, "tools", "", "Optional comma-separated tool allowlist (defaults to XTWIN_MCP_TOOLS)")
	mcpCmd.AddCommand(serveCmd)

	return mcpCmd
}

func scopeProviderFromFlags(base sdk.ToolProvider, flagAllow, envAllow string) sdk.ToolProvider {
	if base == nil {
		return nil
	}
	raw := strings.TrimSpace(flagAllow)
	if raw == "" {
		raw = strings.TrimSpace(envAllow)
	}
	if raw == "" {
		return base
	}
	parts := strings.Split(raw, ",")
	allowlist := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			allowlist = append(allowlist, trimmed)
		}
	}
	if len(allowlist) == 0 {
		return base
	}
	return builtin.ScopeToolProvider(base, allowlist)
}

func attachCallerContextFromEnv(ctx context.Context, deps *runtimeDeps) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	tok := strings.TrimSpace(os.Getenv(execrt.EnvCallerToken))
	envAgent := strings.TrimSpace(os.Getenv(execrt.EnvCallerAgent))
	if envAgent == "" {
		envAgent = strings.TrimSpace(os.Getenv("XTWIN_AGENT"))
	}
	if tok != "" {
		ctx = execrt.WithCallerToken(ctx, tok)
		var dataDir string
		if deps != nil && deps.cfg != nil {
			dataDir = deps.cfg.Workspace.DataDir
		}
		if key, err := execrt.ResolveCallerHMACKey(dataDir); err == nil {
			ctx = execrt.WithCallerHMACKey(ctx, key)
			if claims, vErr := execrt.VerifyCallerToken(key, tok, time.Now().UTC()); vErr == nil {
				if envAgent != "" {
					ctx = sdk.WithAgentName(ctx, envAgent)
				} else {
					ctx = sdk.WithAgentName(ctx, claims.AgentName)
				}
			}
		}
		return ctx
	}
	if envAgent != "" && deps != nil && deps.Handoffs != nil {
		// Reject unsigned XTWIN_AGENT / XTWIN_CALLER_AGENT spoofing when calling task__handoff.
		deps.Handoffs.SetRequireCallerToken(true)
	}
	return ctx
}

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpWireTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpWireContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpWireCallResult struct {
	Content []mcpWireContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

// serveMCPStdio runs a pure-Go line-delimited JSON-RPC 2.0 MCP server over in/out.
func serveMCPStdio(ctx context.Context, in io.Reader, out io.Writer, provider sdk.ToolProvider) error {
	if in == nil || out == nil {
		return errcode.ErrParamInvalid.WithMsg("stdin and stdout streams are required for mcp serve --stdio")
	}
	if provider == nil {
		return errcode.ErrConfigInvalid.WithMsg("tool provider is not configured")
	}
	if ctx == nil {
		return errcode.ErrParamInvalid.WithMsg("context is required for mcp serve --stdio")
	}

	reader := bufio.NewReaderSize(in, 64*1024)
	var writeMu sync.Mutex
	writeResp := func(resp mcpRPCResponse) error {
		b, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		writeMu.Lock()
		_, wErr := out.Write(b)
		writeMu.Unlock()
		return wErr
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			resp, hasResp := handleMCPJSONRPCRequest(ctx, provider, trimmed)
			if hasResp {
				if err := writeResp(resp); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func handleMCPJSONRPCRequest(ctx context.Context, provider sdk.ToolProvider, raw []byte) (mcpRPCResponse, bool) {
	var req mcpRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: jsonRPCErrParseError, Message: "invalid JSON-RPC payload"},
		}, true
	}

	trimmedID := bytes.TrimSpace(req.ID)
	isNotification := len(trimmedID) == 0 || bytes.Equal(trimmedID, []byte("null"))
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		if isNotification {
			return mcpRPCResponse{}, false
		}
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Error:   &mcpRPCError{Code: jsonRPCErrInvalidRequest, Message: "unsupported jsonrpc version"},
		}, true
	}

	if isNotification {
		return mcpRPCResponse{}, false
	}

	switch strings.TrimSpace(req.Method) {
	case "initialize":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Result: map[string]any{
				"protocolVersion": mcpServerProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "xtwin",
					"version": version.Version,
				},
			},
		}, true

	case "ping":
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Result:  map[string]any{},
		}, true

	case "tools/list":
		defs, err := provider.ListTools(ctx)
		if err != nil {
			return mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      trimmedID,
				Error:   &mcpRPCError{Code: -32000, Message: logger.RedactSecrets(err.Error())},
			}, true
		}
		wireTools := make([]mcpWireTool, 0, len(defs))
		for _, d := range defs {
			schema := d.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			wireTools = append(wireTools, mcpWireTool{
				Name:        d.QualifiedName,
				Description: d.Description,
				InputSchema: schema,
			})
		}
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Result:  map[string]any{"tools": wireTools},
		}, true

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if len(bytes.TrimSpace(req.Params)) == 0 {
			return mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      trimmedID,
				Error:   &mcpRPCError{Code: jsonRPCErrInvalidParams, Message: "tools/call params are required"},
			}, true
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      trimmedID,
				Error:   &mcpRPCError{Code: jsonRPCErrInvalidParams, Message: "invalid tools/call params"},
			}, true
		}
		name := strings.TrimSpace(params.Name)
		if name == "" {
			return mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      trimmedID,
				Error:   &mcpRPCError{Code: jsonRPCErrInvalidParams, Message: "tools/call params.name is required"},
			}, true
		}
		argsStr := strings.TrimSpace(string(params.Arguments))
		if argsStr == "" || argsStr == "null" {
			argsStr = "{}"
		}
		res, err := provider.CallTool(ctx, name, argsStr)
		if err != nil {
			if errors.Is(err, errcode.ErrParamInvalid) && strings.Contains(strings.ToLower(err.Error()), "unknown") {
				return mcpRPCResponse{
					JSONRPC: "2.0",
					ID:      trimmedID,
					Error:   &mcpRPCError{Code: jsonRPCErrMethodNotFound, Message: fmt.Sprintf("unknown tool: %s", name)},
				}, true
			}
			return mcpRPCResponse{
				JSONRPC: "2.0",
				ID:      trimmedID,
				Result: mcpWireCallResult{
					Content: []mcpWireContent{{Type: "text", Text: logger.RedactSecrets(err.Error())}},
					IsError: true,
				},
			}, true
		}
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Result: mcpWireCallResult{
				Content: []mcpWireContent{{Type: "text", Text: res.Content}},
				IsError: res.IsError,
			},
		}, true

	default:
		return mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      trimmedID,
			Error:   &mcpRPCError{Code: jsonRPCErrMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}, true
	}
}

// Package mcp implements XTwin's pure-Go Model Context Protocol (MCP) Client runtime
// supporting both stdio subprocess servers and Streamable HTTP / SSE servers.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	mcpProtocolVersion = "2024-11-05"
	transportStdio     = "stdio"
	transportHTTP      = "http"
)

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpToolWire struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

type mcpToolsListResult struct {
	Tools []mcpToolWire `json:"tools"`
}

type mcpToolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type mcpToolCallResult struct {
	Content []mcpToolContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

type serverClient interface {
	Initialize(ctx context.Context) error
	ListTools(ctx context.Context) ([]mcpToolWire, error)
	CallTool(ctx context.Context, name string, args map[string]any) (sdk.ToolCallResult, error)
	Close() error
}

// ─── stdio Transport ─────────────────────────────────────────────────────────

type stdioClient struct {
	cfg         config.MCPServerConfig
	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      *bufio.Scanner
	nextID      atomic.Int64
	initialized bool
}

func newStdioClient(cfg config.MCPServerConfig) *stdioClient {
	return &stdioClient{cfg: cfg}
}

func (c *stdioClient) startLocked() error {
	if c.cmd != nil {
		return nil
	}
	if len(c.cfg.Command) == 0 || strings.TrimSpace(c.cfg.Command[0]) == "" {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("mcp server %q missing command", c.cfg.Name))
	}
	cmd := exec.Command(c.cfg.Command[0], c.cfg.Command[1:]...) // #nosec G204 -- explicit user-configured MCP server command
	cmd.Env = os.Environ()
	for k, v := range c.cfg.Env {
		if strings.TrimSpace(k) != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errcode.ErrPluginFailed.Wrap(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return errcode.ErrPluginFailed.Wrap(err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("failed starting mcp server %q: %s", c.cfg.Name, logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	c.cmd = cmd
	c.stdin = stdin
	c.stdout = scanner
	return nil
}

func (c *stdioClient) Initialize(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initialized {
		return nil
	}
	if err := c.startLocked(); err != nil {
		return err
	}
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "xtwin",
			"version": version.Version,
		},
	}
	if _, err := c.callLocked(ctx, "initialize", params); err != nil {
		c.closeLocked()
		return err
	}
	// Send initialized notification (best effort, no response expected).
	_ = c.notifyLocked("notifications/initialized", map[string]any{})
	c.initialized = true
	return nil
}

func (c *stdioClient) ListTools(ctx context.Context) ([]mcpToolWire, error) {
	if err := c.Initialize(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := c.callLocked(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out mcpToolsListResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp server %q returned invalid tools/list JSON", c.cfg.Name)).Wrap(err)
	}
	return out.Tools, nil
}

func (c *stdioClient) CallTool(ctx context.Context, name string, args map[string]any) (sdk.ToolCallResult, error) {
	if err := c.Initialize(ctx); err != nil {
		return sdk.ToolCallResult{}, err
	}
	if args == nil {
		args = map[string]any{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := c.callLocked(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return parseToolCallResult(raw), nil
}

func (c *stdioClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
	return nil
}

func (c *stdioClient) closeLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	if c.cmd != nil {
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.stdout = nil
	c.initialized = false
}

func (c *stdioClient) notifyLocked(method string, params any) error {
	if c.stdin == nil {
		return nil
	}
	b, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = c.stdin.Write(b)
	return err
}

func (c *stdioClient) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.stdin == nil || c.stdout == nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp server %q process is not running", c.cfg.Name))
	}
	id := c.nextID.Add(1)
	b, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	b = append(b, '\n')
	if _, err := c.stdin.Write(b); err != nil {
		c.closeLocked()
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp server %q write failed", c.cfg.Name)).Wrap(err)
	}

	type readRes struct {
		raw json.RawMessage
		err error
	}
	ch := make(chan readRes, 1)
	go func() {
		raw, rErr := readMatchingResponse(c.stdout, id)
		ch <- readRes{raw: raw, err: rErr}
	}()

	select {
	case <-ctx.Done():
		c.closeLocked()
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp server %q timed out on %s", c.cfg.Name, method)).Wrap(ctx.Err())
	case res := <-ch:
		return res.raw, res.err
	}
}

func readMatchingResponse(scanner *bufio.Scanner, wantID int64) (json.RawMessage, error) {
	wantStr := fmt.Sprintf("%d", wantID)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] != '{' {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if len(resp.ID) == 0 {
			continue // server-initiated notification
		}
		gotID := strings.Trim(strings.TrimSpace(string(resp.ID)), `"`)
		if gotID != wantStr {
			continue
		}
		if resp.Error != nil {
			return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp error (%d): %s", resp.Error.Code, logger.RedactSecrets(resp.Error.Message)))
		}
		return resp.Result, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	return nil, errcode.ErrPluginFailed.WithMsg("mcp server closed stdout unexpectedly")
}

// ─── Streamable HTTP Transport ───────────────────────────────────────────────

type httpClient struct {
	cfg         config.MCPServerConfig
	client      *http.Client
	mu          sync.Mutex
	sessionID   string
	initialized bool
	nextID      atomic.Int64
}

func newHTTPClient(cfg config.MCPServerConfig) *httpClient {
	return &httpClient{
		cfg:    cfg,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

func (h *httpClient) Initialize(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized {
		return nil
	}
	if strings.TrimSpace(h.cfg.URL) == "" {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("mcp server %q missing url", h.cfg.Name))
	}
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "xtwin",
			"version": version.Version,
		},
	}
	if _, err := h.callLocked(ctx, "initialize", params); err != nil {
		return err
	}
	h.initialized = true
	return nil
}

func (h *httpClient) ListTools(ctx context.Context) ([]mcpToolWire, error) {
	if err := h.Initialize(ctx); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, err := h.callLocked(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out mcpToolsListResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp server %q returned invalid tools/list JSON", h.cfg.Name)).Wrap(err)
	}
	return out.Tools, nil
}

func (h *httpClient) CallTool(ctx context.Context, name string, args map[string]any) (sdk.ToolCallResult, error) {
	if err := h.Initialize(ctx); err != nil {
		return sdk.ToolCallResult{}, err
	}
	if args == nil {
		args = map[string]any{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, err := h.callLocked(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return parseToolCallResult(raw), nil
}

func (h *httpClient) Close() error { return nil }

func (h *httpClient) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := h.nextID.Add(1)
	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if h.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", h.sessionID)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}
	for k, v := range h.cfg.Env {
		if strings.HasPrefix(strings.ToUpper(k), "HEADER_") {
			hdr := strings.ReplaceAll(strings.TrimPrefix(k, "HEADER_"), "_", "-")
			req.Header.Set(hdr, v)
		}
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp http server %q unreachable: %s", h.cfg.Name, logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		h.sessionID = sid
	}
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp http server %q HTTP %d: %s", h.cfg.Name, resp.StatusCode, logger.RedactSecrets(strings.TrimSpace(string(rawBytes)))))
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	jsonPayload := bytes.TrimSpace(rawBytes)
	if strings.Contains(contentType, "text/event-stream") {
		jsonPayload = extractSSEJSON(rawBytes)
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(jsonPayload, &rpcResp); err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp http server %q returned invalid JSON-RPC", h.cfg.Name)).Wrap(err)
	}
	if rpcResp.Error != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp error (%d): %s", rpcResp.Error.Code, logger.RedactSecrets(rpcResp.Error.Message)))
	}
	return rpcResp.Result, nil
}

func extractSSEJSON(raw []byte) []byte {
	var last []byte
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if strings.HasPrefix(data, "{") {
				last = []byte(data)
			}
		}
	}
	if len(last) > 0 {
		return last
	}
	return bytes.TrimSpace(raw)
}

func parseToolCallResult(raw json.RawMessage) sdk.ToolCallResult {
	var parsed mcpToolCallResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return sdk.ToolCallResult{Content: strings.TrimSpace(string(raw))}
	}
	parts := make([]string, 0, len(parsed.Content))
	for _, item := range parsed.Content {
		if t := strings.TrimSpace(item.Text); t != "" {
			parts = append(parts, t)
		}
	}
	content := strings.Join(parts, "\n")
	if content == "" {
		content = strings.TrimSpace(string(raw))
	}
	return sdk.ToolCallResult{
		Content: content,
		IsError: parsed.IsError,
	}
}

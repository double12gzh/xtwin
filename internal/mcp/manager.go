package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

var reToolIdentUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

type toolBinding struct {
	serverName string
	rawName    string
}

// Manager implements sdk.ToolProvider across all MCP servers declared in workspace config.
type Manager struct {
	configs  []config.MCPServerConfig
	mu       sync.RWMutex
	clients  map[string]serverClient
	bindings map[string]toolBinding
}

// NewManager constructs an MCP Manager for the configured MCP servers.
func NewManager(servers []config.MCPServerConfig) *Manager {
	m := &Manager{
		configs:  append([]config.MCPServerConfig(nil), servers...),
		clients:  make(map[string]serverClient, len(servers)),
		bindings: make(map[string]toolBinding),
	}
	for _, sc := range servers {
		name := strings.TrimSpace(sc.Name)
		if name == "" {
			continue
		}
		transport := strings.ToLower(strings.TrimSpace(sc.Transport))
		if transport == "" {
			if sc.URL != "" {
				transport = transportHTTP
			} else {
				transport = transportStdio
			}
		}
		switch transport {
		case transportHTTP, "streamable_http", "streamablehttp":
			m.clients[name] = newHTTPClient(sc)
		default:
			m.clients[name] = newStdioClient(sc)
		}
	}
	return m
}

// ListTools discovers tools from all configured MCP servers and returns sorted ToolDefinitions.
func (m *Manager) ListTools(ctx context.Context) ([]sdk.ToolDefinition, error) {
	if len(m.configs) == 0 {
		return nil, nil
	}
	var (
		allTools []sdk.ToolDefinition
		firstErr error
	)
	for _, sc := range m.configs {
		name := strings.TrimSpace(sc.Name)
		cli := m.client(name)
		if cli == nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		wireTools, err := cli.ListTools(callCtx)
		cancel()
		if err != nil {
			logger.Warn(ctx, "mcp server tool discovery failed",
				zap.String("server", name),
				zap.Error(err),
			)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		m.mu.Lock()
		for _, wt := range wireTools {
			qual := QualifyToolName(name, wt.Name)
			m.bindings[qual] = toolBinding{serverName: name, rawName: wt.Name}
			schema := wt.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			allTools = append(allTools, sdk.ToolDefinition{
				Server:        name,
				Name:          wt.Name,
				QualifiedName: qual,
				Description:   wt.Description,
				InputSchema:   schema,
			})
		}
		m.mu.Unlock()
	}

	sort.Slice(allTools, func(i, j int) bool {
		return allTools[i].QualifiedName < allTools[j].QualifiedName
	})
	if len(allTools) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return allTools, nil
}

// CallTool invokes a qualified MCP tool (`<server>__<tool>`) with JSON arguments.
func (m *Manager) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	binding, ok := m.lookupBinding(qualifiedName)
	if !ok {
		// Refresh tool discovery lazily in case CallTool was invoked before ListTools.
		if _, err := m.ListTools(ctx); err != nil {
			return sdk.ToolCallResult{}, err
		}
		binding, ok = m.lookupBinding(qualifiedName)
	}
	if !ok {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("unknown MCP tool %q", qualifiedName)).
			WithHint("run 'xtwin mcp list' to see available qualified tool names")
	}
	cli := m.client(binding.serverName)
	if cli == nil {
		return sdk.ToolCallResult{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("mcp client %q not initialized", binding.serverName))
	}

	args := map[string]any{}
	if trimmed := strings.TrimSpace(argsJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid tool arguments JSON: %v", err)).Wrap(err)
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return cli.CallTool(callCtx, binding.rawName, args)
}

// Health probes each configured MCP server concurrently and returns per-server HealthReports.
func (m *Manager) Health(ctx context.Context) []sdk.HealthReport {
	if len(m.configs) == 0 {
		return nil
	}
	slots := make([]*sdk.HealthReport, len(m.configs))
	var wg sync.WaitGroup
	for i, sc := range m.configs {
		name := strings.TrimSpace(sc.Name)
		cli := m.client(name)
		if cli == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, serverName string, c serverClient) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			tools, err := c.ListTools(probeCtx)
			cancel()
			if err != nil {
				rep := sdk.HealthReport{
					Name:       "mcp:" + serverName,
					Kind:       "mcp",
					State:      sdk.HealthWarning,
					Detail:     logger.RedactSecrets(err.Error()),
					ActionHint: fmt.Sprintf("verify mcp_servers[%s] command/url and runtime dependencies", serverName),
				}
				slots[idx] = &rep
				return
			}
			rep := sdk.HealthReport{
				Name:   "mcp:" + serverName,
				Kind:   "mcp",
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("connected (%d tool(s) discovered)", len(tools)),
			}
			slots[idx] = &rep
		}(i, name, cli)
	}
	wg.Wait()

	reports := make([]sdk.HealthReport, 0, len(slots))
	for _, rep := range slots {
		if rep != nil {
			reports = append(reports, *rep)
		}
	}
	return reports
}

// Close shuts down all active MCP server subprocesses cleanly.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cli := range m.clients {
		_ = cli.Close()
	}
	return nil
}

func (m *Manager) client(name string) serverClient {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clients[name]
}

func (m *Manager) lookupBinding(qualifiedName string) (toolBinding, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.bindings[qualifiedName]
	return b, ok
}

// QualifyToolName converts (server, tool) into an OpenAI-safe function name `<server>__<tool>`.
func QualifyToolName(server, tool string) string {
	s := strings.Trim(reToolIdentUnsafe.ReplaceAllString(strings.TrimSpace(server), "_"), "_")
	t := strings.Trim(reToolIdentUnsafe.ReplaceAllString(strings.TrimSpace(tool), "_"), "_")
	if s == "" {
		s = "mcp"
	}
	if t == "" {
		t = "tool"
	}
	return s + "__" + t
}

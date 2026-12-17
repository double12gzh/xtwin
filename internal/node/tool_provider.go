package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ToolProvider exposes configured RemoteNodes as MCP-compatible `node__*` tools (`sdk.ToolProvider`).
type ToolProvider struct {
	mu          sync.Mutex
	defaultNode string
	hasWritable bool
	configs     map[string]config.RemoteNodeConfig
	clients     map[string]*Client
}

// NewToolProvider constructs a sdk.ToolProvider backed by `remote_nodes` in config.yaml.
func NewToolProvider(nodes map[string]config.RemoteNodeConfig) *ToolProvider {
	if len(nodes) == 0 {
		return nil
	}
	rpcNames := make([]string, 0, len(nodes))
	cp := make(map[string]config.RemoteNodeConfig, len(nodes))
	hasWritable := false
	for k, v := range nodes {
		clean := strings.TrimSpace(k)
		if clean == "" {
			continue
		}
		cp[clean] = v
		if v.EffectiveTransport() == config.RemoteNodeTransportNodeRPC {
			rpcNames = append(rpcNames, clean)
			if !v.Readonly {
				hasWritable = true
			}
		}
	}
	if len(cp) == 0 {
		return nil
	}
	sort.Strings(rpcNames)
	def := ""
	if len(rpcNames) == 1 {
		def = rpcNames[0]
	}
	return &ToolProvider{
		defaultNode: def,
		hasWritable: hasWritable,
		configs:     cp,
		clients:     make(map[string]*Client, len(cp)),
	}
}

// ListTools returns `node__read_file`, `node__list_dir`, `node__git_status`, `node__git_diff`,
// `node__git_log`, plus non-readonly `node__git_fetch` and `node__switch_or_worktree` when writable nodes exist.
func (p *ToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || len(p.configs) == 0 {
		return nil, nil
	}
	tools := []sdk.ToolDefinition{
		{
			Server:        "node",
			Name:          "read_file",
			QualifiedName: ToolNodeReadFile,
			Description:   "Read a bounded slice of a regular file inside a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":   map[string]any{"type": "string", "description": "Configured remote_nodes key (optional when only one node is configured)."},
					"path":   map[string]any{"type": "string", "description": "Relative or confined file path."},
					"offset": map[string]any{"type": "integer", "description": "Byte offset (>=0)."},
					"limit":  map[string]any{"type": "integer", "description": "Max bytes to read (<=262144)."},
				},
				"required": []string{"path"},
			},
		},
		{
			Server:        "node",
			Name:          "list_dir",
			QualifiedName: ToolNodeListDir,
			Description:   "List directory entries inside a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined directory path (defaults to root)."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_status",
			QualifiedName: ToolNodeGitStatus,
			Description:   "Inspect git working tree status for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined repository path."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_diff",
			QualifiedName: ToolNodeGitDiff,
			Description:   "Inspect parameterized git diff for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined repository path."},
					"base": map[string]any{"type": "string", "description": "Optional base commit/branch ref."},
					"file": map[string]any{"type": "string", "description": "Optional relative file filter."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_log",
			QualifiedName: ToolNodeGitLog,
			Description:   "Read recent one-line git commit history for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":  map[string]any{"type": "string"},
					"path":  map[string]any{"type": "string", "description": "Relative or confined repository path."},
					"limit": map[string]any{"type": "integer", "description": "Maximum commits to return (default 20, max 100)."},
				},
			},
		},
	}

	if p.hasWritable {
		tools = append(tools,
			sdk.ToolDefinition{
				Server:        "node",
				Name:          "git_fetch",
				QualifiedName: ToolNodeGitFetch,
				Description:   "Fetch remote tracking refs for a repository on a non-readonly remote node.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node":   map[string]any{"type": "string"},
						"repo":   map[string]any{"type": "string", "description": "Relative or confined repository path."},
						"remote": map[string]any{"type": "string", "description": "Remote name (default origin)."},
						"prune":  map[string]any{"type": "boolean", "description": "Prune deleted remote branches."},
					},
					"required": []string{"repo"},
				},
			},
			sdk.ToolDefinition{
				Server:        "node",
				Name:          "switch_or_worktree",
				QualifiedName: ToolNodeSwitchOrWorktree,
				Description:   "Create a confined worktree under allowed_worktree_roots or switch branches on a non-readonly remote node.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node":     map[string]any{"type": "string"},
						"repo":     map[string]any{"type": "string", "description": "Relative or confined repository path."},
						"branch":   map[string]any{"type": "string", "description": "Branch name to switch to or create."},
						"worktree": map[string]any{"type": "string", "description": "Optional target worktree path under allowed_worktree_roots."},
						"create":   map[string]any{"type": "boolean", "description": "Create branch when switching in-place."},
					},
					"required": []string{"repo", "branch"},
				},
			},
		)
	}
	return tools, nil
}

// CallTool executes one `node__*` tool call against the target RemoteNodeClient.
func (p *ToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || len(p.configs) == 0 {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("no remote_nodes configured")
	}
	var args struct {
		Node     string `json:"node"`
		Path     string `json:"path"`
		Repo     string `json:"repo"`
		Base     string `json:"base"`
		File     string `json:"file"`
		Remote   string `json:"remote"`
		Branch   string `json:"branch"`
		Worktree string `json:"worktree"`
		Create   bool   `json:"create"`
		Prune    bool   `json:"prune"`
		Offset   int64  `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if raw := strings.TrimSpace(argsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for node tool").Wrap(err)
		}
	}
	cli, cfg, err := p.resolveClientAndConfig(args.Node)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	repoRel := strings.TrimSpace(args.Repo)
	if repoRel == "" {
		repoRel = strings.TrimSpace(args.Path)
	}

	switch qualifiedName {
	case ToolNodeReadFile:
		res, callErr := cli.ReadFile(ctx, args.Path, args.Offset, args.Limit)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeListDir:
		res, callErr := cli.ListDir(ctx, args.Path)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeGitStatus:
		out, callErr := cli.GitStatus(ctx, repoRel)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	case ToolNodeGitDiff:
		out, callErr := cli.GitDiff(ctx, repoRel, args.Base, args.File)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	case ToolNodeGitLog:
		out, callErr := cli.GitLog(ctx, repoRel, args.Limit)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	case ToolNodeGitFetch:
		if cfg.Readonly {
			return sdk.ToolCallResult{}, errcode.ErrUnauthorized.WithMsg("node__git_fetch is prohibited on readonly remote node")
		}
		res, callErr := cli.GitFetch(ctx, GitFetchParams{
			Repo:   repoRel,
			Remote: args.Remote,
			Prune:  args.Prune,
		})
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeSwitchOrWorktree:
		if cfg.Readonly {
			return sdk.ToolCallResult{}, errcode.ErrUnauthorized.WithMsg("node__switch_or_worktree is prohibited on readonly remote node")
		}
		res, callErr := cli.GitSwitchOrWorktree(ctx, SwitchOrWorktreeParams{
			Repo:     repoRel,
			Branch:   args.Branch,
			Worktree: args.Worktree,
			Create:   args.Create,
		})
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown node tool %q", qualifiedName))
	}
}

func (p *ToolProvider) resolveClientAndConfig(requested string) (*Client, config.RemoteNodeConfig, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = p.defaultNode
	}
	if name == "" {
		return nil, config.RemoteNodeConfig{}, errcode.ErrParamMissing.WithMsg("node parameter is required when multiple remote_nodes are configured")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	cfg, ok := p.configs[name]
	if !ok {
		return nil, config.RemoteNodeConfig{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown remote node %q", name))
	}
	if cfg.EffectiveTransport() == config.RemoteNodeTransportSSHExec {
		return nil, cfg, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("remote node %q uses transport %q and does not support node_rpc fs/git tools", name, config.RemoteNodeTransportSSHExec))
	}
	if c, ok := p.clients[name]; ok {
		return c, cfg, nil
	}
	cli, err := NewClient(name, cfg)
	if err != nil {
		return nil, config.RemoteNodeConfig{}, err
	}
	p.clients[name] = cli
	return cli, cfg, nil
}

// Health pings each configured remote node concurrently for `xtwin doctor`.
func (p *ToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	if p == nil || len(p.configs) == 0 {
		return nil
	}
	names := make([]string, 0, len(p.configs))
	for k := range p.configs {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]sdk.HealthReport, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, nodeName string) {
			defer wg.Done()
			out[idx] = p.probeNodeHealth(ctx, nodeName)
		}(i, name)
	}
	wg.Wait()
	return out
}

func (p *ToolProvider) probeNodeHealth(ctx context.Context, name string) sdk.HealthReport {
	p.mu.Lock()
	rawCfg := p.configs[name]
	p.mu.Unlock()
	if rawCfg.EffectiveTransport() == config.RemoteNodeTransportSSHExec {
		res, pErr := PingSSHNode(ctx, rawCfg, 10*time.Second)
		if pErr != nil {
			return sdk.HealthReport{
				Name:       "node:" + name,
				Kind:       "remote_node",
				State:      sdk.HealthWarning,
				Detail:     logger.RedactSecrets(pErr.Error()),
				ActionHint: "verify SSH connectivity to ssh_exec remote host",
			}
		}
		return sdk.HealthReport{
			Name:   "node:" + name,
			Kind:   "remote_node",
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("transport=ssh_exec host=%s allowed_commands=%v", res.Host, rawCfg.AllowedCommands),
		}
	}
	cli, _, err := p.resolveClientAndConfig(name)
	if err != nil {
		return sdk.HealthReport{
			Name:   "node:" + name,
			Kind:   "remote_node",
			State:  sdk.HealthDanger,
			Detail: logger.RedactSecrets(err.Error()),
		}
	}
	ping, pErr := cli.Ping(ctx)
	if pErr != nil || !ping.OK {
		detail := "ping failed"
		if pErr != nil {
			detail = logger.RedactSecrets(pErr.Error())
		}
		return sdk.HealthReport{
			Name:       "node:" + name,
			Kind:       "remote_node",
			State:      sdk.HealthWarning,
			Detail:     detail,
			ActionHint: "verify SSH connectivity and 'xtwin' binary on remote host",
		}
	}
	detail := fmt.Sprintf("allowed_root=%s readonly=%v", ping.AllowedRoot, ping.Readonly)
	if ping.AllowedRoot == "" {
		detail = fmt.Sprintf("repo_roots=%v worktree_roots=%v readonly=%v", ping.AllowedRepoRoots, ping.AllowedWorktreeRoots, ping.Readonly)
	}
	return sdk.HealthReport{
		Name:   "node:" + name,
		Kind:   "remote_node",
		State:  sdk.HealthHealthy,
		Detail: detail,
	}
}

// Close closes all active remote node subprocesses.
func (p *ToolProvider) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for name, cli := range p.clients {
		if err := cli.Close(); err != nil && firstErr == nil {
			firstErr = errors.Join(firstErr, err)
		}
		delete(p.clients, name)
	}
	return firstErr
}

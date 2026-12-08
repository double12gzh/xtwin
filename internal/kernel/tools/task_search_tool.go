package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskSearch is the qualified built-in tool name for searching local tasks and audit logs via FTS5 BM25.
	ToolNameTaskSearch = "task__search"
	toolActionSearch   = "search"

	taskSearchScopeAll    = "all"
	taskSearchScopeTasks  = "tasks"
	taskSearchScopeAudits = "audits"
	defaultTaskSearchLim  = 10
	maxTaskSearchLim      = 50
)

// TaskSearchToolProvider exposes `task__search` over local SQLite FTS5 / PostgreSQL task & audit search.
type TaskSearchToolProvider struct {
	search store.TaskAuditSearchStore
}

// NewTaskSearchToolProvider constructs a read-only TaskSearchToolProvider backed by searchStore.
func NewTaskSearchToolProvider(searchStore store.TaskAuditSearchStore) *TaskSearchToolProvider {
	if store.IsNil(searchStore) {
		return nil
	}
	return &TaskSearchToolProvider{search: searchStore}
}

// ListTools returns the `task__search` tool definition.
func (p *TaskSearchToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || store.IsNil(p.search) {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        guard.ToolServerTask,
			Name:          toolActionSearch,
			QualifiedName: ToolNameTaskSearch,
			Description:   "Search local historical tasks and audit logs by error code, keyword, repo, or CJK phrase using BM25 ranking.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query (error signature like HTTP-502, identifier, CJK phrase, or keywords).",
					},
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{taskSearchScopeAll, taskSearchScopeTasks, taskSearchScopeAudits},
						"description": "Search scope: all (default), tasks, or audits.",
					},
					"status": map[string]any{
						"type":        "string",
						"description": "Optional task status filter (e.g. open, pr_open, merged, closed).",
					},
					"repo": map[string]any{
						"type":        "string",
						"description": "Optional task repository filter.",
					},
					"agent_name": map[string]any{
						"type":        "string",
						"description": "Optional task agent_name filter.",
					},
					"action": map[string]any{
						"type":        "string",
						"description": "Optional audit action filter.",
					},
					"actor": map[string]any{
						"type":        "string",
						"description": "Optional audit actor filter.",
					},
					"target": map[string]any{
						"type":        "string",
						"description": "Optional audit target filter.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum matches per category (default 10, max 50).",
					},
				},
				"required": []string{"query"},
			},
		},
	}, nil
}

type taskSearchArgs struct {
	Query     string `json:"query"`
	Q         string `json:"q"`
	Scope     string `json:"scope"`
	Status    string `json:"status"`
	Repo      string `json:"repo"`
	AgentName string `json:"agent_name"`
	Action    string `json:"action"`
	Actor     string `json:"actor"`
	Target    string `json:"target"`
	Limit     int    `json:"limit"`
}

// TaskSearchOutput represents the JSON payload returned by `task__search`.
type TaskSearchOutput struct {
	Query  string                   `json:"query"`
	Scope  string                   `json:"scope"`
	Tasks  []store.TaskSearchMatch  `json:"tasks"`
	Audits []store.AuditSearchMatch `json:"audits"`
	Total  int                      `json:"total"`
}

// CallTool executes `task__search` against the local TaskAuditSearchStore.
func (p *TaskSearchToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || store.IsNil(p.search) {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task search store is not configured")
	}
	if qualifiedName != ToolNameTaskSearch {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task search tool %q", qualifiedName))
	}

	var args taskSearchArgs
	raw := strings.TrimSpace(argsJSON)
	if raw == "" {
		raw = "{}"
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__search").Wrap(err)
	}

	query := strings.TrimSpace(guard.NonEmpty(args.Query, args.Q))
	if query == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("query is required for task__search")
	}

	scope := strings.ToLower(strings.TrimSpace(args.Scope))
	if scope == "" {
		scope = taskSearchScopeAll
	}
	switch scope {
	case taskSearchScopeAll, taskSearchScopeTasks, taskSearchScopeAudits:
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported task__search scope %q", args.Scope))
	}

	limit := args.Limit
	if limit <= 0 {
		limit = defaultTaskSearchLim
	}
	if limit > maxTaskSearchLim {
		limit = maxTaskSearchLim
	}

	out := TaskSearchOutput{
		Query:  query,
		Scope:  scope,
		Tasks:  []store.TaskSearchMatch{},
		Audits: []store.AuditSearchMatch{},
	}

	if scope == taskSearchScopeAll || scope == taskSearchScopeTasks {
		matches, err := p.search.SearchTasksFTS(ctx, query, store.TaskSearchFilter{
			Status:    strings.TrimSpace(args.Status),
			Repo:      strings.TrimSpace(args.Repo),
			AgentName: strings.TrimSpace(args.AgentName),
			Limit:     limit,
		})
		if err != nil {
			return sdk.ToolCallResult{}, err
		}
		for i := range matches {
			matches[i].Task.Title = logger.RedactSecrets(matches[i].Task.Title)
		}
		out.Tasks = matches
	}

	if scope == taskSearchScopeAll || scope == taskSearchScopeAudits {
		matches, err := p.search.SearchAuditsFTS(ctx, query, store.AuditSearchFilter{
			Action: strings.TrimSpace(args.Action),
			Actor:  strings.TrimSpace(args.Actor),
			Target: strings.TrimSpace(args.Target),
			Limit:  limit,
		})
		if err != nil {
			return sdk.ToolCallResult{}, err
		}
		for i := range matches {
			matches[i].Audit.Summary = logger.RedactSecrets(matches[i].Audit.Summary)
		}
		out.Audits = matches
	}

	out.Total = len(out.Tasks) + len(out.Audits)
	encoded, err := json.Marshal(out)
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(encoded)}, nil
}

// Health returns nil so in-process task search does not add external MCP noise.
func (p *TaskSearchToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for TaskSearchToolProvider.
func (p *TaskSearchToolProvider) Close() error {
	return nil
}

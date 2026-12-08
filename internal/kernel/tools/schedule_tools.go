package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Qualified built-in schedule tool names exposed by ScheduleToolProvider.
const (
	// ToolNameScheduleList lists one-shot scheduled actions.
	ToolNameScheduleList = "schedule__list"
	// ToolNameScheduleGet fetches a single scheduled action by ID.
	ToolNameScheduleGet = "schedule__get"
	// ToolNameScheduleCreate schedules a one-shot future agent action.
	ToolNameScheduleCreate = "schedule__create"
	// ToolNameScheduleCancel cancels a pending one-shot scheduled action.
	ToolNameScheduleCancel = "schedule__cancel"
	// ToolServerSchedule is the server name exposed by ScheduleToolProvider.
	ToolServerSchedule = "schedule"

	toolActionSchedList  = "list"
	toolActionSchedGet   = "get"
	toolActionSchedNew   = "create"
	toolActionSchedAbort = "cancel"
)

// ScheduleToolProvider exposes built-in `schedule__*` tools for inspecting, creating, and cancelling scheduled actions.
type ScheduleToolProvider struct {
	sched        store.ScheduledActionStore
	audits       store.AuditStore
	router       *intake.Router
	defaultAgent string
}

// NewScheduleToolProvider constructs a ScheduleToolProvider backed by store.ScheduledActionStore.
func NewScheduleToolProvider(sched store.ScheduledActionStore, audits store.AuditStore, router *intake.Router, cfg *config.Config) *ScheduleToolProvider {
	if store.IsNil(sched) {
		return nil
	}
	defaultAgent := ""
	if cfg != nil {
		defaultAgent = strings.TrimSpace(cfg.Roles.Default)
	}
	return &ScheduleToolProvider{
		sched:        sched,
		audits:       audits,
		router:       router,
		defaultAgent: defaultAgent,
	}
}

// ListTools returns the `schedule__*` tool definitions.
func (p *ScheduleToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.sched == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        ToolServerSchedule,
			Name:          toolActionSchedList,
			QualifiedName: ToolNameScheduleList,
			Description:   "List one-shot scheduled actions, optionally filtered by status (pending, consumed, cancelled, failed, expired).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"", store.ScheduledActionStatusPending, store.ScheduledActionStatusConsumed, store.ScheduledActionStatusCancelled, store.ScheduledActionStatusFailed, store.ScheduledActionStatusExpired},
						"description": "Optional status filter.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of scheduled actions to return (default 50, max 200).",
					},
				},
			},
		},
		{
			Server:        ToolServerSchedule,
			Name:          toolActionSchedGet,
			QualifiedName: ToolNameScheduleGet,
			Description:   "Fetch a single scheduled action by ID (including expires_at and post_check_status).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Scheduled action ID (e.g. SCH-...).",
					},
				},
				"required": []string{"id"},
			},
		},
		{
			Server:        ToolServerSchedule,
			Name:          toolActionSchedNew,
			QualifiedName: ToolNameScheduleCreate,
			Description:   "Schedule a one-shot future agent action with optional expiry and delayed read-only post-check.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"at": map[string]any{
						"type":        "string",
						"description": "Execution time (+15m, +2h, HH:MM, or RFC3339).",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Instruction prompt dispatched to target_agent at run_at.",
					},
					"target_agent": map[string]any{
						"type":        "string",
						"description": "Optional target agent name (defaults to workspace default role).",
					},
					"expires_at": map[string]any{
						"type":        "string",
						"description": "Optional expiry time (+1h, HH:MM, or RFC3339; must follow run_at).",
					},
					"post_check_delay_sec": map[string]any{
						"type":        "integer",
						"description": "Optional delay in seconds after execution before running post_check verification.",
					},
					"channel": map[string]any{
						"type":        "string",
						"description": "Optional channel name for replies or card updates.",
					},
					"thread_id": map[string]any{
						"type":        "string",
						"description": "Optional channel thread/chat ID.",
					},
					"card_ref": map[string]any{
						"type":        "string",
						"description": "Optional interactive/progress card reference to update on post-check.",
					},
					"kind": map[string]any{
						"type":        "string",
						"description": "Optional scheduled action kind (defaults to agent_dispatch).",
					},
					"actor": map[string]any{
						"type":        "string",
						"description": "Optional creator actor ID.",
					},
				},
				"required": []string{"at", "prompt"},
			},
		},
		{
			Server:        ToolServerSchedule,
			Name:          toolActionSchedAbort,
			QualifiedName: ToolNameScheduleCancel,
			Description:   "Cancel a pending one-shot scheduled action before execution.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Scheduled action ID (e.g. SCH-...) to cancel.",
					},
					"actor": map[string]any{
						"type":        "string",
						"description": "Optional operator/agent actor ID recorded in audit logs.",
					},
				},
				"required": []string{"id"},
			},
		},
	}, nil
}

// CallTool executes `schedule__*` built-in tools.
func (p *ScheduleToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.sched == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("scheduled actions store is not configured")
	}

	switch qualifiedName {
	case ToolNameScheduleList:
		return p.callList(ctx, argsJSON)
	case ToolNameScheduleGet:
		return p.callGet(ctx, argsJSON)
	case ToolNameScheduleCreate:
		return p.callCreate(ctx, argsJSON)
	case ToolNameScheduleCancel:
		return p.callCancel(ctx, argsJSON)
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown schedule tool %q", qualifiedName))
	}
}

func (p *ScheduleToolProvider) callList(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var args struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if raw := strings.TrimSpace(argsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for schedule__list").Wrap(err)
		}
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", store.ScheduledActionStatusPending, store.ScheduledActionStatusConsumed,
		store.ScheduledActionStatusCancelled, store.ScheduledActionStatusFailed, store.ScheduledActionStatusExpired:
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported scheduled action status %q", args.Status))
	}
	items, err := p.sched.ListScheduledActions(ctx, status, args.Limit)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return marshalScheduleToolResult(map[string]any{
		"status": status,
		"count":  len(items),
		"items":  items,
	})
}

func (p *ScheduleToolProvider) callGet(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for schedule__get").Wrap(err)
	}
	act, err := p.sched.GetScheduledAction(ctx, args.ID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	return marshalScheduleToolResult(map[string]any{"action": act})
}

func (p *ScheduleToolProvider) callCreate(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var args struct {
		At                string `json:"at"`
		Prompt            string `json:"prompt"`
		TargetAgent       string `json:"target_agent"`
		ExpiresAt         string `json:"expires_at"`
		PostCheckDelaySec int    `json:"post_check_delay_sec"`
		Channel           string `json:"channel"`
		ThreadID          string `json:"thread_id"`
		CardRef           string `json:"card_ref"`
		Kind              string `json:"kind"`
		Actor             string `json:"actor"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for schedule__create").Wrap(err)
	}

	now := time.Now().UTC()
	runAt, err := store.ParseScheduleTime(args.At, now)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}

	expiresAtStr := ""
	if rawExp := strings.TrimSpace(args.ExpiresAt); rawExp != "" {
		expTime, expErr := store.ParseScheduleTime(rawExp, now)
		if expErr != nil {
			return sdk.ToolCallResult{}, expErr
		}
		expiresAtStr = expTime.Format(time.RFC3339)
	}

	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("prompt is required")
	}

	agentName := firstNonEmpty(args.TargetAgent, sdk.AgentNameFromContext(ctx), p.defaultAgent)
	if p.router != nil {
		if resolved, _, ok := p.router.ResolveAgent(agentName); ok {
			agentName = resolved
		} else {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown target_agent %q", agentName))
		}
	}
	if agentName == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("target_agent is required")
	}

	actor := firstNonEmpty(args.Actor, sdk.AgentNameFromContext(ctx), "agent")
	created, err := p.sched.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              args.Kind,
		TargetAgent:       agentName,
		Channel:           args.Channel,
		ThreadID:          args.ThreadID,
		Prompt:            prompt,
		RunAt:             runAt.Format(time.RFC3339),
		ExpiresAt:         expiresAtStr,
		PostCheckDelaySec: args.PostCheckDelaySec,
		CardRef:           args.CardRef,
		CreatedBy:         actor,
	})
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     actor,
			Action:    "tool.schedule_create",
			Target:    created.ID,
			Status:    "ok",
			Summary:   fmt.Sprintf("scheduled %s for %s at %s", created.Kind, created.TargetAgent, created.RunAt),
		})
	}
	return marshalScheduleToolResult(map[string]any{"action": created})
}

func (p *ScheduleToolProvider) callCancel(ctx context.Context, argsJSON string) (sdk.ToolCallResult, error) {
	var args struct {
		ID    string `json:"id"`
		Actor string `json:"actor"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for schedule__cancel").Wrap(err)
	}
	actor := firstNonEmpty(args.Actor, sdk.AgentNameFromContext(ctx), "agent")
	cancelled, err := p.sched.CancelScheduledAction(ctx, args.ID, actor)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     actor,
			Action:    "tool.schedule_cancel",
			Target:    cancelled.ID,
			Status:    "ok",
			Summary:   fmt.Sprintf("cancelled scheduled action %s (%s) via tool", cancelled.ID, cancelled.TargetAgent),
		})
	}
	return marshalScheduleToolResult(map[string]any{"action": cancelled})
}

// Health reports healthy status when the scheduled actions store is available.
func (p *ScheduleToolProvider) Health(_ context.Context) []sdk.HealthReport {
	if p == nil || p.sched == nil {
		return nil
	}
	return []sdk.HealthReport{{
		Name:   "schedule_tools",
		Kind:   "builtin_tools",
		State:  sdk.HealthHealthy,
		Detail: "schedule__* builtin tools ready",
	}}
}

// Close is a no-op for ScheduleToolProvider.
func (p *ScheduleToolProvider) Close() error { return nil }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func marshalScheduleToolResult(payload any) (sdk.ToolCallResult, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

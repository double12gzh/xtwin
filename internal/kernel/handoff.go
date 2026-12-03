package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ToolNameTaskHandoff is the qualified built-in tool name for guarded multi-agent task handoff.
const (
	ToolNameTaskHandoff = "task__handoff"
	toolActionHandoff   = "handoff"
)

// TaskHandoffToolProvider exposes `task__handoff(task_id, to_agent, summary, commit_sha, role)`.
type TaskHandoffToolProvider struct {
	tasks   store.TaskStore
	audits  store.AuditStore
	maxHops int
}

// NewTaskHandoffToolProvider constructs a concurrency-safe TaskHandoffToolProvider.
func NewTaskHandoffToolProvider(tasks store.TaskStore, audits store.AuditStore, maxHops int) *TaskHandoffToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	if maxHops <= 0 {
		maxHops = 8
	}
	return &TaskHandoffToolProvider{
		tasks:   tasks,
		audits:  audits,
		maxHops: maxHops,
	}
}

// ListTools returns the `task__handoff` tool definition.
func (p *TaskHandoffToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        toolServerTask,
			Name:          toolActionHandoff,
			QualifiedName: ToolNameTaskHandoff,
			Description:   "Hand off a task to another agent with loop-bounded hop_count and distinct-reviewer commit SHA tracking.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "Target task identifier (e.g. T-001).",
					},
					"to_agent": map[string]any{
						"type":        "string",
						"description": "Destination agent name receiving the handoff.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise handoff summary describing changes or review findings.",
					},
					"commit_sha": map[string]any{
						"type":        "string",
						"description": "Git commit SHA implemented or reviewed in this handoff.",
					},
					"role": map[string]any{
						"type":        "string",
						"enum":        []string{"implement", "review"},
						"description": "Handoff stage role: 'implement' or 'review'.",
					},
				},
				"required": []string{"task_id", "to_agent", "summary", "role"},
			},
		},
	}, nil
}

type taskHandoffArgs struct {
	TaskID    string `json:"task_id"`
	ToAgent   string `json:"to_agent"`
	Summary   string `json:"summary"`
	CommitSHA string `json:"commit_sha"`
	Role      string `json:"role"`
}

type taskHandoffOutput struct {
	TaskID         string `json:"task_id"`
	FromAgent      string `json:"from_agent"`
	ToAgent        string `json:"to_agent"`
	Role           string `json:"role"`
	HopCount       int    `json:"hop_count"`
	MaxHops        int    `json:"max_hops"`
	CoderAgent     string `json:"coder_agent,omitempty"`
	ReviewedBy     string `json:"reviewed_by,omitempty"`
	ReviewSHA      string `json:"review_sha,omitempty"`
	ReviewRecorded bool   `json:"review_recorded"`
	Summary        string `json:"summary"`
}

// CallTool executes `task__handoff`, atomically enforcing max_handoff_hops and distinct-agent review invariants.
func (p *TaskHandoffToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task__handoff")
	}
	if qualifiedName != ToolNameTaskHandoff {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task handoff tool %q", qualifiedName))
	}

	var args taskHandoffArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handoff").Wrap(err)
	}
	taskID := strings.TrimSpace(args.TaskID)
	toAgent := strings.TrimSpace(args.ToAgent)
	summary := strings.TrimSpace(args.Summary)
	role := strings.ToLower(strings.TrimSpace(args.Role))
	commitSHA := strings.TrimSpace(args.CommitSHA)

	if taskID == "" || toAgent == "" || summary == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("task_id, to_agent, and summary are required")
	}
	if role != "implement" && role != "review" {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("role must be 'implement' or 'review'")
	}

	before, err := p.tasks.GetTask(ctx, taskID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	currentAgent := nonEmpty(sdk.AgentNameFromContext(ctx), before.AgentName)

	updated, err := p.tasks.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     taskID,
		ActorAgent: currentAgent,
		ToAgent:    toAgent,
		Role:       role,
		CommitSHA:  commitSHA,
		MaxHops:    p.maxHops,
	})
	if err != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     nonEmpty(currentAgent, "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "blocked",
				Summary:   logger.RedactSecrets(err.Error()),
			})
		}
		return sdk.ToolCallResult{}, err
	}

	reviewRecorded := role == "review" && updated.ReviewedBy != "" && updated.ReviewSHA != "" && updated.ReviewedBy == currentAgent && updated.ReviewedBy != updated.CoderAgent
	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     nonEmpty(currentAgent, "agent"),
			Action:    "task.handoff",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   logger.RedactSecrets(fmt.Sprintf("role=%s from=%s to=%s hop=%d/%d sha=%s: %s", role, currentAgent, toAgent, updated.HopCount, p.maxHops, commitSHA, summary)),
		})
	}

	raw, err := json.Marshal(taskHandoffOutput{
		TaskID:         updated.ID,
		FromAgent:      currentAgent,
		ToAgent:        updated.AgentName,
		Role:           role,
		HopCount:       updated.HopCount,
		MaxHops:        p.maxHops,
		CoderAgent:     updated.CoderAgent,
		ReviewedBy:     updated.ReviewedBy,
		ReviewSHA:      updated.ReviewSHA,
		ReviewRecorded: reviewRecorded,
		Summary:        summary,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

// Health reports healthy status for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Close() error {
	return nil
}

// VerifyTaskReviewGate verifies that task has been reviewed by an agent distinct from coder_agent
// at the exact currentHeadSHA before allowing merge or non-draft PR promotion.
func VerifyTaskReviewGate(task store.Task, currentHeadSHA string) error {
	head := strings.TrimSpace(currentHeadSHA)
	if head == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review gate requires a non-empty current HEAD commit SHA", task.ID)).
			WithHint("pass --head-sha <commit> or run inside the task's Git repository")
	}
	reviewer := strings.TrimSpace(task.ReviewedBy)
	coder := strings.TrimSpace(task.CoderAgent)
	if reviewer == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s requires review by a distinct agent before PR/merge", task.ID)).
			WithHint("hand off task via task__handoff(..., role='review') from a separate reviewer agent")
	}
	if reviewer == coder {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s reviewer %q must be distinct from coder_agent %q", task.ID, reviewer, coder)).
			WithHint("assign an independent reviewer agent distinct from coder_agent")
	}
	if strings.TrimSpace(task.ReviewSHA) != head {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review_sha %q does not match current HEAD %q", task.ID, task.ReviewSHA, head)).
			WithHint("re-run reviewer handoff against the latest HEAD commit SHA")
	}
	return nil
}

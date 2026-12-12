package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskHandbackFollowup splits a mis-grouped follow-up into an independent store.Task.
	ToolNameTaskHandbackFollowup = "task__handback_followup"
	toolActionHandbackFollowup   = "handback_followup"
)

var reSafeTaskID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)

// TaskHandbackToolProvider exposes the built-in `task__handback_followup` tool for idempotently
// splitting a mis-grouped follow-up out of a parent task into a fresh independent store.Task.
type TaskHandbackToolProvider struct {
	tasks        store.TaskStore
	subs         store.ThreadSubscriptionStore
	audits       store.AuditStore
	defaultAgent string

	mu   sync.Mutex
	seen map[string]string
}

// NewTaskHandbackToolProvider constructs a concurrency-safe TaskHandbackToolProvider.
func NewTaskHandbackToolProvider(tasks store.TaskStore, defaultAgent string, audits store.AuditStore) *TaskHandbackToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	var subs store.ThreadSubscriptionStore
	if ss, ok := tasks.(store.ThreadSubscriptionStore); ok && !store.IsNil(ss) {
		subs = ss
	}
	return &TaskHandbackToolProvider{
		tasks:        tasks,
		subs:         subs,
		audits:       audits,
		defaultAgent: strings.TrimSpace(defaultAgent),
		seen:         make(map[string]string),
	}
}

// ListTools returns the `task__handback_followup` tool definition.
func (p *TaskHandbackToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        guard.ToolServerTask,
			Name:          toolActionHandbackFollowup,
			QualifiedName: ToolNameTaskHandbackFollowup,
			Description:   "Idempotently split a mis-grouped follow-up message out of parent_task_id into a fresh independent task so nothing is lost.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"parent_task_id": map[string]any{
						"type":        "string",
						"description": "Parent task or incident identifier from which the follow-up is being split.",
					},
					"followup_text": map[string]any{
						"type":        "string",
						"description": "Concrete follow-up request or distinct symptom to track as its own task.",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Reason why this follow-up is distinct from parent_task_id.",
					},
					"channel": map[string]any{
						"type":        "string",
						"description": "Optional channel of the thread subscription to release.",
					},
					"thread_id": map[string]any{
						"type":        "string",
						"description": "Optional thread ID of the thread subscription to release.",
					},
					"release_subscription": map[string]any{
						"type":        "boolean",
						"description": "Whether to release owner thread subscription(s) bound to parent_task_id back to normal evaluation (default true).",
					},
				},
				"required": []string{"parent_task_id", "followup_text"},
			},
		},
	}, nil
}

type handbackFollowupArgs struct {
	ParentTaskID        string `json:"parent_task_id"`
	FollowupText        string `json:"followup_text"`
	Reason              string `json:"reason"`
	Channel             string `json:"channel"`
	ThreadID            string `json:"thread_id"`
	ReleaseSubscription *bool  `json:"release_subscription,omitempty"`
}

type handbackFollowupOutput struct {
	TaskID                string `json:"task_id"`
	ParentTaskID          string `json:"parent_task_id"`
	SourceRef             string `json:"source_ref"`
	Title                 string `json:"title"`
	AgentName             string `json:"agent_name"`
	Reason                string `json:"reason,omitempty"`
	Deduplicated          bool   `json:"deduplicated"`
	ReleasedSubscriptions int    `json:"released_subscriptions,omitempty"`
}

// CallTool executes `task__handback_followup` idempotently.
func (p *TaskHandbackToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task tools")
	}
	if qualifiedName != ToolNameTaskHandbackFollowup {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task tool %q", qualifiedName))
	}

	var args handbackFollowupArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handback_followup").Wrap(err)
	}
	parentID := strings.TrimSpace(args.ParentTaskID)
	if parentID == "" || !reSafeTaskID.MatchString(parentID) {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("parent_task_id is required and must match ^[A-Za-z0-9._:-]{1,96}$")
	}
	followup := strings.TrimSpace(args.FollowupText)
	if followup == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("followup_text is required")
	}
	reason := strings.TrimSpace(args.Reason)

	p.mu.Lock()
	defer p.mu.Unlock()

	updated, deduplicated, err := splitHandbackFollowupTask(ctx, p.tasks, p.audits, p.defaultAgent, parentID, followup, reason, p.seen)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	releaseSub := args.ReleaseSubscription == nil || *args.ReleaseSubscription
	var released int
	if releaseSub && !store.IsNil(p.subs) {
		released = releaseOwnerSubscriptionsForHandback(ctx, p.subs, p.audits, parentID, args.Channel, args.ThreadID, reason)
	}
	return marshalHandbackOutput(updated, parentID, reason, deduplicated, released)
}

func splitHandbackFollowupTask(
	ctx context.Context,
	tasks store.TaskStore,
	audits store.AuditStore,
	defaultAgent string,
	parentID string,
	followup string,
	reason string,
	seen map[string]string,
) (store.Task, bool, error) {
	if !reSafeTaskID.MatchString(parentID) {
		return store.Task{}, false, errcode.ErrParamInvalid.WithMsg("parent_task_id is required and must match ^[A-Za-z0-9._:-]{1,96}$")
	}

	sum := sha256.Sum256([]byte(parentID + "\n" + followup))
	externalKey := "handback:" + parentID + ":" + hex.EncodeToString(sum[:8])
	sourceRef := "handback:" + parentID

	if seen != nil {
		if cachedID, ok := seen[externalKey]; ok {
			if existing, err := tasks.GetTask(ctx, cachedID); err == nil {
				return existing, true, nil
			}
		}
	}

	if existingList, err := tasks.ListTasks(ctx, 200); err == nil {
		for _, item := range existingList {
			if item.SourceRef == sourceRef && item.ExternalID == externalKey {
				if seen != nil {
					seen[externalKey] = item.ID
				}
				return item, true, nil
			}
		}
	}

	agentName := guard.NonEmpty(defaultAgent, "assistant")
	channel := "cli"
	if parentTask, err := tasks.GetTask(ctx, parentID); err == nil {
		if strings.TrimSpace(parentTask.AgentName) != "" {
			agentName = strings.TrimSpace(parentTask.AgentName)
		}
		if strings.TrimSpace(parentTask.Channel) != "" {
			channel = strings.TrimSpace(parentTask.Channel)
		}
	}

	title := guard.TruncateRunes(followup, 120)
	reqID := logger.RequestIDFromContext(ctx)
	created, err := tasks.CreateTask(ctx, title, agentName, "open", channel, externalKey, reqID)
	if err != nil {
		return store.Task{}, false, err
	}
	updated, updErr := tasks.UpdateTask(ctx, created.ID, store.TaskPatch{
		SourceRef:  sourceRef,
		ExternalID: externalKey,
	})
	if updErr != nil {
		return store.Task{}, false, updErr
	}
	if seen != nil {
		seen[externalKey] = updated.ID
	}

	if audits != nil && !store.IsNil(audits) {
		_ = audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     agentName,
			Action:    "task.handback_followup",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   fmt.Sprintf("parent=%s reason=%s", parentID, guard.NonEmpty(reason, "split_followup")),
		})
	}
	return updated, false, nil
}

func releaseOwnerSubscriptionsForHandback(
	ctx context.Context,
	subs store.ThreadSubscriptionStore,
	audits store.AuditStore,
	parentID, channel, threadID, reason string,
) int {
	if store.IsNil(subs) {
		return 0
	}
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	var released int
	if ch != "" && th != "" {
		if n, err := subs.DeleteThreadSubscription(ctx, ch, th, parentID); err == nil {
			released += int(n)
		}
	} else if list, err := subs.ListThreadSubscriptionsByTask(ctx, parentID); err == nil {
		for _, sub := range list {
			if sub.Role != store.ThreadSubscriptionRoleOwner || sub.StoppedByHuman {
				continue
			}
			if n, delErr := subs.DeleteThreadSubscription(ctx, sub.Channel, sub.ThreadID, parentID); delErr == nil {
				released += int(n)
			}
		}
	}
	if released > 0 && !store.IsNil(audits) {
		_ = audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "executor",
			Action:    "subscription.handback",
			Target:    parentID,
			Status:    "ok",
			Summary:   fmt.Sprintf("released=%d reason=%s", released, guard.NonEmpty(reason, "handback")),
		})
	}
	return released
}

func marshalHandbackOutput(task store.Task, parentID, reason string, deduplicated bool, released int) (sdk.ToolCallResult, error) {
	raw, err := json.Marshal(handbackFollowupOutput{
		TaskID:                task.ID,
		ParentTaskID:          parentID,
		SourceRef:             task.SourceRef,
		Title:                 task.Title,
		AgentName:             task.AgentName,
		Reason:                reason,
		Deduplicated:          deduplicated,
		ReleasedSubscriptions: released,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

// Health returns nil so built-in task tools do not add noise to external MCP diagnostics.
func (p *TaskHandbackToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for TaskHandbackToolProvider.
func (p *TaskHandbackToolProvider) Close() error {
	return nil
}

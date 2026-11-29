package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload struct {
	TaskID   string            `json:"task_id,omitempty"`
	Prompt   string            `json:"prompt,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// RequestApproval creates a pending human-in-the-loop approval record and records an audit entry.
func (e *Engine) RequestApproval(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error) {
	ctx, reqID := logger.EnsureRequestID(ctx, "apr")
	if strings.TrimSpace(targetAgent) == "" {
		targetAgent = nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default)
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	apr, err := e.store.CreateApproval(ctx, store.Approval{
		Kind:        nonEmpty(kind, "task_dispatch"),
		TargetAgent: targetAgent,
		Subject:     strings.TrimSpace(subject),
		PayloadJSON: string(rawPayload),
		Channel:     channel,
		ThreadID:    threadID,
		RequestID:   reqID,
	})
	if err != nil {
		return store.Approval{}, err
	}
	e.recordAudit(ctx, "system", "approval.request", apr.ID, "pending", apr.Subject, 0)
	return apr, nil
}

// HandleAction processes any channel-agnostic approval decision (Feishu card button, Slack button, or CLI)
// with atomic SQLite idempotency so duplicate clicks never double-dispatch.
func (e *Engine) HandleAction(ctx context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error) {
	start := time.Now()
	ctx, _ = logger.EnsureRequestID(ctx, "act")

	if !e.router.IsOwnerAllowed(act.ActorID) {
		e.recordAudit(ctx, act.ActorID, "approval."+act.Action, act.ApprovalID, "denied", "unauthorized operator", time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrUnauthorized
	}

	action := strings.ToLower(strings.TrimSpace(act.Action))
	var targetStatus string
	switch action {
	case "approve", "approve_task":
		targetStatus = store.ApprovalApproved
	case "defer", "defer_task":
		targetStatus = store.ApprovalDeferred
	case "reject", "cancel", "cancel_task":
		targetStatus = store.ApprovalRejected
	default:
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported approval action %q (expected approve, defer, or reject)", act.Action))
	}

	apr, transitioned, err := e.store.TransitionApproval(ctx, act.ApprovalID, targetStatus, act.ActorID)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	if !transitioned {
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     "already_decided",
			Title:      fmt.Sprintf("Already Decided | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** was already `%s` by `%s` (idempotent skip).", apr.ID, apr.Status, apr.DecidedBy),
		}, nil
	}

	var payload ApprovalPayload
	_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)

	switch targetStatus {
	case store.ApprovalDeferred:
		e.recordAudit(ctx, act.ActorID, "approval.defer", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalDeferred,
			Title:      fmt.Sprintf("Deferred | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** (%s) has been deferred by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, nil

	case store.ApprovalRejected:
		if payload.TaskID != "" {
			_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusClosed, "", 0, "", "")
		}
		e.recordAudit(ctx, act.ActorID, "approval.reject", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalRejected,
			Title:      fmt.Sprintf("Rejected | %s", apr.ID),
			Theme:      "red",
			Body:       fmt.Sprintf("Approval **%s** (%s) was rejected by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, nil

	default:
		return e.executeApprovedAction(ctx, apr, payload, act, start)
	}
}

func (e *Engine) executeApprovedAction(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if payload.TaskID != "" {
		_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusInProgress, "", 0, "", "")
	}

	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		return sdk.ActionOutcome{}, err
	}

	execName := nonEmpty(e.cfg.Executor.Type, "echo")
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil && strings.TrimSpace(gs.ExecutorType) != "" {
		execName = gs.ExecutorType
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}

	meta := cloneMap(payload.Metadata)
	meta["approval_id"] = apr.ID
	meta["approved_by"] = act.ActorID
	meta["request_id"] = logger.RequestIDFromContext(ctx)
	if payload.TaskID != "" {
		meta["task_id"] = payload.TaskID
	}
	if apr.Subject != "" {
		meta["title"] = apr.Subject
	}

	untrusted := nonEmpty(payload.Prompt, apr.Subject)
	if e.plugins != nil {
		dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
			Stage:     sdk.HookStageBeforeDispatch,
			RequestID: meta["request_id"],
			Channel:   apr.Channel,
			ActorID:   act.ActorID,
			AgentName: apr.TargetAgent,
			Text:      untrusted,
			Metadata:  meta,
		})
		if err != nil {
			return sdk.ActionOutcome{}, err
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "blocked by hook after approval")
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, "denied", reason, time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			untrusted = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
	}

	instruction := fmt.Sprintf("Approved by operator %q (%s). Execute assigned work for agent %q following SOUL.md boundaries.", act.ActorID, apr.ID, apr.TargetAgent)
	prompt := PromptPayload{
		SourceLabel:      nonEmpty(apr.Channel, "approval"),
		UntrustedContent: untrusted,
		Instruction:      instruction,
		Meta:             meta,
	}
	sysPrompt := e.cfg.ReadAgentSoul(apr.TargetAgent)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if add := strings.TrimSpace(dp.SystemPromptAddendum(apr.TargetAgent)); add != "" {
			if sysPrompt != "" {
				sysPrompt += "\n\n---\n\n" + add
			} else {
				sysPrompt = add
			}
		}
	}

	dispRes, err := execImpl.Execute(ctx, sdk.DispatchRequest{
		RequestID:        meta["request_id"],
		AgentName:        apr.TargetAgent,
		SystemPrompt:     sysPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   prompt.Render(e.cfg.Executor.RenderMode),
		RenderMode:       e.cfg.Executor.RenderMode,
		Metadata:         meta,
	})
	if err != nil {
		e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, "error", err.Error(), time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(err.Error()).Wrap(err)
	}
	e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)

	e.recordAudit(ctx, act.ActorID, "approval.approve", apr.ID, "ok", fmt.Sprintf("dispatched via %s to %s", dispRes.Executor, apr.TargetAgent), time.Since(start).Milliseconds())
	refLine := ""
	if dispRes.ExternalID != "" {
		refLine = fmt.Sprintf("\n- **Ref**: `%s`", dispRes.ExternalID)
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("Approved & Dispatched | %s", apr.ID),
		Theme:      "green",
		Body:       fmt.Sprintf("Approval **%s** (%s) approved by `%s` and dispatched via `%s` to `%s`.%s", apr.ID, apr.Subject, act.ActorID, dispRes.Executor, apr.TargetAgent, refLine),
	}, nil
}

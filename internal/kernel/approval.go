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
	TaskID          string            `json:"task_id,omitempty"`
	Prompt          string            `json:"prompt,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	SourceKind      string            `json:"source_kind,omitempty"` // im_group | doc_comment | comment_mention
	SourceChatID    string            `json:"source_chat_id,omitempty"`
	SourceMessageID string            `json:"source_message_id,omitempty"`
	FileToken       string            `json:"file_token,omitempty"`
	FileType        string            `json:"file_type,omitempty"`
	CommentID       string            `json:"comment_id,omitempty"`
	SourceURL       string            `json:"source_url,omitempty"`
	OriginalText    string            `json:"original_text,omitempty"`
	DraftReply      string            `json:"draft_reply,omitempty"`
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
	case "approve", "approve_task", "send_draft_reply", "convert_draft_to_task":
		targetStatus = store.ApprovalApproved
	case "defer", "defer_task":
		targetStatus = store.ApprovalDeferred
	case "reject", "cancel", "cancel_task", "ignore_draft":
		targetStatus = store.ApprovalRejected
	default:
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported approval action %q", act.Action))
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

	switch action {
	case "send_draft_reply":
		return e.executeDraftReply(ctx, apr, payload, act, start)
	case "convert_draft_to_task":
		return e.executeConvertDraftToTask(ctx, apr, payload, act, start)
	case "ignore_draft":
		e.recordAudit(ctx, act.ActorID, "approval.ignore_draft", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     "ignored",
			Title:      fmt.Sprintf("Ignored | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Draft **%s** (%s) marked ignored by `%s`; no external reply was sent.", apr.ID, apr.Subject, act.ActorID),
		}, nil
	}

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

func (e *Engine) resolveChannel(preferred string) sdk.Channel {
	cp, ok := e.plugins.(ChannelProvider)
	if !ok || cp == nil {
		return nil
	}
	channels := cp.Channels()
	for _, ch := range channels {
		if preferred != "" && ch.Name() == preferred {
			return ch
		}
	}
	if len(channels) > 0 {
		return channels[0]
	}
	return nil
}

func (e *Engine) executeDraftReply(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	draftBody := strings.TrimSpace(nonEmpty(payload.DraftReply, payload.Prompt))
	if draftBody == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("draft %q has empty draft_reply", apr.ID))
	}
	finalText := draftBody
	if prefix := strings.TrimSpace(e.cfg.Identity.ReplyPrefix); prefix != "" && !strings.HasPrefix(finalText, prefix) {
		finalText = prefix + "\n" + finalText
	}

	ch := e.resolveChannel(nonEmpty(apr.Channel, act.Channel))
	if ch == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("no channel mounted to deliver draft reply")
	}

	isComment := payload.SourceKind == "doc_comment" ||
		payload.SourceKind == "comment_mention" ||
		(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")

	var deliveryErr error
	if isComment {
		crc, ok := ch.(sdk.CommentReplyChannel)
		if !ok {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("channel %q does not support comment replies", ch.Name()))
		}
		deliveryErr = crc.ReplyComment(ctx, payload.FileToken, nonEmpty(payload.FileType, "docx"), payload.CommentID, finalText)
	} else {
		targetThread := nonEmpty(payload.SourceChatID, apr.ThreadID)
		if strings.TrimSpace(targetThread) == "" {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("draft reply requires source_chat_id or thread_id")
		}
		meta := map[string]string{}
		if strings.TrimSpace(payload.SourceMessageID) != "" {
			meta["reply_to"] = strings.TrimSpace(payload.SourceMessageID)
		}
		deliveryErr = ch.Send(ctx, targetThread, finalText, meta)
	}

	if deliveryErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, "error", deliveryErr.Error(), time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(deliveryErr.Error()).Wrap(deliveryErr)
	}

	e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, "ok", fmt.Sprintf("delivered reply via %s", ch.Name()), time.Since(start).Milliseconds())
	var bodyLines []string
	bodyLines = append(bodyLines, fmt.Sprintf("Draft **%s** reply sent via `%s` by `%s`.", apr.ID, ch.Name(), act.ActorID))
	if strings.TrimSpace(payload.SourceURL) != "" {
		bodyLines = append(bodyLines, fmt.Sprintf("- **Source**: %s", payload.SourceURL))
	}
	bodyLines = append(bodyLines, "", "**Delivered Reply**:", draftBody)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "sent",
		Title:      fmt.Sprintf("Reply Sent | %s", apr.ID),
		Theme:      "green",
		Body:       strings.Join(bodyLines, "\n"),
	}, nil
}

func (e *Engine) executeConvertDraftToTask(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	title := truncateRunes(nonEmpty(payload.OriginalText, apr.Subject), 72)
	if title == "" {
		title = fmt.Sprintf("Task from %s", apr.ID)
	}
	agent := nonEmpty(apr.TargetAgent, nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default))
	reqID := logger.RequestIDFromContext(ctx)

	task, err := e.store.CreateTask(ctx, title, agent, store.TaskStatusPending, apr.Channel, "", reqID)
	if err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	promptParts := []string{fmt.Sprintf("[Converted from draft %s]", apr.ID)}
	if strings.TrimSpace(payload.OriginalText) != "" {
		promptParts = append(promptParts, "Original request:\n"+payload.OriginalText)
	} else if strings.TrimSpace(apr.Subject) != "" {
		promptParts = append(promptParts, "Subject:\n"+apr.Subject)
	}
	if strings.TrimSpace(payload.SourceURL) != "" {
		promptParts = append(promptParts, "Source URL: "+payload.SourceURL)
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		promptParts = append(promptParts, "Draft analysis:\n"+payload.DraftReply)
	}
	followPrompt := strings.Join(promptParts, "\n\n")
	followMeta := cloneMap(payload.Metadata)
	followMeta["source_draft_id"] = apr.ID
	if payload.SourceURL != "" {
		followMeta["source_url"] = payload.SourceURL
	}
	followThread := nonEmpty(act.ActorID, apr.ThreadID)

	followApr, aprErr := e.RequestApproval(ctx, "task_dispatch", agent, task.Title, ApprovalPayload{
		TaskID:   task.ID,
		Prompt:   followPrompt,
		Metadata: followMeta,
	}, apr.Channel, followThread)
	if aprErr == nil {
		if ch := e.resolveChannel(nonEmpty(apr.Channel, act.Channel)); ch != nil {
			if ic, ok := ch.(sdk.InteractiveChannel); ok {
				if ref, sendErr := ic.SendApprovalCard(ctx, followThread, sdk.ApprovalCard{
					ApprovalID: followApr.ID,
					Kind:       followApr.Kind,
					Subject:    followApr.Subject,
					AgentName:  followApr.TargetAgent,
					Summary:    truncateRunes(followPrompt, 400),
					Metadata:   followMeta,
				}); sendErr == nil && ref != "" {
					_ = e.store.SetApprovalExternalRef(ctx, followApr.ID, ref)
				}
			}
		}
	}

	summary := fmt.Sprintf("converted to task %s", task.ID)
	if aprErr == nil {
		summary = fmt.Sprintf("converted to task %s (approval %s)", task.ID, followApr.ID)
	}
	e.recordAudit(ctx, act.ActorID, "approval.convert_draft_to_task", apr.ID, "ok", summary, time.Since(start).Milliseconds())

	body := fmt.Sprintf("Converted draft **%s** into task **%s** (`pending_approval`) assigned to `%s`.", apr.ID, task.ID, agent)
	if aprErr == nil {
		body += fmt.Sprintf("\n- **Follow-up Approval**: `%s` (confirmation card sent to operator)", followApr.ID)
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "converted",
		Title:      fmt.Sprintf("Converted to Task %s | %s", task.ID, apr.ID),
		Theme:      "orange",
		Body:       body,
	}, nil
}

func (e *Engine) executeApprovedAction(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if payload.TaskID != "" {
		_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusInProgress, "", 0, "", "")
	}

	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		return sdk.ActionOutcome{}, err
	}

	var gateExec string
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
		gateExec = gs.ExecutorType
	}
	execName := e.resolveExecutorName(apr.TargetAgent, gateExec)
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

	agentCfg := e.cfg.Agents[apr.TargetAgent]
	dispRes, err := execImpl.Execute(ctx, sdk.DispatchRequest{
		RequestID:        meta["request_id"],
		AgentName:        apr.TargetAgent,
		Channel:          apr.Channel,
		ThreadID:         apr.ThreadID,
		CWD:              agentCfg.CWD,
		Model:            agentCfg.Model,
		ToolsAllowlist:   agentCfg.Tools,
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

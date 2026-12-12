package rdpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// R&D-specific decision card labels and approval action verbs handled by rdpolicy.
const (
	HandlerName = "rdpolicy-approval"

	OptionDecisionDispatch = "[放行建单排障]"
	OptionDecisionIgnore   = "[忽略]"

	ActionConvertDraftToTask = sdk.ApprovalActionConvertDraftToTask
	ActionHandoffTask        = "handoff_task"
	ActionHandoffFix         = "handoff_fix"
	ActionHandoff            = "handoff"
	ActionAppendFollowup     = "append_followup"
	ActionFollowup           = "followup"

	approvalStatusApproved = "approved"
	approvalStatusRejected = "rejected"
	approvalKeyPrefix      = "approval:"
)

// ApprovalHandler implements sdk.ApprovalHandler for R&D-specific approval flows:
//   - decision-gate ignore option resolution (e.g. [忽略])
//   - draft_reply -> task conversion (convert_draft_to_task)
//   - draft_reply handoff to engineering agent (转交修复 / handoff_fix / handoff_task)
//   - external orchestrator task follow-up (append_followup / followup)
type ApprovalHandler struct{}

// NewApprovalHandler constructs the R&D ApprovalHandler extension.
func NewApprovalHandler() *ApprovalHandler {
	return &ApprovalHandler{}
}

// Name returns HandlerName.
func (h *ApprovalHandler) Name() string {
	return HandlerName
}

// PlanAction classifies R&D-specific approval actions and selected options before
// the kernel commits the approval state transition (zero external I/O).
func (h *ApprovalHandler) PlanAction(_ context.Context, apr sdk.ApprovalRecord, act sdk.ActionEvent) (sdk.ApprovalPlan, bool, error) {
	action := strings.ToLower(strings.TrimSpace(act.Action))
	switch action {
	case ActionConvertDraftToTask:
		return sdk.ApprovalPlan{
			Handled:           true,
			TargetStatus:      approvalStatusApproved,
			SkipExecutionGate: true,
		}, true, nil
	case ActionHandoffTask, ActionHandoffFix, ActionHandoff, ActionAppendFollowup, ActionFollowup:
		return sdk.ApprovalPlan{
			Handled:      true,
			TargetStatus: approvalStatusApproved,
		}, true, nil
	case "", sdk.ApprovalActionApprove, "approve_task":
		if IsDecisionIgnoreOption(act.SelectedOption) {
			return sdk.ApprovalPlan{
				Handled:      true,
				TargetStatus: approvalStatusRejected,
			}, true, nil
		}
		if strings.EqualFold(strings.TrimSpace(apr.Kind), sdk.ApprovalKindDraftReply) && IsHandoffOptionSelected(act) {
			return sdk.ApprovalPlan{
				Handled:      true,
				TargetStatus: approvalStatusApproved,
			}, true, nil
		}
	}
	return sdk.ApprovalPlan{}, false, nil
}

// ExecuteAction runs post-commit R&D approval workflows after the kernel has atomically
// transitioned the approval record in the store.
func (h *ApprovalHandler) ExecuteAction(
	ctx context.Context,
	host sdk.ApprovalExecutionHost,
	apr sdk.ApprovalRecord,
	act sdk.ActionEvent,
) (sdk.ActionOutcome, bool, error) {
	if host == nil {
		return sdk.ActionOutcome{}, false, errcode.ErrInternal.WithMsg("approval execution host is nil")
	}
	start := time.Now()
	action := strings.ToLower(strings.TrimSpace(act.Action))
	switch action {
	case ActionConvertDraftToTask:
		out, err := h.executeConvertDraftToTask(ctx, host, apr, act, start)
		return out, true, err
	case ActionAppendFollowup, ActionFollowup:
		out, err := h.executeApprovalFollowup(ctx, host, apr, act, start)
		return out, true, err
	case ActionHandoffTask, ActionHandoffFix, ActionHandoff:
		out, err := h.executeDraftHandoff(ctx, host, apr, act, start)
		return out, true, err
	case "", sdk.ApprovalActionApprove, "approve_task":
		if strings.EqualFold(strings.TrimSpace(apr.Kind), sdk.ApprovalKindDraftReply) && IsHandoffOptionSelected(act) {
			out, err := h.executeDraftHandoff(ctx, host, apr, act, start)
			return out, true, err
		}
	}
	return sdk.ActionOutcome{}, false, nil
}

// IsHandoffOptionSelected reports whether act selected an R&D handoff-fix option.
func IsHandoffOptionSelected(act sdk.ActionEvent) bool {
	sel := strings.ToLower(strings.TrimSpace(act.SelectedOption))
	if sel == "" {
		return false
	}
	norm := strings.Trim(sel, "[] ")
	return strings.Contains(norm, "转交修复") ||
		strings.Contains(norm, "handoff") ||
		strings.Contains(norm, "fix")
}

// IsDecisionIgnoreOption reports whether selected matches an R&D decision-gate ignore option.
func IsDecisionIgnoreOption(selected string) bool {
	sel := strings.ToLower(strings.TrimSpace(selected))
	if sel == "" {
		return false
	}
	norm := strings.Trim(sel, "[] ")
	return norm == "忽略" || norm == "ignore" || norm == "dismiss"
}

func (h *ApprovalHandler) executeConvertDraftToTask(
	ctx context.Context,
	host sdk.ApprovalExecutionHost,
	apr sdk.ApprovalRecord,
	act sdk.ActionEvent,
	start time.Time,
) (sdk.ActionOutcome, error) {
	title := guard.TruncateRunes(guard.NonEmpty(apr.OriginalText, apr.Subject), 72)
	if title == "" {
		title = fmt.Sprintf("Task from %s", apr.ID)
	}
	agent := guard.NonEmpty(apr.TargetAgent, host.CoordinatorAgent(""))

	promptParts := []string{fmt.Sprintf("[Converted from draft %s]", apr.ID)}
	if strings.TrimSpace(apr.OriginalText) != "" {
		promptParts = append(promptParts, "Original request:\n"+apr.OriginalText)
	} else if strings.TrimSpace(apr.Subject) != "" {
		promptParts = append(promptParts, "Subject:\n"+apr.Subject)
	}
	if strings.TrimSpace(apr.SourceURL) != "" {
		promptParts = append(promptParts, "Source URL: "+apr.SourceURL)
	}
	if strings.TrimSpace(apr.DraftReply) != "" {
		promptParts = append(promptParts, "Draft analysis:\n"+apr.DraftReply)
	}
	followPrompt := strings.Join(promptParts, "\n\n")
	followMeta := cloneMeta(apr.Metadata)
	followMeta["source_draft_id"] = apr.ID
	if apr.SourceURL != "" {
		followMeta[sdk.MetaKeySourceURL] = apr.SourceURL
	}
	followThread := guard.NonEmpty(act.ActorID, apr.ThreadID)

	taskID, followAprID, err := host.CreateTaskAndFollowupApproval(ctx, sdk.FollowupApprovalRequest{
		SourceApprovalID: apr.ID,
		Title:            title,
		TargetAgent:      agent,
		Channel:          apr.Channel,
		ThreadID:         followThread,
		ActorID:          act.ActorID,
		Kind:             sdk.ApprovalKindTaskDispatch,
		Prompt:           followPrompt,
		Metadata:         followMeta,
	})
	if err != nil {
		return sdk.ActionOutcome{}, err
	}

	summary := fmt.Sprintf("converted to task %s", taskID)
	if followAprID != "" {
		summary = fmt.Sprintf("converted to task %s (approval %s)", taskID, followAprID)
	}
	host.RecordAudit(ctx, act.ActorID, "approval.convert_draft_to_task", apr.ID, "ok", summary, time.Since(start).Milliseconds())

	body := fmt.Sprintf("Converted draft **%s** into task **%s** (`pending_approval`) assigned to `%s`.", apr.ID, taskID, agent)
	if followAprID != "" {
		body += fmt.Sprintf("\n- **Follow-up Approval**: `%s` (confirmation card sent to operator)", followAprID)
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "converted",
		Title:      fmt.Sprintf("Converted to Task %s | %s", taskID, apr.ID),
		Theme:      "orange",
		Body:       body,
	}, nil
}

func (h *ApprovalHandler) executeDraftHandoff(
	ctx context.Context,
	host sdk.ApprovalExecutionHost,
	apr sdk.ApprovalRecord,
	act sdk.ActionEvent,
	start time.Time,
) (sdk.ActionOutcome, error) {
	if err := host.VerifyExecutionAllowed(ctx, apr, act.ActorID); err != nil {
		return sdk.ActionOutcome{}, err
	}
	if err := host.CheckBudget(ctx, act.ActorID, apr.TargetAgent); err != nil {
		return sdk.ActionOutcome{}, err
	}

	taskID := strings.TrimSpace(guard.NonEmpty(apr.TaskID, apr.Metadata[sdk.MetaKeyTaskID]))
	externalID := strings.TrimSpace(apr.Metadata[sdk.MetaKeyExternalID])
	coordFallback := host.CoordinatorAgent(apr.TargetAgent)
	toAgent := strings.TrimSpace(guard.NonEmpty(act.Metadata["to_agent"], guard.NonEmpty(apr.Metadata[sdk.MetaKeyHandoffTarget], coordFallback)))
	summary := strings.TrimSpace(guard.NonEmpty(act.EditedDraftReply, guard.NonEmpty(apr.DraftReply, apr.Subject)))

	handoffReq := sdk.HandoffRequest{
		RequestID:  logger.RequestIDFromContext(ctx),
		TaskID:     taskID,
		ExternalID: externalID,
		FromAgent:  apr.TargetAgent,
		ToAgent:    toAgent,
		Role:       strings.TrimSpace(act.Metadata["role"]),
		Summary:    summary,
		Wake:       true,
		Metadata:   cloneMeta(apr.Metadata),
	}
	if handoffReq.Metadata == nil {
		handoffReq.Metadata = make(map[string]string, 3)
	}
	handoffReq.Metadata["executor"] = strings.TrimSpace(apr.Metadata["executor"])
	handoffReq.Metadata[sdk.MetaKeyActorID] = strings.TrimSpace(act.ActorID)

	var hRes sdk.HandoffResult
	idemKey := approvalKeyPrefix + apr.ID + ":handoff:" + apr.TargetFingerprint
	effPayload := map[string]string{
		sdk.MetaKeyApprovalID: apr.ID,
		sdk.MetaKeyTaskID:     taskID,
		sdk.MetaKeyExternalID: externalID,
		"to_agent":            toAgent,
	}
	cachedJSON, cached, _, execErr := host.RunOutbox(ctx, "approval.handoff_task", idemKey, effPayload, func(runCtx context.Context) (string, error) {
		res, callErr := host.HandoffTask(runCtx, handoffReq)
		if callErr != nil {
			return "", callErr
		}
		hRes = res
		raw, _ := json.Marshal(res)
		return string(raw), nil
	})
	if execErr != nil {
		return sdk.ActionOutcome{}, execErr
	}
	if cached && cachedJSON != "" {
		_ = json.Unmarshal([]byte(cachedJSON), &hRes)
	}

	target := guard.NonEmpty(hRes.ToAgent, toAgent)
	host.RecordAudit(ctx, act.ActorID, "approval.handoff_task", apr.ID, "ok",
		fmt.Sprintf("handed off external_id=%s to=%s", guard.NonEmpty(hRes.ExternalID, externalID), target),
		time.Since(start).Milliseconds(),
	)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "handed_off",
		Title:      fmt.Sprintf("Handed Off | %s", apr.ID),
		Theme:      "orange",
		Body:       fmt.Sprintf("Task `%s` (external `%s`) handed off to `%s` by `%s`.", guard.NonEmpty(taskID, apr.ID), guard.NonEmpty(hRes.ExternalID, externalID), target, act.ActorID),
	}, nil
}

func (h *ApprovalHandler) executeApprovalFollowup(
	ctx context.Context,
	host sdk.ApprovalExecutionHost,
	apr sdk.ApprovalRecord,
	act sdk.ActionEvent,
	start time.Time,
) (sdk.ActionOutcome, error) {
	if err := host.VerifyExecutionAllowed(ctx, apr, act.ActorID); err != nil {
		return sdk.ActionOutcome{}, err
	}
	content := strings.TrimSpace(guard.NonEmpty(act.EditedDraftReply, guard.NonEmpty(act.Metadata["followup_text"], apr.Prompt)))
	if content == "" {
		return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("followup content is required")
	}
	wake := !strings.EqualFold(strings.TrimSpace(act.Metadata["wake"]), "false")
	meta := cloneMeta(apr.Metadata)
	meta["executor"] = strings.TrimSpace(apr.Metadata["executor"])
	meta[sdk.MetaKeyActorID] = strings.TrimSpace(act.ActorID)

	fRes, err := host.AppendFollowup(ctx, sdk.FollowupRequest{
		RequestID:  logger.RequestIDFromContext(ctx),
		TaskID:     strings.TrimSpace(guard.NonEmpty(apr.TaskID, apr.Metadata[sdk.MetaKeyTaskID])),
		ExternalID: strings.TrimSpace(apr.Metadata[sdk.MetaKeyExternalID]),
		AgentName:  apr.TargetAgent,
		Channel:    apr.Channel,
		ThreadID:   guard.NonEmpty(apr.SourceChatID, apr.ThreadID),
		Content:    content,
		Wake:       wake,
		Metadata:   meta,
	})
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	host.RecordAudit(ctx, act.ActorID, "approval.append_followup", apr.ID, "ok",
		fmt.Sprintf("appended followup external_id=%s", fRes.ExternalID),
		time.Since(start).Milliseconds(),
	)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "followup_sent",
		Title:      fmt.Sprintf("Follow-up Sent | %s", apr.ID),
		Theme:      "green",
		Body:       fmt.Sprintf("Follow-up appended to external session `%s` by `%s`.", fRes.ExternalID, act.ActorID),
	}, nil
}

func cloneMeta(in map[string]string) map[string]string {
	if len(in) == 0 {
		return make(map[string]string)
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

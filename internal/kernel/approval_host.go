package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const auditActionFingerprintMismatch = "approval.fingerprint_mismatch"

// ComputeTargetFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical approval target fields (excluding volatile metadata like request_id).
func ComputeTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string {
	return store.ComputeApprovalTargetFingerprint(kind, targetAgent, payload)
}

func validateSelectedOption(selected string, allowed []string) (string, bool) {
	sel := strings.TrimSpace(selected)
	if sel == "" {
		return "", true
	}
	if len(allowed) == 0 {
		return sel, true
	}
	for _, opt := range allowed {
		clean := strings.TrimSpace(opt)
		if clean != "" && strings.EqualFold(clean, sel) {
			return clean, true
		}
	}
	return "", false
}

func isIgnoreSelectedOption(selected string) bool {
	sel := strings.ToLower(strings.TrimSpace(selected))
	if sel == "" {
		return false
	}
	norm := strings.Trim(sel, "[] ")
	return norm == "ignore" || norm == "dismiss"
}

func (e *Engine) verifyApprovalExecutionAllowed(ctx context.Context, apr store.Approval, actorID string, start time.Time) error {
	var gs store.GateState
	if e.store != nil {
		var gsErr error
		gs, gsErr = e.store.GetGateState(ctx)
		if gsErr != nil {
			return gsErr
		}
		if gs.Paused {
			e.recordAudit(ctx, actorID, "approval.gate_blocked", apr.ID, approvalAuditDenied, "workspace gate is paused", time.Since(start).Milliseconds())
			return errcode.ErrGateBlocked.WithMsg("workspace gate is paused; resume before executing approvals")
		}
	}
	if e.resolveAgentAdmissionMode(apr.TargetAgent) == config.AdmissionModeObserve {
		e.recordAudit(ctx, actorID, "approval.gate_blocked", apr.ID, approvalAuditDenied, "agent admission_mode is observe", time.Since(start).Milliseconds())
		return errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("agent %q is in observe mode; switch admission_mode to active before executing approvals", apr.TargetAgent))
	}
	if !strings.EqualFold(apr.Kind, ApprovalKindKBPromote) && !strings.EqualFold(apr.Kind, ApprovalKindKBGraduate) && e.router != nil {
		var payload ApprovalPayload
		_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
		recordedFP := strings.TrimSpace(payload.Metadata[guard.MetaKeyMandateFingerprint])
		inCfg := false
		if cfg := e.currentConfig(); cfg != nil {
			_, inCfg = guard.LookupAgentConfigCaseInsensitive(cfg.Agents, apr.TargetAgent)
		}
		if recordedFP != "" || inCfg {
			if mRes, mErr := e.router.VerifyPreSendMandate(apr.TargetAgent, gs, recordedFP, false); mErr != nil {
				action := "approval.mandate_blocked"
				if errors.Is(mErr, errcode.ErrFingerprintMismatch) {
					action = auditActionFingerprintMismatch
				}
				e.recordAudit(ctx, actorID, action, apr.ID, approvalAuditDenied, logger.RedactSecrets(guard.NonEmpty(mRes.Reason, mErr.Error())), time.Since(start).Milliseconds())
				return mErr
			}
		}
	}
	return nil
}

func (e *Engine) verifyPendingApprovalFingerprint(ctx context.Context, current store.Approval, act sdk.ActionEvent, start time.Time) error {
	storedFP := strings.TrimSpace(current.TargetFingerprint)
	if storedFP == "" {
		e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied, "missing stored target_fingerprint", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint is missing", current.ID))
	}
	var storedPayload ApprovalPayload
	if err := json.Unmarshal([]byte(current.PayloadJSON), &storedPayload); err != nil {
		e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied, "invalid stored payload_json", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s payload could not be verified", current.ID))
	}
	recomputed := ComputeTargetFingerprint(current.Kind, current.TargetAgent, storedPayload)
	if !guard.ConstantTimeEqualHex(storedFP, recomputed) {
		e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied,
			fmt.Sprintf("stored=%s recomputed=%s", storedFP, recomputed), time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
	}
	if act.Metadata != nil {
		if expectedFP := strings.TrimSpace(act.Metadata[metaExpectedFingerprint]); expectedFP != "" && !guard.ConstantTimeEqualHex(expectedFP, storedFP) {
			e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied,
				fmt.Sprintf("expected=%s actual=%s", expectedFP, storedFP), time.Since(start).Milliseconds())
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
		}
	}
	return nil
}

func (e *Engine) planApprovalAction(ctx context.Context, apr sdk.ApprovalRecord, act sdk.ActionEvent) (sdk.ApprovalHandler, sdk.ApprovalPlan, bool, error) {
	for _, h := range e.approvalHandlers() {
		if h == nil {
			continue
		}
		plan, handled, err := h.PlanAction(ctx, apr, act)
		if err != nil {
			return nil, sdk.ApprovalPlan{}, false, err
		}
		if handled && plan.Handled {
			return h, plan, true, nil
		}
	}
	return nil, sdk.ApprovalPlan{}, false, nil
}

func approvalRecordFromStore(apr store.Approval, payload ApprovalPayload) sdk.ApprovalRecord {
	return sdk.ApprovalRecord{
		ID:                apr.ID,
		Kind:              apr.Kind,
		Status:            apr.Status,
		TargetAgent:       apr.TargetAgent,
		Subject:           apr.Subject,
		Channel:           apr.Channel,
		ThreadID:          apr.ThreadID,
		RequestID:         apr.RequestID,
		TargetFingerprint: apr.TargetFingerprint,
		TaskID:            payload.TaskID,
		Prompt:            payload.Prompt,
		DraftReply:        payload.DraftReply,
		OriginalText:      payload.OriginalText,
		Question:          payload.Question,
		SourceKind:        payload.SourceKind,
		SourceChatID:      payload.SourceChatID,
		SourceMessageID:   payload.SourceMessageID,
		SourceURL:         payload.SourceURL,
		Options:           append([]string(nil), payload.Options...),
		Metadata:          cloneMap(payload.Metadata),
	}
}

type kernelApprovalExecutionHost struct {
	engine                *Engine
	start                 time.Time
	lastUncertainEffectID string
}

func (h *kernelApprovalExecutionHost) VerifyExecutionAllowed(ctx context.Context, apr sdk.ApprovalRecord, actorID string) error {
	return h.engine.verifyApprovalExecutionAllowed(ctx, store.Approval{
		ID:          apr.ID,
		Kind:        apr.Kind,
		TargetAgent: apr.TargetAgent,
		Channel:     apr.Channel,
		ThreadID:    apr.ThreadID,
	}, actorID, h.start)
}

func (h *kernelApprovalExecutionHost) CheckBudget(ctx context.Context, actorID, agentName string) error {
	return h.engine.checkBudget(ctx, actorID, agentName, h.start)
}

func (h *kernelApprovalExecutionHost) CoordinatorAgent(fallback string) string {
	if cfg := h.engine.currentConfig(); cfg != nil {
		return guard.NonEmpty(cfg.Roles.Coordinator, guard.NonEmpty(cfg.Roles.Default, fallback))
	}
	return fallback
}

func (h *kernelApprovalExecutionHost) RunOutbox(
	ctx context.Context,
	effectKind, idempotencyKey string,
	payload map[string]string,
	fn func(context.Context) (string, error),
) (string, bool, string, error) {
	if h.engine.outbox == nil {
		resJSON, err := fn(ctx)
		return resJSON, false, "", err
	}
	out, err := h.engine.outbox.RunWithOptions(ctx, effectKind, idempotencyKey, payload, execrt.EffectRunOptions{
		MaxAttempts:       3,
		AllowRetryDropped: true,
	}, fn)
	if err != nil && errors.Is(err, errcode.ErrEffectUncertain) {
		h.lastUncertainEffectID = out.Effect.ID
	}
	return out.ResultJSON, out.Cached, out.Effect.ID, err
}

func (h *kernelApprovalExecutionHost) CreateTaskAndFollowupApproval(ctx context.Context, req sdk.FollowupApprovalRequest) (string, string, error) {
	reqID := logger.RequestIDFromContext(ctx)
	task, err := h.engine.store.CreateTask(ctx, req.Title, req.TargetAgent, store.TaskStatusPending, req.Channel, "", reqID)
	if err != nil {
		return "", "", err
	}
	if gs, gsErr := h.engine.store.GetGateState(ctx); gsErr == nil {
		if updatedTask, snapErr := h.engine.attachTaskMandateSnapshot(ctx, task.ID, req.TargetAgent, gs, req.ActorID, req.Channel, req.ThreadID, req.Metadata); snapErr == nil && updatedTask.ID != "" {
			task = updatedTask
		}
	}
	followMeta := cloneMap(req.Metadata)
	followKind := guard.NonEmpty(req.Kind, defaultApprovalKind)
	followApr, aprErr := h.engine.RequestApproval(ctx, followKind, req.TargetAgent, task.Title, ApprovalPayload{
		TaskID:   task.ID,
		Prompt:   req.Prompt,
		Metadata: followMeta,
	}, req.Channel, req.ThreadID)
	if aprErr != nil {
		logger.Warn(ctx, "failed creating follow-up approval for converted task",
			zap.String("task_id", task.ID),
			zap.String("error", logger.RedactSecrets(aprErr.Error())),
		)
		return task.ID, "", nil //nolint:nilerr // task creation succeeded; follow-up approval card is best-effort
	}
	if confirmURL := h.engine.MintActionConfirmURL(followApr); confirmURL != "" {
		followMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}
	if ch := h.engine.resolveChannel(req.Channel); ch != nil {
		if ic, ok := channelAsInteractive(ch); ok {
			if ref, sendErr := h.engine.sendApprovalCardWithOutbox(ctx, ic, req.ThreadID, sdk.ApprovalCard{
				ApprovalID: followApr.ID,
				Kind:       followApr.Kind,
				Subject:    followApr.Subject,
				AgentName:  followApr.TargetAgent,
				Summary:    guard.TruncateRunes(req.Prompt, 400),
				Metadata:   followMeta,
			}); sendErr == nil && ref != "" {
				_ = h.engine.store.SetApprovalExternalRef(ctx, followApr.ID, ref)
			}
		}
	}
	return task.ID, followApr.ID, nil
}

func (h *kernelApprovalExecutionHost) HandoffTask(ctx context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	return h.engine.HandoffExternalTask(ctx, ExternalHandoffInput{
		TaskID:     req.TaskID,
		ExternalID: req.ExternalID,
		Executor:   req.Metadata["executor"],
		FromAgent:  req.FromAgent,
		ToAgent:    req.ToAgent,
		Role:       req.Role,
		Summary:    req.Summary,
		ActorID:    req.Metadata[sdk.MetaKeyActorID],
		Wake:       req.Wake,
		Metadata:   req.Metadata,
	})
}

func (h *kernelApprovalExecutionHost) AppendFollowup(ctx context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	return h.engine.AppendTaskFollowup(ctx, FollowupTaskInput{
		TaskID:     req.TaskID,
		ExternalID: req.ExternalID,
		Executor:   req.Metadata["executor"],
		AgentName:  req.AgentName,
		Channel:    req.Channel,
		ThreadID:   req.ThreadID,
		ActorID:    req.Metadata[sdk.MetaKeyActorID],
		Content:    req.Content,
		Wake:       req.Wake,
		Metadata:   req.Metadata,
	})
}

func (h *kernelApprovalExecutionHost) RecordAudit(ctx context.Context, actor, action, target, status, summary string, durationMS int64) {
	h.engine.recordAudit(ctx, actor, action, target, status, summary, durationMS)
}

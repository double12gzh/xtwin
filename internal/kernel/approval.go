package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ApprovalKindKBPromote identifies human-in-the-loop approvals for promoting a knowledge draft.
	ApprovalKindKBPromote = store.ApprovalKindKBPromote
	// ApprovalKindKBGraduate identifies human-in-the-loop approvals for graduating a knowledge note to an L1 SKILL.md pack.
	ApprovalKindKBGraduate = store.ApprovalKindKBGraduate

	defaultApprovalKind         = store.ApprovalKindTaskDispatch
	approvalKeyPrefix           = "approval:"
	metaExpectedFingerprint     = "expected_fingerprint"
	metaAllowOverwrite          = "allow_overwrite"
	approvalAuditDenied         = "denied"
	approvalAuditError          = "error"
	auditActionToolApproval     = "event.tool_approval"
	auditActionApprovalDispatch = "approval.dispatch"
	effectKindToolApproval      = "approval." + store.ApprovalKindToolApproval
	actionSendDraftReply        = "send_draft_reply"
	actionResolveByOwner        = "resolve_by_owner"

	// DefaultActionConfirmTTL is the default 24-hour expiration window for signed `/act/{token}` links.
	DefaultActionConfirmTTL = 24 * time.Hour
)

type trustedControlPlaneKey struct{}

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload = store.ApprovalPayload

var reKernelPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

// RequestApproval creates a pending human-in-the-loop approval record and records an audit entry.
func (e *Engine) RequestApproval(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error) {
	ctx, reqID := logger.EnsureRequestID(ctx, "apr")
	cfg := e.currentConfig()
	if strings.TrimSpace(targetAgent) == "" && cfg != nil {
		targetAgent = guard.NonEmpty(cfg.Roles.Coordinator, cfg.Roles.Default)
	}
	effKind := guard.NonEmpty(kind, defaultApprovalKind)
	var gate store.GateState
	if e.store != nil {
		gate, _ = e.store.GetGateState(ctx)
	}
	if payload.Metadata == nil {
		payload.Metadata = make(map[string]string, 1)
	}
	polVer, basisJSON, _ := e.CaptureMandateBasis(ctx, targetAgent, gate, payload.Metadata[sdk.MetaKeyActorID], channel, threadID, payload.Metadata)
	if strings.TrimSpace(payload.Metadata[MetaKeyPolicyVersion]) == "" && polVer != "" {
		payload.Metadata[MetaKeyPolicyVersion] = polVer
	}
	annotateApprovalAllowMetadata(effKind, targetAgent, strings.TrimSpace(subject), &payload)
	expiresAt := resolveDeadlineTimestamp(e.now(), payload.Metadata, MetaKeyApprovalExpiresAt, MetaKeyApprovalTTL)
	fp := ComputeTargetFingerprint(effKind, targetAgent, payload)
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	apr, err := e.store.CreateApproval(ctx, store.Approval{
		Kind:              effKind,
		TargetAgent:       targetAgent,
		Subject:           strings.TrimSpace(subject),
		PayloadJSON:       string(rawPayload),
		TargetFingerprint: fp,
		Channel:           channel,
		ThreadID:          threadID,
		RequestID:         reqID,
		PolicyVersion:     polVer,
		MandateBasisJSON:  basisJSON,
		ExpiresAt:         expiresAt,
	})
	if err != nil {
		return store.Approval{}, err
	}
	e.InvalidateMenuCache()
	e.recordAudit(ctx, "system", "approval.request", apr.ID, store.ApprovalPending, apr.Subject, 0)
	return apr, nil
}

// HandleAction processes any channel-agnostic approval decision (Feishu card button, Slack button, or CLI)
// with atomic SQLite idempotency so duplicate clicks never double-dispatch.
func (e *Engine) HandleAction(ctx context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error) {
	start := time.Now()
	ctx, _ = logger.EnsureRequestID(ctx, "act")
	ctx = e.withSubprocessContext(ctx, true)

	if !e.isAuthorizedApprover(ctx, act) {
		e.recordAudit(ctx, act.ActorID, "approval."+act.Action, act.ApprovalID, approvalAuditDenied, "unauthorized operator", time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrUnauthorized
	}

	current, err := e.store.GetApproval(ctx, act.ApprovalID)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	if current.Status == store.ApprovalUncertain {
		return sdk.ActionOutcome{}, errcode.ErrEffectUncertain.WithMsg(
			fmt.Sprintf("approval %s outcome is uncertain; reconcile outbox effect before acting", current.ID),
		)
	}

	var pendingPayload ApprovalPayload
	if current.Status == store.ApprovalPending {
		pendingPayload, act, err = e.decodePendingApprovalPayload(current, act)
		if err != nil {
			return sdk.ActionOutcome{}, err
		}
	}

	action, targetStatus, skipExecGate, plannedHandler, err := e.resolveApprovalActionPlan(ctx, current, pendingPayload, act)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	if current.Status == store.ApprovalPending {
		if valErr := e.validatePendingApprovalAction(ctx, current, pendingPayload, act, targetStatus, skipExecGate, start); valErr != nil {
			return sdk.ActionOutcome{}, valErr
		}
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
	e.InvalidateMenuCache()
	defer e.InvalidateMenuCache()

	var payload ApprovalPayload
	if decodeErr := json.Unmarshal([]byte(apr.PayloadJSON), &payload); decodeErr != nil {
		_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, "")
		return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
			fmt.Sprintf("approval %s carries corrupt payload json: %s", apr.ID, logger.RedactSecrets(decodeErr.Error())),
		)
	}

	if outcome, handled := e.handleNonApprovedOutcome(ctx, apr, payload, act, action, targetStatus, start); handled {
		return outcome, nil
	}
	outcome, dispErr := e.dispatchApprovedAction(ctx, apr, payload, act, action, plannedHandler, start)
	if dispErr != nil {
		return sdk.ActionOutcome{}, dispErr
	}
	if action == sdk.ApprovalActionApproveSimilar {
		if rule, ruleErr := e.persistAllowRuleForApprovedAction(ctx, apr, payload, act.ActorID, start); ruleErr != nil {
			logger.Warn(ctx, "failed persisting approval allow rule after approve_similar",
				zap.String("approval_id", apr.ID),
				zap.String("error", logger.RedactSecrets(ruleErr.Error())),
			)
		} else if rule.ID != "" {
			ruleLine := fmt.Sprintf("\n- **Allow Rule**: `%s` (agent=`%s`, kind=`%s`, max_risk=`%s`)", rule.ID, rule.Agent, rule.ActionKind, rule.MaxRisk)
			if rule.ToolPattern != "" {
				ruleLine = fmt.Sprintf("\n- **Allow Rule**: `%s` (agent=`%s`, kind=`%s`, tool=`%s`, max_risk=`%s`)", rule.ID, rule.Agent, rule.ActionKind, rule.ToolPattern, rule.MaxRisk)
			}
			outcome.Body += ruleLine
		}
	}
	return outcome, nil
}

func (e *Engine) decodePendingApprovalPayload(current store.Approval, act sdk.ActionEvent) (ApprovalPayload, sdk.ActionEvent, error) {
	var pendingPayload ApprovalPayload
	if decodeErr := json.Unmarshal([]byte(current.PayloadJSON), &pendingPayload); decodeErr != nil {
		return ApprovalPayload{}, act, errcode.ErrStoreCorrupt.WithMsg(
			fmt.Sprintf("approval %s carries corrupt payload json: %s", current.ID, logger.RedactSecrets(decodeErr.Error())),
		)
	}
	if strings.TrimSpace(act.SelectedOption) == "" && act.Metadata != nil {
		if mSel := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOption]); mSel != "" {
			act.SelectedOption = mSel
		} else if rawIdx := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOptionIndex]); rawIdx != "" {
			idx, idxErr := strconv.Atoi(rawIdx)
			if idxErr != nil || idx < 0 || idx >= len(pendingPayload.Options) {
				return ApprovalPayload{}, act, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option_index %q is out of range", rawIdx))
			}
			act.SelectedOption = strings.TrimSpace(pendingPayload.Options[idx])
		}
	}
	return pendingPayload, act, nil
}

func (e *Engine) resolveApprovalActionPlan(
	ctx context.Context,
	current store.Approval,
	pendingPayload ApprovalPayload,
	act sdk.ActionEvent,
) (action, targetStatus string, skipExecGate bool, plannedHandler sdk.ApprovalHandler, err error) {
	action = strings.ToLower(strings.TrimSpace(act.Action))
	h, plan, handled, planErr := e.planApprovalAction(ctx, approvalRecordFromStore(current, pendingPayload), act)
	if planErr != nil {
		return "", "", false, nil, planErr
	}
	if handled {
		return action, plan.TargetStatus, plan.SkipExecutionGate, h, nil
	}
	switch action {
	case "approve", "approve_task", sdk.ApprovalActionApproveSimilar, actionSendDraftReply, sdk.ApprovalActionAckClose, sdk.ApprovalActionDecisionCode, sdk.ApprovalActionDecisionTriage:
		targetStatus = store.ApprovalApproved
	case "defer", "defer_task":
		targetStatus = store.ApprovalDeferred
	case "reject", "cancel", "cancel_task", "ignore_draft", sdk.ApprovalActionDecisionDismiss:
		targetStatus = store.ApprovalRejected
	case actionResolveByOwner, store.ApprovalResolvedByOwner:
		targetStatus = store.ApprovalResolvedByOwner
	default:
		return "", "", false, nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported approval action %q", act.Action))
	}
	if targetStatus == store.ApprovalApproved && isIgnoreSelectedOption(act.SelectedOption) {
		targetStatus = store.ApprovalRejected
	}
	return action, targetStatus, false, nil, nil
}

func (e *Engine) validatePendingApprovalAction(
	ctx context.Context,
	current store.Approval,
	pendingPayload ApprovalPayload,
	act sdk.ActionEvent,
	targetStatus string,
	skipExecGate bool,
	start time.Time,
) error {
	if err := e.checkPendingApprovalExpiry(ctx, current, act.ActorID, start); err != nil {
		return err
	}
	if targetStatus == store.ApprovalApproved && !skipExecGate {
		if err := e.verifyApprovalExecutionAllowed(ctx, current, act.ActorID, start); err != nil {
			return err
		}
	}
	if err := e.verifyPendingApprovalFingerprint(ctx, current, act, start); err != nil {
		return err
	}
	if targetStatus != store.ApprovalApproved {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(act.Action), sdk.ApprovalActionApproveSimilar) {
		elig := EvaluateApprovalAllowSimilarForApproval(current, pendingPayload)
		if !elig.Eligible {
			e.recordAudit(ctx, act.ActorID, auditActionAllowRuleDenied, current.ID, approvalAuditDenied, elig.Reason, time.Since(start).Milliseconds())
			return errcode.ErrSecurityHighRisk.WithMsg(
				fmt.Sprintf("approval %s is not eligible for approve_similar: %s", current.ID, elig.Reason),
			)
		}
		if _, ok := e.approvalAllowRuleStore(); !ok {
			return errcode.ErrConfigInvalid.WithMsg("approval allowlist store is not configured")
		}
	}
	if strings.TrimSpace(act.SelectedOption) != "" {
		if _, ok := validateSelectedOption(act.SelectedOption, pendingPayload.Options); !ok {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
		}
	}
	return e.verifyPendingKBApproval(ctx, current, pendingPayload, act, start)
}

func (e *Engine) checkPendingApprovalExpiry(ctx context.Context, current store.Approval, actorID string, start time.Time) error {
	if strings.TrimSpace(current.ExpiresAt) == "" {
		return nil
	}
	var gsPaused bool
	if e.store != nil {
		if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
			gsPaused = gs.Paused
		}
	}
	if gsPaused {
		return nil
	}
	if expAt, expErr := store.ParseTimestampFlexible(current.ExpiresAt); expErr == nil && !expAt.After(e.now()) {
		_, _, _ = e.store.TransitionApproval(ctx, current.ID, store.ApprovalExpired, "system")
		e.recordAudit(ctx, actorID, "approval.expired", current.ID, store.ApprovalExpired,
			fmt.Sprintf("expired at %s", current.ExpiresAt), time.Since(start).Milliseconds())
		return errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("approval %s expired at %s", current.ID, current.ExpiresAt))
	}
	return nil
}

func (e *Engine) verifyPendingKBApproval(ctx context.Context, current store.Approval, pendingPayload ApprovalPayload, act sdk.ActionEvent, start time.Time) error {
	allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == guard.MetaFlagTrue
	switch {
	case strings.EqualFold(current.Kind, ApprovalKindKBPromote):
		promoter := e.getKBPromoter()
		if promoter == nil {
			return errcode.ErrConfigInvalid.WithMsg("knowledge engine is disabled or kb_promote handler is not configured")
		}
		promoteReq := e.buildKBPromoteRequest(current, pendingPayload, act.ActorID, act.SelectedOption, allowOverwrite)
		if verifyErr := promoter.VerifyDraft(ctx, promoteReq); verifyErr != nil {
			if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
				e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
			}
			return verifyErr
		}
	case strings.EqualFold(current.Kind, ApprovalKindKBGraduate):
		gradReq := e.buildKBGraduateRequest(current, pendingPayload, act.ActorID, act.SelectedOption, allowOverwrite)
		if verifyErr := e.verifyKBGraduate(ctx, gradReq); verifyErr != nil {
			if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
				e.recordAudit(ctx, act.ActorID, auditActionFingerprintMismatch, current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
			}
			return verifyErr
		}
	}
	return nil
}

func (e *Engine) handleNonApprovedOutcome(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	act sdk.ActionEvent,
	action, targetStatus string,
	start time.Time,
) (sdk.ActionOutcome, bool) {
	if action == "ignore_draft" {
		if payload.TaskID != "" || strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata[sdk.MetaKeyExternalID], "ignore_draft", act.ActorID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.ignore_draft", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     "ignored",
			Title:      fmt.Sprintf("Ignored | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Draft **%s** (%s) marked ignored by `%s`; no external reply was sent.", apr.ID, apr.Subject, act.ActorID),
		}, true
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
		}, true

	case store.ApprovalResolvedByOwner:
		if payload.TaskID != "" || strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata[sdk.MetaKeyExternalID], store.ApprovalResolvedByOwner, act.ActorID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.resolve_by_owner", apr.ID, store.ApprovalResolvedByOwner, apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalResolvedByOwner,
			Title:      fmt.Sprintf("Resolved by Owner | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** (%s) marked `resolved_by_owner` by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, true

	case store.ApprovalRejected:
		if action == sdk.ApprovalActionDecisionDismiss {
			if payload.TaskID != "" || strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID]) != "" {
				e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata[sdk.MetaKeyExternalID], sdk.ApprovalActionDecisionDismiss, act.ActorID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.decision_dismiss", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
			return sdk.ActionOutcome{
				ApprovalID: apr.ID,
				Status:     "dismissed",
				Title:      fmt.Sprintf("Dismissed | %s", apr.ID),
				Theme:      "grey",
				Body:       fmt.Sprintf("Decision gate **%s** (%s) dismissed by `%s`.", apr.ID, apr.Subject, act.ActorID),
			}, true
		}
		if strings.EqualFold(apr.Kind, ApprovalKindKBPromote) {
			draftID := guard.NonEmpty(payload.Metadata[store.ApprovalMetaDraftID], payload.TaskID)
			if draftID != "" {
				if _, updErr := e.store.UpdateKBDraft(ctx, draftID, store.KBDraftStatusRejected, "", apr.ID, act.ActorID); updErr != nil {
					logger.Warn(ctx, "failed updating rejected kb draft status",
						zap.String("approval_id", apr.ID),
						zap.String("draft_id", draftID),
						zap.String("error", logger.RedactSecrets(updErr.Error())),
					)
				}
			}
		} else if payload.TaskID != "" || strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata[sdk.MetaKeyExternalID], "rejected", act.ActorID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.reject", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalRejected,
			Title:      fmt.Sprintf("Rejected | %s", apr.ID),
			Theme:      "red",
			Body:       fmt.Sprintf("Approval **%s** (%s) was rejected by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, true
	}
	return sdk.ActionOutcome{}, false
}

func (e *Engine) dispatchApprovedAction(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	act sdk.ActionEvent,
	action string,
	plannedHandler sdk.ApprovalHandler,
	start time.Time,
) (sdk.ActionOutcome, error) {
	if plannedHandler != nil {
		execHost := &kernelApprovalExecutionHost{engine: e, start: start}
		out, handled, execErr := plannedHandler.ExecuteAction(ctx, execHost, approvalRecordFromStore(apr, payload), act)
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, execHost.lastUncertainEffectID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			return sdk.ActionOutcome{}, execErr
		}
		if handled {
			return out, nil
		}
	}
	if action == sdk.ApprovalActionAckClose {
		return e.executeAckCloseDraft(ctx, apr, payload, act, start)
	}
	if action == actionSendDraftReply {
		return e.executeDraftReply(ctx, apr, payload, act, start)
	}
	if action == sdk.ApprovalActionDecisionCode || action == sdk.ApprovalActionDecisionTriage {
		return e.executeDecisionDispatch(ctx, apr, payload, act, action, start)
	}
	switch {
	case strings.EqualFold(apr.Kind, ApprovalKindKBPromote):
		return e.executeKBPromote(ctx, apr, payload, act, start)
	case strings.EqualFold(apr.Kind, ApprovalKindKBGraduate):
		return e.executeKBGraduate(ctx, apr, payload, act, start)
	case strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply):
		if isAckCloseSelectedOption(act.SelectedOption) {
			return e.executeAckCloseDraft(ctx, apr, payload, act, start)
		}
		if !isSendReplySelectedOption(act.SelectedOption) && !hasExternalReplyTarget(payload) {
			return e.executeAckCloseDraft(ctx, apr, payload, act, start)
		}
		return e.executeDraftReply(ctx, apr, payload, act, start)
	case strings.EqualFold(apr.Kind, store.ApprovalKindToolApproval):
		return e.executeToolApproval(ctx, apr, payload, act, start)
	case strings.EqualFold(apr.Kind, store.ApprovalKindDecisionGate):
		defaultMode := sdk.ApprovalActionDecisionTriage
		if strings.EqualFold(strings.TrimSpace(payload.Metadata[metaKeyDecisionDefaultAction]), sdk.ApprovalActionDecisionCode) {
			defaultMode = sdk.ApprovalActionDecisionCode
		}
		return e.executeDecisionDispatch(ctx, apr, payload, act, defaultMode, start)
	default:
		return e.executeApprovedAction(ctx, apr, payload, act, start)
	}
}

func (e *Engine) isAuthorizedApprover(ctx context.Context, act sdk.ActionEvent) bool {
	if e.hasConfiguredOwners() && e.router.IsOwnerAllowed(act.ActorID) {
		return true
	}
	if !IsTrustedControlPlane(ctx) {
		return false
	}
	if act.Metadata == nil || act.Metadata[guard.MetaTrustedControlPlane] != guard.MetaFlagTrue {
		return false
	}
	if strings.TrimSpace(act.ActorID) == "" {
		return false
	}
	return act.Channel == guard.ControlChannelWeb || act.Channel == guard.ControlChannelCLI
}

func (e *Engine) resolveChannel(preferred string) sdk.Channel {
	cp, ok := e.currentPlugins().(ChannelProvider)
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

func isDraftCommentPayload(payload ApprovalPayload) bool {
	return strings.EqualFold(strings.TrimSpace(payload.SourceKind), sdk.SourceKindDocComment) ||
		strings.EqualFold(strings.TrimSpace(payload.SourceKind), sdk.SourceKindCommentMention) ||
		(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")
}

func hasExternalReplyTarget(payload ApprovalPayload) bool {
	return isDraftCommentPayload(payload) || strings.TrimSpace(payload.SourceChatID) != ""
}

func formatDraftDeliveryTarget(channel string, payload ApprovalPayload) string {
	if isDraftCommentPayload(payload) {
		if srcURL := strings.TrimSpace(payload.SourceURL); srcURL != "" {
			return fmt.Sprintf("文档评论 (%s)", srcURL)
		}
		if fileToken := strings.TrimSpace(payload.FileToken); fileToken != "" {
			return fmt.Sprintf("文档评论 (%s)", fileToken)
		}
		return "文档评论"
	}
	chatID := strings.TrimSpace(payload.SourceChatID)
	if chatID == "" {
		return ""
	}
	srcCh := strings.TrimSpace(guard.NonEmpty(payload.Metadata["source_channel"], channel))
	if srcCh != "" && !strings.EqualFold(srcCh, "multica") {
		return srcCh + " / " + chatID
	}
	return chatID
}

func isAckCloseSelectedOption(selected string) bool {
	norm := strings.ToLower(strings.Trim(strings.TrimSpace(selected), "[] "))
	if norm == "" {
		return false
	}
	return strings.Contains(norm, "确认结单") ||
		strings.Contains(norm, "ack_close") ||
		strings.Contains(norm, "ack close")
}

func isSendReplySelectedOption(selected string) bool {
	trimmed := strings.TrimSpace(selected)
	if trimmed == "" {
		return false
	}
	if trimmed == sdk.ApprovalOptionSendReply {
		return true
	}
	norm := strings.ToLower(strings.Trim(trimmed, "[] 📤"))
	return norm == "发送" || norm == "send" || norm == actionSendDraftReply
}

func (e *Engine) executeAckCloseDraft(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	extID := strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID])
	if payload.TaskID != "" || extID != "" {
		e.closeAndSyncExternalTask(ctx, payload.TaskID, extID, "owner_ack_closed", act.ActorID)
	}
	e.recordAudit(
		ctx,
		act.ActorID,
		"approval.ack_close",
		apr.ID,
		"ok",
		fmt.Sprintf("acknowledged and closed without resending (external_id=%s)", guard.NonEmpty(extID, "-")),
		time.Since(start).Milliseconds(),
	)
	bodyLines := []string{
		fmt.Sprintf("已确认结单 **%s**（操作人：`%s`），未向任何会话重新发送消息。", apr.ID, act.ActorID),
	}
	if extID != "" {
		bodyLines = append(bodyLines, fmt.Sprintf("- **External Task**: `%s` (已静默关闭, `no_wake=true`)", extID))
	}
	if strings.TrimSpace(payload.SourceURL) != "" {
		bodyLines = append(bodyLines, fmt.Sprintf("- **Source**: %s", payload.SourceURL))
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "closed",
		Title:      fmt.Sprintf("Acknowledged & Closed | %s", apr.ID),
		Theme:      "green",
		Body:       strings.Join(bodyLines, "\n"),
	}, nil
}

func (e *Engine) executeDraftReply(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	draftBody := strings.TrimSpace(guard.NonEmpty(payload.DraftReply, payload.Prompt))
	if draftBody == "" && strings.TrimSpace(act.SelectedOption) != "" {
		draftBody = strings.TrimSpace(act.SelectedOption)
	}
	edited := false
	if strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply) && strings.TrimSpace(act.EditedDraftReply) != "" {
		editedBody := strings.TrimSpace(act.EditedDraftReply)
		if editedBody != draftBody {
			edited = true
			draftBody = editedBody
		}
	}
	if draftBody == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("draft %q has empty draft_reply", apr.ID))
	}
	finalText := draftBody
	if cfg := e.currentConfig(); cfg != nil {
		if prefix := strings.TrimSpace(cfg.Identity.ReplyPrefix); prefix != "" && !strings.HasPrefix(finalText, prefix) {
			finalText = prefix + "\n" + finalText
		}
	}

	ch := e.Radar().ResolveChannelWithContext(ctx, guard.NonEmpty(apr.Channel, act.Channel))
	if ch == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("no channel mounted to deliver draft reply")
	}

	isComment := isDraftCommentPayload(payload)

	var (
		crc          sdk.CommentReplyChannel
		targetThread string
	)
	if isComment {
		var ok bool
		crc, ok = channelAsCommentReply(ch)
		if !ok {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("channel %q does not support comment replies", ch.Name()))
		}
	} else {
		targetThread = strings.TrimSpace(payload.SourceChatID)
		if targetThread == "" {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, approvalAuditError, "missing external source_chat_id; refused owner DM fallback", time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("draft reply has no external delivery target (source_chat_id is empty); use ack_close or ignore_draft instead")
		}
	}

	var (
		deliveryErr error
		outEffID    string
	)
	deliver := func(runCtx context.Context) error {
		if isComment {
			return crc.ReplyComment(runCtx, payload.FileToken, guard.NonEmpty(payload.FileType, "docx"), payload.CommentID, finalText)
		}
		meta := map[string]string{}
		if strings.TrimSpace(payload.SourceMessageID) != "" {
			meta[sdk.MetaKeyReplyTo] = strings.TrimSpace(payload.SourceMessageID)
		}
		return ch.Send(runCtx, targetThread, finalText, meta)
	}

	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"target_fingerprint":  apr.TargetFingerprint,
			"is_comment":          strconv.FormatBool(isComment),
		}
		var out execrt.EffectOutcome
		out, deliveryErr = e.outbox.RunWithOptions(ctx, "approval.send_draft_reply", idemKey, effPayload, execrt.EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			if err := deliver(runCtx); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		})
		outEffID = out.Effect.ID
	} else {
		deliveryErr = deliver(ctx)
	}

	if deliveryErr != nil {
		if errors.Is(deliveryErr, errcode.ErrEffectUncertain) {
			_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, outEffID)
		} else {
			_ = e.store.ReopenApproval(ctx, apr.ID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, approvalAuditError, logger.RedactSecrets(deliveryErr.Error()), time.Since(start).Milliseconds())
		if e.outbox != nil {
			return sdk.ActionOutcome{}, deliveryErr
		}
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(deliveryErr.Error())).Wrap(deliveryErr)
	}

	auditSummary := fmt.Sprintf("delivered reply via %s", ch.Name())
	if edited {
		auditSummary = fmt.Sprintf("delivered reply via %s (edited=true)", ch.Name())
	}
	if payload.TaskID != "" || strings.TrimSpace(payload.Metadata[sdk.MetaKeyExternalID]) != "" {
		e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata[sdk.MetaKeyExternalID], "draft_reply_sent", act.ActorID)
	}
	e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, "ok", auditSummary, time.Since(start).Milliseconds())
	var bodyLines []string
	bodyLines = append(bodyLines, fmt.Sprintf("Draft **%s** reply sent via `%s` by `%s`.", apr.ID, ch.Name(), act.ActorID))
	if isComment {
		bodyLines = append(bodyLines, fmt.Sprintf("- **Delivered To**: comment `%s`", strings.TrimSpace(payload.CommentID)))
	} else if targetThread != "" {
		bodyLines = append(bodyLines, fmt.Sprintf("- **Delivered To**: `%s`", targetThread))
	}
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

func (e *Engine) executeDecisionDispatch(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	act sdk.ActionEvent,
	mode string,
	start time.Time,
) (sdk.ActionOutcome, error) {
	_, origAgentCfg := e.lookupAgentConfig(apr.TargetAgent)
	var targetAgent string
	updatedMeta := cloneMap(payload.Metadata)
	ownerNote := strings.TrimSpace(guard.NonEmpty(act.Metadata["owner_decision_note"], act.EditedDraftReply))
	if ownerNote != "" {
		updatedMeta["owner_decision_note"] = ownerNote
	}

	var modeLabel string
	if mode == sdk.ApprovalActionDecisionCode {
		targetAgent = guard.NonEmpty(
			strings.TrimSpace(payload.DecisionCodeAgent),
			guard.NonEmpty(strings.TrimSpace(origAgentCfg.DecisionCodeTarget), apr.TargetAgent),
		)
		updatedMeta[guard.MetaKeyIntent] = guard.IntentCodeFix
		updatedMeta[guard.MetaKeyReadOnly] = strconv.FormatBool(false)
		updatedMeta["decision_action"] = sdk.ApprovalActionDecisionCode
		modeLabel = fmt.Sprintf("[Decision Gate]: Routed to %s for code fix.", targetAgent)
	} else {
		targetAgent = guard.NonEmpty(
			strings.TrimSpace(payload.DecisionTriageAgent),
			guard.NonEmpty(strings.TrimSpace(origAgentCfg.DecisionTriageTarget), apr.TargetAgent),
		)
		updatedMeta[guard.MetaKeyIntent] = guard.IntentTriage
		updatedMeta["decision_action"] = sdk.ApprovalActionDecisionTriage
		modeLabel = fmt.Sprintf("[Decision Gate]: Routed to %s for triage.", targetAgent)
	}

	if targetAgent != "" && !strings.EqualFold(targetAgent, apr.TargetAgent) {
		updatedMeta = stripOrchestratorTargetMeta(updatedMeta)
		if e.router != nil && e.store != nil {
			if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
				if fp, ok := e.router.RouteMandateFingerprint(targetAgent, gs); ok {
					updatedMeta[guard.MetaKeyMandateFingerprint] = fp
				} else {
					delete(updatedMeta, guard.MetaKeyMandateFingerprint)
				}
			}
		}
	}

	basePrompt := guard.NonEmpty(payload.Prompt, guard.NonEmpty(payload.OriginalText, apr.Subject))
	if ownerNote != "" && !strings.Contains(basePrompt, ownerNote) {
		payload.Prompt = fmt.Sprintf("%s\n[Owner Decision Note]: %s\n\n%s", modeLabel, ownerNote, basePrompt)
	} else if !strings.Contains(basePrompt, modeLabel) {
		payload.Prompt = fmt.Sprintf("%s\n\n%s", modeLabel, basePrompt)
	}
	payload.Metadata = updatedMeta
	if rawPayload, mErr := json.Marshal(payload); mErr == nil {
		apr.PayloadJSON = string(rawPayload)
	}
	if targetAgent != "" {
		apr.TargetAgent = targetAgent
	}
	return e.executeApprovedAction(ctx, apr, payload, act, start)
}

func (e *Engine) executeApprovedAction(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	execImpl, plugins, err := e.prepareApprovedDispatchExecutor(ctx, apr, act, start)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}

	dispReq, instructionsHash, releaseWT, err := e.buildApprovedDispatchRequest(ctx, apr, payload, act, execImpl, plugins, start)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	defer releaseWT()

	dispRes, err := e.executeApprovedDispatch(ctx, apr, act, execImpl, dispReq, instructionsHash, start)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	return e.finalizeApprovedDispatchOutcome(ctx, apr, payload, act, dispRes, dispReq.Metadata, start), nil
}

func (e *Engine) prepareApprovedDispatchExecutor(ctx context.Context, apr store.Approval, act sdk.ActionEvent, start time.Time) (sdk.Executor, PluginResolver, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return nil, nil, err
	}
	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return nil, nil, err
	}

	var gateExec string
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
		gateExec = gs.ExecutorType
	}
	execName := e.resolveExecutorName(apr.TargetAgent, gateExec)
	plugins := e.currentPlugins()
	if plugins == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return nil, nil, errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	execImpl, ok := plugins.ResolveExecutor(execName)
	if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return nil, nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}
	return execImpl, plugins, nil
}

func (e *Engine) buildApprovedDispatchRequest(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	act sdk.ActionEvent,
	execImpl sdk.Executor,
	plugins PluginResolver,
	start time.Time,
) (sdk.DispatchRequest, string, func(), error) {
	meta := cloneMap(payload.Metadata)
	delete(meta, guard.MetaTrustedControlPlane)
	meta[sdk.MetaKeyApprovalID] = apr.ID
	meta["approved_by"] = act.ActorID
	meta["request_id"] = logger.RequestIDFromContext(ctx)
	if payload.TaskID != "" {
		meta[sdk.MetaKeyTaskID] = payload.TaskID
	}
	if apr.Subject != "" {
		meta["title"] = apr.Subject
	}
	if sel, ok := validateSelectedOption(act.SelectedOption, payload.Options); ok && sel != "" {
		meta[sdk.MetaKeySelectedOption] = sel
	} else if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.DispatchRequest{}, "", nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
	}

	untrusted := guard.NonEmpty(payload.Prompt, apr.Subject)
	if polDec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
		Stage:            sdk.DispatchPolicyStageApprovalDispatch,
		Event:            sdk.Event{Channel: apr.Channel, ThreadID: apr.ThreadID, ActorID: act.ActorID, Text: untrusted},
		Text:             untrusted,
		AgentName:        apr.TargetAgent,
		Metadata:         meta,
		ActionMetadata:   act.Metadata,
		EditedDraftReply: act.EditedDraftReply,
	}); handled {
		for k, v := range polDec.MetaSet {
			meta[k] = v
		}
		for _, k := range polDec.MetaDelete {
			delete(meta, k)
		}
		if polDec.MutatedText != "" {
			untrusted = polDec.MutatedText
		}
	}
	dec, err := plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
		Stage:     sdk.HookStageBeforeDispatch,
		RequestID: meta["request_id"],
		Channel:   apr.Channel,
		ActorID:   act.ActorID,
		AgentName: apr.TargetAgent,
		Text:      untrusted,
		Metadata:  meta,
	})
	if err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.DispatchRequest{}, "", nil, err
	}
	if !dec.Allow {
		reason := guard.NonEmpty(dec.DenyReason, "blocked by hook after approval")
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, auditActionApprovalDispatch, apr.ID, approvalAuditDenied, reason, time.Since(start).Milliseconds())
		return sdk.DispatchRequest{}, "", nil, errcode.ErrHookDenied.WithMsg(reason)
	}
	if dec.MutatedText != "" {
		untrusted = dec.MutatedText
	}
	mergeMap(meta, dec.ExtraMeta)

	instruction := fmt.Sprintf("Approved by operator %q (%s). Execute assigned work for agent %q following SOUL.md boundaries.", act.ActorID, apr.ID, apr.TargetAgent)
	prompt := guard.PromptPayload{
		SourceLabel:      guard.NonEmpty(apr.Channel, "approval"),
		UntrustedContent: untrusted,
		Instruction:      instruction,
		Meta:             meta,
	}
	canonicalAgent, agentCfg := e.lookupAgentConfig(apr.TargetAgent)
	sysPrompt := e.resolveSystemPromptForExecutor(canonicalAgent, execImpl)

	resolvedCWD, releaseWT, wtErr := e.prepareExecutorCWD(ctx, execImpl, apr.TargetAgent, agentCfg, apr.Subject, apr.Channel, meta["request_id"], meta)
	if wtErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, "approval.worktree", apr.ID, approvalAuditError, logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return sdk.DispatchRequest{}, "", nil, wtErr
	}

	renderMode := ""
	if cfg := e.currentConfig(); cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	dispReq, instructionsHash := buildDispatchRequest(
		execImpl,
		agentCfg,
		meta["request_id"],
		apr.TargetAgent,
		apr.Channel,
		apr.ThreadID,
		resolvedCWD,
		sysPrompt,
		instruction,
		untrusted,
		prompt.Render(renderMode),
		meta,
		renderMode,
	)
	return dispReq, instructionsHash, releaseWT, nil
}

func (e *Engine) executeApprovedDispatch(
	ctx context.Context,
	apr store.Approval,
	act sdk.ActionEvent,
	execImpl sdk.Executor,
	dispReq sdk.DispatchRequest,
	instructionsHash string,
	start time.Time,
) (sdk.DispatchResult, error) {
	execCtx := sdk.WithInstructionsHash(ctx, instructionsHash)
	var dispRes sdk.DispatchResult
	if e.outbox != nil {
		effKind := "approval." + guard.NonEmpty(apr.Kind, defaultApprovalKind)
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"kind":                apr.Kind,
			"target_agent":        apr.TargetAgent,
			"executor":            execImpl.Name(),
			"target_fingerprint":  apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(execCtx, effKind, idemKey, effPayload, execrt.EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := e.runApprovedExecutorOrHandoff(runCtx, apr, execImpl, dispReq)
			if callErr != nil {
				return "", callErr
			}
			dispRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{"executor": res.Executor})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, auditActionApprovalDispatch, apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.DispatchResult{}, execErr
		}
		if out.Cached {
			if out.ResultJSON != "" {
				if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &dispRes); decodeErr != nil {
					_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
					return sdk.DispatchResult{}, errcode.ErrStoreCorrupt.WithMsg(
						fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
					)
				}
			}
			if dispRes.Executor == "" {
				dispRes.Executor = execImpl.Name()
			}
		} else {
			e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)
		}
		return dispRes, nil
	}

	var execErr error
	dispRes, execErr = e.runApprovedExecutorOrHandoff(execCtx, apr, execImpl, dispReq)
	if execErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, auditActionApprovalDispatch, apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(execErr.Error())).Wrap(execErr)
	}
	e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)
	return dispRes, nil
}

func (e *Engine) runApprovedExecutorOrHandoff(
	runCtx context.Context,
	apr store.Approval,
	execImpl sdk.Executor,
	dispReq sdk.DispatchRequest,
) (sdk.DispatchResult, error) {
	if dispReq.Metadata != nil && dispReq.Metadata[metaKeyPreCreatedTicket] == guard.MetaFlagTrue {
		if extID := strings.TrimSpace(dispReq.Metadata[sdk.MetaKeyExternalID]); extID != "" {
			if orch, isOrch := execImpl.(sdk.SessionOrchestrator); isOrch {
				handoffRole := guard.IntentTriage
				if dispReq.Metadata["decision_action"] == sdk.ApprovalActionDecisionCode {
					handoffRole = "implement"
				}
				handoffRes, err := orch.HandoffTask(
					sdk.WithAgentName(e.withSubprocessContext(runCtx, true), apr.TargetAgent),
					sdk.HandoffRequest{
						RequestID:  dispReq.RequestID,
						TaskID:     dispReq.Metadata[sdk.MetaKeyTaskID],
						ExternalID: extID,
						FromAgent:  guard.NonEmpty(dispReq.Metadata[metaKeySourceAgent], apr.TargetAgent),
						ToAgent:    apr.TargetAgent,
						Role:       handoffRole,
						Summary:    dispReq.UntrustedContent,
						Wake:       true,
						Metadata:   dispReq.Metadata,
					},
				)
				if err != nil {
					return sdk.DispatchResult{}, err
				}
				resMeta := cloneMap(handoffRes.Metadata)
				if resMeta == nil {
					resMeta = map[string]string{}
				}
				if taskID := strings.TrimSpace(dispReq.Metadata[sdk.MetaKeyTaskID]); taskID != "" && resMeta[sdk.MetaKeyTaskID] == "" {
					resMeta[sdk.MetaKeyTaskID] = taskID
				}
				finalExtID := guard.NonEmpty(handoffRes.ExternalID, extID)
				if finalExtID != "" && resMeta[sdk.MetaKeyExternalID] == "" {
					resMeta[sdk.MetaKeyExternalID] = finalExtID
				}
				return sdk.DispatchResult{
					Executor:     execImpl.Name(),
					AgentName:    apr.TargetAgent,
					Output:       handoffRes.Output,
					ExternalID:   finalExtID,
					AsyncPending: true,
					Metadata:     resMeta,
					DurationMS:   handoffRes.DurationMS,
				}, nil
			}
		}
	}
	return e.executeWithSubprocessBudget(runCtx, execImpl, dispReq, true)
}

func (e *Engine) finalizeApprovedDispatchOutcome(
	ctx context.Context,
	apr store.Approval,
	payload ApprovalPayload,
	act sdk.ActionEvent,
	dispRes sdk.DispatchResult,
	meta map[string]string,
	start time.Time,
) sdk.ActionOutcome {
	if dispRes.AsyncPending {
		taskEv := sdk.Event{
			RequestID: meta["request_id"],
			Channel:   apr.Channel,
			ActorID:   act.ActorID,
			ThreadID:  guard.NonEmpty(payload.SourceChatID, apr.ThreadID),
			Text:      guard.NonEmpty(payload.OriginalText, apr.Subject),
			Metadata:  meta,
		}
		if _, persistErr := e.persistAsyncDispatchTask(ctx, taskEv, apr.TargetAgent, dispRes, meta); persistErr != nil {
			logger.Warn(ctx, "failed persisting async task after approval",
				zap.String("approval_id", apr.ID),
				zap.String("error", logger.RedactSecrets(persistErr.Error())),
			)
		}
	} else if payload.TaskID != "" {
		_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusInProgress, "", 0, "", "")
	}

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
	}
}

func (e *Engine) resolveToolApprovalResumer(ctx context.Context, apr store.Approval, payload ApprovalPayload) (guard.ToolApprovalResumer, error) {
	plugins := e.currentPlugins()
	if plugins == nil {
		return nil, errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	var gateExec string
	if e.store != nil {
		if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
			gateExec = gs.ExecutorType
		}
	}
	execName := guard.NonEmpty(
		strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolExecutor]),
		e.resolveExecutorName(apr.TargetAgent, gateExec),
	)
	if execImpl, ok := plugins.ResolveExecutor(execName); ok {
		if resumer, canResume := execImpl.(guard.ToolApprovalResumer); canResume {
			return resumer, nil
		}
	}
	if ep, ok := plugins.(ExecutorProvider); ok && ep != nil {
		for _, ex := range ep.Executors() {
			if resumer, canResume := ex.(guard.ToolApprovalResumer); canResume {
				return resumer, nil
			}
		}
	}
	return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("executor %q does not support tool_approval resume", execName))
}

func (e *Engine) executeToolApproval(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	toolName := strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolName])
	if toolName == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg(fmt.Sprintf("tool_approval %s is missing %s", apr.ID, store.ApprovalMetaToolName))
	}

	resumer, resErr := e.resolveToolApprovalResumer(ctx, apr, payload)
	if resErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, resErr
	}

	channel := guard.NonEmpty(payload.Metadata[store.ApprovalMetaToolChannel], apr.Channel)
	threadID := guard.NonEmpty(payload.Metadata[store.ApprovalMetaToolThreadID], apr.ThreadID)
	resumeReq := guard.ToolApprovalResumeRequest{
		ApprovalID:        apr.ID,
		TargetFingerprint: apr.TargetFingerprint,
		AgentName:         apr.TargetAgent,
		Channel:           channel,
		ThreadID:          threadID,
		ToolName:          toolName,
		ArgsJSON:          payload.Metadata[store.ApprovalMetaToolArgsJSON],
		ToolCallID:        strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolCallID]),
		ContinuationJSON:  payload.Metadata[store.ApprovalMetaToolContinuationJSON],
		ActorID:           act.ActorID,
		RequestID:         logger.RequestIDFromContext(ctx),
	}

	execCtx := ctx
	if cfg := e.currentConfig(); cfg != nil {
		if reqTools := cfg.EffectiveRequireApprovalTools(apr.TargetAgent); len(reqTools) > 0 {
			execCtx = guard.WithRequireApprovalTools(execCtx, reqTools)
		}
	}

	var resumeRes guard.ToolApprovalResumeResult
	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID:      apr.ID,
			"kind":                     apr.Kind,
			"target_agent":             apr.TargetAgent,
			store.ApprovalMetaToolName: toolName,
			"target_fingerprint":       apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(execCtx, effectKindToolApproval, idemKey, effPayload, execrt.EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := resumer.ResumeApprovedTool(runCtx, resumeReq)
			if callErr != nil {
				return "", callErr
			}
			resumeRes = res
			raw, mErr := json.Marshal(res)
			if mErr != nil {
				return "", errcode.ErrInternal.Wrap(mErr)
			}
			return string(raw), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, effectKindToolApproval, apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &resumeRes); decodeErr != nil {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
				)
			}
		} else if !out.Cached && resumeRes.Dispatch.Usage != nil {
			e.recordUsage(ctx, act.ActorID, apr.TargetAgent, resumeRes.Dispatch)
		}
	} else {
		var execErr error
		resumeRes, execErr = resumer.ResumeApprovedTool(execCtx, resumeReq)
		if execErr != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, effectKindToolApproval, apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if resumeRes.Dispatch.Usage != nil {
			e.recordUsage(ctx, act.ActorID, apr.TargetAgent, resumeRes.Dispatch)
		}
	}

	var followAprID string
	if next := resumeRes.NextApprovalRequired; next != nil && strings.TrimSpace(next.ToolName) != "" {
		nextPayload, nextSummary := buildToolApprovalPayloadAndSummary(
			channel,
			threadID,
			apr.TargetAgent,
			payload.Prompt,
			payload.OriginalText,
			payload.Metadata,
			next.ToolName,
			next.ArgsJSON,
			next.ToolCallID,
			strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolExecutor]),
			next.ContinuationJSON,
			resumeRes.Dispatch.Attention,
		)
		followSubject := fmt.Sprintf("Tool approval: %s", next.ToolName)
		if followApr, followErr := e.RequestApproval(ctx, store.ApprovalKindToolApproval, apr.TargetAgent, followSubject, nextPayload, channel, threadID); followErr == nil {
			followAprID = followApr.ID
			e.deliverApprovalCard(ctx, followApr, sdk.Event{
				Channel:  channel,
				ThreadID: threadID,
				ActorID:  act.ActorID,
				Metadata: payload.Metadata,
			}, nextSummary)
		}
	}

	e.recordAudit(ctx, act.ActorID, "approval.approve", apr.ID, "ok", fmt.Sprintf("executed tool %s for %s", toolName, apr.TargetAgent), time.Since(start).Milliseconds())
	var bodyLines []string
	bodyLines = append(bodyLines, fmt.Sprintf("Tool approval **%s** (`%s`) approved by `%s` for `%s`.", apr.ID, toolName, act.ActorID, apr.TargetAgent))
	if outPreview := strings.TrimSpace(logger.RedactSecrets(resumeRes.ToolOutput)); outPreview != "" {
		bodyLines = append(bodyLines, "", "**Tool Output**:", guard.TruncateRunes(outPreview, 600))
	}
	if resumeRes.Resumed && strings.TrimSpace(resumeRes.Dispatch.Output) != "" {
		bodyLines = append(bodyLines, "", "**Resumed Response**:", guard.TruncateRunes(logger.RedactSecrets(strings.TrimSpace(resumeRes.Dispatch.Output)), 800))
	}
	if followAprID != "" {
		bodyLines = append(bodyLines, "", fmt.Sprintf("- **Follow-up Tool Approval**: `%s`", followAprID))
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("Tool Executed | %s", apr.ID),
		Theme:      "green",
		Body:       strings.Join(bodyLines, "\n"),
	}, nil
}

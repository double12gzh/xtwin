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

	"github.com/double12gzh/xtwin/internal/config"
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

	// MetaTrustedControlPlane marks an internal authenticated control-plane action (Web/CLI)
	// when paired with an unforgeable trustedControlPlaneKey in context.Context.
	MetaTrustedControlPlane = "trusted_control_plane"

	// TaskStatusDispatched marks a task that has been accepted by an async external orchestrator
	// and is awaiting completion report callback/polling.
	TaskStatusDispatched = "dispatched"

	defaultApprovalKind            = store.ApprovalKindTaskDispatch
	approvalKeyPrefix              = "approval:"
	metaExpectedFingerprint        = "expected_fingerprint"
	metaAllowOverwrite             = "allow_overwrite"
	approvalAuditDenied            = "denied"
	approvalAuditError             = "error"
	controlChannelWeb              = "web"
	controlChannelCLI              = "cli"
	defaultFallbackAgent           = "assistant"
	actionSendDraftReply           = "send_draft_reply"
	actionConvertDraftToTask       = "convert_draft_to_task"
	actionHandoffTask              = "handoff_task"
	actionHandoffFix               = "handoff_fix"
	actionHandoff                  = "handoff"
	actionAppendFollowup           = "append_followup"
	actionFollowup                 = "followup"
	actionResolveByOwner           = "resolve_by_owner"
	asyncTaskSessionPrefix         = "async_task:"
	metaKeyOwnerDecisionNote       = "owner_decision_note"
	metaKeyDecisionGate            = "decision_gate"
	metaKeyDecisionDownstream      = "decision_downstream_intent"
	approvalOptionDecisionDispatch = "[放行建单排障]"
	approvalOptionDecisionIgnore   = "[忽略]"

	// DefaultActionConfirmTTL is the default 24-hour expiration window for signed `/act/{token}` links.
	DefaultActionConfirmTTL = 24 * time.Hour
)

type trustedControlPlaneKey struct{}

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload = store.ApprovalPayload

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

// RequestApproval creates a pending human-in-the-loop approval record and records an audit entry.
func (e *Engine) RequestApproval(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error) {
	ctx, reqID := logger.EnsureRequestID(ctx, "apr")
	if strings.TrimSpace(targetAgent) == "" {
		targetAgent = nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default)
	}
	effKind := nonEmpty(kind, defaultApprovalKind)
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

	action := strings.ToLower(strings.TrimSpace(act.Action))
	var targetStatus string
	switch action {
	case "approve", "approve_task", actionSendDraftReply, actionConvertDraftToTask,
		actionHandoffTask, actionHandoffFix, actionHandoff,
		actionAppendFollowup, actionFollowup:
		targetStatus = store.ApprovalApproved
	case "defer", "defer_task":
		targetStatus = store.ApprovalDeferred
	case "reject", "cancel", "cancel_task", "ignore_draft":
		targetStatus = store.ApprovalRejected
	case actionResolveByOwner, store.ApprovalResolvedByOwner:
		targetStatus = store.ApprovalResolvedByOwner
	default:
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported approval action %q", act.Action))
	}

	current, getErr := e.store.GetApproval(ctx, act.ApprovalID)
	if getErr != nil {
		return sdk.ActionOutcome{}, getErr
	}
	if targetStatus == store.ApprovalApproved && isDecisionIgnoreOption(act.SelectedOption) {
		targetStatus = store.ApprovalRejected
	}
	if current.Status == store.ApprovalUncertain {
		return sdk.ActionOutcome{}, errcode.ErrEffectUncertain.WithMsg(
			fmt.Sprintf("approval %s outcome is uncertain; reconcile outbox effect before acting", current.ID),
		)
	}
	if current.Status == store.ApprovalPending {
		if targetStatus == store.ApprovalApproved && action != actionConvertDraftToTask {
			if err := e.verifyApprovalExecutionAllowed(ctx, current, act.ActorID, start); err != nil {
				return sdk.ActionOutcome{}, err
			}
		}
		if err := e.verifyPendingApprovalFingerprint(ctx, current, act, start); err != nil {
			return sdk.ActionOutcome{}, err
		}
		var pendingPayload ApprovalPayload
		if decodeErr := json.Unmarshal([]byte(current.PayloadJSON), &pendingPayload); decodeErr != nil {
			return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
				fmt.Sprintf("approval %s carries corrupt payload json: %s", current.ID, logger.RedactSecrets(decodeErr.Error())),
			)
		}
		if strings.TrimSpace(act.SelectedOption) == "" && act.Metadata != nil {
			if mSel := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOption]); mSel != "" {
				act.SelectedOption = mSel
			} else if rawIdx := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOptionIndex]); rawIdx != "" {
				idx, idxErr := strconv.Atoi(rawIdx)
				if idxErr != nil || idx < 0 || idx >= len(pendingPayload.Options) {
					return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option_index %q is out of range", rawIdx))
				}
				act.SelectedOption = strings.TrimSpace(pendingPayload.Options[idx])
			}
		}
		if targetStatus == store.ApprovalApproved && strings.TrimSpace(act.SelectedOption) != "" {
			if _, ok := validateSelectedOption(act.SelectedOption, pendingPayload.Options); !ok {
				return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
			}
		}
		if strings.EqualFold(current.Kind, ApprovalKindKBPromote) && targetStatus == store.ApprovalApproved {
			promoter := e.getKBPromoter()
			if promoter == nil {
				return sdk.ActionOutcome{}, errcode.ErrConfigInvalid.WithMsg("knowledge engine is disabled or kb_promote handler is not configured")
			}
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
			promoteReq := e.buildKBPromoteRequest(current, pendingPayload, act.ActorID, act.SelectedOption, allowOverwrite)
			if verifyErr := promoter.VerifyDraft(ctx, promoteReq); verifyErr != nil {
				if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
					e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
				}
				return sdk.ActionOutcome{}, verifyErr
			}
		}
		if strings.EqualFold(current.Kind, ApprovalKindKBGraduate) && targetStatus == store.ApprovalApproved {
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
			gradReq := e.buildKBGraduateRequest(current, pendingPayload, act.ActorID, act.SelectedOption, allowOverwrite)
			if verifyErr := e.verifyKBGraduate(ctx, gradReq); verifyErr != nil {
				if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
					e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
				}
				return sdk.ActionOutcome{}, verifyErr
			}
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

	switch action {
	case actionSendDraftReply:
		return e.executeDraftReply(ctx, apr, payload, act, start)
	case actionConvertDraftToTask:
		return e.executeConvertDraftToTask(ctx, apr, payload, act, start)
	case actionAppendFollowup, actionFollowup:
		return e.executeApprovalFollowup(ctx, apr, payload, act, start)
	case actionHandoffTask, actionHandoffFix, actionHandoff:
		return e.executeDraftHandoff(ctx, apr, payload, act, start)
	case "ignore_draft":
		if payload.TaskID != "" || strings.TrimSpace(payload.Metadata["external_id"]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata["external_id"], "ignore_draft", act.ActorID)
		}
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

	case store.ApprovalResolvedByOwner:
		if payload.TaskID != "" || strings.TrimSpace(payload.Metadata["external_id"]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata["external_id"], store.ApprovalResolvedByOwner, act.ActorID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.resolve_by_owner", apr.ID, store.ApprovalResolvedByOwner, apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalResolvedByOwner,
			Title:      fmt.Sprintf("Resolved by Owner | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** (%s) marked `resolved_by_owner` by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, nil

	case store.ApprovalRejected:
		if strings.EqualFold(apr.Kind, ApprovalKindKBPromote) {
			draftID := nonEmpty(payload.Metadata[store.ApprovalMetaDraftID], payload.TaskID)
			if draftID != "" {
				if _, updErr := e.store.UpdateKBDraft(ctx, draftID, store.KBDraftStatusRejected, "", apr.ID, act.ActorID); updErr != nil {
					logger.Warn(ctx, "failed updating rejected kb draft status",
						zap.String("approval_id", apr.ID),
						zap.String("draft_id", draftID),
						zap.String("error", logger.RedactSecrets(updErr.Error())),
					)
				}
			}
		} else if payload.TaskID != "" || strings.TrimSpace(payload.Metadata["external_id"]) != "" {
			e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata["external_id"], "rejected", act.ActorID)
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
		if strings.EqualFold(apr.Kind, ApprovalKindKBPromote) {
			return e.executeKBPromote(ctx, apr, payload, act, start)
		}
		if strings.EqualFold(apr.Kind, ApprovalKindKBGraduate) {
			return e.executeKBGraduate(ctx, apr, payload, act, start)
		}
		if strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply) {
			if isHandoffOptionSelected(act, payload) {
				return e.executeDraftHandoff(ctx, apr, payload, act, start)
			}
			return e.executeDraftReply(ctx, apr, payload, act, start)
		}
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
	if act.Metadata == nil || act.Metadata[MetaTrustedControlPlane] != metaFlagTrue {
		return false
	}
	if strings.TrimSpace(act.ActorID) == "" {
		return false
	}
	return act.Channel == controlChannelWeb || act.Channel == controlChannelCLI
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
		recordedFP := strings.TrimSpace(payload.Metadata[MetaKeyMandateFingerprint])
		inCfg := false
		if e.cfg != nil {
			_, inCfg = lookupAgentConfigCaseInsensitive(e.cfg.Agents, apr.TargetAgent)
		}
		if recordedFP != "" || inCfg {
			if mRes, mErr := e.router.VerifyPreSendMandate(apr.TargetAgent, gs, recordedFP, false); mErr != nil {
				action := "approval.mandate_blocked"
				if errors.Is(mErr, errcode.ErrFingerprintMismatch) {
					action = "approval.fingerprint_mismatch"
				}
				e.recordAudit(ctx, actorID, action, apr.ID, approvalAuditDenied, logger.RedactSecrets(nonEmpty(mRes.Reason, mErr.Error())), time.Since(start).Milliseconds())
				return mErr
			}
		}
	}
	return nil
}

func (e *Engine) executeDraftReply(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	draftBody := strings.TrimSpace(nonEmpty(payload.DraftReply, payload.Prompt))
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
	if prefix := strings.TrimSpace(e.cfg.Identity.ReplyPrefix); prefix != "" && !strings.HasPrefix(finalText, prefix) {
		finalText = prefix + "\n" + finalText
	}

	ch := e.resolveChannelWithContext(ctx, nonEmpty(apr.Channel, act.Channel))
	if ch == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("no channel mounted to deliver draft reply")
	}

	isComment := payload.SourceKind == sdk.SourceKindDocComment ||
		payload.SourceKind == sdk.SourceKindCommentMention ||
		(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")

	var (
		crc          sdk.CommentReplyChannel
		targetThread string
	)
	if isComment {
		var ok bool
		crc, ok = ch.(sdk.CommentReplyChannel)
		if !ok {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("channel %q does not support comment replies", ch.Name()))
		}
	} else {
		targetThread = nonEmpty(payload.SourceChatID, apr.ThreadID)
		if strings.TrimSpace(targetThread) == "" {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("draft reply requires source_chat_id or thread_id")
		}
	}

	var (
		deliveryErr error
		outEffID    string
	)
	deliver := func(runCtx context.Context) error {
		if isComment {
			return crc.ReplyComment(runCtx, payload.FileToken, nonEmpty(payload.FileType, "docx"), payload.CommentID, finalText)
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
		var out EffectOutcome
		out, deliveryErr = e.outbox.RunWithOptions(ctx, "approval.send_draft_reply", idemKey, effPayload, EffectRunOptions{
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
	if payload.TaskID != "" || strings.TrimSpace(payload.Metadata["external_id"]) != "" {
		e.closeAndSyncExternalTask(ctx, payload.TaskID, payload.Metadata["external_id"], "draft_reply_sent", act.ActorID)
	}
	e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, "ok", auditSummary, time.Since(start).Milliseconds())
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
		followMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	followThread := nonEmpty(act.ActorID, apr.ThreadID)

	followApr, aprErr := e.RequestApproval(ctx, defaultApprovalKind, agent, task.Title, ApprovalPayload{
		TaskID:   task.ID,
		Prompt:   followPrompt,
		Metadata: followMeta,
	}, apr.Channel, followThread)
	if aprErr == nil {
		if confirmURL := e.MintActionConfirmURL(followApr); confirmURL != "" {
			followMeta[sdk.MetaKeyConfirmURL] = confirmURL
		}
		if ch := e.resolveChannel(nonEmpty(apr.Channel, act.Channel)); ch != nil {
			if ic, ok := ch.(sdk.InteractiveChannel); ok {
				if ref, sendErr := e.sendApprovalCardWithOutbox(ctx, ic, followThread, sdk.ApprovalCard{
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
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	var gateExec string
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
		gateExec = gs.ExecutorType
	}
	execName := e.resolveExecutorName(apr.TargetAgent, gateExec)
	if e.plugins == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}

	meta := cloneMap(payload.Metadata)
	delete(meta, MetaTrustedControlPlane)
	meta[sdk.MetaKeyApprovalID] = apr.ID
	meta["approved_by"] = act.ActorID
	meta["request_id"] = logger.RequestIDFromContext(ctx)
	if payload.TaskID != "" {
		meta["task_id"] = payload.TaskID
	}
	if apr.Subject != "" {
		meta["title"] = apr.Subject
	}
	if sel, ok := validateSelectedOption(act.SelectedOption, payload.Options); ok && sel != "" {
		meta[sdk.MetaKeySelectedOption] = sel
	} else if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
	}

	untrusted := nonEmpty(payload.Prompt, apr.Subject)
	if payload.Metadata[metaKeyDecisionGate] == metaFlagTrue {
		meta["approved_by_owner"] = metaFlagTrue
		meta["decision_approved"] = metaFlagTrue
		if meta["intent"] == "" || meta["intent"] == IntentDecision {
			meta["intent"] = nonEmpty(payload.Metadata[metaKeyDecisionDownstream], IntentTriage)
		}
		if ownerNote := strings.TrimSpace(nonEmpty(act.Metadata[metaKeyOwnerDecisionNote], nonEmpty(act.EditedDraftReply, act.Metadata["context_value"]))); ownerNote != "" {
			meta[metaKeyOwnerDecisionNote] = ownerNote
			if untrusted != "" {
				untrusted = untrusted + "\n\n[Owner Decision Note]\n" + ownerNote
			} else {
				untrusted = ownerNote
			}
		}
	}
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
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, err
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "blocked by hook after approval")
			_ = e.store.ReopenApproval(ctx, apr.ID)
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
	canonicalAgent, agentCfg := e.lookupAgentConfig(apr.TargetAgent)
	sysPrompt := e.cfg.ReadAgentSoul(canonicalAgent)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if add := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); add != "" {
			if sysPrompt != "" {
				sysPrompt += "\n\n---\n\n" + add
			} else {
				sysPrompt = add
			}
		}
	}

	resolvedCWD, releaseWT, wtErr := e.prepareAgentIsolatedWorktree(ctx, apr.TargetAgent, agentCfg, apr.Subject, apr.Channel, meta["request_id"], meta)
	if wtErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, "approval.worktree", apr.ID, approvalAuditError, logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, wtErr
	}
	defer releaseWT()

	meta = applyOrchestratorTargetMeta(meta, agentCfg.OrchestratorTarget)
	dispReq := sdk.DispatchRequest{
		RequestID:        meta["request_id"],
		AgentName:        apr.TargetAgent,
		Channel:          apr.Channel,
		ThreadID:         apr.ThreadID,
		CWD:              resolvedCWD,
		Model:            agentCfg.Model,
		ToolsAllowlist:   agentCfg.Tools,
		SystemPrompt:     sysPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   prompt.Render(e.cfg.Executor.RenderMode),
		RenderMode:       e.cfg.Executor.RenderMode,
		Metadata:         meta,
	}

	var dispRes sdk.DispatchResult
	if e.outbox != nil {
		effKind := "approval." + nonEmpty(apr.Kind, defaultApprovalKind)
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"kind":                apr.Kind,
			"target_agent":        apr.TargetAgent,
			"executor":            execImpl.Name(),
			"target_fingerprint":  apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, effKind, idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := e.executeWithSubprocessBudget(runCtx, execImpl, dispReq, true)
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
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached {
			if out.ResultJSON != "" {
				if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &dispRes); decodeErr != nil {
					_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
					return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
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
	} else {
		var execErr error
		dispRes, execErr = e.executeWithSubprocessBudget(ctx, execImpl, dispReq, true)
		if execErr != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(execErr.Error())).Wrap(execErr)
		}
		e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)
	}

	if dispRes.AsyncPending {
		taskEv := sdk.Event{
			RequestID: meta["request_id"],
			Channel:   apr.Channel,
			ActorID:   act.ActorID,
			ThreadID:  nonEmpty(payload.SourceChatID, apr.ThreadID),
			Text:      nonEmpty(payload.OriginalText, apr.Subject),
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
	}, nil
}

func (e *Engine) verifyPendingApprovalFingerprint(ctx context.Context, current store.Approval, act sdk.ActionEvent, start time.Time) error {
	storedFP := strings.TrimSpace(current.TargetFingerprint)
	if storedFP == "" {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, "missing stored target_fingerprint", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint is missing", current.ID))
	}
	var storedPayload ApprovalPayload
	if err := json.Unmarshal([]byte(current.PayloadJSON), &storedPayload); err != nil {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, "invalid stored payload_json", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s payload could not be verified", current.ID))
	}
	recomputed := ComputeTargetFingerprint(current.Kind, current.TargetAgent, storedPayload)
	if !constantTimeEqualHex(storedFP, recomputed) {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
			fmt.Sprintf("stored=%s recomputed=%s", storedFP, recomputed), time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
	}
	if act.Metadata != nil {
		if expectedFP := strings.TrimSpace(act.Metadata[metaExpectedFingerprint]); expectedFP != "" && !constantTimeEqualHex(expectedFP, storedFP) {
			e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
				fmt.Sprintf("expected=%s actual=%s", expectedFP, storedFP), time.Since(start).Milliseconds())
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
		}
	}
	return nil
}

var reKernelPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

// TrackerProvider is an optional interface implemented by PluginResolver to expose mounted Trackers.
type TrackerProvider interface {
	Trackers() []sdk.Tracker
}

// FollowupTaskInput specifies parameters for appending follow-up context to an externally orchestrated task.
type FollowupTaskInput struct {
	TaskID     string
	ExternalID string
	Executor   string
	AgentName  string
	Channel    string
	ThreadID   string
	ActorID    string
	Content    string
	Wake       bool
	Metadata   map[string]string
}

// ExternalHandoffInput specifies parameters for handing off an externally orchestrated task to another agent.
type ExternalHandoffInput struct {
	TaskID     string
	ExternalID string
	Executor   string
	FromAgent  string
	ToAgent    string
	Role       string
	Summary    string
	ActorID    string
	Wake       bool
	Metadata   map[string]string
}

type asyncDispatchContext struct {
	TaskID          string            `json:"task_id,omitempty"`
	ExternalID      string            `json:"external_id,omitempty"`
	Executor        string            `json:"executor,omitempty"`
	AgentName       string            `json:"agent_name,omitempty"`
	Channel         string            `json:"channel,omitempty"`
	ThreadID        string            `json:"thread_id,omitempty"`
	ActorID         string            `json:"actor_id,omitempty"`
	SourceKind      string            `json:"source_kind,omitempty"`
	SourceChatID    string            `json:"source_chat_id,omitempty"`
	SourceMessageID string            `json:"source_message_id,omitempty"`
	SourceURL       string            `json:"source_url,omitempty"`
	OriginalText    string            `json:"original_text,omitempty"`
	HandoffTarget   string            `json:"handoff_target,omitempty"`
	RequestID       string            `json:"request_id,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

func asyncSessionKey(taskID string) string {
	return asyncTaskSessionPrefix + strings.TrimSpace(taskID)
}

func (e *Engine) persistAsyncDispatchTask(
	ctx context.Context,
	ev sdk.Event,
	agentName string,
	dispRes sdk.DispatchResult,
	meta map[string]string,
) (store.Task, error) {
	if e == nil || e.store == nil {
		return store.Task{}, nil
	}
	extID := strings.TrimSpace(dispRes.ExternalID)
	taskID := strings.TrimSpace(nonEmpty(meta["task_id"], dispRes.Metadata["task_id"]))
	sourceRef := strings.TrimSpace(nonEmpty(meta["source_ref"], meta["record_id"]))
	effAgent := strings.TrimSpace(nonEmpty(agentName, dispRes.AgentName))

	var (
		task store.Task
		err  error
	)
	if taskID != "" {
		task, err = e.store.UpdateTask(ctx, taskID, store.TaskPatch{
			AgentName:  effAgent,
			Status:     TaskStatusDispatched,
			ExternalID: extID,
			SourceRef:  sourceRef,
		})
		if err != nil && !errors.Is(err, errcode.ErrTaskNotFound) {
			return store.Task{}, err
		}
		if errors.Is(err, errcode.ErrTaskNotFound) {
			task = store.Task{}
		}
	}
	if task.ID == "" && extID != "" {
		if existing, found := e.lookupAsyncTask(ctx, "", extID); found {
			task, err = e.store.UpdateTask(ctx, existing.ID, store.TaskPatch{
				AgentName:  effAgent,
				Status:     TaskStatusDispatched,
				ExternalID: extID,
				SourceRef:  sourceRef,
			})
			if err != nil {
				return store.Task{}, err
			}
		}
	}
	if task.ID == "" {
		title := truncateRunes(nonEmpty(meta["title"], nonEmpty(ev.Text, extID)), 120)
		if title == "" {
			title = fmt.Sprintf("Async task (%s)", nonEmpty(effAgent, "agent"))
		}
		task, err = e.store.CreateTask(ctx, title, effAgent, TaskStatusDispatched, ev.Channel, extID, ev.RequestID)
		if err != nil {
			return store.Task{}, err
		}
		if sourceRef != "" {
			if patched, pErr := e.store.UpdateTask(ctx, task.ID, store.TaskPatch{SourceRef: sourceRef}); pErr == nil {
				task = patched
			}
		}
	}

	_, sourceKind := isRadarInterceptSource(ev)
	if sourceKind == "" && meta != nil {
		sourceKind = strings.TrimSpace(meta["source_kind"])
	}
	mergedMeta := cloneMap(meta)
	delete(mergedMeta, MetaTrustedControlPlane)
	for k, v := range dispRes.Metadata {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(k) != MetaTrustedControlPlane {
			mergedMeta[k] = v
		}
	}
	mergedMeta["task_id"] = task.ID
	if extID != "" {
		mergedMeta["external_id"] = extID
	}

	asyncCtx := asyncDispatchContext{
		TaskID:          task.ID,
		ExternalID:      nonEmpty(extID, task.ExternalID),
		Executor:        strings.TrimSpace(nonEmpty(dispRes.Executor, meta["executor"])),
		AgentName:       effAgent,
		Channel:         strings.TrimSpace(nonEmpty(ev.Channel, task.Channel)),
		ThreadID:        strings.TrimSpace(nonEmpty(meta["source_chat_id"], ev.ThreadID)),
		ActorID:         strings.TrimSpace(ev.ActorID),
		SourceKind:      sourceKind,
		SourceChatID:    strings.TrimSpace(nonEmpty(meta["source_chat_id"], ev.ThreadID)),
		SourceMessageID: strings.TrimSpace(nonEmpty(meta[sdk.MetaKeyMessageID], meta[sdk.MetaKeyReplyTo])),
		SourceURL:       strings.TrimSpace(meta[sdk.MetaKeySourceURL]),
		OriginalText:    ev.Text,
		HandoffTarget:   strings.TrimSpace(nonEmpty(dispRes.Metadata["handoff_target"], meta["handoff_target"])),
		RequestID:       ev.RequestID,
		Metadata:        mergedMeta,
	}
	e.saveAsyncDispatchContext(ctx, asyncCtx)
	return task, nil
}

func (e *Engine) saveAsyncDispatchContext(ctx context.Context, ac asyncDispatchContext) {
	if e == nil || e.store == nil || strings.TrimSpace(ac.TaskID) == "" {
		return
	}
	raw, err := json.Marshal(ac)
	if err != nil {
		return
	}
	if upErr := e.store.UpsertSession(ctx, store.AgentSession{
		SessionKey: asyncSessionKey(ac.TaskID),
		Executor:   ac.Executor,
		AgentName:  ac.AgentName,
		SessionID:  ac.ExternalID,
		CWD:        string(raw),
	}); upErr != nil {
		logger.Warn(ctx, "failed persisting async dispatch context",
			zap.String("task_id", ac.TaskID),
			zap.String("error", logger.RedactSecrets(upErr.Error())),
		)
	}
}

func (e *Engine) loadAsyncDispatchContext(ctx context.Context, taskID string) (asyncDispatchContext, bool) {
	if e == nil || e.store == nil || strings.TrimSpace(taskID) == "" {
		return asyncDispatchContext{}, false
	}
	sess, ok, err := e.store.GetSession(ctx, asyncSessionKey(taskID))
	if err != nil || !ok {
		return asyncDispatchContext{}, false
	}
	var ac asyncDispatchContext
	if strings.TrimSpace(sess.CWD) != "" {
		if jErr := json.Unmarshal([]byte(sess.CWD), &ac); jErr != nil {
			return asyncDispatchContext{
				TaskID:     taskID,
				ExternalID: sess.SessionID,
				Executor:   sess.Executor,
				AgentName:  sess.AgentName,
			}, true
		}
	}
	if ac.TaskID == "" {
		ac.TaskID = taskID
	}
	if ac.ExternalID == "" {
		ac.ExternalID = sess.SessionID
	}
	if ac.Executor == "" {
		ac.Executor = sess.Executor
	}
	if ac.AgentName == "" {
		ac.AgentName = sess.AgentName
	}
	return ac, true
}

func (e *Engine) lookupAsyncTask(ctx context.Context, taskID, externalID string) (store.Task, bool) {
	if e == nil || e.store == nil {
		return store.Task{}, false
	}
	if tid := strings.TrimSpace(taskID); tid != "" {
		if t, err := e.store.GetTask(ctx, tid); err == nil {
			return t, true
		}
	}
	ext := strings.TrimSpace(externalID)
	if ext == "" {
		return store.Task{}, false
	}
	if dispatched, err := e.store.ListTasksByStatus(ctx, TaskStatusDispatched, 200); err == nil {
		for _, t := range dispatched {
			if strings.TrimSpace(t.ExternalID) == ext {
				return t, true
			}
		}
	}
	if recent, err := e.store.ListTasks(ctx, 200); err == nil {
		for _, t := range recent {
			if strings.TrimSpace(t.ExternalID) == ext {
				return t, true
			}
		}
	}
	return store.Task{}, false
}

const taskStatusDone = "done"

func isTerminalTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusClosed, store.TaskStatusMerged, store.ScheduledActionStatusCancelled, "canceled", taskStatusDone, store.ScheduledActionStatusFailed:
		return true
	default:
		return false
	}
}

// findActiveThreadExternalTask locates the newest non-terminal external task bound to (channel, threadID),
// preferring same-agent tasks when agentName is specified so multi-agent groups do not cross-attach followups.
func (e *Engine) findActiveThreadExternalTask(ctx context.Context, channel, threadID, agentName string) (store.Task, asyncDispatchContext, bool) {
	if e == nil || e.store == nil {
		return store.Task{}, asyncDispatchContext{}, false
	}
	ch := strings.TrimSpace(channel)
	tid := strings.TrimSpace(threadID)
	if ch == "" || tid == "" {
		return store.Task{}, asyncDispatchContext{}, false
	}
	tasks, err := e.store.ListTasks(ctx, 100)
	if err != nil || len(tasks) == 0 {
		return store.Task{}, asyncDispatchContext{}, false
	}
	wantAgent := strings.TrimSpace(agentName)
	for _, t := range tasks {
		if isTerminalTaskStatus(t.Status) || strings.TrimSpace(t.ExternalID) == "" {
			continue
		}
		if wantAgent != "" && strings.TrimSpace(t.AgentName) != "" && !strings.EqualFold(strings.TrimSpace(t.AgentName), wantAgent) {
			continue
		}
		ac, ok := e.loadAsyncDispatchContext(ctx, t.ID)
		if !ok {
			continue
		}
		taskCh := strings.TrimSpace(nonEmpty(ac.Channel, t.Channel))
		taskThread := strings.TrimSpace(nonEmpty(ac.ThreadID, ac.SourceChatID))
		if strings.EqualFold(taskCh, ch) && taskThread == tid {
			return t, ac, true
		}
	}
	return store.Task{}, asyncDispatchContext{}, false
}

// IngestTrackerRecord ingests a structured WatchableTracker completion record directly into
// the kernel approval pipeline, emitting an owner DM draft_reply approval card.
func (e *Engine) IngestTrackerRecord(ctx context.Context, trackerName string, rec sdk.TrackerRecord) (HandleResult, error) {
	start := time.Now()
	ctx, reqID := logger.EnsureRequestID(ctx, "trp")
	raw, _ := json.Marshal(rec)
	ev := sdk.Event{
		ID:               fmt.Sprintf("tracker_report:%s:%s:%s", trackerName, nonEmpty(rec.RecordID, nonEmpty(rec.ExternalID, rec.TaskID)), rec.Hash),
		RequestID:        reqID,
		Channel:          trackerName,
		ActorID:          "tracker_watcher",
		Kind:             sdk.EventKindTrackerReport,
		Text:             rec.Title,
		UntrustedPayload: string(raw),
		Metadata: map[string]string{
			"tracker_name": trackerName,
			"record_id":    rec.RecordID,
			"task_id":      rec.TaskID,
			"external_id":  rec.ExternalID,
			"status":       rec.Status,
		},
		Timestamp: time.Now().UTC(),
	}
	return e.ingestTrackerReport(ctx, trackerName, rec, ev, start)
}

func (e *Engine) handleTrackerReportEvent(ctx context.Context, ev sdk.Event, start time.Time) (HandleResult, error) {
	var rec sdk.TrackerRecord
	if raw := strings.TrimSpace(ev.UntrustedPayload); raw != "" {
		_ = json.Unmarshal([]byte(raw), &rec)
	}
	if rec.RecordID == "" && ev.Metadata != nil {
		rec.RecordID = ev.Metadata["record_id"]
	}
	if rec.TaskID == "" && ev.Metadata != nil {
		rec.TaskID = ev.Metadata["task_id"]
	}
	if rec.ExternalID == "" && ev.Metadata != nil {
		rec.ExternalID = ev.Metadata["external_id"]
	}
	if rec.Title == "" {
		rec.Title = ev.Text
	}
	if rec.URL == "" && ev.Metadata != nil {
		rec.URL = ev.Metadata[sdk.MetaKeySourceURL]
	}
	if rec.Report == nil {
		rec.Report = &sdk.TrackerCompletionReport{
			Summary:       ev.Text,
			DraftReply:    ev.Text,
			AgentName:     ev.Metadata["agent_name"],
			HandoffTarget: ev.Metadata["handoff_target"],
			ArtifactURL:   rec.URL,
		}
	}
	trackerName := ev.Channel
	if ev.Metadata != nil {
		trackerName = nonEmpty(ev.Metadata["tracker_name"], ev.Channel)
	}
	return e.ingestTrackerReport(ctx, trackerName, rec, ev, start)
}

func (e *Engine) ingestTrackerReport(
	ctx context.Context,
	trackerName string,
	rec sdk.TrackerRecord,
	ev sdk.Event,
	start time.Time,
) (HandleResult, error) {
	if e == nil || e.store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("store is required to ingest tracker completion reports")
	}
	report := rec.Report
	if report == nil {
		report = &sdk.TrackerCompletionReport{
			Summary:     nonEmpty(ev.Text, rec.Title),
			DraftReply:  nonEmpty(ev.Text, rec.Title),
			ArtifactURL: rec.URL,
		}
	}

	taskID := strings.TrimSpace(nonEmpty(rec.TaskID, ev.Metadata["task_id"]))
	externalID := strings.TrimSpace(nonEmpty(rec.ExternalID, ev.Metadata["external_id"]))
	task, hasTask := e.lookupAsyncTask(ctx, taskID, externalID)
	var asyncCtx asyncDispatchContext
	if hasTask {
		taskID = task.ID
		externalID = nonEmpty(externalID, task.ExternalID)
		asyncCtx, _ = e.loadAsyncDispatchContext(ctx, task.ID)
	}

	targetChannel := strings.TrimSpace(nonEmpty(asyncCtx.Channel, nonEmpty(task.Channel, ev.Metadata["source_channel"])))
	if targetChannel == "" {
		targetChannel = strings.TrimSpace(ev.Channel)
	}
	// Prefer canonical local XTwin agent keys over external tracker display names / UUIDs.
	agentName := ""
	agentCandidates := []string{
		asyncCtx.AgentName,
		task.AgentName,
		ev.Metadata["agent_name"],
		report.AgentName,
	}
	for _, cand := range agentCandidates {
		trimmed := strings.TrimSpace(cand)
		if trimmed == "" {
			continue
		}
		if e.router != nil {
			if canonical, _, ok := e.router.ResolveAgentAlias(trimmed); ok {
				agentName = canonical
				break
			}
		} else if e.cfg != nil {
			if canonical, _, ok := lookupAgentConfigNamedCaseInsensitive(e.cfg.Agents, trimmed); ok {
				agentName = canonical
				break
			}
		}
	}
	if agentName == "" {
		defaultAgent := defaultFallbackAgent
		if e.cfg != nil {
			defaultAgent = nonEmpty(e.cfg.Roles.Default, defaultFallbackAgent)
		}
		agentName = strings.TrimSpace(nonEmpty(asyncCtx.AgentName, nonEmpty(task.AgentName, nonEmpty(ev.Metadata["agent_name"], nonEmpty(report.AgentName, defaultAgent)))))
	}

	dmThread := e.resolveOwnerDMThread(ctx, targetChannel)
	draftReply := strings.TrimSpace(nonEmpty(report.DraftReply, nonEmpty(report.Summary, nonEmpty(ev.Text, rec.Title))))
	subject := truncateRunes(nonEmpty(rec.Title, nonEmpty(task.Title, nonEmpty(asyncCtx.OriginalText, fmt.Sprintf("Task %s completed", nonEmpty(taskID, externalID))))), 120)

	options := make([]string, 0, len(report.Options))
	for _, opt := range report.Options {
		if clean := strings.TrimSpace(opt); clean != "" {
			options = append(options, clean)
		}
	}
	if len(options) == 0 && (externalID != "" || taskID != "" || strings.TrimSpace(report.HandoffTarget) != "") {
		options = []string{sdk.ApprovalOptionSendReply, sdk.ApprovalOptionHandoffFix}
	}

	payloadMeta := cloneMap(asyncCtx.Metadata)
	delete(payloadMeta, MetaTrustedControlPlane)
	if taskID != "" {
		payloadMeta["task_id"] = taskID
	}
	if externalID != "" {
		payloadMeta["external_id"] = externalID
	}
	if asyncCtx.Executor != "" {
		payloadMeta["executor"] = asyncCtx.Executor
	}
	if strings.TrimSpace(trackerName) != "" {
		payloadMeta["tracker_name"] = strings.TrimSpace(trackerName)
	}
	if ht := strings.TrimSpace(nonEmpty(report.HandoffTarget, asyncCtx.HandoffTarget)); ht != "" {
		payloadMeta["handoff_target"] = ht
	}
	if trackerAgent := strings.TrimSpace(report.AgentName); trackerAgent != "" && !strings.EqualFold(trackerAgent, agentName) {
		payloadMeta["tracker_agent_name"] = trackerAgent
	}
	if targetChannel != "" {
		payloadMeta["source_channel"] = targetChannel
	}
	sourceChatID := strings.TrimSpace(nonEmpty(asyncCtx.SourceChatID, nonEmpty(asyncCtx.ThreadID, ev.Metadata["source_chat_id"])))
	if sourceChatID != "" {
		payloadMeta["source_chat_id"] = sourceChatID
	}

	payload := ApprovalPayload{
		TaskID:          taskID,
		SourceKind:      nonEmpty(asyncCtx.SourceKind, sdk.SourceKindIMGroup),
		SourceChatID:    sourceChatID,
		SourceMessageID: strings.TrimSpace(nonEmpty(asyncCtx.SourceMessageID, ev.Metadata["source_message_id"])),
		SourceURL:       strings.TrimSpace(nonEmpty(report.ArtifactURL, nonEmpty(rec.URL, nonEmpty(asyncCtx.SourceURL, ev.Metadata[sdk.MetaKeySourceURL])))),
		OriginalText:    nonEmpty(asyncCtx.OriginalText, rec.Title),
		DraftReply:      draftReply,
		Options:         options,
		Metadata:        payloadMeta,
	}

	apr, err := e.RequestApproval(ctx, store.ApprovalKindDraftReply, agentName, subject, payload, targetChannel, dmThread)
	if err != nil {
		return HandleResult{}, err
	}
	e.deliverRadarDraftCard(ctx, &apr, payload, dmThread)

	if hasTask && task.ID != "" {
		if updErr := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskStatusPending, "", 0, "", ""); updErr != nil {
			logger.Warn(ctx, "failed updating async task status to pending_approval",
				zap.String("task_id", task.ID),
				zap.String("error", logger.RedactSecrets(updErr.Error())),
			)
		}
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		nonEmpty(ev.ActorID, "tracker_watcher"),
		"tracker.completion_report",
		apr.ID,
		metricStatusPendingApproval,
		fmt.Sprintf("ingested completion report external_id=%s task_id=%s -> dm=%s", nonEmpty(externalID, "-"), nonEmpty(taskID, "-"), nonEmpty(dmThread, "-")),
		durationMS,
	)
	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              metricStatusPendingApproval,
		Reply:               "",
		SuppressSourceReply: true,
		Approval:            &apr,
		DurationMS:          durationMS,
	}, nil
}

// AppendTaskFollowup appends fenced follow-up context to an externally orchestrated task via sdk.SessionOrchestrator.
func (e *Engine) AppendTaskFollowup(ctx context.Context, in FollowupTaskInput) (sdk.FollowupResult, error) {
	if e == nil {
		return sdk.FollowupResult{}, errcode.ErrInternal.WithMsg("engine is nil")
	}
	ctx, reqID := logger.EnsureRequestID(ctx, "flw")
	ctx = e.withSubprocessContext(ctx, true)

	task, hasTask := e.lookupAsyncTask(ctx, in.TaskID, in.ExternalID)
	var asyncCtx asyncDispatchContext
	if hasTask {
		asyncCtx, _ = e.loadAsyncDispatchContext(ctx, task.ID)
	}
	taskID := strings.TrimSpace(nonEmpty(in.TaskID, task.ID))
	externalID := strings.TrimSpace(nonEmpty(in.ExternalID, nonEmpty(task.ExternalID, asyncCtx.ExternalID)))
	if externalID == "" {
		return sdk.FollowupResult{}, errcode.ErrParamMissing.WithMsg("external_id is required to append follow-up to external session")
	}
	agentName := strings.TrimSpace(nonEmpty(in.AgentName, nonEmpty(asyncCtx.AgentName, task.AgentName)))
	if agentName == "" && e.cfg != nil {
		agentName = e.cfg.Roles.Default
	}
	channel := strings.TrimSpace(nonEmpty(in.Channel, nonEmpty(asyncCtx.Channel, task.Channel)))
	threadID := strings.TrimSpace(nonEmpty(in.ThreadID, asyncCtx.ThreadID))

	orch, _, err := e.resolveOrchestrator(ctx, nonEmpty(in.Executor, asyncCtx.Executor), agentName)
	if err != nil {
		return sdk.FollowupResult{}, err
	}

	renderMode := ""
	if e.cfg != nil {
		renderMode = e.cfg.Executor.RenderMode
	}
	meta := cloneMap(in.Metadata)
	delete(meta, MetaTrustedControlPlane)
	meta["request_id"] = reqID
	if taskID != "" {
		meta["task_id"] = taskID
	}
	meta["external_id"] = externalID
	fenced := PromptPayload{
		SourceLabel:      nonEmpty(channel, "followup"),
		UntrustedContent: in.Content,
		Instruction:      fmt.Sprintf("Follow-up context for active external task %s.", nonEmpty(taskID, externalID)),
		Meta:             meta,
	}.Render(renderMode)

	res, err := orch.AppendFollowup(sdk.WithAgentName(ctx, agentName), sdk.FollowupRequest{
		RequestID:  reqID,
		TaskID:     taskID,
		ExternalID: externalID,
		AgentName:  agentName,
		Channel:    channel,
		ThreadID:   threadID,
		Content:    fenced,
		Wake:       in.Wake,
		Metadata:   meta,
	})
	if err != nil {
		e.recordAudit(ctx, nonEmpty(in.ActorID, "system"), "task.followup", nonEmpty(taskID, externalID), "error", logger.RedactSecrets(err.Error()), 0)
		return sdk.FollowupResult{}, err
	}
	if in.Wake && hasTask && task.ID != "" && e.store != nil {
		_ = e.store.UpdateTaskStatus(ctx, task.ID, TaskStatusDispatched, "", 0, "", "")
	}
	e.recordAudit(ctx, nonEmpty(in.ActorID, "system"), "task.followup", nonEmpty(taskID, externalID), "ok", fmt.Sprintf("external_id=%s wake=%v", externalID, in.Wake), res.DurationMS)
	return res, nil
}

// HandoffExternalTask delegates an externally orchestrated task to another specialist agent via sdk.SessionOrchestrator.
func (e *Engine) HandoffExternalTask(ctx context.Context, in ExternalHandoffInput) (sdk.HandoffResult, error) {
	if e == nil {
		return sdk.HandoffResult{}, errcode.ErrInternal.WithMsg("engine is nil")
	}
	ctx, reqID := logger.EnsureRequestID(ctx, "ehf")
	ctx = e.withSubprocessContext(ctx, true)

	task, hasTask := e.lookupAsyncTask(ctx, in.TaskID, in.ExternalID)
	var asyncCtx asyncDispatchContext
	if hasTask {
		asyncCtx, _ = e.loadAsyncDispatchContext(ctx, task.ID)
	}
	taskID := strings.TrimSpace(nonEmpty(in.TaskID, task.ID))
	externalID := strings.TrimSpace(nonEmpty(in.ExternalID, nonEmpty(task.ExternalID, asyncCtx.ExternalID)))
	if externalID == "" {
		return sdk.HandoffResult{}, errcode.ErrParamMissing.WithMsg("external_id is required to hand off external task")
	}
	fromAgent := strings.TrimSpace(nonEmpty(in.FromAgent, nonEmpty(asyncCtx.AgentName, task.AgentName)))
	toAgent := strings.TrimSpace(nonEmpty(in.ToAgent, nonEmpty(in.Metadata["handoff_target"], asyncCtx.HandoffTarget)))
	if toAgent == "" && e.cfg != nil {
		toAgent = nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default)
	}
	if toAgent == "" {
		return sdk.HandoffResult{}, errcode.ErrParamMissing.WithMsg("to_agent is required to hand off external task")
	}

	orch, execName, err := e.resolveOrchestrator(ctx, nonEmpty(in.Executor, asyncCtx.Executor), fromAgent)
	if err != nil {
		return sdk.HandoffResult{}, err
	}

	meta := cloneMap(in.Metadata)
	delete(meta, MetaTrustedControlPlane)
	meta["request_id"] = reqID
	if taskID != "" {
		meta["task_id"] = taskID
	}
	meta["external_id"] = externalID

	res, err := orch.HandoffTask(sdk.WithAgentName(ctx, fromAgent), sdk.HandoffRequest{
		RequestID:  reqID,
		TaskID:     taskID,
		ExternalID: externalID,
		FromAgent:  fromAgent,
		ToAgent:    toAgent,
		Role:       strings.TrimSpace(in.Role),
		Summary:    strings.TrimSpace(in.Summary),
		Wake:       in.Wake,
		Metadata:   meta,
	})
	if err != nil {
		e.recordAudit(ctx, nonEmpty(in.ActorID, "system"), "task.external_handoff", nonEmpty(taskID, externalID), "error", logger.RedactSecrets(err.Error()), 0)
		return sdk.HandoffResult{}, err
	}

	finalToAgent := nonEmpty(strings.TrimSpace(res.ToAgent), toAgent)
	if hasTask && task.ID != "" && e.store != nil {
		if _, updErr := e.store.UpdateTask(ctx, task.ID, store.TaskPatch{
			AgentName:  finalToAgent,
			Status:     TaskStatusDispatched,
			ExternalID: nonEmpty(strings.TrimSpace(res.ExternalID), externalID),
		}); updErr != nil {
			logger.Warn(ctx, "failed updating local task after external handoff",
				zap.String("task_id", task.ID),
				zap.String("error", logger.RedactSecrets(updErr.Error())),
			)
		}
		if asyncCtx.TaskID == "" {
			asyncCtx.TaskID = task.ID
		}
		asyncCtx.AgentName = finalToAgent
		asyncCtx.Executor = nonEmpty(asyncCtx.Executor, execName)
		asyncCtx.ExternalID = nonEmpty(strings.TrimSpace(res.ExternalID), externalID)
		e.saveAsyncDispatchContext(ctx, asyncCtx)
	}

	e.recordAudit(
		ctx,
		nonEmpty(in.ActorID, "system"),
		"task.external_handoff",
		nonEmpty(taskID, externalID),
		"ok",
		fmt.Sprintf("from=%s to=%s external_id=%s", nonEmpty(fromAgent, "-"), finalToAgent, externalID),
		res.DurationMS,
	)
	return res, nil
}

// ResolveTaskByOwner silently closes a locally and externally tracked task (e.g. when the owner
// replied directly in group), transitioning any linked pending approvals to resolved_by_owner
// and notifying mounted Trackers with `"no_wake": true`.
func (e *Engine) ResolveTaskByOwner(ctx context.Context, taskID, actorID, reason string) error {
	if e == nil || e.store == nil {
		return nil
	}
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return errcode.ErrParamMissing.WithMsg("task_id is required")
	}
	task, err := e.store.GetTask(ctx, tid)
	if err != nil {
		return err
	}
	effReason := nonEmpty(strings.TrimSpace(reason), store.ApprovalResolvedByOwner)
	if updErr := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskStatusClosed, "", 0, "", ""); updErr != nil {
		return updErr
	}
	if pending, listErr := e.store.ListApprovals(ctx, store.ApprovalPending, 100); listErr == nil {
		for _, apr := range pending {
			var p ApprovalPayload
			if json.Unmarshal([]byte(apr.PayloadJSON), &p) != nil || strings.TrimSpace(p.TaskID) != task.ID {
				continue
			}
			if updated, ok, trErr := e.store.TransitionApproval(ctx, apr.ID, store.ApprovalResolvedByOwner, actorID); trErr == nil && ok {
				ch := e.resolveChannelWithContext(ctx, updated.Channel)
				NotifyAutoResolvedCard(ctx, ch, updated, actorID)
			}
		}
	}
	e.syncTrackersSilentClose(ctx, task.ID, task.ExternalID, effReason, actorID)
	e.recordAudit(ctx, nonEmpty(actorID, "owner"), "task.resolved_by_owner", task.ID, store.ApprovalResolvedByOwner, fmt.Sprintf("external_id=%s reason=%s", nonEmpty(task.ExternalID, "-"), effReason), 0)
	return nil
}

func (e *Engine) resolveOrchestrator(ctx context.Context, preferredExec, agentName string) (sdk.SessionOrchestrator, string, error) {
	if e.plugins == nil {
		return nil, "", errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	execName := strings.ToLower(strings.TrimSpace(preferredExec))
	if execName == "" {
		var gateExec string
		if e.store != nil {
			if gs, err := e.store.GetGateState(ctx); err == nil {
				gateExec = gs.ExecutorType
			}
		}
		execName = e.resolveExecutorName(agentName, gateExec)
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		return nil, "", errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}
	orch, ok := execImpl.(sdk.SessionOrchestrator)
	if !ok {
		return nil, "", errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("executor %q does not implement SessionOrchestrator", execName))
	}
	return orch, execName, nil
}

func (e *Engine) resolveTrackers() []sdk.Tracker {
	if e == nil || e.plugins == nil {
		return nil
	}
	if tp, ok := e.plugins.(TrackerProvider); ok && tp != nil {
		return tp.Trackers()
	}
	return nil
}

func (e *Engine) closeAndSyncExternalTask(ctx context.Context, taskID, externalID, reason, actorID string) {
	tid := strings.TrimSpace(taskID)
	extID := strings.TrimSpace(externalID)
	if e.store != nil {
		if tid == "" && extID != "" {
			if t, ok := e.lookupAsyncTask(ctx, "", extID); ok {
				tid = t.ID
			}
		}
		if tid != "" {
			_ = e.store.UpdateTaskStatus(ctx, tid, store.TaskStatusClosed, "", 0, "", "")
		}
	}
	e.syncTrackersSilentClose(ctx, tid, extID, reason, actorID)
}

func (e *Engine) syncTrackersSilentClose(ctx context.Context, taskID, externalID, reason, actorID string) {
	tid := strings.TrimSpace(taskID)
	extID := strings.TrimSpace(externalID)
	var sourceRef string
	if e.store != nil && (tid != "" || extID != "") {
		if t, ok := e.lookupAsyncTask(ctx, tid, extID); ok {
			tid = nonEmpty(tid, t.ID)
			extID = nonEmpty(extID, t.ExternalID)
			sourceRef = strings.TrimSpace(t.SourceRef)
		}
	}
	if extID == "" && sourceRef == "" {
		return
	}
	trackers := e.resolveTrackers()
	if len(trackers) == 0 {
		return
	}
	fields := map[string]any{
		sdk.TrackerSyncFieldNoWake: true,
	}
	if extID != "" {
		fields["external_id"] = extID
	}
	if sourceRef != "" {
		fields["record_id"] = sourceRef
		fields["source_ref"] = sourceRef
	}
	if strings.TrimSpace(reason) != "" {
		fields["reason"] = strings.TrimSpace(reason)
	}
	if strings.TrimSpace(actorID) != "" {
		fields["actor_id"] = strings.TrimSpace(actorID)
	}
	syncTargetID := nonEmpty(tid, extID)
	for _, tr := range trackers {
		if tr == nil {
			continue
		}
		if syncErr := tr.SyncTask(ctx, syncTargetID, store.TaskStatusClosed, fields); syncErr != nil {
			logger.Warn(ctx, "failed syncing silent close to tracker",
				zap.String("task_id", syncTargetID),
				zap.String("tracker", tr.Name()),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		} else {
			e.recordAudit(ctx, nonEmpty(actorID, "system"), "tracker.sync_silent_close", syncTargetID, store.TaskStatusClosed, fmt.Sprintf("tracker=%s external_id=%s no_wake=true", tr.Name(), nonEmpty(extID, "-")), 0)
		}
	}
}

func isHandoffOptionSelected(act sdk.ActionEvent, _ ApprovalPayload) bool {
	sel := strings.ToLower(strings.TrimSpace(act.SelectedOption))
	if sel == "" {
		return false
	}
	norm := strings.Trim(sel, "[] ")
	return strings.Contains(norm, "转交修复") ||
		strings.Contains(norm, "handoff") ||
		strings.Contains(norm, "fix")
}

func isDecisionIgnoreOption(selected string) bool {
	sel := strings.ToLower(strings.TrimSpace(selected))
	if sel == "" {
		return false
	}
	norm := strings.Trim(sel, "[] ")
	return norm == "忽略" || norm == "ignore" || norm == "dismiss"
}

func (e *Engine) executeDraftHandoff(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	taskID := strings.TrimSpace(nonEmpty(payload.TaskID, payload.Metadata["task_id"]))
	externalID := strings.TrimSpace(payload.Metadata["external_id"])
	toAgent := strings.TrimSpace(nonEmpty(act.Metadata["to_agent"], nonEmpty(payload.Metadata["handoff_target"], nonEmpty(e.cfg.Roles.Coordinator, apr.TargetAgent))))
	summary := strings.TrimSpace(nonEmpty(act.EditedDraftReply, nonEmpty(payload.DraftReply, apr.Subject)))

	handoffIn := ExternalHandoffInput{
		TaskID:     taskID,
		ExternalID: externalID,
		Executor:   strings.TrimSpace(payload.Metadata["executor"]),
		FromAgent:  apr.TargetAgent,
		ToAgent:    toAgent,
		Role:       strings.TrimSpace(act.Metadata["role"]),
		Summary:    summary,
		ActorID:    act.ActorID,
		Wake:       true,
		Metadata:   payload.Metadata,
	}

	var hRes sdk.HandoffResult
	runHandoff := func(runCtx context.Context) error {
		var callErr error
		hRes, callErr = e.HandoffExternalTask(runCtx, handoffIn)
		return callErr
	}

	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":handoff:" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"task_id":             taskID,
			"external_id":         externalID,
			"to_agent":            toAgent,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.handoff_task", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			if err := runHandoff(runCtx); err != nil {
				return "", err
			}
			raw, _ := json.Marshal(hRes)
			return string(raw), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			_ = json.Unmarshal([]byte(out.ResultJSON), &hRes)
		}
	} else if err := runHandoff(ctx); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	target := nonEmpty(hRes.ToAgent, toAgent)
	e.recordAudit(ctx, act.ActorID, "approval.handoff_task", apr.ID, "ok", fmt.Sprintf("handed off external_id=%s to=%s", nonEmpty(hRes.ExternalID, externalID), target), time.Since(start).Milliseconds())
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "handed_off",
		Title:      fmt.Sprintf("Handed Off | %s", apr.ID),
		Theme:      "orange",
		Body:       fmt.Sprintf("Task `%s` (external `%s`) handed off to `%s` by `%s`.", nonEmpty(taskID, apr.ID), nonEmpty(hRes.ExternalID, externalID), target, act.ActorID),
	}, nil
}

func (e *Engine) executeApprovalFollowup(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	content := strings.TrimSpace(nonEmpty(act.EditedDraftReply, nonEmpty(act.Metadata["followup_text"], payload.Prompt)))
	if content == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("followup content is required")
	}
	wake := !strings.EqualFold(strings.TrimSpace(act.Metadata["wake"]), "false")
	fRes, err := e.AppendTaskFollowup(ctx, FollowupTaskInput{
		TaskID:     strings.TrimSpace(nonEmpty(payload.TaskID, payload.Metadata["task_id"])),
		ExternalID: strings.TrimSpace(payload.Metadata["external_id"]),
		Executor:   strings.TrimSpace(payload.Metadata["executor"]),
		AgentName:  apr.TargetAgent,
		Channel:    apr.Channel,
		ThreadID:   nonEmpty(payload.SourceChatID, apr.ThreadID),
		ActorID:    act.ActorID,
		Content:    content,
		Wake:       wake,
		Metadata:   payload.Metadata,
	})
	if err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	e.recordAudit(ctx, act.ActorID, "approval.append_followup", apr.ID, "ok", fmt.Sprintf("appended followup external_id=%s", fRes.ExternalID), time.Since(start).Milliseconds())
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "followup_sent",
		Title:      fmt.Sprintf("Follow-up Sent | %s", apr.ID),
		Theme:      "green",
		Body:       fmt.Sprintf("Follow-up appended to external session `%s` by `%s`.", fRes.ExternalID, act.ActorID),
	}, nil
}

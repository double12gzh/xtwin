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

	defaultApprovalKind            = store.ApprovalKindTaskDispatch
	approvalKeyPrefix              = "approval:"
	metaExpectedFingerprint        = "expected_fingerprint"
	metaAllowOverwrite             = "allow_overwrite"
	approvalAuditDenied            = "denied"
	approvalAuditError             = "error"
	auditActionToolApproval        = "event.tool_approval"
	effectKindToolApproval         = "approval." + store.ApprovalKindToolApproval
	actionSendDraftReply           = "send_draft_reply"
	actionConvertDraftToTask       = "convert_draft_to_task"
	actionHandoffTask              = "handoff_task"
	actionHandoffFix               = "handoff_fix"
	actionHandoff                  = "handoff"
	actionAppendFollowup           = "append_followup"
	actionFollowup                 = "followup"
	actionResolveByOwner           = "resolve_by_owner"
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
	polVer, basisJSON, _ := e.CaptureMandateBasis(ctx, targetAgent, gate, payload.Metadata["actor_id"], channel, threadID, payload.Metadata)
	if strings.TrimSpace(payload.Metadata[MetaKeyPolicyVersion]) == "" && polVer != "" {
		payload.Metadata[MetaKeyPolicyVersion] = polVer
	}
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
		if strings.TrimSpace(current.ExpiresAt) != "" {
			var gsPaused bool
			if e.store != nil {
				if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
					gsPaused = gs.Paused
				}
			}
			if !gsPaused {
				if expAt, expErr := store.ParseTimestampFlexible(current.ExpiresAt); expErr == nil && !expAt.After(e.now()) {
					_, _, _ = e.store.TransitionApproval(ctx, current.ID, store.ApprovalExpired, "system")
					e.recordAudit(ctx, act.ActorID, "approval.expired", current.ID, store.ApprovalExpired,
						fmt.Sprintf("expired at %s", current.ExpiresAt), time.Since(start).Milliseconds())
					return sdk.ActionOutcome{}, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("approval %s expired at %s", current.ID, current.ExpiresAt))
				}
			}
		}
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
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == guard.MetaFlagTrue
			promoteReq := e.buildKBPromoteRequest(current, pendingPayload, act.ActorID, act.SelectedOption, allowOverwrite)
			if verifyErr := promoter.VerifyDraft(ctx, promoteReq); verifyErr != nil {
				if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
					e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
				}
				return sdk.ActionOutcome{}, verifyErr
			}
		}
		if strings.EqualFold(current.Kind, ApprovalKindKBGraduate) && targetStatus == store.ApprovalApproved {
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == guard.MetaFlagTrue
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
		if strings.EqualFold(apr.Kind, store.ApprovalKindToolApproval) {
			return e.executeToolApproval(ctx, apr, payload, act, start)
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
					action = "approval.fingerprint_mismatch"
				}
				e.recordAudit(ctx, actorID, action, apr.ID, approvalAuditDenied, logger.RedactSecrets(guard.NonEmpty(mRes.Reason, mErr.Error())), time.Since(start).Milliseconds())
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

	isComment := payload.SourceKind == sdk.SourceKindDocComment ||
		payload.SourceKind == sdk.SourceKindCommentMention ||
		(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")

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
		targetThread = guard.NonEmpty(payload.SourceChatID, apr.ThreadID)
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
	title := guard.TruncateRunes(guard.NonEmpty(payload.OriginalText, apr.Subject), 72)
	if title == "" {
		title = fmt.Sprintf("Task from %s", apr.ID)
	}
	cfg := e.currentConfig()
	defaultAgent := ""
	if cfg != nil {
		defaultAgent = guard.NonEmpty(cfg.Roles.Coordinator, cfg.Roles.Default)
	}
	agent := guard.NonEmpty(apr.TargetAgent, defaultAgent)
	reqID := logger.RequestIDFromContext(ctx)

	task, err := e.store.CreateTask(ctx, title, agent, store.TaskStatusPending, apr.Channel, "", reqID)
	if err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
		if updatedTask, snapErr := e.attachTaskMandateSnapshot(ctx, task.ID, agent, gs, act.ActorID, apr.Channel, apr.ThreadID, payload.Metadata); snapErr == nil && updatedTask.ID != "" {
			task = updatedTask
		}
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
	followThread := guard.NonEmpty(act.ActorID, apr.ThreadID)

	followApr, aprErr := e.RequestApproval(ctx, defaultApprovalKind, agent, task.Title, ApprovalPayload{
		TaskID:   task.ID,
		Prompt:   followPrompt,
		Metadata: followMeta,
	}, apr.Channel, followThread)
	if aprErr == nil {
		if confirmURL := e.MintActionConfirmURL(followApr); confirmURL != "" {
			followMeta[sdk.MetaKeyConfirmURL] = confirmURL
		}
		if ch := e.resolveChannel(guard.NonEmpty(apr.Channel, act.Channel)); ch != nil {
			if ic, ok := channelAsInteractive(ch); ok {
				if ref, sendErr := e.sendApprovalCardWithOutbox(ctx, ic, followThread, sdk.ApprovalCard{
					ApprovalID: followApr.ID,
					Kind:       followApr.Kind,
					Subject:    followApr.Subject,
					AgentName:  followApr.TargetAgent,
					Summary:    guard.TruncateRunes(followPrompt, 400),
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
	plugins := e.currentPlugins()
	if plugins == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	execImpl, ok := plugins.ResolveExecutor(execName)
	if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}

	meta := cloneMap(payload.Metadata)
	delete(meta, guard.MetaTrustedControlPlane)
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

	untrusted := guard.NonEmpty(payload.Prompt, apr.Subject)
	if payload.Metadata[metaKeyDecisionGate] == guard.MetaFlagTrue {
		meta["approved_by_owner"] = guard.MetaFlagTrue
		meta["decision_approved"] = guard.MetaFlagTrue
		if meta["intent"] == "" || meta["intent"] == guard.IntentDecision {
			meta["intent"] = guard.NonEmpty(payload.Metadata[metaKeyDecisionDownstream], guard.IntentTriage)
		}
		if ownerNote := strings.TrimSpace(guard.NonEmpty(act.Metadata[metaKeyOwnerDecisionNote], guard.NonEmpty(act.EditedDraftReply, act.Metadata["context_value"]))); ownerNote != "" {
			meta[metaKeyOwnerDecisionNote] = ownerNote
			if untrusted != "" {
				untrusted = untrusted + "\n\n[Owner Decision Note]\n" + ownerNote
			} else {
				untrusted = ownerNote
			}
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
		return sdk.ActionOutcome{}, err
	}
	if !dec.Allow {
		reason := guard.NonEmpty(dec.DenyReason, "blocked by hook after approval")
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, "denied", reason, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrHookDenied.WithMsg(reason)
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
		return sdk.ActionOutcome{}, wtErr
	}
	defer releaseWT()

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
	meta = dispReq.Metadata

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
		dispRes, execErr = e.executeWithSubprocessBudget(execCtx, execImpl, dispReq, true)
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
	}, nil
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
	if execName != "openai" {
		if oa, ok := plugins.ResolveExecutor("openai"); ok {
			if resumer, canResume := oa.(guard.ToolApprovalResumer); canResume {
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
	if !guard.ConstantTimeEqualHex(storedFP, recomputed) {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
			fmt.Sprintf("stored=%s recomputed=%s", storedFP, recomputed), time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
	}
	if act.Metadata != nil {
		if expectedFP := strings.TrimSpace(act.Metadata[metaExpectedFingerprint]); expectedFP != "" && !guard.ConstantTimeEqualHex(expectedFP, storedFP) {
			e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
				fmt.Sprintf("expected=%s actual=%s", expectedFP, storedFP), time.Since(start).Milliseconds())
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
		}
	}
	return nil
}

var reKernelPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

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

	taskID := strings.TrimSpace(guard.NonEmpty(payload.TaskID, payload.Metadata["task_id"]))
	externalID := strings.TrimSpace(payload.Metadata["external_id"])
	coordFallback := apr.TargetAgent
	if cfg := e.currentConfig(); cfg != nil {
		coordFallback = guard.NonEmpty(cfg.Roles.Coordinator, apr.TargetAgent)
	}
	toAgent := strings.TrimSpace(guard.NonEmpty(act.Metadata["to_agent"], guard.NonEmpty(payload.Metadata["handoff_target"], coordFallback)))
	summary := strings.TrimSpace(guard.NonEmpty(act.EditedDraftReply, guard.NonEmpty(payload.DraftReply, apr.Subject)))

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
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.handoff_task", idemKey, effPayload, execrt.EffectRunOptions{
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

	target := guard.NonEmpty(hRes.ToAgent, toAgent)
	e.recordAudit(ctx, act.ActorID, "approval.handoff_task", apr.ID, "ok", fmt.Sprintf("handed off external_id=%s to=%s", guard.NonEmpty(hRes.ExternalID, externalID), target), time.Since(start).Milliseconds())
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "handed_off",
		Title:      fmt.Sprintf("Handed Off | %s", apr.ID),
		Theme:      "orange",
		Body:       fmt.Sprintf("Task `%s` (external `%s`) handed off to `%s` by `%s`.", guard.NonEmpty(taskID, apr.ID), guard.NonEmpty(hRes.ExternalID, externalID), target, act.ActorID),
	}, nil
}

func (e *Engine) executeApprovalFollowup(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	content := strings.TrimSpace(guard.NonEmpty(act.EditedDraftReply, guard.NonEmpty(act.Metadata["followup_text"], payload.Prompt)))
	if content == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("followup content is required")
	}
	wake := !strings.EqualFold(strings.TrimSpace(act.Metadata["wake"]), "false")
	fRes, err := e.AppendTaskFollowup(ctx, FollowupTaskInput{
		TaskID:     strings.TrimSpace(guard.NonEmpty(payload.TaskID, payload.Metadata["task_id"])),
		ExternalID: strings.TrimSpace(payload.Metadata["external_id"]),
		Executor:   strings.TrimSpace(payload.Metadata["executor"]),
		AgentName:  apr.TargetAgent,
		Channel:    apr.Channel,
		ThreadID:   guard.NonEmpty(payload.SourceChatID, apr.ThreadID),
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

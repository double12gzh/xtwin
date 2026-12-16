package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func isExternalTaskNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not found") || strings.Contains(lower, "404")
}

func applyOrchestratorTargetMeta(meta, target map[string]string) map[string]string {
	out := cloneMap(meta)
	if len(target) == 0 {
		return out
	}
	clean := make(map[string]string, len(target))
	keys := make([]string, 0, len(target))
	for k, v := range target {
		ck := strings.TrimSpace(k)
		cv := strings.TrimSpace(v)
		if ck == "" || cv == "" {
			continue
		}
		clean[ck] = cv
		keys = append(keys, ck)
	}
	if len(clean) == 0 {
		return out
	}
	sort.Strings(keys)
	for _, k := range keys {
		prefKey := sdk.MetaKeyOrchestratorTargetPrefix + k
		if strings.TrimSpace(out[prefKey]) == "" {
			out[prefKey] = clean[k]
		}
	}
	if strings.TrimSpace(out[sdk.MetaKeyOrchestratorTarget]) == "" {
		if raw, err := json.Marshal(clean); err == nil {
			out[sdk.MetaKeyOrchestratorTarget] = string(raw)
		}
	}
	return out
}

func stripOrchestratorTargetMeta(meta map[string]string) map[string]string {
	out := cloneMap(meta)
	if len(out) == 0 {
		return out
	}
	delete(out, sdk.MetaKeyOrchestratorTarget)
	for k := range out {
		if strings.HasPrefix(k, sdk.MetaKeyOrchestratorTargetPrefix) {
			delete(out, k)
		}
	}
	return out
}

// applyDispatchPolicyStage evaluates mounted DispatchPolicy extensions after Stage-2 intent
// classification and records an audit entry whenever a policy requests auditing.
func (e *Engine) applyDispatchPolicyStage(ctx context.Context, p *dispatchPipeline) {
	if e == nil || p == nil {
		return
	}
	if p.meta == nil {
		p.meta = make(map[string]string)
	}
	evForPolicy := p.ev
	evForPolicy.Text = guard.NonEmpty(p.text, p.ev.Text)
	evForPolicy.Metadata = p.meta

	wasDowngraded := p.route.PolicyDowngraded
	dec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
		Stage:            sdk.DispatchPolicyStagePostClassify,
		Event:            evForPolicy,
		Text:             evForPolicy.Text,
		AgentName:        p.route.AgentName,
		RouteIntent:      p.route.Intent,
		RouteAction:      p.route.Action,
		RequestedIntent:  strings.TrimSpace(p.meta[guard.MetaKeyIntent]),
		PolicyDowngraded: wasDowngraded,
		OverrideAgent:    p.overrideAgent,
		Metadata:         p.meta,
	})
	if handled {
		if dec.EffectiveIntent != "" {
			p.route.Intent = dec.EffectiveIntent
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			p.route.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			p.route.ReadOnly = *dec.ReadOnly
		}
		if dec.PolicyDowngraded != nil {
			p.route.PolicyDowngraded = *dec.PolicyDowngraded
		}
		if dec.PolicyReason != "" {
			p.route.PolicyReason = dec.PolicyReason
		}
		if dec.RouteAction != "" && strings.TrimSpace(p.route.Action) == "" {
			p.route.Action = dec.RouteAction
		}
		for k, v := range dec.MetaSet {
			p.meta[k] = v
		}
		for _, k := range dec.MetaDelete {
			delete(p.meta, k)
		}
	}

	if (dec.PolicyDowngraded == nil || !*dec.PolicyDowngraded) && wasDowngraded && p.overrideAgent == "" {
		p.route.ReadOnly = true
		p.route.PolicyDowngraded = true
		for k, v := range p.route.DispatchMetadata() {
			if k == guard.MetaKeyIntent && p.meta[guard.MetaKeyIntent] != "" {
				continue
			}
			p.meta[k] = v
		}
		delete(p.meta, guard.MetaKeyStopBoundary)
	} else if !handled || dec.EffectiveIntent == "" {
		for k, v := range p.route.DispatchMetadata() {
			if k == guard.MetaKeyIntent && p.meta[guard.MetaKeyIntent] != "" {
				continue
			}
			if strings.TrimSpace(p.meta[k]) == "" {
				p.meta[k] = v
			}
		}
	}
	if dec.AuditAction != "" {
		e.recordAudit(ctx, p.ev.ActorID, dec.AuditAction, p.route.AgentName, guard.NonEmpty(dec.AuditStatus, "ok"), dec.AuditReason, time.Since(p.start).Milliseconds())
	}
}

func (e *Engine) applyRouteDispatchPolicies(ctx context.Context, ev sdk.Event, utterance string, route *intake.RouteResult) {
	if e == nil || route == nil {
		return
	}
	if e.router != nil {
		e.router.ApplyDispatchPolicies(ctx, ev, route, nil, sdk.DispatchPolicyStageRoute, utterance, "")
		return
	}
	dec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
		Stage:       sdk.DispatchPolicyStageRoute,
		Event:       ev,
		Text:        utterance,
		AgentName:   route.AgentName,
		RouteIntent: route.Intent,
		RouteAction: route.Action,
		Metadata:    ev.Metadata,
	})
	if !handled {
		return
	}
	if dec.EffectiveIntent != "" {
		route.Intent = dec.EffectiveIntent
	}
	if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
		route.StopBoundary = dec.StopBoundary
	}
	if dec.ReadOnly != nil {
		route.ReadOnly = *dec.ReadOnly
	}
	if dec.PolicyDowngraded != nil {
		route.PolicyDowngraded = *dec.PolicyDowngraded
	}
	if dec.PolicyReason != "" {
		route.PolicyReason = dec.PolicyReason
	}
	if dec.RouteAction != "" && strings.TrimSpace(route.Action) == "" {
		route.Action = dec.RouteAction
	}
}

func (e *Engine) evaluateDispatchPolicies(ctx context.Context, req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, bool) {
	if e == nil {
		return sdk.DispatchPolicyDecision{}, false
	}
	policies := e.dispatchPolicies()
	if len(policies) == 0 {
		return sdk.DispatchPolicyDecision{}, false
	}
	var merged sdk.DispatchPolicyDecision
	var anyHandled bool
	for _, pol := range policies {
		dec, err := pol.EvaluatePolicy(ctx, req)
		if err != nil {
			continue
		}
		if dec.Handled {
			anyHandled = true
			merged.Handled = true
		}
		if dec.EffectiveIntent != "" {
			merged.EffectiveIntent = dec.EffectiveIntent
		}
		if dec.RouteAction != "" {
			merged.RouteAction = dec.RouteAction
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			merged.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			v := *dec.ReadOnly
			merged.ReadOnly = &v
		}
		if dec.PolicyDowngraded != nil {
			v := *dec.PolicyDowngraded
			merged.PolicyDowngraded = &v
		}
		if dec.PolicyReason != "" {
			merged.PolicyReason = dec.PolicyReason
		}
		if dec.AuditAction != "" {
			merged.AuditAction = dec.AuditAction
			merged.AuditStatus = dec.AuditStatus
			merged.AuditReason = dec.AuditReason
		}
		if dec.MutatedText != "" {
			merged.MutatedText = dec.MutatedText
		}
		if len(dec.MetaSet) > 0 {
			if merged.MetaSet == nil {
				merged.MetaSet = make(map[string]string, len(dec.MetaSet))
			}
			for k, v := range dec.MetaSet {
				merged.MetaSet[k] = v
			}
		}
		if len(dec.MetaDelete) > 0 {
			merged.MetaDelete = append(merged.MetaDelete, dec.MetaDelete...)
		}
		if len(dec.DecisionOptions) > 0 {
			merged.DecisionOptions = append([]string(nil), dec.DecisionOptions...)
		}
		if len(dec.DraftOptions) > 0 {
			merged.DraftOptions = append([]string(nil), dec.DraftOptions...)
		}
		if dec.Block {
			merged.Block = true
			merged.BlockCode = dec.BlockCode
			merged.BlockReason = dec.BlockReason
			return merged, true
		}
	}
	return merged, anyHandled
}

// checkDispatchPolicyOpsStage enforces mounted DispatchPolicy ops_guard rules before execution.
func (e *Engine) checkDispatchPolicyOpsStage(ctx context.Context, p *dispatchPipeline, useOverrideText bool, overrideText string) *stageExit {
	if e == nil || p == nil {
		return nil
	}
	evForOps := p.ev
	if useOverrideText && strings.TrimSpace(overrideText) != "" {
		evForOps.Text = overrideText
	} else {
		evForOps.Text = guard.NonEmpty(p.text, p.ev.Text)
	}
	evForOps.Metadata = p.meta
	dec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageOpsGuard,
		Event:     evForOps,
		Text:      evForOps.Text,
		AgentName: p.route.AgentName,
		Metadata:  p.meta,
	})
	if handled && dec.Block {
		durationMS := time.Since(p.start).Milliseconds()
		auditAction := guard.NonEmpty(dec.AuditAction, "event.policy_blocked")
		auditStatus := guard.NonEmpty(dec.AuditStatus, metricStatusGateBlocked)
		reason := guard.NonEmpty(dec.BlockReason, dec.AuditReason)
		e.recordAudit(ctx, p.ev.ActorID, auditAction, p.route.AgentName, auditStatus, reason, durationMS)
		reply := reason
		if cfg := e.currentConfig(); cfg != nil && strings.TrimSpace(cfg.Identity.ReplyPrefix) != "" {
			reply = strings.TrimSpace(cfg.Identity.ReplyPrefix) + " " + reply
		}
		return &stageExit{
			result: HandleResult{
				RequestID:  p.ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      p.route,
				Reply:      reply,
				GateState:  &p.gate,
				DurationMS: durationMS,
			},
			err: errcode.ErrGateBlocked.WithMsg(reason),
		}
	}
	return nil
}

func (e *Engine) isExternalAutoReply(ev sdk.Event) bool {
	if e != nil && e.Radar().IsConfiguredOwner(ev.ActorID) {
		return false
	}
	if isSource, _ := isRadarInterceptSource(ev); isSource {
		return true
	}
	ch := strings.ToLower(strings.TrimSpace(ev.Channel))
	return ch != "" && ch != guard.ControlChannelCLI && ch != guard.ControlChannelWeb
}

// verifyPreSendMandateStage re-verifies route Mandate state and recorded fingerprint prior to outbound auto-send.
func (e *Engine) verifyPreSendMandateStage(
	ctx context.Context,
	ev sdk.Event,
	route intake.RouteResult,
	gate store.GateState,
	meta map[string]string,
	requireAutoReply bool,
	start time.Time,
) *stageExit {
	if e == nil || e.router == nil {
		return nil
	}
	recordedFP := ""
	if meta != nil {
		recordedFP = strings.TrimSpace(meta[guard.MetaKeyMandateFingerprint])
	}
	inCfg := false
	if cfg := e.currentConfig(); cfg != nil {
		_, inCfg = guard.LookupAgentConfigCaseInsensitive(cfg.Agents, route.AgentName)
	}
	if recordedFP == "" && !inCfg {
		return nil
	}
	res, err := e.router.VerifyPreSendMandate(route.AgentName, gate, recordedFP, requireAutoReply)
	if err != nil {
		durationMS := time.Since(start).Milliseconds()
		action := "event.mandate_blocked"
		if errors.Is(err, errcode.ErrFingerprintMismatch) {
			action = "event.fingerprint_mismatch"
		}
		reason := logger.RedactSecrets(guard.NonEmpty(res.Reason, err.Error()))
		e.recordAudit(ctx, ev.ActorID, action, route.AgentName, metricStatusGateBlocked, reason, durationMS)
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &gate,
				DurationMS:          durationMS,
			},
			err: err,
		}
	}
	return nil
}

// evaluateFollowupGateStage applies the deterministic three-state followup gate before appending
// to an active external orchestrator task. Returns splitHandled=true when a conflicting followup
// was split into a new task and should proceed through fresh dispatch rather than AppendTaskFollowup.
func (e *Engine) evaluateFollowupGateStage(
	ctx context.Context,
	p *dispatchPipeline,
	followupTaskID string,
	followupExtID string,
) (splitHandled bool, exit *stageExit) {
	if e == nil || p == nil || e.store == nil {
		return false, nil
	}
	task, hasTask := e.lookupAsyncTask(ctx, followupTaskID, followupExtID)
	if !hasTask || guard.IsTerminalStage2TaskStatus(task.Status) {
		return false, nil
	}
	asyncCtx, _ := e.loadAsyncDispatchContext(ctx, task.ID)
	cand := intake.FollowupCandidateTask{
		TaskID:      task.ID,
		ExternalID:  guard.NonEmpty(task.ExternalID, asyncCtx.ExternalID),
		Title:       task.Title,
		Description: asyncCtx.OriginalText,
		ActorID:     asyncCtx.ActorID,
		ThreadID:    guard.NonEmpty(asyncCtx.SourceChatID, asyncCtx.ThreadID),
		Metadata:    asyncCtx.Metadata,
	}
	if strings.TrimSpace(asyncCtx.SourceMessageID) != "" {
		cand.MessageIDs = []string{strings.TrimSpace(asyncCtx.SourceMessageID)}
	}
	evForGate := p.ev
	evForGate.Text = guard.NonEmpty(p.text, p.ev.Text)
	evForGate.Metadata = p.meta

	dec := intake.EvaluateFollowupGate(evForGate, cand)
	switch dec.Verdict {
	case intake.FollowupVerdictResolvedOrIgnore:
		if p.meta[intake.MetaKeySubscribedFollowup] == guard.MetaFlagTrue && isAffirmativeSubscribedAck(evForGate.Text) {
			return false, nil
		}
		if _, err := intake.ApplyFollowupGate(ctx, e.store, e.store, p.route.AgentName, evForGate, cand); err != nil {
			return false, &stageExit{err: err}
		}
		return false, &stageExit{
			result: HandleResult{
				RequestID:           p.ev.RequestID,
				Status:              "ignored",
				Route:               p.route,
				Reply:               "",
				SuppressSourceReply: true,
				GateState:           &p.gate,
				DurationMS:          time.Since(p.start).Milliseconds(),
			},
		}

	case intake.FollowupVerdictNewTopic:
		if len(dec.ConflictingIDs) == 0 {
			return false, nil
		}
		applied, err := intake.ApplyFollowupGate(ctx, e.store, e.store, p.route.AgentName, evForGate, cand)
		if err != nil {
			return false, &stageExit{err: err}
		}
		if p.meta == nil {
			p.meta = make(map[string]string, 4)
		}
		delete(p.meta, "followup_task_id")
		delete(p.meta, "followup_external_id")
		p.meta["split_from_task_id"] = task.ID
		if applied.SplitTaskID != "" {
			p.meta[sdk.MetaKeyTaskID] = applied.SplitTaskID
		}
		return true, nil

	default:
		return false, nil
	}
}

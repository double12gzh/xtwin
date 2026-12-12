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

// applyCodeFixPolicyStage enforces code_fix allowlist policy after Stage-2 intent classification
// and records an audit entry whenever a code_fix request is downgraded to read-only triage.
func (e *Engine) applyCodeFixPolicyStage(ctx context.Context, p *dispatchPipeline) {
	if e == nil || e.router == nil || p == nil {
		return
	}
	if p.meta == nil {
		p.meta = make(map[string]string)
	}
	evForPolicy := p.ev
	evForPolicy.Text = guard.NonEmpty(p.text, p.ev.Text)
	evForPolicy.Metadata = p.meta

	reqIntent := strings.TrimSpace(p.meta["intent"])
	if reqIntent == "" && p.route.PolicyDowngraded && p.overrideAgent != "" {
		reqIntent = guard.IntentCodeFix
	}
	wasDowngraded := p.route.PolicyDowngraded
	dec := e.router.ApplyCodeFixPolicy(evForPolicy, &p.route, p.meta, reqIntent)
	if !dec.Downgraded && wasDowngraded && p.overrideAgent == "" {
		p.route.ReadOnly = true
		p.route.PolicyDowngraded = true
		if p.route.PolicyReason == "" {
			p.route.PolicyReason = guard.ReasonCodeFixUnauthorizedDowngraded
		}
		p.meta[guard.MetaKeyCodeFixDowngraded] = guard.MetaFlagTrue
		p.meta[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
		p.meta[guard.MetaKeyCodeFixPolicyReason] = p.route.PolicyReason
		delete(p.meta, guard.MetaKeyStopBoundary)
		delete(p.meta, guard.MetaKeyAutoFixStopBoundary)
	} else if dec.RequestedIntent != guard.IntentCodeFix {
		for k, v := range p.route.DispatchMetadata() {
			if k == "intent" && p.meta["intent"] != "" {
				continue
			}
			if strings.TrimSpace(p.meta[k]) == "" {
				p.meta[k] = v
			}
		}
	}
	if dec.Downgraded || p.route.PolicyDowngraded {
		reason := guard.NonEmpty(dec.AuditReason, guard.NonEmpty(p.route.PolicyReason, guard.ReasonCodeFixUnauthorizedDowngraded))
		e.recordAudit(ctx, p.ev.ActorID, "event.code_fix_downgrade", p.route.AgentName, "downgraded", reason, time.Since(p.start).Milliseconds())
	}
}

// checkOpsEnvStage enforces allowed_ops_envs and hard-blocks prod/production automated ops mutations.
func (e *Engine) checkOpsEnvStage(ctx context.Context, p *dispatchPipeline, useOverrideText bool, overrideText string) *stageExit {
	if e == nil || e.router == nil || p == nil {
		return nil
	}
	evForOps := p.ev
	if useOverrideText && strings.TrimSpace(overrideText) != "" {
		evForOps.Text = overrideText
	} else {
		evForOps.Text = guard.NonEmpty(p.text, p.ev.Text)
	}
	evForOps.Metadata = p.meta
	if dec := e.router.CheckOpsEnv(evForOps, p.route.AgentName, ""); dec.Rejected {
		durationMS := time.Since(p.start).Milliseconds()
		e.recordAudit(ctx, p.ev.ActorID, "event.ops_env_blocked", p.route.AgentName, metricStatusGateBlocked, dec.Reason, durationMS)
		reply := dec.Reason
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
			err: dec.Err,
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
			p.meta["task_id"] = applied.SplitTaskID
		}
		return true, nil

	default:
		return false, nil
	}
}

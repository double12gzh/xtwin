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
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// composeDispatch builds the fenced payload, rendered prompt, agent config, and capability-gated system prompt for the executor.
func (e *Engine) composeDispatch(p *dispatchPipeline, untrusted, knowledgeCtx string, execImpl sdk.Executor) (string, string, config.AgentConfig, string) {
	ev, meta, route := p.ev, p.meta, p.route
	instruction := fmt.Sprintf("Respond concisely as agent %q following your SOUL.md boundaries.", route.AgentName)
	payload := guard.PromptPayload{
		SourceLabel:      guard.NonEmpty(ev.Channel, "cli"),
		UntrustedContent: untrusted,
		KnowledgeContext: knowledgeCtx,
		Instruction:      instruction,
		Meta:             meta,
	}
	renderMode := ""
	if cfg := e.currentConfig(); cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	rendered := payload.Render(renderMode)
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	systemPrompt := e.resolveSystemPromptForExecutor(canonicalAgent, execImpl)
	return rendered, instruction, agentCfg, systemPrompt
}

func (e *Engine) resolveSystemPromptForExecutor(canonicalAgent string, execImpl sdk.Executor) string {
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		if !capExec.Capabilities().SupportsSystemPrompt {
			return ""
		}
	}
	snap := e.currentSnapshot()
	var systemPrompt string
	if snap.agentSouls != nil {
		systemPrompt = snap.agentSouls[strings.ToLower(strings.TrimSpace(canonicalAgent))]
	} else if snap.cfg != nil {
		systemPrompt = snap.cfg.ReadAgentSoul(canonicalAgent)
	}
	if dp, ok := snap.plugins.(intake.DeclarativeProvider); ok && dp != nil {
		if addendum := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); addendum != "" {
			if systemPrompt != "" {
				systemPrompt = systemPrompt + "\n\n---\n\n" + addendum
			} else {
				systemPrompt = addendum
			}
		}
	}
	return systemPrompt
}

func (e *Engine) prepareExecutorCWD(
	ctx context.Context,
	execImpl sdk.Executor,
	agentName string,
	agentCfg config.AgentConfig,
	title, channel, reqID string,
	meta map[string]string,
) (string, func(), error) {
	noop := func() {}
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		if !capExec.Capabilities().SupportsCWD {
			return "", noop, nil
		}
	}
	return e.prepareAgentIsolatedWorktree(ctx, agentName, agentCfg, title, channel, reqID, meta)
}

func buildDispatchRequest(
	execImpl sdk.Executor,
	agentCfg config.AgentConfig,
	reqID, agentName, channel, threadID, cwd, systemPrompt, instruction, untrusted, rendered string,
	meta map[string]string,
	renderMode string,
) (sdk.DispatchRequest, string) {
	toolsAllowlist := agentCfg.Tools
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		caps := capExec.Capabilities()
		if !caps.SupportsToolsAllowlist {
			toolsAllowlist = nil
		}
		if !caps.SupportsCWD {
			cwd = ""
		}
		if !caps.SupportsSystemPrompt {
			systemPrompt = ""
		}
	}
	reqMeta := applyOrchestratorTargetMeta(meta, agentCfg.OrchestratorTarget)
	instructionsHash := sdk.ComputeInstructionsHash(systemPrompt)
	reqMeta[sdk.MetaKeyInstructionsHash] = instructionsHash
	req := sdk.DispatchRequest{
		RequestID:        reqID,
		AgentName:        agentName,
		Channel:          channel,
		ThreadID:         threadID,
		CWD:              cwd,
		Model:            agentCfg.Model,
		ToolsAllowlist:   toolsAllowlist,
		SystemPrompt:     systemPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   rendered,
		RenderMode:       renderMode,
		Metadata:         reqMeta,
	}
	return req, instructionsHash
}

// HandleEvent runs Event through: dedup -> before_route hooks -> router -> control/gate ->
// before_dispatch hooks -> fenced prompt -> executor -> after_result hooks -> audit log -> on_audit hooks.
func (e *Engine) HandleEvent(ctx context.Context, ev sdk.Event) (res HandleResult, retErr error) {
	start := time.Now()
	var (
		claimedDedupID    string
		claimedStoreDedup bool
		claimedMemDedup   bool
		dedupTTL          time.Duration
		p                 *dispatchPipeline
	)
	defer func() {
		if claimedDedupID != "" {
			shouldCommitDedup := p != nil && p.executed || res.Approval != nil || retErr == nil
			if shouldCommitDedup {
				if claimedStoreDedup && e.store != nil {
					promCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execrt.OutboxFinalizeTimeout)
					if promErr := e.store.PromoteInboundDedup(promCtx, ev.Channel, claimedDedupID, store.InboundDedupAccepted, dedupTTL); promErr != nil {
						logger.Warn(ctx, "failed promoting inbound dedup claim to accepted", zap.Error(promErr))
					}
					cancel()
				}
			} else {
				if claimedStoreDedup && e.store != nil {
					delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execrt.OutboxFinalizeTimeout)
					if delErr := e.store.DeleteInboundDedup(delCtx, ev.Channel, claimedDedupID); delErr != nil {
						logger.Warn(ctx, "failed releasing inbound dedup claim after error", zap.Error(delErr))
					}
					cancel()
				}
				if claimedMemDedup && e.dedup != nil {
					e.dedup.Delete(dedupFallbackKey(ev.Channel, claimedDedupID))
				}
			}
		}
		status := res.Status
		if status == "" {
			if retErr != nil {
				if errors.Is(retErr, errcode.ErrHookDenied) || errors.Is(retErr, errcode.ErrUnauthorized) {
					status = metricStatusDenied
				} else {
					status = metricStatusError
				}
			} else {
				status = metricOtherLabel
			}
		}
		e.recordEventMetric(ev.Channel, status)
	}()
	ctx, reqID := logger.EnsureRequestID(ctx, "evt")
	ctx = e.AttachSubprocessContext(ctx, ev)
	if ev.RequestID == "" {
		ev.RequestID = reqID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	if evID := strings.TrimSpace(ev.ID); evID != "" {
		var (
			isDup            bool
			existingDecision string
		)
		if e.store != nil {
			if cfg := e.currentConfig(); cfg != nil {
				dedupTTL = cfg.Outbox.DedupTTLDuration()
			}
			dup, prevDec, dupErr := e.store.ClaimInboundDedup(ctx, ev.Channel, evID, store.InboundDedupInFlight, dedupTTL)
			if dupErr != nil {
				logger.Warn(ctx, "persistent inbound dedup failed; falling back to memory cache", zap.Error(dupErr))
				isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
				if !isDup {
					claimedDedupID = evID
					claimedMemDedup = true
				}
			} else {
				isDup = dup
				existingDecision = prevDec
				if !isDup {
					claimedDedupID = evID
					claimedStoreDedup = true
				}
			}
		} else {
			isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
			if !isDup {
				claimedDedupID = evID
				claimedMemDedup = true
			}
		}
		if isDup {
			if guard.IsDeferredReplayContext(ctx) && existingDecision == store.InboundDedupInFlight {
				return HandleResult{
					RequestID:  ev.RequestID,
					Status:     metricStatusInFlight,
					DurationMS: time.Since(start).Milliseconds(),
				}, ErrEventInFlight
			}
			return HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusDuplicate,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}
	}

	if strings.EqualFold(strings.TrimSpace(ev.Kind), sdk.EventKindTrackerReport) {
		return e.handleTrackerReportEvent(ctx, ev, start)
	}

	if strings.TrimSpace(ev.Text) == "" && len(ev.Attachments) > 0 {
		ev.Text = sdk.PlaceholderImageAttachment
	}
	if vis := e.VisionEnricher(); !intake.IsVisionEnriched(ctx) && vis != nil && vis.Enabled() && len(ev.Attachments) > 0 {
		ev = vis.EnrichEvent(ctx, e.Radar().ResolveChannelWithContext(ctx, ev.Channel), ev)
		ctx = intake.WithVisionEnriched(ctx)
	}

	text := ev.Text
	meta := cloneMap(ev.Metadata)
	delete(meta, guard.MetaTrustedControlPlane)

	// Track A passive stream observation: auto-resolve pending group draft_reply items when owner replies or reacts in group.
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction") {
		if e.Radar().IsConfiguredOwner(ev.ActorID) {
			if _, obsErr := e.ObserveOwnerGroupActivity(ctx, ev); obsErr != nil {
				logger.Warn(ctx, "failed observing owner reaction for radar auto-resolve", zap.Error(obsErr))
			}
		}
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "ignored",
			SuppressSourceReply: true,
			DurationMS:          time.Since(start).Milliseconds(),
		}, nil
	}
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) && e.Radar().IsConfiguredOwner(ev.ActorID) {
		if _, obsErr := e.ObserveOwnerGroupActivity(ctx, ev); obsErr != nil {
			logger.Warn(ctx, "failed observing owner group activity for radar auto-resolve", zap.Error(obsErr))
		}
	}
	meta["request_id"] = ev.RequestID
	if ev.Channel != "" {
		meta["channel"] = ev.Channel
	}
	if ev.ActorID != "" {
		meta[sdk.MetaKeyActorID] = ev.ActorID
	}
	if ev.ThreadID != "" && meta["thread_id"] == "" {
		meta["thread_id"] = ev.ThreadID
	}
	if cfg := e.currentConfig(); cfg != nil {
		if cfg.Identity.ReplyPrefix != "" && meta["reply_prefix"] == "" {
			meta["reply_prefix"] = cfg.Identity.ReplyPrefix
		}
		if cfg.Trackers.FeishuBase != nil && cfg.Trackers.FeishuBase.Enabled {
			// Never place live credentials (base tokens) into model-visible prompt metadata.
			if cfg.Trackers.FeishuBase.TableID != "" && meta["default_table_id"] == "" {
				meta["default_table_id"] = cfg.Trackers.FeishuBase.TableID
			}
		}
	}

	_, extractedQuote := guard.SplitQuotedUtterance(ev)
	if extractedQuote != "" && strings.TrimSpace(meta[sdk.MetaKeyQuotedText]) == "" {
		meta[sdk.MetaKeyQuotedText] = extractedQuote
	}

	p = &dispatchPipeline{
		start:    start,
		ev:       ev,
		text:     text,
		meta:     meta,
		rawEvent: ev,
		rawText:  text,
		rawMeta:  cloneMap(meta),
	}
	return e.runPostInitPipeline(ctx, p)
}

func (e *Engine) runPostInitPipeline(ctx context.Context, p *dispatchPipeline) (HandleResult, error) {
	ev, meta, start := p.ev, p.meta, p.start

	subRes := e.resolveThreadSubscription(ctx, ev, meta)
	switch subRes.Kind {
	case intake.SubscriptionMatchOwner:
		allowResume := true
		if subRes.HasTask && !intake.IsActiveSubscriptionTaskStatus(subRes.Task.Status) {
			reval := e.RevalidateMandate(ctx, subRes.Task, ev)
			if !reval.Valid {
				allowResume = false
				meta["mandate_revalidation_rejected"] = guard.MetaFlagTrue
				if reval.ReasonCode != "" {
					meta["mandate_revalidation_reason"] = reval.ReasonCode
				}
				e.recordAudit(ctx, ev.ActorID, "mandate.revalidate_rejected", subRes.Task.ID, "rejected",
					fmt.Sprintf("reason=%s %s", guard.NonEmpty(reval.ReasonCode, "invalid"), logger.RedactSecrets(reval.Reason)), 0)
			}
		}
		if allowResume {
			p.subscription = &subRes
			p.skipAdmissionNoise = true
			meta[intake.MetaKeySubscribedFollowup] = guard.MetaFlagTrue
			meta[intake.MetaKeySubscribedTaskID] = subRes.Subscription.TaskID
			meta[intake.MetaKeySubscriptionRole] = store.ThreadSubscriptionRoleOwner
		}
	case intake.SubscriptionMatchContextOnly:
		p.subscription = &subRes
	}
	p.meta = meta

	if ex := e.stageAdmission(ctx, p); ex != nil {
		return ex.result, ex.err
	}

	// Stage 1b: deterministic admission is now enforced inside stageAdmission.
	if ex := e.stageBeforeRoute(ctx, p); ex != nil {
		return ex.result, ex.err
	}
	ev, text, meta := p.ev, p.text, p.meta

	// Stage 2: deterministic zero-token event-aware routing.
	evForRoute := ev
	evForRoute.Text = text
	evForRoute.Metadata = meta
	route := e.router.RouteEvent(evForRoute)
	if p.subscription != nil && p.subscription.Kind == intake.SubscriptionMatchOwner && route.Mode != intake.RouteModeControl {
		route = e.applySubscribedRouteAndClamp(ctx, p, route)
		meta = p.meta
	} else if p.subscription != nil && p.subscription.Kind == intake.SubscriptionMatchContextOnly && route.Mode != intake.RouteModeControl {
		explicitOther := route.Mode == intake.RouteModeDirect &&
			(route.Prefix != "" || route.MatchedLayer == intake.MatchedLayerMentionAlias) &&
			!strings.EqualFold(strings.TrimSpace(route.AgentName), strings.TrimSpace(guard.NonEmpty(p.subscription.Subscription.AgentName, p.subscription.Task.AgentName)))
		if !explicitOther {
			e.handleContextOnlySubscription(ctx, p, *p.subscription)
			meta = p.meta
		}
	}
	if route.Mode != intake.RouteModeControl && !route.BlockedExclusive && (p.subscription == nil || p.subscription.Kind != intake.SubscriptionMatchOwner) {
		if resumedRoute, resumed := e.tryResumeAwaitingClue(ctx, p, route); resumed {
			route = resumedRoute
			ev, meta = p.ev, p.meta
		}
	}
	if route.Mode == intake.RouteModeIgnore {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "ignored",
			Route:      route,
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	// Stage 3: deterministic control commands (/status, /help, /digest, /gate, /pause, /resume, /abort).
	if route.Mode == intake.RouteModeControl {
		if route.Action == intake.ActionAbort {
			return e.handleAbortControl(ctx, ev, route, start)
		}
		return e.handleControl(ctx, ev, route, start)
	}

	// Suppress unwanted bot replies when a configured owner replies to colleagues in a group without addressing XTwin.
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) &&
		e.Radar().IsConfiguredOwner(ev.ActorID) &&
		!e.Radar().IsBotAddressedInGroup(ev, route) &&
		meta[guard.MetaKeyAwaitingClueResumed] != guard.MetaFlagTrue &&
		meta[intake.MetaKeySubscribedFollowup] != guard.MetaFlagTrue {
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "ignored",
			Route:               route,
			Reply:               "",
			SuppressSourceReply: true,
			DurationMS:          time.Since(start).Milliseconds(),
		}, nil
	}

	if p.overrideAgent != "" {
		if resolvedName, resolvedLabel, ok := e.resolveKnownAgent(p.overrideAgent); ok {
			prevAgent := route.AgentName
			route.AgentName = resolvedName
			route.Label = resolvedLabel
			if e.router != nil {
				if allowed, explicit := e.router.AgentAutoReplyPolicy(route.AgentName); explicit {
					v := allowed
					route.AutoReply = &v
				} else {
					route.AutoReply = nil
				}
			}
			e.recordAudit(ctx, ev.ActorID, auditActionRouteOverride, route.AgentName, "ok",
				fmt.Sprintf("before_route hook overrode agent from %q to %q", prevAgent, route.AgentName),
				time.Since(start).Milliseconds())
		} else {
			logger.Warn(ctx, "ignoring unknown override_agent from before_route hook",
				zap.String("override_agent", p.overrideAgent),
				zap.String("fallback_agent", route.AgentName),
			)
			e.recordAudit(ctx, ev.ActorID, auditActionRouteOverride, p.overrideAgent, "ignored",
				fmt.Sprintf("unknown override_agent %q; keeping %q", p.overrideAgent, route.AgentName),
				time.Since(start).Milliseconds())
		}
	}

	if route.AutoReply != nil {
		if *route.AutoReply {
			meta[guard.MetaKeyAutoReply] = guard.MetaFlagTrue
		} else {
			meta[guard.MetaKeyAutoReply] = guard.MetaFlagFalse
		}
	}
	p.meta = meta
	p.route = route

	// Stage 3b: route-level observe shadow mode (zero LLM execution, zero approvals, zero external reply).
	if e.resolveAgentAdmissionMode(route.AgentName) == config.AdmissionModeObserve {
		durationMS := time.Since(start).Milliseconds()
		e.recordObserveShadowMetric()
		matchedRule := "agent.admission_mode=observe"
		if meta["admission_truncated"] == guard.MetaFlagTrue {
			matchedRule = "max_inline_chars,agent.admission_mode=observe"
		}
		summary := fmt.Sprintf("agent=%s channel=%s reason=admission_mode_observe matched_rule=%s",
			route.AgentName, guard.NonEmpty(ev.Channel, "cli"), matchedRule)
		e.recordAudit(ctx, ev.ActorID, intake.AuditActionObserveShadow, route.AgentName, "observe_shadow", summary, durationMS)
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "observe_shadow",
			Route:      route,
			Reply:      "",
			DurationMS: durationMS,
		}, nil
	}

	if steerRes, steered, steerErr := e.trySteerActiveRun(ctx, p); steered || steerErr != nil {
		return steerRes, steerErr
	}

	if ex := e.stageGate(ctx, p); ex != nil {
		return ex.result, ex.err
	}
	if ex := e.stageBeforeDispatch(ctx, p); ex != nil {
		return ex.result, ex.err
	}

	execImpl, ex := e.stageExecutor(ctx, p)
	if ex != nil {
		return ex.result, ex.err
	}

	return e.runDispatch(ctx, p, execImpl)
}

// runDispatch executes the post-admission pipeline: knowledge lookup, prompt composition,
// storm coalescing, worktree preparation, executor invocation, after_result hooks, and DM-draft interception.
func (e *Engine) runDispatch(ctx context.Context, p *dispatchPipeline, execImpl sdk.Executor) (res HandleResult, retErr error) {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	gate := p.gate
	untrusted := p.untrusted

	knowledgeCtx := e.retrieveKnowledge(ctx, p, untrusted)
	rendered, instruction, agentCfg, systemPrompt := e.composeDispatch(p, untrusted, knowledgeCtx, execImpl)

	autoAttachedFollowup := false
	isDirectDM := strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeDirect)
	if p.subscription != nil && p.subscription.Kind == intake.SubscriptionMatchOwner &&
		strings.TrimSpace(meta["followup_task_id"]) == "" &&
		strings.TrimSpace(meta["followup_external_id"]) == "" {
		if _, isOrch := execImpl.(sdk.SessionOrchestrator); isOrch && p.subscription.HasTask && strings.TrimSpace(p.subscription.Task.ExternalID) != "" {
			meta["followup_task_id"] = p.subscription.Task.ID
			meta["followup_external_id"] = p.subscription.Task.ExternalID
			autoAttachedFollowup = true
		} else if strings.TrimSpace(meta[sdk.MetaKeyTaskID]) == "" && strings.TrimSpace(p.subscription.Subscription.TaskID) != "" {
			if p.subscription.HasTask {
				if e.reopenEndedTaskForOwnerSubscription(ctx, p.subscription.Task, ev) {
					meta[sdk.MetaKeyTaskID] = p.subscription.Subscription.TaskID
				}
			} else {
				meta[sdk.MetaKeyTaskID] = p.subscription.Subscription.TaskID
			}
		}
	}
	if !isDirectDM &&
		strings.TrimSpace(meta["followup_task_id"]) == "" &&
		strings.TrimSpace(meta["followup_external_id"]) == "" &&
		strings.TrimSpace(meta[intake.MetaKeyContextOnlyTaskID]) == "" &&
		!strings.EqualFold(strings.TrimSpace(meta[guard.MetaKeyForceNewTask]), guard.MetaFlagTrue) {
		if _, isOrch := execImpl.(sdk.SessionOrchestrator); isOrch {
			if activeTask, _, found := e.findActiveThreadExternalTask(ctx, ev.Channel, ev.ThreadID, route.AgentName); found {
				meta["followup_task_id"] = activeTask.ID
				meta["followup_external_id"] = activeTask.ExternalID
				autoAttachedFollowup = true
			}
		}
	}

	if followupTaskID, followupExtID := strings.TrimSpace(meta["followup_task_id"]), strings.TrimSpace(meta["followup_external_id"]); followupTaskID != "" || followupExtID != "" {
		if _, isOrch := execImpl.(sdk.SessionOrchestrator); isOrch {
			splitHandled, exit := e.evaluateFollowupGateStage(ctx, p, followupTaskID, followupExtID)
			if exit != nil {
				return exit.result, exit.err
			}
			if !splitHandled {
				if meta[intake.MetaKeySubscribedFollowup] == guard.MetaFlagTrue && strings.TrimSpace(meta[guard.MetaKeyMandateFingerprint]) != "" {
					if exit := e.verifyPreSendMandateStage(ctx, ev, route, gate, meta, false, start); exit != nil {
						return exit.result, exit.err
					}
				}
				e.startDeferredProgress(ctx, p)
				followupCtx := ctx
				if !guard.IsDeferredReplayContext(ctx) && !execrt.IsAutomatedBackgroundEvent(ev) {
					followupCtx = execrt.WithHumanPriority(sdk.WithInteractiveExecution(ctx, true), true)
				}
				wake := !strings.EqualFold(strings.TrimSpace(meta["wake"]), "false")
				fRes, fErr := e.AppendTaskFollowup(followupCtx, FollowupTaskInput{
					TaskID:     followupTaskID,
					ExternalID: followupExtID,
					Executor:   execImpl.Name(),
					AgentName:  route.AgentName,
					Channel:    ev.Channel,
					ThreadID:   ev.ThreadID,
					ActorID:    ev.ActorID,
					Content:    untrusted,
					Wake:       wake,
					Metadata:   meta,
				})
				switch {
				case fErr != nil:
					if autoAttachedFollowup && isExternalTaskNotFoundErr(fErr) {
						logger.Warn(ctx, "stale external task not found during auto-attached followup; closing local task and dispatching fresh task",
							zap.String("task_id", followupTaskID),
							zap.String("external_id", followupExtID),
							zap.Error(fErr),
						)
						if e.store != nil && followupTaskID != "" {
							_ = e.store.UpdateTaskStatus(ctx, followupTaskID, store.TaskStatusClosed, "", 0, "", "")
						}
						delete(meta, "followup_task_id")
						delete(meta, "followup_external_id")
					} else {
						return HandleResult{}, fErr
					}
				case isHandbackSignal(fRes.Status, fRes.Metadata) && meta[intake.MetaKeyHandbackReleased] != guard.MetaFlagTrue:
					releaseSub := !strings.EqualFold(strings.TrimSpace(fRes.Metadata[sdk.MetaKeyHandbackReleaseSubscription]), "false")
					e.releaseSubscriptionOnHandback(ctx, p, followupTaskID, fRes.Metadata[sdk.MetaKeyHandbackReason], releaseSub)
					return e.runPostInitPipeline(ctx, p)
				default:
					p.executed = true
					durationMS := time.Since(start).Milliseconds()
					disp := sdk.DispatchResult{
						Executor:     execImpl.Name(),
						AgentName:    route.AgentName,
						Output:       fRes.Output,
						ExternalID:   fRes.ExternalID,
						AsyncPending: true,
						Metadata:     fRes.Metadata,
						DurationMS:   durationMS,
					}
					return HandleResult{
						RequestID:           ev.RequestID,
						Status:              TaskStatusDispatched,
						Route:               route,
						Reply:               "",
						SuppressSourceReply: true,
						Dispatch:            &disp,
						GateState:           &gate,
						DurationMS:          durationMS,
					}, nil
				}
			}
		}
	}

	var (
		stormFlight *intake.StormFlight
		isLeader    bool
	)
	if meta[intake.MetaKeySubscribedFollowup] != guard.MetaFlagTrue {
		var ex *stageExit
		stormFlight, isLeader, ex = e.stormStage(ctx, p, untrusted)
		if ex != nil {
			if ex.keepClaim {
				p.executed = true
			}
			return ex.result, ex.err
		}
		if isLeader && stormFlight != nil {
			defer func() {
				e.stormCoalescer.CompleteFlightContext(context.WithoutCancel(ctx), stormFlight, sdk.DispatchResult{}, "", retErr)
			}()
		}
	}

	e.startDeferredProgress(ctx, p)
	dispRes, exit := e.runExecutor(ctx, p, execImpl, agentCfg, rendered, instruction, systemPrompt)
	if exit != nil {
		return exit.result, exit.err
	}

	if isHandbackSignal("", dispRes.Metadata) && meta[intake.MetaKeyHandbackReleased] != guard.MetaFlagTrue && p.subscription != nil {
		releaseSub := !strings.EqualFold(strings.TrimSpace(dispRes.Metadata[sdk.MetaKeyHandbackReleaseSubscription]), "false")
		e.releaseSubscriptionOnHandback(ctx, p, p.subscription.Subscription.TaskID, dispRes.Metadata[sdk.MetaKeyHandbackReason], releaseSub)
		return e.runPostInitPipeline(ctx, p)
	}

	dispRes, exit = e.applyAfterResultHooks(ctx, p, dispRes, meta)
	if exit != nil {
		return exit.result, exit.err
	}
	dispRes = e.consolidateStormLeader(ctx, p, stormFlight, isLeader, dispRes)

	if dispRes.AsyncPending {
		return e.completeAsyncDispatch(ctx, ev, route, gate, dispRes, meta, start)
	}
	if boundTaskID := strings.TrimSpace(guard.NonEmpty(meta[sdk.MetaKeyTaskID], dispRes.Metadata[sdk.MetaKeyTaskID])); boundTaskID != "" {
		e.ensureOwnerThreadSubscription(ctx, ev, boundTaskID, route.AgentName, meta)
	}

	output := dispRes.Output

	liveGate := gate
	if e.store != nil {
		if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
			liveGate = gs
		}
	}

	if e.Radar().ShouldInterceptIntoDMDraft(ev, route, liveGate, meta) {
		return e.Radar().InterceptRadarDMDraft(ctx, ev, route, liveGate, dispRes, output, meta, start)
	}

	if exit := e.verifyPreSendMandateStage(ctx, ev, route, liveGate, meta, e.isExternalAutoReply(ev), start); exit != nil {
		return exit.result, exit.err
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "ok", fmt.Sprintf("executor=%s", dispRes.Executor), durationMS)

	return HandleResult{
		RequestID:  ev.RequestID,
		Status:     "ok",
		Route:      route,
		Reply:      output,
		Dispatch:   &dispRes,
		GateState:  &liveGate,
		DurationMS: durationMS,
	}, nil
}

// runExecutor prepares an isolated worktree, invokes the executor under the subprocess budget,
// and records usage. Returns a stageExit with a zero-cost result on failure.
func (e *Engine) runExecutor(ctx context.Context, p *dispatchPipeline, execImpl sdk.Executor, agentCfg config.AgentConfig, rendered, instruction, systemPrompt string) (sdk.DispatchResult, *stageExit) {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start

	resolvedCWD, releaseWT, wtErr := e.prepareExecutorCWD(ctx, execImpl, route.AgentName, agentCfg, guard.NonEmpty(route.Body, ev.Text), ev.Channel, ev.RequestID, meta)
	if wtErr != nil {
		e.recordAudit(ctx, ev.ActorID, "event.worktree", route.AgentName, "error", logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return sdk.DispatchResult{}, &stageExit{err: wtErr}
	}
	defer releaseWT()

	resolvedCaps := sdk.ResolveExecutorCapabilities(execImpl)
	if !agentCfg.IsolateWorktree && e.store != nil && strings.TrimSpace(meta[sdk.MetaKeyTaskID]) == "" {
		if _, isOrch := execImpl.(sdk.SessionOrchestrator); !isOrch && resolvedCaps.SupportsTaskBinding() {
			if _, bindErr := execrt.EnsureDispatchTask(ctx, e.store, route.AgentName, guard.NonEmpty(route.Body, ev.Text), ev.Channel, ev.RequestID, meta); bindErr != nil {
				logger.Warn(ctx, "failed ensuring dispatch task binding for solo executor",
					zap.String("agent", route.AgentName),
					zap.String("executor", execImpl.Name()),
					zap.String("error", logger.RedactSecrets(bindErr.Error())),
				)
			}
		}
	}
	if e.store != nil && strings.TrimSpace(meta[sdk.MetaKeyTaskID]) != "" {
		if updatedTask, snapErr := e.attachTaskMandateSnapshot(ctx, meta[sdk.MetaKeyTaskID], route.AgentName, p.gate, ev.ActorID, ev.Channel, ev.ThreadID, meta); snapErr == nil && updatedTask.PolicyVersion != "" {
			meta[MetaKeyPolicyVersion] = updatedTask.PolicyVersion
		}
	}

	renderMode := ""
	if cfg := e.currentConfig(); cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	req, instructionsHash := buildDispatchRequest(
		execImpl,
		agentCfg,
		ev.RequestID,
		route.AgentName,
		ev.Channel,
		ev.ThreadID,
		resolvedCWD,
		systemPrompt,
		instruction,
		p.untrusted,
		rendered,
		meta,
		renderMode,
	)

	logger.Info(ctx, "dispatching event to executor",
		zap.String("agent", route.AgentName),
		zap.String("executor", execImpl.Name()),
		zap.String("channel", ev.Channel),
	)

	humanPriority := execrt.IsHumanPriorityContext(ctx)
	interactiveExec := (execrt.IsInteractiveExecution(ctx) || humanPriority) && !guard.IsDeferredReplayContext(ctx)
	execCtx := sdk.WithInstructionsHash(sdk.WithAgentName(ctx, route.AgentName), instructionsHash)
	if cfg := e.currentConfig(); cfg != nil {
		if reqTools := cfg.EffectiveRequireApprovalTools(route.AgentName); len(reqTools) > 0 {
			execCtx = guard.WithRequireApprovalTools(execCtx, reqTools)
		}
	}
	if humanPriority {
		execCtx = execrt.WithHumanPriority(execCtx, true)
	}
	runCtx, runCancel := context.WithCancel(execCtx)
	defer runCancel()
	unregRun := e.registerActiveRun(ev, route.AgentName, execImpl, req, runCancel)
	defer unregRun()
	dispRes, err := e.executeWithSubprocessBudget(runCtx, execImpl, req, interactiveExec)
	if err != nil {
		if exit := e.handleToolApprovalInterception(ctx, p, execImpl, dispRes, err); exit != nil {
			return sdk.DispatchResult{}, exit
		}
		e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "error", err.Error(), time.Since(start).Milliseconds())
		return sdk.DispatchResult{}, &stageExit{err: errcode.ErrExecutorFailed.WithMsg(err.Error()).Wrap(err)}
	}
	p.executed = true
	e.recordUsage(ctx, ev.ActorID, route.AgentName, dispRes)
	return dispRes, nil
}

func (e *Engine) handleToolApprovalInterception(
	ctx context.Context,
	p *dispatchPipeline,
	execImpl sdk.Executor,
	dispRes sdk.DispatchResult,
	execErr error,
) *stageExit {
	var toolAprErr *guard.ToolApprovalRequiredError
	isToolApproval := errors.As(execErr, &toolAprErr) ||
		(dispRes.Metadata != nil && dispRes.Metadata[guard.MetaKeyToolApprovalRequired] == guard.MetaFlagTrue)
	if !isToolApproval {
		return nil
	}

	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	if e.store == nil {
		return &stageExit{err: errcode.ErrGateBlocked.WithMsg(execErr.Error()).Wrap(execErr)}
	}

	p.executed = true
	e.recordUsage(ctx, ev.ActorID, route.AgentName, dispRes)

	var (
		toolName         string
		argsJSON         string
		toolCallID       string
		executorName     string
		continuationJSON string
	)
	if toolAprErr != nil {
		toolName = strings.TrimSpace(toolAprErr.ToolName)
		argsJSON = toolAprErr.ArgsJSON
		toolCallID = strings.TrimSpace(toolAprErr.ToolCallID)
		executorName = strings.TrimSpace(toolAprErr.Executor)
		continuationJSON = toolAprErr.ContinuationJSON
	}
	if dispRes.Metadata != nil {
		if toolName == "" {
			toolName = strings.TrimSpace(dispRes.Metadata[store.ApprovalMetaToolName])
		}
		if argsJSON == "" {
			argsJSON = dispRes.Metadata[store.ApprovalMetaToolArgsJSON]
		}
		if toolCallID == "" {
			toolCallID = strings.TrimSpace(dispRes.Metadata[store.ApprovalMetaToolCallID])
		}
		if executorName == "" {
			executorName = strings.TrimSpace(dispRes.Metadata[store.ApprovalMetaToolExecutor])
		}
		if continuationJSON == "" {
			continuationJSON = dispRes.Metadata[store.ApprovalMetaToolContinuationJSON]
		}
	}
	if executorName == "" && execImpl != nil {
		executorName = execImpl.Name()
	}

	payload, summary := buildToolApprovalPayloadAndSummary(
		ev.Channel,
		ev.ThreadID,
		route.AgentName,
		guard.TruncateRunes(p.untrusted, 1000),
		ev.Text,
		meta,
		toolName,
		argsJSON,
		toolCallID,
		executorName,
		continuationJSON,
		dispRes.Attention,
	)
	subject := fmt.Sprintf("Tool approval: %s", guard.NonEmpty(toolName, "unknown_tool"))
	apr, aprErr := e.RequestApproval(ctx, store.ApprovalKindToolApproval, route.AgentName, subject, payload, ev.Channel, ev.ThreadID)
	if aprErr != nil {
		e.recordAudit(ctx, ev.ActorID, auditActionToolApproval, route.AgentName, approvalAuditError, logger.RedactSecrets(aprErr.Error()), time.Since(start).Milliseconds())
		return &stageExit{err: aprErr}
	}

	e.deliverApprovalCard(ctx, apr, ev, summary)
	att := AttentionFromApproval(apr, e.MintActionConfirmURL(apr))
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, auditActionToolApproval, apr.ID, metricStatusPendingApproval,
		fmt.Sprintf("tool=%s agent=%s fp=%s", toolName, route.AgentName, apr.TargetFingerprint), durationMS)

	replyPrefix := ""
	if cfg := e.currentConfig(); cfg != nil {
		replyPrefix = strings.TrimSpace(cfg.Identity.ReplyPrefix)
	}
	reply := fmt.Sprintf("Tool %q requires approval (%s).", toolName, apr.ID)
	if replyPrefix != "" {
		reply = replyPrefix + " " + reply
	}
	return &stageExit{
		result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusPendingApproval,
			Route:               route,
			Reply:               reply,
			SuppressSourceReply: true,
			Dispatch:            &dispRes,
			Attention:           att,
			GateState:           &p.gate,
			Approval:            &apr,
			DurationMS:          durationMS,
		},
	}
}

func buildToolApprovalPayloadAndSummary(
	channel string,
	threadID string,
	agentName string,
	prompt string,
	originalText string,
	srcMeta map[string]string,
	toolName string,
	argsJSON string,
	toolCallID string,
	executorName string,
	continuationJSON string,
	attHint *sdk.Attention,
) (ApprovalPayload, string) {
	aprMeta := cloneMap(srcMeta)
	delete(aprMeta, guard.MetaTrustedControlPlane)
	delete(aprMeta, config.MetaKeyOutboxAuthToken)
	delete(aprMeta, config.MetaKeyWorkerBinDir)

	aprMeta[store.ApprovalMetaToolName] = strings.TrimSpace(toolName)
	aprMeta[store.ApprovalMetaToolArgsJSON] = argsJSON
	if strings.TrimSpace(toolCallID) != "" {
		aprMeta[store.ApprovalMetaToolCallID] = strings.TrimSpace(toolCallID)
	}
	aprMeta[store.ApprovalMetaToolChannel] = strings.TrimSpace(channel)
	aprMeta[store.ApprovalMetaToolThreadID] = strings.TrimSpace(threadID)
	if strings.TrimSpace(executorName) != "" {
		aprMeta[store.ApprovalMetaToolExecutor] = strings.TrimSpace(executorName)
	}
	if strings.TrimSpace(continuationJSON) != "" {
		aprMeta[store.ApprovalMetaToolContinuationJSON] = continuationJSON
	}

	redactedArgs := logger.RedactSecrets(guard.NonEmpty(strings.TrimSpace(argsJSON), "{}"))
	if len(redactedArgs) > 320 {
		redactedArgs = guard.TruncateRunes(redactedArgs, 320)
	}
	question := fmt.Sprintf("Approve sensitive tool %q for agent %q?", toolName, agentName)
	detail := fmt.Sprintf("Tool: %s\nAgent: %s\nArgs: %s", toolName, agentName, redactedArgs)
	if attHint != nil && strings.TrimSpace(attHint.Question) != "" {
		question = strings.TrimSpace(attHint.Question)
	}
	att := sdk.Attention{
		Kind:     sdk.AttentionKindApproval,
		Question: question,
		Detail:   detail,
		Urgency:  "high",
	}
	if rawAtt, mErr := json.Marshal(att); mErr == nil {
		aprMeta["attention_json"] = string(rawAtt)
	}

	summaryLines := []string{
		fmt.Sprintf("Tool: `%s`", toolName),
		fmt.Sprintf("Agent: `%s`", agentName),
		fmt.Sprintf("Thread: `%s` (%s)", guard.NonEmpty(threadID, "-"), guard.NonEmpty(channel, "-")),
		fmt.Sprintf("Args: `%s`", redactedArgs),
	}
	payload := ApprovalPayload{
		TaskID:       strings.TrimSpace(aprMeta[sdk.MetaKeyTaskID]),
		Prompt:       prompt,
		OriginalText: originalText,
		Question:     question,
		Metadata:     aprMeta,
	}
	return payload, strings.Join(summaryLines, "\n")
}

// applyAfterResultHooks runs after_result hooks and returns the (possibly mutated) DispatchResult.
func (e *Engine) applyAfterResultHooks(ctx context.Context, p *dispatchPipeline, dispRes sdk.DispatchResult, meta map[string]string) (sdk.DispatchResult, *stageExit) {
	ev, route, start := p.ev, p.route, p.start
	plugins := e.currentPlugins()
	if plugins == nil {
		return dispRes, nil
	}
	output := dispRes.Output
	dec, hookErr := plugins.EvaluateHooks(ctx, sdk.HookStageAfterResult, sdk.HookPayload{
		Stage:      sdk.HookStageAfterResult,
		RequestID:  ev.RequestID,
		Channel:    ev.Channel,
		ActorID:    ev.ActorID,
		AgentName:  route.AgentName,
		Output:     output,
		Metadata:   meta,
		DurationMS: time.Since(start).Milliseconds(),
	})
	if hookErr != nil {
		return dispRes, &stageExit{err: hookErr}
	}
	if !dec.Allow {
		reason := guard.NonEmpty(dec.DenyReason, "response blocked by after_result hook")
		e.recordAudit(ctx, ev.ActorID, "event.after_result", route.AgentName, "denied", reason, time.Since(start).Milliseconds())
		return dispRes, &stageExit{err: errcode.ErrHookDenied.WithMsg(reason)}
	}
	if dec.MutatedText != "" {
		dispRes.Output = dec.MutatedText
	}
	return dispRes, nil
}

// consolidateStormLeader applies the storm-coalescing leader outcome to the result.
func (e *Engine) consolidateStormLeader(ctx context.Context, p *dispatchPipeline, stormFlight *intake.StormFlight, isLeader bool, dispRes sdk.DispatchResult) sdk.DispatchResult {
	if !isLeader || stormFlight == nil {
		return dispRes
	}
	output := dispRes.Output
	consolidated, followers := e.stormCoalescer.CompleteFlightContext(ctx, stormFlight, dispRes, output, nil)
	dispRes.Output = consolidated
	if len(followers) > 0 {
		if dispRes.Metadata == nil {
			dispRes.Metadata = make(map[string]string, 2)
		}
		dispRes.Metadata["storm_coalesced_count"] = fmt.Sprintf("%d", len(followers))
	}
	return dispRes
}

// HasSeenEventFor returns true if (channel, id) has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEventFor(ctx context.Context, channel, id string) bool {
	evID := strings.TrimSpace(id)
	if evID == "" {
		return false
	}
	if e.store != nil {
		chkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		seen, err := e.store.HasInboundDedup(chkCtx, channel, evID)
		if err == nil {
			return seen
		}
		logger.Warn(ctx, "persistent inbound dedup lookup failed; falling back to memory cache", zap.Error(err))
	}
	if strings.TrimSpace(channel) != "" {
		return e.dedup.Has(dedupFallbackKey(channel, evID))
	}
	return e.dedup.Has(evID) || e.dedup.Has(dedupFallbackKey("", evID))
}

// HasSeenEvent returns true if an event ID has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEvent(id string) bool {
	return e.HasSeenEventFor(context.Background(), "", id)
}

// ShouldSkipProgressContext evaluates ShouldSkipProgress using the caller's context.
func (e *Engine) ShouldSkipProgressContext(ctx context.Context, ev sdk.Event) bool {
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction") {
		return true
	}
	ctx = e.AttachSubprocessContext(ctx, ev)
	if e.hasResumableOwnerSubscription(ctx, ev) {
		return false
	}
	if e.CanSteerActiveRun(ctx, ev) {
		return true
	}
	preview, err := e.PreviewAdmission(ev)
	if err == nil && (preview.Decision == intake.AdmissionDecisionIgnored || preview.ObserveShadow) {
		return true
	}
	if e != nil && e.stormCoalescer != nil && e.stormCoalescer.Enabled() &&
		ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		symptom := composeUntrustedWithQuoted(ev.UntrustedPayload, preview.Route.Body, ev.Metadata[sdk.MetaKeyQuotedText])
		if e.stormCoalescer.MatchesActiveFlightContext(ctx, ev, preview.Route.AgentName, symptom, ev.Metadata) {
			return true
		}
	}
	return e.Radar().ShouldSkipRadarGroupProgress(ctx, ev)
}

// ShouldSkipProgress returns true when Stage-1 AdmissionFilter, observe shadow mode,
// or mention-radar DM_DRAFT / passive owner activity will not post a reply in the source thread.
func (e *Engine) ShouldSkipProgress(ev sdk.Event) bool {
	return e.ShouldSkipProgressContext(context.Background(), ev)
}

// dispatchPipeline carries the mutable state threaded through the dispatch stages.
type dispatchPipeline struct {
	executed           bool
	progressStarted    bool
	skipAdmissionNoise bool
	ev                 sdk.Event
	text               string
	meta               map[string]string
	rawEvent           sdk.Event
	rawText            string
	rawMeta            map[string]string
	route              intake.RouteResult
	gate               store.GateState
	untrusted          string
	overrideAgent      string
	subscription       *intake.ThreadSubscriptionResolution
	origTaskMeta       map[string]string
	start              time.Time
}

// ProgressStarter starts an optional channel progress card only after Stage-1 and Stage-2
// admission/intent gates allow execution.
type ProgressStarter func(ctx context.Context, ev sdk.Event, route intake.RouteResult) string

type progressStarterContextKey struct{}

// WithProgressStarter attaches a deferred progress-card starter callback to ctx.
func WithProgressStarter(ctx context.Context, fn ProgressStarter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressStarterContextKey{}, fn)
}

func progressStarterFromContext(ctx context.Context) ProgressStarter {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(progressStarterContextKey{}).(ProgressStarter)
	return fn
}

func (e *Engine) startDeferredProgress(ctx context.Context, p *dispatchPipeline) {
	if p == nil || p.progressStarted {
		return
	}
	p.progressStarted = true
	fn := progressStarterFromContext(ctx)
	if fn == nil {
		return
	}
	if cardRef := strings.TrimSpace(fn(ctx, p.ev, p.route)); cardRef != "" {
		if p.meta == nil {
			p.meta = make(map[string]string, 2)
		}
		p.meta["progress_card_message_id"] = cardRef
		if p.ev.Metadata == nil {
			p.ev.Metadata = make(map[string]string, 2)
		}
		p.ev.Metadata["progress_card_message_id"] = cardRef
	}
}

// stageExit carries a terminal pipeline outcome that short-circuits HandleEvent.
type stageExit struct {
	result    HandleResult
	err       error
	keepClaim bool // terminal success that must keep the dedup claim (e.g. storm-coalesced follower)
}

// stageAdmission implements Stage 1a (deterministic admission filter) and the oversized-payload truncation.
func (e *Engine) stageAdmission(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, text, meta := p.ev, p.text, p.meta

	cfg := e.currentConfig()
	if admFilter := e.currentAdmission(); admFilter != nil {
		adm := admFilter.EvaluateEventForSubscription(ev, p.skipAdmissionNoise)
		if adm.Decision == intake.AdmissionDecisionIgnore {
			durationMS := time.Since(p.start).Milliseconds()
			e.recordAdmissionDropMetric(adm.Reason)
			e.recordAudit(ctx, ev.ActorID, intake.AuditActionAdmissionIgnored, guard.NonEmpty(ev.Channel, "cli"), "ignored",
				fmt.Sprintf("reason=%s matched_rule=%s", adm.Reason, adm.MatchedRule), durationMS)
			return &stageExit{result: HandleResult{
				RequestID:  ev.RequestID,
				Status:     "ignored",
				Route:      adm.Route,
				DurationMS: durationMS,
			}}
		}
		if adm.Truncated {
			inlineOut := adm.Text
			if cfg != nil && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
				resID := intake.SanitizeRequestID(ev.RequestID)
				if archivePath, ok := archiveOversizedResource(ctx, cfg.Workspace.DataDir, resID, text); ok {
					meta["admission_archive_path"] = archivePath
					meta["admission_resource_id"] = resID
					inlineOut = admFilter.TruncateWithResource(text, adm.Route, resID)
				}
			}
			text = inlineOut
			ev.Text = inlineOut
			meta["admission_truncated"] = guard.MetaFlagTrue
		}
	}
	if cfg != nil && cfg.Admission.Enabled && ev.UntrustedPayload != "" {
		maxInline := cfg.Admission.MaxInlineChars
		if maxInline <= 0 {
			maxInline = intake.DefaultAdmissionMaxInlineChars
		}
		if bounded, payloadTrunc, _, _ := intake.TruncateInlineText(ev.UntrustedPayload, maxInline); payloadTrunc {
			if strings.TrimSpace(cfg.Workspace.DataDir) != "" {
				payloadResID := intake.SanitizeRequestID(ev.RequestID) + "-payload"
				if archivePath, ok := archiveOversizedResource(ctx, cfg.Workspace.DataDir, payloadResID, ev.UntrustedPayload); ok {
					meta["admission_payload_archive_path"] = archivePath
					meta["admission_payload_resource_id"] = payloadResID
					bounded, _, _, _ = intake.TruncateInlineTextWithResource(ev.UntrustedPayload, maxInline, payloadResID)
				}
			}
			ev.UntrustedPayload = bounded
			meta["admission_payload_truncated"] = guard.MetaFlagTrue
		}
	}

	p.ev, p.text, p.meta = ev, text, meta
	return nil
}

// stageBeforeRoute implements Stage 1b: before_route governance hooks. It may mutate
// p.text/p.meta and records p.overrideAgent for the router override later in the pipeline.
// A non-nil stageExit short-circuits HandleEvent (denied, error, or hook-requested fast reply).
func (e *Engine) stageBeforeRoute(ctx context.Context, p *dispatchPipeline) *stageExit {
	plugins := e.currentPlugins()
	if plugins == nil {
		return nil
	}
	text, meta := p.text, p.meta
	dec, err := plugins.EvaluateHooks(ctx, sdk.HookStageBeforeRoute, sdk.HookPayload{
		Stage:     sdk.HookStageBeforeRoute,
		RequestID: p.ev.RequestID,
		Channel:   p.ev.Channel,
		ActorID:   p.ev.ActorID,
		Text:      text,
		Metadata:  meta,
	})
	if err != nil {
		return &stageExit{err: err}
	}
	if !dec.Allow {
		reason := guard.NonEmpty(dec.DenyReason, "blocked at before_route")
		e.recordAudit(ctx, p.ev.ActorID, auditActionBeforeRoute, p.ev.Channel, "denied", reason, time.Since(p.start).Milliseconds())
		return &stageExit{err: errcode.ErrHookDenied.WithMsg(reason)}
	}
	if dec.MutatedText != "" {
		p.text = dec.MutatedText
	}
	mergeMap(meta, dec.ExtraMeta)
	p.meta = meta
	p.overrideAgent = strings.TrimSpace(dec.OverrideAgent)
	if dec.ShortCircuit {
		status := guard.NonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
		durationMS := time.Since(p.start).Milliseconds()
		e.recordAudit(ctx, p.ev.ActorID, auditActionBeforeRoute, guard.NonEmpty(p.ev.Channel, "cli"), status, "short-circuited by before_route hook", durationMS)
		return &stageExit{result: HandleResult{
			RequestID:  p.ev.RequestID,
			Status:     status,
			Reply:      dec.ShortCircuitReply,
			DurationMS: durationMS,
		}}
	}
	return nil
}

// stageGate implements Stage 4 (pause/gate enforcement, radar mode, Stage-2 intent
// classification, and ALL_MANUAL approval queueing). Sets p.gate.
func (e *Engine) stageGate(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start

	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return &stageExit{err: err}
	}
	p.gate = gate
	if gate.Paused {
		replyPrefix := ""
		if cfg := e.currentConfig(); cfg != nil {
			replyPrefix = cfg.Identity.ReplyPrefix
		}
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "workspace is paused", time.Since(start).Milliseconds())
		return &stageExit{
			result: HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      route,
				Reply:      fmt.Sprintf("%s Workspace is currently paused. Run '/resume' to continue.", replyPrefix),
				GateState:  &gate,
				DurationMS: time.Since(start).Milliseconds(),
			},
			err: errcode.ErrGateBlocked.WithMsg("workspace is paused"),
		}
	}
	if gate.RadarMode != "" && meta["radar_mode"] == "" {
		meta["radar_mode"] = gate.RadarMode
	}
	if e.router != nil && strings.TrimSpace(meta[guard.MetaKeyMandateFingerprint]) == "" {
		if fp, ok := e.router.RouteMandateFingerprint(route.AgentName, gate); ok {
			meta[guard.MetaKeyMandateFingerprint] = fp
		}
	}
	p.meta = meta
	p.route = route

	if ex := e.classifyAmbiguousIntent(ctx, p); ex != nil {
		return ex
	}
	e.applyDispatchPolicyStage(ctx, p)
	e.clampSubscribedPrivileges(p)
	if ex := e.checkDispatchPolicyOpsStage(ctx, p, false, ""); ex != nil {
		return ex
	}
	return e.queueAllManualApproval(ctx, p)
}

func (e *Engine) stageBeforeDispatch(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start

	untrusted := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
	var hookMutatedText, hookMutatedMeta bool
	if plugins := e.currentPlugins(); plugins != nil {
		dec, err := plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
			Stage:     sdk.HookStageBeforeDispatch,
			RequestID: ev.RequestID,
			Channel:   ev.Channel,
			ActorID:   ev.ActorID,
			AgentName: route.AgentName,
			Text:      untrusted,
			Metadata:  meta,
		})
		if err != nil {
			return &stageExit{err: err}
		}
		if !dec.Allow {
			reason := guard.NonEmpty(dec.DenyReason, "blocked at before_dispatch")
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeDispatch, route.AgentName, "denied", reason, time.Since(start).Milliseconds())
			return &stageExit{err: errcode.ErrHookDenied.WithMsg(reason)}
		}
		if dec.MutatedText != "" {
			untrusted = dec.MutatedText
			hookMutatedText = true
		}
		if len(dec.ExtraMeta) > 0 {
			hookMutatedMeta = true
		}
		mergeMap(meta, dec.ExtraMeta)
		if dec.ShortCircuit {
			status := guard.NonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
			durationMS := time.Since(start).Milliseconds()
			e.recordAudit(ctx, ev.ActorID, auditActionBeforeDispatch, route.AgentName, status, "short-circuited by before_dispatch hook", durationMS)
			return &stageExit{
				result: HandleResult{
					RequestID:  ev.RequestID,
					Status:     status,
					Route:      route,
					Reply:      dec.ShortCircuitReply,
					GateState:  &p.gate,
					DurationMS: durationMS,
				},
			}
		}
	}
	p.untrusted = untrusted
	p.meta = meta
	if hookMutatedText || hookMutatedMeta {
		if ex := e.checkDispatchPolicyOpsStage(ctx, p, hookMutatedText, untrusted); ex != nil {
			return ex
		}
	}
	return nil
}

// stageExecutor implements Stage 6 budget hard-stop plus executor resolution.
func (e *Engine) stageExecutor(ctx context.Context, p *dispatchPipeline) (sdk.Executor, *stageExit) {
	ev, route, gate, start := p.ev, p.route, p.gate, p.start

	if err := e.checkBudget(ctx, ev.ActorID, route.AgentName, start); err != nil {
		replyPrefix := ""
		if cfg := e.currentConfig(); cfg != nil {
			replyPrefix = cfg.Identity.ReplyPrefix
		}
		return nil, &stageExit{
			result: HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      route,
				Reply:      fmt.Sprintf("%s %s", replyPrefix, err.Error()),
				GateState:  &gate,
				DurationMS: time.Since(start).Milliseconds(),
			},
			err: err,
		}
	}

	execName := e.resolveExecutorName(route.AgentName, gate.ExecutorType)
	plugins := e.currentPlugins()
	if plugins == nil {
		return nil, &stageExit{err: errcode.ErrExecutorFailed.
			WithMsg("executor plugin host is not configured").
			WithHint("initialize the kernel with a plugin host or register a builtin executor")}
	}
	execImpl, ok := plugins.ResolveExecutor(execName)
	if !ok {
		return nil, &stageExit{err: errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName)).
			WithHint("configure executor.type to echo, openai, cli, pi, or a loaded plugin name")}
	}
	return execImpl, nil
}

// retrieveKnowledge performs the fail-open pre-dispatch knowledge lookup, setting kb metadata on p.meta.
func (e *Engine) retrieveKnowledge(ctx context.Context, p *dispatchPipeline, untrusted string) string {
	ev, meta, route := p.ev, p.meta, p.route
	_ = ev
	cfg := e.currentConfig()
	if kr := e.knowledgeRetriever(); kr != nil && cfg != nil && cfg.Knowledge.Enabled && cfg.Knowledge.Inject.IsEnabled() {
		kbQuery := buildKBRetrievalQuery(route.Body, meta[sdk.MetaKeyQuotedText], meta[guard.MetaVisionOCRText], untrusted)
		if meta[guard.MetaKeyIntent] == intake.IntentKBQA {
			if pubHit, pubErr := kr.RetrieveForDispatch(
				ctx,
				kbQuery,
				cfg.Knowledge.Inject.TopK,
				cfg.Knowledge.Inject.MaxChars,
				false,
			); pubErr == nil && strings.TrimSpace(pubHit) != "" {
				meta["kb_published_hit"] = guard.MetaFlagTrue
				return pubHit
			}
		}
		retrieved, kbErr := kr.RetrieveForDispatch(
			ctx,
			kbQuery,
			cfg.Knowledge.Inject.TopK,
			cfg.Knowledge.Inject.MaxChars,
			cfg.Knowledge.Inject.IncludeCuratedDrafts,
		)
		if kbErr != nil {
			logger.Warn(ctx, "fail-open pre-dispatch knowledge retrieval failed",
				zap.String("error", logger.RedactSecrets(kbErr.Error())),
			)
			return ""
		}
		return retrieved
	}
	return ""
}

// stormStage performs storm-coalescing acquisition for group alerts. On a coalesced follower
// it returns a terminal stageExit marked keepClaim (the follower's dedup claim must survive).
func (e *Engine) stormStage(ctx context.Context, p *dispatchPipeline, untrusted string) (*intake.StormFlight, bool, *stageExit) {
	ev, route, meta, gate, start := p.ev, p.route, p.meta, p.gate, p.start

	if e.stormCoalescer == nil ||
		!e.stormCoalescer.Enabled() ||
		!strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) ||
		e.Radar().ShouldInterceptIntoDMDraft(ev, route, gate, meta) {
		return nil, false, nil
	}
	var stormHints []string
	if e.router != nil {
		if agCfg, ok := e.router.AgentConfig(route.AgentName); ok {
			stormHints = agCfg.StormKeywords
		}
	}
	var coalesced bool
	flight, isLeader, coalesced := e.stormCoalescer.AcquireOrCoalesceWithHintsContext(ctx, ev, route.AgentName, untrusted, meta, stormHints)
	if coalesced && flight != nil {
		if waitErr := flight.Wait(ctx); waitErr != nil {
			return nil, false, &stageExit{err: waitErr}
		}
		leaderDisp, leaderReply, leaderThreadID, leaderErr := flight.Outcome()
		if leaderErr != nil {
			return nil, false, &stageExit{
				err: errcode.ErrExecutorFailed.
					WithMsg(logger.RedactSecrets(leaderErr.Error())).
					Wrap(leaderErr),
			}
		}
		durationMS := time.Since(start).Milliseconds()
		sameThread := strings.TrimSpace(ev.ThreadID) != "" && ev.ThreadID == leaderThreadID
		followerReply := leaderReply
		if !sameThread {
			followerReply = intake.FormatCrossThreadFollowerReply(leaderDisp.Output, ev)
		}
		e.recordAudit(ctx, ev.ActorID, "event.storm_coalesced", route.AgentName, intake.MetricStatusCoalesced,
			fmt.Sprintf("leader_thread=%s same_thread=%v", leaderThreadID, sameThread), durationMS)
		return nil, false, &stageExit{result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              intake.MetricStatusCoalesced,
			Route:               route,
			Reply:               followerReply,
			SuppressSourceReply: sameThread,
			Dispatch:            &leaderDisp,
			GateState:           &gate,
			DurationMS:          durationMS,
		}, keepClaim: true}
	}
	return flight, isLeader, nil
}

func (e *Engine) completeAsyncDispatch(
	ctx context.Context,
	ev sdk.Event,
	route intake.RouteResult,
	gate store.GateState,
	dispRes sdk.DispatchResult,
	meta map[string]string,
	start time.Time,
) (HandleResult, error) {
	if e.store != nil {
		task, err := e.persistAsyncDispatchTask(ctx, ev, route.AgentName, dispRes, meta)
		if err != nil {
			return HandleResult{}, err
		}
		if dispRes.Metadata == nil {
			dispRes.Metadata = make(map[string]string, 2)
		}
		if task.ID != "" {
			dispRes.Metadata[sdk.MetaKeyTaskID] = task.ID
		}
	}
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		ev.ActorID,
		"event.dispatch_async",
		route.AgentName,
		TaskStatusDispatched,
		fmt.Sprintf("executor=%s external_id=%s", dispRes.Executor, guard.NonEmpty(dispRes.ExternalID, "-")),
		durationMS,
	)
	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              TaskStatusDispatched,
		Route:               route,
		Reply:               "",
		SuppressSourceReply: true,
		Dispatch:            &dispRes,
		GateState:           &gate,
		DurationMS:          durationMS,
	}, nil
}

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// composeDispatch builds the fenced payload, rendered prompt, agent config, and system prompt for the executor.
func (e *Engine) composeDispatch(p *dispatchPipeline, untrusted, knowledgeCtx string) (string, string, config.AgentConfig, string) {
	ev, meta, route := p.ev, p.meta, p.route
	instruction := fmt.Sprintf("Respond concisely as agent %q following your SOUL.md boundaries.", route.AgentName)
	payload := PromptPayload{
		SourceLabel:      nonEmpty(ev.Channel, "cli"),
		UntrustedContent: untrusted,
		KnowledgeContext: knowledgeCtx,
		Instruction:      instruction,
		Meta:             meta,
	}
	rendered := payload.Render(e.cfg.Executor.RenderMode)
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	systemPrompt := e.cfg.ReadAgentSoul(canonicalAgent)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if addendum := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); addendum != "" {
			if systemPrompt != "" {
				systemPrompt = systemPrompt + "\n\n---\n\n" + addendum
			} else {
				systemPrompt = addendum
			}
		}
	}
	return rendered, instruction, agentCfg, systemPrompt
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
					promCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxFinalizeTimeout)
					if promErr := e.store.PromoteInboundDedup(promCtx, ev.Channel, claimedDedupID, store.InboundDedupAccepted, dedupTTL); promErr != nil {
						logger.Warn(ctx, "failed promoting inbound dedup claim to accepted", zap.Error(promErr))
					}
					cancel()
				}
			} else {
				if claimedStoreDedup && e.store != nil {
					delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxFinalizeTimeout)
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
			if e.cfg != nil {
				dedupTTL = e.cfg.Outbox.DedupTTLDuration()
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
			if isDeferredReplayContext(ctx) && existingDecision == store.InboundDedupInFlight {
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
	if !isVisionEnriched(ctx) && e.vision != nil && e.vision.Enabled() && len(ev.Attachments) > 0 {
		ev = e.vision.EnrichEvent(ctx, e.resolveChannelWithContext(ctx, ev.Channel), ev)
		ctx = withVisionEnriched(ctx)
	}

	text := ev.Text
	meta := cloneMap(ev.Metadata)
	delete(meta, MetaTrustedControlPlane)

	// Track A passive stream observation: auto-resolve pending group draft_reply items when owner replies or reacts in group.
	if strings.EqualFold(strings.TrimSpace(ev.Kind), "reaction") {
		if e.isConfiguredOwner(ev.ActorID) {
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
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) && e.isConfiguredOwner(ev.ActorID) {
		if _, obsErr := e.ObserveOwnerGroupActivity(ctx, ev); obsErr != nil {
			logger.Warn(ctx, "failed observing owner group activity for radar auto-resolve", zap.Error(obsErr))
		}
	}
	meta["request_id"] = ev.RequestID
	if ev.Channel != "" {
		meta["channel"] = ev.Channel
	}
	if ev.ActorID != "" {
		meta["actor_id"] = ev.ActorID
	}
	if ev.ThreadID != "" && meta["thread_id"] == "" {
		meta["thread_id"] = ev.ThreadID
	}
	if e.cfg.Identity.ReplyPrefix != "" && meta["reply_prefix"] == "" {
		meta["reply_prefix"] = e.cfg.Identity.ReplyPrefix
	}
	if e.cfg.Trackers.FeishuBase != nil && e.cfg.Trackers.FeishuBase.Enabled {
		// Never place live credentials (base tokens) into model-visible prompt metadata.
		if e.cfg.Trackers.FeishuBase.TableID != "" && meta["default_table_id"] == "" {
			meta["default_table_id"] = e.cfg.Trackers.FeishuBase.TableID
		}
	}

	_, extractedQuote := SplitQuotedUtterance(ev)
	if extractedQuote != "" && strings.TrimSpace(meta[sdk.MetaKeyQuotedText]) == "" {
		meta[sdk.MetaKeyQuotedText] = extractedQuote
	}

	p = &dispatchPipeline{start: start, ev: ev, text: text, meta: meta}
	if ex := e.stageAdmission(ctx, p); ex != nil {
		return ex.result, ex.err
	}

	// Stage 1b: deterministic admission is now enforced inside stageAdmission.
	if ex := e.stageBeforeRoute(ctx, p); ex != nil {
		return ex.result, ex.err
	}
	ev, text, meta = p.ev, p.text, p.meta

	// Stage 2: deterministic zero-token event-aware routing.
	evForRoute := ev
	evForRoute.Text = text
	evForRoute.Metadata = meta
	route := e.router.RouteEvent(evForRoute)
	if route.Mode != RouteModeControl && !route.BlockedExclusive {
		if resumedRoute, resumed := e.tryResumeAwaitingClue(ctx, p, route); resumed {
			route = resumedRoute
			ev, meta = p.ev, p.meta
		}
	}
	if route.Mode == RouteModeIgnore {
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "ignored",
			Route:      route,
			DurationMS: time.Since(start).Milliseconds(),
		}, nil
	}

	// Stage 3: deterministic control commands (/status, /help, /digest, /gate, /pause, /resume).
	if route.Mode == RouteModeControl {
		return e.handleControl(ctx, ev, route, start)
	}

	// Suppress unwanted bot replies when a configured owner replies to colleagues in a group without addressing XTwin.
	if strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) && e.isConfiguredOwner(ev.ActorID) && !e.isBotAddressedInGroup(ev, route) && meta["awaiting_clue_resumed"] != metaFlagTrue {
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
			meta[MetaKeyAutoReply] = metaFlagTrue
		} else {
			meta[MetaKeyAutoReply] = metaFlagFalse
		}
	}
	p.meta = meta
	p.route = route

	// Stage 3b: route-level observe shadow mode (zero LLM execution, zero approvals, zero external reply).
	if e.resolveAgentAdmissionMode(route.AgentName) == config.AdmissionModeObserve {
		durationMS := time.Since(start).Milliseconds()
		e.recordObserveShadowMetric()
		matchedRule := "agent.admission_mode=observe"
		if meta["admission_truncated"] == metaFlagTrue {
			matchedRule = "max_inline_chars,agent.admission_mode=observe"
		}
		summary := fmt.Sprintf("agent=%s channel=%s reason=admission_mode_observe matched_rule=%s",
			route.AgentName, nonEmpty(ev.Channel, "cli"), matchedRule)
		e.recordAudit(ctx, ev.ActorID, auditActionObserveShadow, route.AgentName, "observe_shadow", summary, durationMS)
		return HandleResult{
			RequestID:  ev.RequestID,
			Status:     "observe_shadow",
			Route:      route,
			Reply:      "",
			DurationMS: durationMS,
		}, nil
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
	rendered, instruction, agentCfg, systemPrompt := e.composeDispatch(p, untrusted, knowledgeCtx)

	autoAttachedFollowup := false
	isDirectDM := strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeDirect)
	if !isDirectDM &&
		strings.TrimSpace(meta["followup_task_id"]) == "" &&
		strings.TrimSpace(meta["followup_external_id"]) == "" &&
		!strings.EqualFold(strings.TrimSpace(meta["force_new_task"]), metaFlagTrue) {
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
				e.startDeferredProgress(ctx, p)
				wake := !strings.EqualFold(strings.TrimSpace(meta["wake"]), "false")
				fRes, fErr := e.AppendTaskFollowup(ctx, FollowupTaskInput{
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
				if fErr != nil {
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
				} else {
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

	stormFlight, isLeader, ex := e.stormStage(ctx, p, untrusted)
	if ex != nil {
		if ex.keepClaim {
			p.executed = true
		}
		return ex.result, ex.err
	}
	if isLeader && stormFlight != nil {
		defer func() {
			e.stormCoalescer.CompleteFlight(stormFlight, sdk.DispatchResult{}, "", retErr)
		}()
	}

	e.startDeferredProgress(ctx, p)
	dispRes, exit := e.runExecutor(ctx, p, execImpl, agentCfg, rendered, instruction, systemPrompt)
	if exit != nil {
		return exit.result, exit.err
	}

	dispRes, exit = e.applyAfterResultHooks(ctx, p, dispRes, meta)
	if exit != nil {
		return exit.result, exit.err
	}
	dispRes = e.consolidateStormLeader(p, stormFlight, isLeader, dispRes)

	if dispRes.AsyncPending {
		return e.completeAsyncDispatch(ctx, ev, route, gate, dispRes, meta, start)
	}

	output := dispRes.Output

	liveGate := gate
	if e.store != nil {
		if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
			liveGate = gs
		}
	}

	if e.shouldInterceptIntoDMDraft(ev, route, liveGate, meta) {
		return e.interceptRadarDMDraft(ctx, ev, route, liveGate, dispRes, output, meta, start)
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

	resolvedCWD, releaseWT, wtErr := e.prepareAgentIsolatedWorktree(ctx, route.AgentName, agentCfg, nonEmpty(route.Body, ev.Text), ev.Channel, ev.RequestID, meta)
	if wtErr != nil {
		e.recordAudit(ctx, ev.ActorID, "event.worktree", route.AgentName, "error", logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return sdk.DispatchResult{}, &stageExit{err: wtErr}
	}
	defer releaseWT()

	if !agentCfg.IsolateWorktree && e.store != nil && strings.TrimSpace(meta["task_id"]) == "" {
		if _, isOrch := execImpl.(sdk.SessionOrchestrator); !isOrch && !strings.EqualFold(strings.TrimSpace(execImpl.Name()), "echo") {
			if _, bindErr := EnsureDispatchTask(ctx, e.store, route.AgentName, nonEmpty(route.Body, ev.Text), ev.Channel, ev.RequestID, meta); bindErr != nil {
				logger.Warn(ctx, "failed ensuring dispatch task binding for solo executor",
					zap.String("agent", route.AgentName),
					zap.String("executor", execImpl.Name()),
					zap.String("error", logger.RedactSecrets(bindErr.Error())),
				)
			}
		}
	}

	reqMeta := applyOrchestratorTargetMeta(meta, agentCfg.OrchestratorTarget)
	req := sdk.DispatchRequest{
		RequestID:        ev.RequestID,
		AgentName:        route.AgentName,
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		CWD:              resolvedCWD,
		Model:            agentCfg.Model,
		ToolsAllowlist:   agentCfg.Tools,
		SystemPrompt:     systemPrompt,
		Instruction:      instruction,
		UntrustedContent: p.untrusted,
		RenderedPrompt:   rendered,
		RenderMode:       e.cfg.Executor.RenderMode,
		Metadata:         reqMeta,
	}

	logger.Info(ctx, "dispatching event to executor",
		zap.String("agent", route.AgentName),
		zap.String("executor", execImpl.Name()),
		zap.String("channel", ev.Channel),
	)

	interactiveExec := IsInteractiveExecution(ctx) && !isDeferredReplayContext(ctx)
	dispRes, err := e.executeWithSubprocessBudget(sdk.WithAgentName(ctx, route.AgentName), execImpl, req, interactiveExec)
	if err != nil {
		e.recordAudit(ctx, ev.ActorID, "event.execute", route.AgentName, "error", err.Error(), time.Since(start).Milliseconds())
		return sdk.DispatchResult{}, &stageExit{err: errcode.ErrExecutorFailed.WithMsg(err.Error()).Wrap(err)}
	}
	p.executed = true
	e.recordUsage(ctx, ev.ActorID, route.AgentName, dispRes)
	return dispRes, nil
}

// applyAfterResultHooks runs after_result hooks and returns the (possibly mutated) DispatchResult.
func (e *Engine) applyAfterResultHooks(ctx context.Context, p *dispatchPipeline, dispRes sdk.DispatchResult, meta map[string]string) (sdk.DispatchResult, *stageExit) {
	ev, route, start := p.ev, p.route, p.start
	if e.plugins == nil {
		return dispRes, nil
	}
	output := dispRes.Output
	dec, hookErr := e.plugins.EvaluateHooks(ctx, sdk.HookStageAfterResult, sdk.HookPayload{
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
		reason := nonEmpty(dec.DenyReason, "response blocked by after_result hook")
		e.recordAudit(ctx, ev.ActorID, "event.after_result", route.AgentName, "denied", reason, time.Since(start).Milliseconds())
		return dispRes, &stageExit{err: errcode.ErrHookDenied.WithMsg(reason)}
	}
	if dec.MutatedText != "" {
		dispRes.Output = dec.MutatedText
	}
	return dispRes, nil
}

// consolidateStormLeader applies the storm-coalescing leader outcome to the result.
func (e *Engine) consolidateStormLeader(p *dispatchPipeline, stormFlight *StormFlight, isLeader bool, dispRes sdk.DispatchResult) sdk.DispatchResult {
	if !isLeader || stormFlight == nil {
		return dispRes
	}
	output := dispRes.Output
	consolidated, followers := e.stormCoalescer.CompleteFlight(stormFlight, dispRes, output, nil)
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
	preview, err := e.PreviewAdmission(ev)
	if err == nil && (preview.Decision == AdmissionDecisionIgnored || preview.ObserveShadow) {
		return true
	}
	if e != nil && e.stormCoalescer != nil && e.stormCoalescer.Enabled() &&
		ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		symptom := composeUntrustedWithQuoted(ev.UntrustedPayload, preview.Route.Body, ev.Metadata[sdk.MetaKeyQuotedText])
		if e.stormCoalescer.MatchesActiveFlight(ev, preview.Route.AgentName, symptom, ev.Metadata) {
			return true
		}
	}
	return e.shouldSkipRadarGroupProgress(ctx, ev)
}

// ShouldSkipProgress returns true when Stage-1 AdmissionFilter, observe shadow mode,
// or mention-radar DM_DRAFT / passive owner activity will not post a reply in the source thread.
func (e *Engine) ShouldSkipProgress(ev sdk.Event) bool {
	return e.ShouldSkipProgressContext(context.Background(), ev)
}

// dispatchPipeline carries the mutable state threaded through the dispatch stages.
type dispatchPipeline struct {
	executed        bool
	progressStarted bool
	ev              sdk.Event
	text            string
	meta            map[string]string
	route           RouteResult
	gate            store.GateState
	untrusted       string
	overrideAgent   string
	start           time.Time
}

// ProgressStarter starts an optional channel progress card only after Stage-1 and Stage-2
// admission/intent gates allow execution.
type ProgressStarter func(ctx context.Context, ev sdk.Event, route RouteResult) string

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

func isExternalTaskNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not found") || strings.Contains(lower, "404")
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

	if e.admission != nil {
		adm := e.admission.EvaluateEvent(ev)
		if adm.Decision == AdmissionDecisionIgnore {
			durationMS := time.Since(p.start).Milliseconds()
			e.recordAdmissionDropMetric(adm.Reason)
			e.recordAudit(ctx, ev.ActorID, auditActionAdmissionIgnored, nonEmpty(ev.Channel, "cli"), "ignored",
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
			if e.cfg != nil && strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
				resID := sanitizeRequestID(ev.RequestID)
				if archivePath, ok := archiveOversizedResource(ctx, e.cfg.Workspace.DataDir, resID, text); ok {
					meta["admission_archive_path"] = archivePath
					meta["admission_resource_id"] = resID
					inlineOut = e.admission.TruncateWithResource(text, adm.Route, resID)
				}
			}
			text = inlineOut
			ev.Text = inlineOut
			meta["admission_truncated"] = metaFlagTrue
		}
	}
	if e.cfg != nil && e.cfg.Admission.Enabled && ev.UntrustedPayload != "" {
		maxInline := e.cfg.Admission.MaxInlineChars
		if maxInline <= 0 {
			maxInline = defaultAdmissionMaxInlineChars
		}
		if bounded, payloadTrunc, _, _ := TruncateInlineText(ev.UntrustedPayload, maxInline); payloadTrunc {
			if strings.TrimSpace(e.cfg.Workspace.DataDir) != "" {
				payloadResID := sanitizeRequestID(ev.RequestID) + "-payload"
				if archivePath, ok := archiveOversizedResource(ctx, e.cfg.Workspace.DataDir, payloadResID, ev.UntrustedPayload); ok {
					meta["admission_payload_archive_path"] = archivePath
					meta["admission_payload_resource_id"] = payloadResID
					bounded, _, _, _ = TruncateInlineTextWithResource(ev.UntrustedPayload, maxInline, payloadResID)
				}
			}
			ev.UntrustedPayload = bounded
			meta["admission_payload_truncated"] = metaFlagTrue
		}
	}

	p.ev, p.text, p.meta = ev, text, meta
	return nil
}

// stageBeforeRoute implements Stage 1b: before_route governance hooks. It may mutate
// p.text/p.meta and records p.overrideAgent for the router override later in the pipeline.
// A non-nil stageExit short-circuits HandleEvent (denied, error, or hook-requested fast reply).
func (e *Engine) stageBeforeRoute(ctx context.Context, p *dispatchPipeline) *stageExit {
	if e.plugins == nil {
		return nil
	}
	text, meta := p.text, p.meta
	dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeRoute, sdk.HookPayload{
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
		reason := nonEmpty(dec.DenyReason, "blocked at before_route")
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
		status := nonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
		durationMS := time.Since(p.start).Milliseconds()
		e.recordAudit(ctx, p.ev.ActorID, auditActionBeforeRoute, nonEmpty(p.ev.Channel, "cli"), status, "short-circuited by before_route hook", durationMS)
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
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "workspace is paused", time.Since(start).Milliseconds())
		return &stageExit{
			result: HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      route,
				Reply:      fmt.Sprintf("%s Workspace is currently paused. Run '/resume' to continue.", e.cfg.Identity.ReplyPrefix),
				GateState:  &gate,
				DurationMS: time.Since(start).Milliseconds(),
			},
			err: errcode.ErrGateBlocked.WithMsg("workspace is paused"),
		}
	}
	if gate.RadarMode != "" && meta["radar_mode"] == "" {
		meta["radar_mode"] = gate.RadarMode
	}
	if e.router != nil && strings.TrimSpace(meta[MetaKeyMandateFingerprint]) == "" {
		if fp, ok := e.router.RouteMandateFingerprint(route.AgentName, gate); ok {
			meta[MetaKeyMandateFingerprint] = fp
		}
	}
	p.meta = meta
	p.route = route

	if ex := e.classifyAmbiguousIntent(ctx, p); ex != nil {
		return ex
	}
	e.applyCodeFixPolicyStage(ctx, p)
	if ex := e.checkOpsEnvStage(ctx, p, false, ""); ex != nil {
		return ex
	}
	return e.queueAllManualApproval(ctx, p)
}

// classifyAmbiguousIntent implements Stage 4b: the optional Stage-2 lightweight intent gate for
// ambiguous non-command group messages (Fail-Open). Off-topic chatter (`ignore`) and incomplete
// reports (`missing_clue`) short-circuit before spamming operators with manual approvals.
func (e *Engine) classifyAmbiguousIntent(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, text, meta, route, start := p.ev, p.text, p.meta, p.route, p.start

	if meta["awaiting_clue_resumed"] == metaFlagTrue {
		return nil
	}

	cls := e.intentClassifier()
	if cls == nil || !cls.Enabled() ||
		!strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) ||
		route.Prefix != "" {
		return nil
	}
	evForRoute := ev
	evForRoute.Text = text
	evForRoute.Metadata = meta
	utteranceOnly, quoted := SplitQuotedUtterance(evForRoute)
	if quoted == "" {
		quoted = strings.TrimSpace(meta[sdk.MetaKeyQuotedText])
	}
	contextWindow := strings.TrimSpace(meta[sdk.MetaKeyContextWindow])
	ocrSnippet := strings.TrimSpace(meta[metaVisionOCRText])

	bodySignals := extractClassifierFaultSignals(utteranceOnly, meta, false)
	if payload := strings.TrimSpace(ev.UntrustedPayload); payload != "" {
		bodySignals = appendUniqueStrings(bodySignals, extractClassifierFaultSignals(payload, nil, false)...)
	}
	quotedSignals := extractClassifierFaultSignals(quoted, nil, true)
	ocrSignals := extractClassifierFaultSignals(ocrSnippet, nil, true)
	allSignals := appendUniqueStrings(appendUniqueStrings(bodySignals, quotedSignals...), ocrSignals...)

	hasClue := strings.TrimSpace(ev.UntrustedPayload) != "" ||
		len(ev.Attachments) > 0 ||
		ocrSnippet != "" ||
		len(bodySignals) > 0 ||
		len(quotedSignals) > 0

	targetRepoHint, configuredRepos := e.boundTargetRepoHints(route, meta)
	activeTasks := e.activeOpenTaskSummaries(ctx, ev, route)

	clsInput := IntentClassifyInput{
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		AgentName:        route.AgentName,
		Utterance:        utteranceOnly,
		QuotedText:       quoted,
		ContextWindow:    contextWindow,
		VisionOCRText:    ocrSnippet,
		UntrustedPayload: ev.UntrustedPayload,
		FaultSignals:     allSignals,
		ActiveTasks:      activeTasks,
		TargetRepoHint:   targetRepoHint,
		ConfiguredRepos:  configuredRepos,
		HasClue:          hasClue,
	}

	var verdict IntentClassification
	if sc, ok := cls.(StructuredIntentClassifier); ok {
		verdict = sc.ClassifyWithInput(ctx, clsInput)
	} else {
		verdict = cls.Classify(ctx, formatClassifierPromptPayload(clsInput), hasClue)
	}
	if verdict.FellOpen {
		return nil
	}
	if verdict.Intent == IntentIgnore {
		durationMS := time.Since(start).Milliseconds()
		e.recordAdmissionDropMetric("stage2_ignore")
		e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", nonEmpty(ev.Channel, "cli"), "admission_stage2_ignore",
			fmt.Sprintf("intent=ignore confidence=%.2f", verdict.Confidence), durationMS)
		route.Action = "admission_stage2_ignore"
		p.route = route
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              "ignored",
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &p.gate,
				DurationMS:          durationMS,
			},
		}
	}

	isMissingClue := verdict.Intent == IntentMissingClue ||
		(verdict.EvidenceStatus == EvidenceMissingKeyClue &&
			verdict.Intent != IntentHelpOrStatus &&
			verdict.Intent != IntentDecision)
	if isMissingClue {
		return e.handleMissingClueGate(ctx, p, verdict, utteranceOnly, quoted)
	}

	meta["intent"] = verdict.Intent
	if verdict.EvidenceStatus != "" {
		meta["evidence_status"] = verdict.EvidenceStatus
	}
	if verdict.TargetRepoHint != "" {
		meta["target_repo_hint"] = verdict.TargetRepoHint
	}
	if len(verdict.MissingClues) > 0 {
		meta["missing_clues"] = strings.Join(verdict.MissingClues, ", ")
	}
	p.meta = meta

	switch verdict.Intent {
	case IntentHelpOrStatus:
		return e.handleHelpOrStatusShortCircuit(ctx, p, verdict)
	case IntentDecision:
		return e.handleDecisionShortCircuit(ctx, p, verdict)
	case IntentKBQA:
		return e.handleKBQAShortCircuit(ctx, p, verdict, quoted)
	default:
		return nil
	}
}

func (e *Engine) handleHelpOrStatusShortCircuit(ctx context.Context, p *dispatchPipeline, verdict IntentClassification) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	replyText := e.buildHelpOrStatusReply(ctx, ev, route, p.gate)
	if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
		return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, replyText, meta, "help_or_status_dm_draft", start)
	}
	if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
		return exit
	}
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, defaultShortCircuitStatus,
		fmt.Sprintf("intent=help_or_status confidence=%.2f", verdict.Confidence), durationMS)
	return &stageExit{
		result: HandleResult{
			RequestID:  ev.RequestID,
			Status:     defaultShortCircuitStatus,
			Route:      route,
			Reply:      replyText,
			GateState:  &p.gate,
			DurationMS: durationMS,
		},
	}
}

func (e *Engine) buildHelpOrStatusReply(ctx context.Context, ev sdk.Event, route RouteResult, gate store.GateState) string {
	prefix := ""
	display := nonEmpty(route.Label, route.AgentName)
	if e != nil && e.cfg != nil {
		prefix = strings.TrimSpace(e.cfg.Identity.ReplyPrefix)
		if display == "" {
			display = nonEmpty(e.cfg.Identity.DisplayName, "XTwin")
		}
	}
	var lines []string
	header := fmt.Sprintf("Assistant: %s (route=%s)", nonEmpty(display, "assistant"), nonEmpty(route.AgentName, "-"))
	if prefix != "" {
		header = prefix + " " + header
	}
	lines = append(lines, header)

	activeExec := strings.TrimSpace(gate.ExecutorType)
	if activeExec == "" && e != nil && e.cfg != nil {
		activeExec = strings.TrimSpace(e.cfg.Executor.Type)
	}
	radarMode := nonEmpty(gate.RadarMode, store.RadarModeDMDraft)
	lines = append(lines, fmt.Sprintf("- Service Status: gate=%s paused=%v radar=%s executor=%s",
		nonEmpty(gate.Mode, "AUTO"), gate.Paused, radarMode, nonEmpty(activeExec, "echo")))

	if e != nil && e.cfg != nil {
		_, agentCfg := e.lookupAgentConfig(route.AgentName)
		var bindings []string
		if tid := strings.TrimSpace(ev.ThreadID); tid != "" {
			if title := strings.TrimSpace(metaOrCachedThreadTitle(e, ev)); title != "" {
				bindings = append(bindings, fmt.Sprintf("current=%s (%s)", tid, title))
			} else {
				bindings = append(bindings, fmt.Sprintf("current=%s", tid))
			}
		}
		if len(agentCfg.MatchThreads) > 0 {
			bindings = append(bindings, "match_threads="+strings.Join(agentCfg.MatchThreads, ","))
		}
		if len(agentCfg.MatchThreadNames) > 0 {
			bindings = append(bindings, "match_thread_names="+strings.Join(agentCfg.MatchThreadNames, ","))
		}
		if route.MatchedLayer != "" {
			bindings = append(bindings, "matched_layer="+route.MatchedLayer)
		}
		if len(bindings) > 0 {
			lines = append(lines, "- Thread Bindings: "+strings.Join(bindings, " | "))
		}

		var caps []string
		if len(e.cfg.Agents) > 0 {
			agentKeys := make([]string, 0, len(e.cfg.Agents))
			for k := range e.cfg.Agents {
				agentKeys = append(agentKeys, k)
			}
			sort.Strings(agentKeys)
			for _, k := range agentKeys {
				ag := e.cfg.Agents[k]
				entry := k
				if pfx := strings.TrimSpace(ag.RoutePrefix); pfx != "" {
					entry += "(" + pfx + ")"
				}
				caps = append(caps, entry)
			}
		}
		if len(caps) > 0 {
			lines = append(lines, "- Active Capabilities: "+strings.Join(caps, ", "))
		}
		if len(e.cfg.Repos) > 0 {
			repoKeys := make([]string, 0, len(e.cfg.Repos))
			for k := range e.cfg.Repos {
				repoKeys = append(repoKeys, k)
			}
			sort.Strings(repoKeys)
			var repoDescs []string
			for _, rk := range repoKeys {
				rc := e.cfg.Repos[rk]
				desc := rk
				if strings.TrimSpace(rc.DefaultBranch) != "" {
					desc += "@" + strings.TrimSpace(rc.DefaultBranch)
				}
				repoDescs = append(repoDescs, desc)
			}
			lines = append(lines, "- Bound Repositories: "+strings.Join(repoDescs, ", "))
		}
		lines = append(lines, fmt.Sprintf("- Knowledge Base: enabled=%v", e.cfg.Knowledge.Enabled))
	}

	if activeTasks := e.activeOpenTaskSummaries(ctx, ev, route); len(activeTasks) > 0 {
		lines = append(lines, fmt.Sprintf("- Active Tasks (%d): %s", len(activeTasks), strings.Join(activeTasks, "; ")))
	}
	lines = append(lines, "- Commands: /status, /help, /menu, /digest")
	return strings.Join(lines, "\n")
}

func metaOrCachedThreadTitle(e *Engine, ev sdk.Event) string {
	if ev.Metadata != nil {
		if t := strings.TrimSpace(ev.Metadata[sdk.MetaKeyThreadName]); t != "" {
			return t
		}
	}
	if e != nil && e.router != nil {
		if dc := e.router.DirectoryCache(); dc != nil {
			return dc.LookupTitle(ev.Channel, ev.ThreadID)
		}
	}
	return ""
}

func (e *Engine) handleDecisionShortCircuit(ctx context.Context, p *dispatchPipeline, verdict IntentClassification) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	if e.store == nil {
		durationMS := time.Since(start).Milliseconds()
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &p.gate,
				DurationMS:          durationMS,
			},
		}
	}

	_, sourceKind := isRadarInterceptSource(ev)
	dmThread := e.resolveOwnerDMThread(ctx, ev.Channel)
	subject := truncateRunes(nonEmpty(route.Body, ev.Text), 120)
	if subject == "" {
		subject = fmt.Sprintf("Decision required for %s", nonEmpty(ev.ThreadID, ev.Channel))
	}
	question := nonEmpty(strings.TrimSpace(verdict.Reason), "Owner decision required before dispatching downstream triage.")
	prompt := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])

	decisionMeta := cloneMap(meta)
	decisionMeta["intent"] = IntentDecision
	decisionMeta[metaKeyDecisionGate] = metaFlagTrue
	decisionMeta[metaKeyDecisionDownstream] = IntentTriage
	if sourceKind != "" {
		decisionMeta["source_kind"] = sourceKind
	}
	if strings.TrimSpace(ev.ThreadID) != "" {
		decisionMeta["source_chat_id"] = ev.ThreadID
	}
	if msgID := strings.TrimSpace(meta[sdk.MetaKeyMessageID]); msgID != "" {
		decisionMeta["source_message_id"] = msgID
	}
	if strings.TrimSpace(verdict.Reason) != "" {
		decisionMeta["llm_reason"] = strings.TrimSpace(verdict.Reason)
	}

	payload := ApprovalPayload{
		SourceKind:      sourceKind,
		SourceChatID:    ev.ThreadID,
		SourceMessageID: meta[sdk.MetaKeyMessageID],
		FileToken:       meta["file_token"],
		FileType:        meta["file_type"],
		CommentID:       meta["comment_id"],
		SourceURL:       meta[sdk.MetaKeySourceURL],
		OriginalText:    ev.Text,
		Prompt:          prompt,
		Question:        question,
		Options:         []string{approvalOptionDecisionDispatch, approvalOptionDecisionIgnore},
		Metadata:        decisionMeta,
	}

	apr, err := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, route.AgentName, subject, payload, ev.Channel, dmThread)
	if err != nil {
		return &stageExit{err: err}
	}

	summaryLines := []string{
		fmt.Sprintf("Source: `%s` (actor `%s`, agent `%s`)", nonEmpty(ev.ThreadID, nonEmpty(sourceKind, ev.Channel)), nonEmpty(ev.ActorID, "-"), nonEmpty(route.AgentName, "-")),
		"Policy: 0-token gate (no external ticket created or agent woken without owner approval).",
		"",
		"**Request**:",
		truncateRunes(nonEmpty(route.Body, ev.Text), 600),
		"",
		fmt.Sprintf("Reply `/approve %s <note>` (or quote-reply) to inject `owner_decision_note` into downstream dispatch.", apr.ID),
	}
	e.deliverDecisionDMCard(ctx, &apr, payload, strings.Join(summaryLines, "\n"), dmThread)

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.decision_gate", apr.ID, metricStatusPendingApproval,
		fmt.Sprintf("decision card %s pushed to owner dm=%s (0 executor calls)", apr.ID, nonEmpty(dmThread, "-")), durationMS)

	return &stageExit{
		result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusPendingApproval,
			Route:               route,
			Reply:               "",
			SuppressSourceReply: true,
			GateState:           &p.gate,
			Approval:            &apr,
			DurationMS:          durationMS,
		},
	}
}

func (e *Engine) deliverDecisionDMCard(ctx context.Context, apr *store.Approval, payload ApprovalPayload, summary, dmThread string) {
	if e == nil || apr == nil || strings.TrimSpace(dmThread) == "" {
		return
	}
	ch := e.resolveChannelWithContext(ctx, apr.Channel)
	if ch == nil {
		return
	}
	confirmURL := e.MintActionConfirmURL(*apr)
	cardMeta := map[string]string{
		metaKeyDecisionGate: metaFlagTrue,
		"source_kind":       payload.SourceKind,
		"source_chat_id":    payload.SourceChatID,
		"original_text":     payload.OriginalText,
		"question":          payload.Question,
	}
	if payload.SourceURL != "" {
		cardMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}

	if ic, ok := ch.(sdk.InteractiveChannel); ok {
		ref, err := e.sendApprovalCardWithOutbox(ctx, ic, dmThread, sdk.ApprovalCard{
			ApprovalID: apr.ID,
			Kind:       apr.Kind,
			Title:      fmt.Sprintf("Decision Gate | %s", apr.ID),
			Subject:    apr.Subject,
			AgentName:  apr.TargetAgent,
			Summary:    truncateRunes(summary, 1000),
			Question:   payload.Question,
			Options:    payload.Options,
			Metadata:   cardMeta,
		})
		if err != nil {
			logger.Warn(ctx, "failed sending owner decision approval card",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ic.Name()),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return
		}
		if ref != "" {
			_ = e.store.SetApprovalExternalRef(ctx, apr.ID, ref)
			apr.ExternalRef = ref
		}
		return
	}

	lines := []string{
		fmt.Sprintf("%s Decision Gate | %s", e.cfg.Identity.ReplyPrefix, apr.ID),
		summary,
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm in Browser: "+confirmURL)
	}
	lines = append(lines, "", fmt.Sprintf("Actions: /approve %s [owner_decision_note] | /reject %s", apr.ID, apr.ID))
	body := strings.Join(lines, "\n")

	if e.outbox != nil {
		idemKey := "decision_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"thread_id":           dmThread,
		}
		_, sendErr := e.outbox.Run(ctx, "channel.send_decision_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
			if err := ch.Send(runCtx, dmThread, body, nil); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		})
		if sendErr != nil {
			logger.Warn(ctx, "failed sending plain owner decision notice",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ch.Name()),
				zap.String("error", logger.RedactSecrets(sendErr.Error())),
			)
		}
		return
	}
	if sendErr := ch.Send(ctx, dmThread, body, nil); sendErr != nil {
		logger.Warn(ctx, "failed sending plain owner decision notice",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

var reKBHitStart = regexp.MustCompile(`^(?:\[⚠️|\[\d+\])`)

func (e *Engine) handleKBQAShortCircuit(ctx context.Context, p *dispatchPipeline, verdict IntentClassification, quoted string) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	kr := e.knowledgeRetriever()
	if kr != nil && e.cfg != nil && e.cfg.Knowledge.Enabled {
		topK := e.cfg.Knowledge.Inject.TopK
		if topK <= 0 {
			topK = 3
		}
		maxChars := e.cfg.Knowledge.Inject.MaxChars
		if maxChars <= 0 {
			maxChars = 2400
		}
		fallbackUntrusted := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, quoted, meta[sdk.MetaKeyContextWindow])
		kbQuery := buildKBRetrievalQuery(route.Body, quoted, meta[metaVisionOCRText], fallbackUntrusted)
		rawHits, kbErr := kr.RetrieveForDispatch(ctx, kbQuery, topK, maxChars, false)
		if kbErr != nil {
			logger.Warn(ctx, "kb_qa knowledge lookup failed; escalating to triage",
				zap.String("error", logger.RedactSecrets(kbErr.Error())),
			)
		} else if cleanHits := filterCleanPublishedKBHits(rawHits); cleanHits != "" {
			meta["kb_published_hit"] = metaFlagTrue
			replyDraft := buildKBQAReply(e.cfg.Identity.ReplyPrefix, cleanHits)
			if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
				return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, replyDraft, meta, "kb_qa_hit_dm_draft", start)
			}
			if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
				return exit
			}
			durationMS := time.Since(start).Milliseconds()
			e.recordAudit(ctx, ev.ActorID, "event.kb_qa_hit", route.AgentName, "ok",
				fmt.Sprintf("intent=kb_qa confidence=%.2f zero_executor=true", verdict.Confidence), durationMS)
			return &stageExit{
				result: HandleResult{
					RequestID:  ev.RequestID,
					Status:     "ok",
					Route:      route,
					Reply:      replyDraft,
					GateState:  &p.gate,
					DurationMS: durationMS,
				},
			}
		}
	}

	// KB miss (or only code_drift / draft notes found): automatically escalate to triage dispatch.
	meta["intent"] = IntentTriage
	meta["kb_qa_escalated"] = metaFlagTrue
	p.meta = meta
	e.recordAudit(ctx, ev.ActorID, "event.kb_qa_escalated", route.AgentName, "escalated",
		"kb_qa miss or code_drift; escalating to triage", time.Since(start).Milliseconds())
	return nil
}

func filterCleanPublishedKBHits(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	paragraphs := strings.Split(trimmed, "\n\n")
	var (
		blocks []string
		cur    []string
	)
	for _, para := range paragraphs {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		if reKBHitStart.MatchString(p) && len(cur) > 0 {
			blocks = append(blocks, strings.Join(cur, "\n\n"))
			cur = []string{p}
		} else {
			cur = append(cur, p)
		}
	}
	if len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n\n"))
	}

	kept := make([]string, 0, len(blocks))
	for _, blk := range blocks {
		low := strings.ToLower(blk)
		if strings.Contains(blk, "[⚠️ Referenced code paths changed") ||
			strings.Contains(low, "code_drift") ||
			strings.Contains(blk, "[Draft - 待人工核验]") ||
			strings.Contains(low, "status: draft") ||
			strings.Contains(low, "status: archived") ||
			strings.Contains(low, "status: superseded") {
			continue
		}
		kept = append(kept, blk)
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

func buildKBQAReply(replyPrefix, cleanHits string) string {
	pfx := strings.TrimSpace(replyPrefix)
	body := "根据已发布知识库：\n\n" + strings.TrimSpace(cleanHits)
	if pfx == "" {
		return body
	}
	return pfx + " " + body
}

func (e *Engine) handleMissingClueGate(
	ctx context.Context,
	p *dispatchPipeline,
	verdict IntentClassification,
	utteranceOnly, quoted string,
) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	origIntent := strings.TrimSpace(verdict.Intent)
	if origIntent == "" || origIntent == IntentMissingClue {
		origIntent = IntentTriage
	}
	if clueStore, ok := e.store.(store.AwaitingClueStore); ok && clueStore != nil &&
		strings.TrimSpace(ev.ThreadID) != "" && strings.TrimSpace(ev.ActorID) != "" {
		cluesJSON := "[]"
		if len(verdict.MissingClues) > 0 {
			if raw, mErr := json.Marshal(verdict.MissingClues); mErr == nil {
				cluesJSON = string(raw)
			}
		}
		qSummary := truncateRunes(nonEmpty(utteranceOnly, nonEmpty(route.Body, ev.Text)), 300)
		if qSummary == "" && quoted != "" {
			qSummary = truncateRunes(quoted, 300)
		}
		if _, acErr := clueStore.UpsertAwaitingClue(ctx, store.AwaitingClue{
			Channel:          nonEmpty(ev.Channel, "cli"),
			ThreadID:         ev.ThreadID,
			ActorID:          ev.ActorID,
			AgentName:        route.AgentName,
			OriginalIntent:   origIntent,
			OriginalText:     nonEmpty(route.Body, ev.Text),
			QuestionSummary:  qSummary,
			MissingCluesJSON: cluesJSON,
		}); acErr != nil {
			logger.Warn(ctx, "failed persisting awaiting_clue record",
				zap.String("error", logger.RedactSecrets(acErr.Error())),
			)
		}
	}

	meta["intent"] = origIntent
	meta["evidence_status"] = EvidenceMissingKeyClue
	meta["awaiting_clue"] = metaFlagTrue
	if len(verdict.MissingClues) > 0 {
		meta["missing_clues"] = strings.Join(verdict.MissingClues, ", ")
	}
	if verdict.TargetRepoHint != "" {
		meta["target_repo_hint"] = verdict.TargetRepoHint
	}

	agentHint := ""
	if e.router != nil {
		if agCfg, ok := e.router.AgentConfig(route.AgentName); ok {
			agentHint = strings.TrimSpace(agCfg.MissingCluePrompt)
		}
	}
	promptText := buildMissingCluePrompt(e.cfg.Identity.ReplyPrefix, verdict.MissingClues, agentHint)
	if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
		return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, promptText, meta, "missing_clue_dm_draft", start)
	}
	if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
		return exit
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, defaultShortCircuitStatus,
		fmt.Sprintf("intent=%s evidence_status=missing_key_clue confidence=%.2f", origIntent, verdict.Confidence), durationMS)
	return &stageExit{
		result: HandleResult{
			RequestID:  ev.RequestID,
			Status:     defaultShortCircuitStatus,
			Route:      route,
			Reply:      promptText,
			GateState:  &p.gate,
			DurationMS: durationMS,
		},
	}
}

func buildMissingCluePrompt(replyPrefix string, missingClues []string, agentHint string) string {
	pfx := strings.TrimSpace(replyPrefix)
	clean := make([]string, 0, 3)
	for _, c := range missingClues {
		if t := strings.TrimSpace(c); t != "" {
			clean = append(clean, t)
			if len(clean) >= 3 {
				break
			}
		}
	}
	var msg string
	if len(clean) > 0 {
		msg = fmt.Sprintf("收到，为了准确定位问题，请补充以下关键线索：%s（10分钟内在本群补发报错日志、截图或请求ID将自动续接排查）。", strings.Join(clean, "、"))
	} else if hint := strings.TrimSpace(agentHint); hint != "" {
		msg = fmt.Sprintf("收到，为了准确定位问题，请补充%s（10分钟内在本群补发将自动续接排查）。", hint)
	} else {
		msg = "收到，为了准确定位问题，请补充具体报错日志、截图或请求/任务ID（10分钟内在本群补发将自动续接排查）。"
	}
	if pfx == "" {
		return msg
	}
	return pfx + " " + msg
}

func (e *Engine) shouldGateShortCircuitReply(ev sdk.Event, route RouteResult, gate store.GateState, meta map[string]string) bool {
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["auto_reply"]), "false") {
		return true
	}
	if e.shouldInterceptIntoDMDraft(ev, route, gate, meta) {
		return true
	}
	if gate.Mode == config.GateAllManual && !e.isConfiguredOwner(ev.ActorID) {
		return true
	}
	return false
}

func (e *Engine) deliverShortCircuitDMDraft(
	ctx context.Context,
	ev sdk.Event,
	route RouteResult,
	gate store.GateState,
	draftReply string,
	meta map[string]string,
	auditReason string,
	start time.Time,
) *stageExit {
	if e.store == nil {
		durationMS := time.Since(start).Milliseconds()
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &gate,
				DurationMS:          durationMS,
			},
		}
	}
	res, err := e.interceptRadarDMDraft(ctx, ev, route, gate, sdk.DispatchResult{
		Executor:  "kernel_gate",
		AgentName: route.AgentName,
		Output:    draftReply,
		Metadata:  meta,
	}, draftReply, meta, start)
	if err != nil {
		return &stageExit{err: err}
	}
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, metricStatusPendingApproval, auditReason, time.Since(start).Milliseconds())
	return &stageExit{result: res}
}

func (e *Engine) tryResumeAwaitingClue(ctx context.Context, p *dispatchPipeline, route RouteResult) (RouteResult, bool) {
	if e == nil || p == nil || e.store == nil {
		return route, false
	}
	clueStore, ok := e.store.(store.AwaitingClueStore)
	if !ok || clueStore == nil {
		return route, false
	}
	ev := p.ev
	if strings.TrimSpace(ev.ThreadID) == "" || strings.TrimSpace(ev.ActorID) == "" {
		return route, false
	}
	if !e.isClueFollowupCandidate(ev, p.text, p.meta) {
		return route, false
	}
	now := time.Now().UTC()
	channel := nonEmpty(ev.Channel, "cli")
	pending, found, err := clueStore.GetPendingAwaitingClue(ctx, channel, ev.ThreadID, ev.ActorID, now)
	if err != nil || !found {
		return route, false
	}
	claimed, ok, claimErr := clueStore.ClaimAwaitingClue(ctx, pending.ID, now)
	if claimErr != nil || !ok {
		return route, false
	}

	mergedText := mergeAwaitingClueText(claimed, p.text, p.meta)
	p.text = mergedText
	p.ev.Text = mergedText
	if strings.TrimSpace(p.ev.UntrustedPayload) != "" {
		orig := strings.TrimSpace(nonEmpty(claimed.QuestionSummary, claimed.OriginalText))
		if orig != "" && !strings.Contains(p.ev.UntrustedPayload, orig) {
			p.ev.UntrustedPayload = "[Pending Question]\n" + orig + "\n\n[Follow-up Clue]\n" + strings.TrimSpace(p.ev.UntrustedPayload)
		}
	}
	if p.meta == nil {
		p.meta = make(map[string]string, 6)
	}
	p.meta["awaiting_clue_resumed"] = metaFlagTrue
	p.meta["awaiting_clue_id"] = claimed.ID
	p.meta["evidence_status"] = EvidenceSufficient
	p.meta["intent"] = IntentTriage

	if route.Mode == RouteModeIgnore || route.Mode == RouteModeDefault || strings.TrimSpace(route.AgentName) == "" {
		targetAgent := strings.TrimSpace(claimed.AgentName)
		label := targetAgent
		if targetAgent != "" {
			if resolvedName, resolvedLabel, resolvedOK := e.resolveKnownAgent(targetAgent); resolvedOK {
				targetAgent = resolvedName
				label = resolvedLabel
			}
		} else if e.cfg != nil {
			targetAgent = e.cfg.Roles.Default
			label = targetAgent
		}
		route.Mode = RouteModeDirect
		route.Action = ""
		route.AgentName = targetAgent
		route.Label = label
		route.MatchedLayer = "awaiting_clue_followup"
	}
	route.Body = mergedText

	e.recordAudit(ctx, ev.ActorID, "event.awaiting_clue_resumed", route.AgentName, "resumed",
		fmt.Sprintf("clue_id=%s orig_intent=%s", claimed.ID, nonEmpty(claimed.OriginalIntent, IntentTriage)), 0)
	return route, true
}

func (e *Engine) isClueFollowupCandidate(ev sdk.Event, text string, meta map[string]string) bool {
	if len(ev.Attachments) > 0 || strings.TrimSpace(ev.UntrustedPayload) != "" {
		return true
	}
	if meta != nil && strings.TrimSpace(meta[metaVisionOCRText]) != "" {
		return true
	}
	utterance, _ := SplitQuotedUtterance(sdk.Event{Text: text, Metadata: meta})
	trimmed := strings.TrimSpace(utterance)
	if trimmed == "" || trimmed == sdk.PlaceholderImageAttachment {
		return false
	}
	if _, isAck := pureAckSet[normalizeAckText(trimmed)]; isAck {
		return false
	}
	if isDeferredProvideAck(trimmed) {
		return false
	}
	if len(extractClassifierFaultSignals(trimmed, meta, true)) > 0 {
		return true
	}
	if strings.Contains(trimmed, "```") {
		return true
	}
	if strings.Contains(trimmed, "\n") && utf8.RuneCountInString(trimmed) >= 16 {
		return true
	}
	return utf8.RuneCountInString(trimmed) >= 40
}

func mergeAwaitingClueText(clue store.AwaitingClue, followText string, meta map[string]string) string {
	orig := strings.TrimSpace(nonEmpty(clue.QuestionSummary, clue.OriginalText))
	follow := strings.TrimSpace(followText)
	var parts []string
	if orig != "" {
		parts = append(parts, "[Pending Question]\n"+orig)
	}
	if follow != "" && follow != orig {
		parts = append(parts, "[Follow-up Clue]\n"+follow)
	}
	if meta != nil {
		if ocr := strings.TrimSpace(meta[metaVisionOCRText]); ocr != "" && !strings.Contains(follow, ocr) {
			parts = append(parts, "[Screenshot OCR]\n"+ocr)
		}
	}
	if len(parts) == 0 {
		return follow
	}
	return strings.Join(parts, "\n\n")
}

func (e *Engine) activeOpenTaskSummaries(ctx context.Context, ev sdk.Event, route RouteResult) []string {
	if e == nil || e.store == nil {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	tasks, err := e.store.ListTasks(qCtx, 50)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	threadID := strings.TrimSpace(ev.ThreadID)
	agentName := strings.TrimSpace(route.AgentName)

	var threadMatches, routeMatches []string
	for _, t := range tasks {
		if isTerminalStage2TaskStatus(t.Status) {
			continue
		}
		summary := fmt.Sprintf("%s [%s] (%s): %s", t.ID, t.Status, nonEmpty(t.Repo, t.AgentName), truncateRunes(t.Title, 80))
		if threadID != "" && (strings.Contains(t.SourceRef, threadID) || strings.EqualFold(strings.TrimSpace(t.ExternalID), threadID)) {
			threadMatches = append(threadMatches, summary)
			continue
		}
		if agentName != "" && strings.EqualFold(strings.TrimSpace(t.AgentName), agentName) {
			routeMatches = append(routeMatches, summary)
		}
	}
	combined := appendUniqueStrings(threadMatches, routeMatches...)
	if len(combined) > 5 {
		combined = combined[:5]
	}
	return combined
}

func isTerminalStage2TaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusClosed, store.TaskStatusMerged, "done", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func (e *Engine) boundTargetRepoHints(route RouteResult, meta map[string]string) (string, []string) {
	var bound string
	if meta != nil {
		bound = strings.TrimSpace(nonEmpty(meta["target_repo"], meta[sdk.MetaKeyOrchestratorTargetPrefix+"repo"]))
	}
	if e == nil || e.cfg == nil {
		return bound, nil
	}
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	if bound == "" && len(agentCfg.OrchestratorTarget) > 0 {
		bound = strings.TrimSpace(nonEmpty(agentCfg.OrchestratorTarget["repo"], agentCfg.OrchestratorTarget["project"]))
	}
	if len(e.cfg.Repos) == 0 {
		return bound, nil
	}

	keys := make([]string, 0, len(e.cfg.Repos))
	for k := range e.cfg.Repos {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	configured := make([]string, 0, len(keys))
	cleanAgentCWD := ""
	if strings.TrimSpace(agentCfg.CWD) != "" {
		cleanAgentCWD = filepath.Clean(agentCfg.CWD)
	}
	for _, repoID := range keys {
		rc := e.cfg.Repos[repoID]
		label := repoID
		if strings.TrimSpace(rc.Repo) != "" {
			label = fmt.Sprintf("%s (%s)", repoID, strings.TrimSpace(rc.Repo))
		}
		if len(configured) < 10 {
			configured = append(configured, label)
		}
		if bound == "" {
			devMatch := strings.EqualFold(strings.TrimSpace(rc.DevAgent), canonicalAgent) ||
				strings.EqualFold(strings.TrimSpace(rc.DevAgent), strings.TrimSpace(route.AgentName))
			cwdMatch := cleanAgentCWD != "" && strings.TrimSpace(rc.Path) != "" && cleanAgentCWD == filepath.Clean(rc.Path)
			if devMatch || cwdMatch {
				bound = label
			}
		}
	}
	return bound, configured
}

func appendUniqueStrings(dst []string, items ...string) []string {
	if len(items) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst)+len(items))
	for _, existing := range dst {
		seen[existing] = struct{}{}
	}
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		dst = append(dst, trimmed)
	}
	return dst
}

// queueAllManualApproval implements the ALL_MANUAL gate: non-owner channel actors get their
// dispatch queued as a pending human approval instead of executing.
func (e *Engine) queueAllManualApproval(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	gate := p.gate

	if gate.Mode != config.GateAllManual || e.isConfiguredOwner(ev.ActorID) {
		return nil
	}
	subject := truncateRunes(nonEmpty(route.Body, ev.Text), 120)
	prompt := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
	apr, aprErr := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, route.AgentName, subject, ApprovalPayload{
		Prompt:   prompt,
		Metadata: meta,
	}, ev.Channel, ev.ThreadID)
	if aprErr != nil {
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "manual approval required", time.Since(start).Milliseconds())
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				Reply:               fmt.Sprintf("%s Execution gated by ALL_MANUAL policy; operator approval required.", e.cfg.Identity.ReplyPrefix),
				SuppressSourceReply: true,
				GateState:           &gate,
				DurationMS:          time.Since(start).Milliseconds(),
			},
			err: errcode.ErrGateBlocked.WithMsg("manual approval required by ALL_MANUAL gate"),
		}
	}
	e.deliverApprovalCard(ctx, apr, ev, prompt)
	e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, metricStatusPendingApproval, fmt.Sprintf("queued approval %s (%s)", apr.ID, apr.Subject), time.Since(start).Milliseconds())
	return &stageExit{
		result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusPendingApproval,
			Route:               route,
			Reply:               fmt.Sprintf("%s Queued approval %s for %s; operator confirmation required.", e.cfg.Identity.ReplyPrefix, apr.ID, route.AgentName),
			SuppressSourceReply: true,
			GateState:           &gate,
			Approval:            &apr,
			DurationMS:          time.Since(start).Milliseconds(),
		},
		err: errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("manual approval required (%s queued)", apr.ID)),
	}
}

func (e *Engine) stageBeforeDispatch(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start

	untrusted := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
	var hookMutatedText, hookMutatedMeta bool
	if e.plugins != nil {
		dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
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
			reason := nonEmpty(dec.DenyReason, "blocked at before_dispatch")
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
			status := nonEmpty(strings.TrimSpace(dec.ShortCircuitStatus), defaultShortCircuitStatus)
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
		if ex := e.checkOpsEnvStage(ctx, p, hookMutatedText, untrusted); ex != nil {
			return ex
		}
	}
	return nil
}

// stageExecutor implements Stage 6 budget hard-stop plus executor resolution.
func (e *Engine) stageExecutor(ctx context.Context, p *dispatchPipeline) (sdk.Executor, *stageExit) {
	ev, route, gate, start := p.ev, p.route, p.gate, p.start

	if err := e.checkBudget(ctx, ev.ActorID, route.AgentName, start); err != nil {
		return nil, &stageExit{
			result: HandleResult{
				RequestID:  ev.RequestID,
				Status:     metricStatusGateBlocked,
				Route:      route,
				Reply:      fmt.Sprintf("%s %s", e.cfg.Identity.ReplyPrefix, err.Error()),
				GateState:  &gate,
				DurationMS: time.Since(start).Milliseconds(),
			},
			err: err,
		}
	}

	execName := e.resolveExecutorName(route.AgentName, gate.ExecutorType)
	if e.plugins == nil {
		return nil, &stageExit{err: errcode.ErrExecutorFailed.
			WithMsg("executor plugin host is not configured").
			WithHint("initialize the kernel with a plugin host or register a builtin executor")}
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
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
	if kr := e.knowledgeRetriever(); kr != nil && e.cfg != nil && e.cfg.Knowledge.Enabled && e.cfg.Knowledge.Inject.IsEnabled() {
		kbQuery := buildKBRetrievalQuery(route.Body, meta[sdk.MetaKeyQuotedText], meta[metaVisionOCRText], untrusted)
		if meta["intent"] == IntentKBQA {
			if pubHit, pubErr := kr.RetrieveForDispatch(
				ctx,
				kbQuery,
				e.cfg.Knowledge.Inject.TopK,
				e.cfg.Knowledge.Inject.MaxChars,
				false,
			); pubErr == nil && strings.TrimSpace(pubHit) != "" {
				meta["kb_published_hit"] = metaFlagTrue
				return pubHit
			}
		}
		retrieved, kbErr := kr.RetrieveForDispatch(
			ctx,
			kbQuery,
			e.cfg.Knowledge.Inject.TopK,
			e.cfg.Knowledge.Inject.MaxChars,
			e.cfg.Knowledge.Inject.IncludeCuratedDrafts,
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
func (e *Engine) stormStage(ctx context.Context, p *dispatchPipeline, untrusted string) (*StormFlight, bool, *stageExit) {
	ev, route, meta, gate, start := p.ev, p.route, p.meta, p.gate, p.start

	if e.stormCoalescer == nil ||
		!e.stormCoalescer.Enabled() ||
		!strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) ||
		e.shouldInterceptIntoDMDraft(ev, route, gate, meta) {
		return nil, false, nil
	}
	var stormHints []string
	if e.router != nil {
		if agCfg, ok := e.router.AgentConfig(route.AgentName); ok {
			stormHints = agCfg.StormKeywords
		}
	}
	var coalesced bool
	flight, isLeader, coalesced := e.stormCoalescer.AcquireOrCoalesceWithHints(ev, route.AgentName, untrusted, meta, stormHints)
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
			followerReply = formatCrossThreadFollowerReply(leaderDisp.Output, ev)
		}
		e.recordAudit(ctx, ev.ActorID, "event.storm_coalesced", route.AgentName, metricStatusCoalesced,
			fmt.Sprintf("leader_thread=%s same_thread=%v", leaderThreadID, sameThread), durationMS)
		return nil, false, &stageExit{result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusCoalesced,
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

func (e *Engine) completeAsyncDispatch(
	ctx context.Context,
	ev sdk.Event,
	route RouteResult,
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
			dispRes.Metadata["task_id"] = task.ID
		}
	}
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		ev.ActorID,
		"event.dispatch_async",
		route.AgentName,
		TaskStatusDispatched,
		fmt.Sprintf("executor=%s external_id=%s", dispRes.Executor, nonEmpty(dispRes.ExternalID, "-")),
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
	evForPolicy.Text = nonEmpty(p.text, p.ev.Text)
	evForPolicy.Metadata = p.meta

	reqIntent := strings.TrimSpace(p.meta["intent"])
	if reqIntent == "" && p.route.PolicyDowngraded && p.overrideAgent != "" {
		reqIntent = IntentCodeFix
	}
	wasDowngraded := p.route.PolicyDowngraded
	dec := e.router.ApplyCodeFixPolicy(evForPolicy, &p.route, p.meta, reqIntent)
	if !dec.Downgraded && wasDowngraded && p.overrideAgent == "" {
		p.route.ReadOnly = true
		p.route.PolicyDowngraded = true
		if p.route.PolicyReason == "" {
			p.route.PolicyReason = ReasonCodeFixUnauthorizedDowngraded
		}
		p.meta[MetaKeyCodeFixDowngraded] = metaFlagTrue
		p.meta[MetaKeyReadOnly] = metaFlagTrue
		p.meta[MetaKeyCodeFixPolicyReason] = p.route.PolicyReason
		delete(p.meta, MetaKeyStopBoundary)
		delete(p.meta, MetaKeyAutoFixStopBoundary)
	} else if dec.RequestedIntent != IntentCodeFix {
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
		reason := nonEmpty(dec.AuditReason, nonEmpty(p.route.PolicyReason, ReasonCodeFixUnauthorizedDowngraded))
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
		evForOps.Text = nonEmpty(p.text, p.ev.Text)
	}
	evForOps.Metadata = p.meta
	if dec := e.router.CheckOpsEnv(evForOps, p.route.AgentName, ""); dec.Rejected {
		durationMS := time.Since(p.start).Milliseconds()
		e.recordAudit(ctx, p.ev.ActorID, "event.ops_env_blocked", p.route.AgentName, metricStatusGateBlocked, dec.Reason, durationMS)
		reply := dec.Reason
		if e.cfg != nil && strings.TrimSpace(e.cfg.Identity.ReplyPrefix) != "" {
			reply = strings.TrimSpace(e.cfg.Identity.ReplyPrefix) + " " + reply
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
	if e != nil && e.isConfiguredOwner(ev.ActorID) {
		return false
	}
	if isSource, _ := isRadarInterceptSource(ev); isSource {
		return true
	}
	ch := strings.ToLower(strings.TrimSpace(ev.Channel))
	return ch != "" && ch != controlChannelCLI && ch != controlChannelWeb
}

// verifyPreSendMandateStage re-verifies route Mandate state and recorded fingerprint prior to outbound auto-send.
func (e *Engine) verifyPreSendMandateStage(
	ctx context.Context,
	ev sdk.Event,
	route RouteResult,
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
		recordedFP = strings.TrimSpace(meta[MetaKeyMandateFingerprint])
	}
	inCfg := false
	if e.cfg != nil {
		_, inCfg = lookupAgentConfigCaseInsensitive(e.cfg.Agents, route.AgentName)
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
		reason := logger.RedactSecrets(nonEmpty(res.Reason, err.Error()))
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
	if !hasTask || isTerminalStage2TaskStatus(task.Status) {
		return false, nil
	}
	asyncCtx, _ := e.loadAsyncDispatchContext(ctx, task.ID)
	cand := FollowupCandidateTask{
		TaskID:      task.ID,
		ExternalID:  nonEmpty(task.ExternalID, asyncCtx.ExternalID),
		Title:       task.Title,
		Description: asyncCtx.OriginalText,
		ActorID:     asyncCtx.ActorID,
		ThreadID:    nonEmpty(asyncCtx.SourceChatID, asyncCtx.ThreadID),
		Metadata:    asyncCtx.Metadata,
	}
	if strings.TrimSpace(asyncCtx.SourceMessageID) != "" {
		cand.MessageIDs = []string{strings.TrimSpace(asyncCtx.SourceMessageID)}
	}
	evForGate := p.ev
	evForGate.Text = nonEmpty(p.text, p.ev.Text)
	evForGate.Metadata = p.meta

	dec := EvaluateFollowupGate(evForGate, cand)
	switch dec.Verdict {
	case FollowupVerdictResolvedOrIgnore:
		if _, err := ApplyFollowupGate(ctx, e.store, e.store, p.route.AgentName, evForGate, cand); err != nil {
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

	case FollowupVerdictNewTopic:
		if len(dec.ConflictingIDs) == 0 {
			return false, nil
		}
		applied, err := ApplyFollowupGate(ctx, e.store, e.store, p.route.AgentName, evForGate, cand)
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

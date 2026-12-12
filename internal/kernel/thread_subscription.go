package kernel

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	maxContextOnlyNotesPerTask = 8
	maxContextOnlyNoteRunes    = 400
)

func (e *Engine) threadSubscriptionStore() store.ThreadSubscriptionStore {
	if e == nil || e.store == nil || store.IsNil(e.store) {
		return nil
	}
	subStore, ok := e.store.(store.ThreadSubscriptionStore)
	if !ok || store.IsNil(subStore) {
		return nil
	}
	return subStore
}

// SubscribeThread registers or updates a persistent thread-to-task subscription (`owner` or `context_only`).
func (e *Engine) SubscribeThread(ctx context.Context, sub store.ThreadSubscription) (store.ThreadSubscription, error) {
	subStore := e.threadSubscriptionStore()
	if subStore == nil {
		return store.ThreadSubscription{}, errcode.ErrConfigInvalid.WithMsg("thread subscription store is not configured")
	}
	return subStore.UpsertThreadSubscription(ctx, sub)
}

// HandbackThreadSubscription releases an owner thread subscription for taskID back to normal evaluation.
func (e *Engine) HandbackThreadSubscription(ctx context.Context, channel, threadID, taskID, reason string) error {
	subStore := e.threadSubscriptionStore()
	if subStore == nil {
		return nil
	}
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return nil
	}
	if _, err := subStore.DeleteThreadSubscription(ctx, ch, th, tid); err != nil {
		return err
	}
	e.detachAsyncTaskSubscription(ctx, ch, th, tid)
	e.recordAudit(ctx, "executor", "subscription.handback", guard.NonEmpty(tid, th), "ok",
		fmt.Sprintf("channel=%s thread=%s reason=%s", ch, th, guard.NonEmpty(strings.TrimSpace(reason), "handback")), 0)
	return nil
}

func (e *Engine) resolveThreadSubscription(ctx context.Context, ev sdk.Event, meta map[string]string) intake.ThreadSubscriptionResolution {
	subStore := e.threadSubscriptionStore()
	if subStore == nil {
		return intake.ThreadSubscriptionResolution{Kind: intake.SubscriptionMatchNone}
	}
	evProbe := ev
	evProbe.Metadata = meta
	return intake.ResolveThreadSubscription(ctx, subStore, e.store, e.router, evProbe)
}

func (e *Engine) ensureOwnerThreadSubscription(ctx context.Context, ev sdk.Event, taskID, agentName string, meta map[string]string) {
	subStore := e.threadSubscriptionStore()
	if subStore == nil || strings.TrimSpace(taskID) == "" || !intake.ShouldTrackThreadSubscription(ev) {
		return
	}
	if _, err := subStore.UpsertThreadSubscription(ctx, store.ThreadSubscription{
		Channel:   strings.TrimSpace(ev.Channel),
		ThreadID:  strings.TrimSpace(ev.ThreadID),
		TaskID:    strings.TrimSpace(taskID),
		Role:      store.ThreadSubscriptionRoleOwner,
		AgentName: strings.TrimSpace(agentName),
	}); err != nil {
		logger.Warn(ctx, "failed persisting owner thread subscription",
			zap.String("task_id", taskID),
			zap.String("thread_id", ev.ThreadID),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return
	}

	// Persist initial authorization/mandate baseline for non-async tasks so follow-ups cannot escalate privileges.
	if e.store != nil && meta != nil {
		if _, exists := e.loadAsyncDispatchContext(ctx, taskID); !exists {
			baselineMeta := cloneMap(meta)
			delete(baselineMeta, guard.MetaTrustedControlPlane)
			e.saveAsyncDispatchContext(ctx, asyncDispatchContext{
				TaskID:       strings.TrimSpace(taskID),
				AgentName:    strings.TrimSpace(agentName),
				Channel:      strings.TrimSpace(ev.Channel),
				ThreadID:     strings.TrimSpace(ev.ThreadID),
				ActorID:      strings.TrimSpace(ev.ActorID),
				SourceChatID: strings.TrimSpace(ev.ThreadID),
				OriginalText: ev.Text,
				RequestID:    ev.RequestID,
				Metadata:     baselineMeta,
			})
		}
	}
}

func (e *Engine) handleContextOnlySubscription(ctx context.Context, p *dispatchPipeline, subRes intake.ThreadSubscriptionResolution) {
	if e == nil || p == nil || !subRes.HasTask {
		return
	}
	if !intake.IsActiveSubscriptionTaskStatus(subRes.Task.Status) {
		// context_only subscriptions never resume ended tasks.
		return
	}
	if p.meta == nil {
		p.meta = make(map[string]string, 4)
	}
	p.meta[intake.MetaKeySubscriptionRole] = store.ThreadSubscriptionRoleContextOnly
	p.meta[intake.MetaKeyContextOnlyTaskID] = subRes.Task.ID

	snippet := guard.TruncateRunes(strings.TrimSpace(guard.NonEmpty(p.text, p.ev.Text)), maxContextOnlyNoteRunes)
	if snippet == "" {
		return
	}
	e.recordContextOnlyNote(subRes.Task.ID, p.ev, snippet)

	if strings.TrimSpace(subRes.Task.ExternalID) != "" {
		agentName := guard.NonEmpty(subRes.Subscription.AgentName, subRes.Task.AgentName)
		if orch, execName, err := e.resolveOrchestrator(ctx, "", agentName); err == nil && orch != nil {
			_, _ = e.AppendTaskFollowup(ctx, FollowupTaskInput{
				TaskID:     subRes.Task.ID,
				ExternalID: subRes.Task.ExternalID,
				Executor:   execName,
				AgentName:  agentName,
				Channel:    p.ev.Channel,
				ThreadID:   p.ev.ThreadID,
				ActorID:    p.ev.ActorID,
				Content:    snippet,
				Wake:       false,
				Metadata: map[string]string{
					intake.MetaKeySubscriptionRole:  store.ThreadSubscriptionRoleContextOnly,
					intake.MetaKeyContextOnlyTaskID: subRes.Task.ID,
				},
			})
		}
	}
	e.recordAudit(ctx, p.ev.ActorID, "subscription.context_only", subRes.Task.ID, "ok",
		fmt.Sprintf("channel=%s thread=%s wake=false", p.ev.Channel, p.ev.ThreadID), 0)
}

func (e *Engine) recordContextOnlyNote(taskID string, ev sdk.Event, snippet string) {
	tid := strings.TrimSpace(taskID)
	clean := strings.TrimSpace(snippet)
	if e == nil || tid == "" || clean == "" {
		return
	}
	actor := guard.NonEmpty(strings.TrimSpace(ev.ActorName), guard.NonEmpty(strings.TrimSpace(ev.ActorID), "participant"))
	line := fmt.Sprintf("[%s (%s)]: %s", actor, guard.NonEmpty(strings.TrimSpace(ev.ThreadID), ev.Channel), clean)

	e.contextNotes.mu.Lock()
	defer e.contextNotes.mu.Unlock()
	if e.contextNotes.notes == nil {
		e.contextNotes.notes = make(map[string][]string)
	}
	cur := e.contextNotes.notes[tid]
	cur = append(cur, line)
	if len(cur) > maxContextOnlyNotesPerTask {
		cur = append([]string(nil), cur[len(cur)-maxContextOnlyNotesPerTask:]...)
	}
	e.contextNotes.notes[tid] = cur
}

func (e *Engine) contextOnlyNotesForTask(taskID string) string {
	tid := strings.TrimSpace(taskID)
	if e == nil || tid == "" {
		return ""
	}
	e.contextNotes.mu.Lock()
	defer e.contextNotes.mu.Unlock()
	lines := e.contextNotes.notes[tid]
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) applySubscribedRouteAndClamp(ctx context.Context, p *dispatchPipeline, route intake.RouteResult) intake.RouteResult {
	if e == nil || p == nil || p.subscription == nil || p.subscription.Kind != intake.SubscriptionMatchOwner {
		return route
	}
	sub := p.subscription.Subscription
	task := p.subscription.Task

	if route.Mode == intake.RouteModeIgnore || (route.Prefix == "" && route.MatchedLayer != intake.MatchedLayerMentionAlias) {
		targetAgent := strings.TrimSpace(guard.NonEmpty(sub.AgentName, task.AgentName))
		if targetAgent == "" {
			if cfg := e.currentConfig(); cfg != nil {
				targetAgent = cfg.Roles.Default
			}
		}
		label := targetAgent
		if resolvedName, resolvedLabel, ok := e.resolveKnownAgent(targetAgent); ok {
			targetAgent = resolvedName
			label = resolvedLabel
		}
		route.Mode = intake.RouteModeDirect
		route.Action = ""
		route.AgentName = targetAgent
		route.Label = label
		route.MatchedLayer = intake.MatchedLayerThreadSubscription
		route.BlockedExclusive = false
		route.Body = guard.NonEmpty(route.Body, guard.NonEmpty(p.text, p.ev.Text))
		if e.router != nil {
			if allowed, explicit := e.router.AgentAutoReplyPolicy(targetAgent); explicit {
				v := allowed
				route.AutoReply = &v
			}
			if guard.DetectCodeFixRequest(route.Body, p.meta) {
				e.router.ApplyCodeFixPolicy(p.ev, &route, nil, guard.IntentCodeFix)
			}
		}
	}

	if ac, hasAC := e.loadAsyncDispatchContext(ctx, sub.TaskID); hasAC && len(ac.Metadata) > 0 {
		p.origTaskMeta = cloneMap(ac.Metadata)
		if origFP := strings.TrimSpace(ac.Metadata[guard.MetaKeyMandateFingerprint]); origFP != "" && strings.TrimSpace(p.meta[guard.MetaKeyMandateFingerprint]) == "" {
			p.meta[guard.MetaKeyMandateFingerprint] = origFP
		}
	}
	if bg := e.contextOnlyNotesForTask(sub.TaskID); bg != "" {
		existing := strings.TrimSpace(p.meta[sdk.MetaKeyContextWindow])
		if existing == "" {
			p.meta[sdk.MetaKeyContextWindow] = "[Background Thread Context]\n" + bg
		} else if !strings.Contains(existing, bg) {
			p.meta[sdk.MetaKeyContextWindow] = existing + "\n\n[Background Thread Context]\n" + bg
		}
	}

	return route
}

// clampSubscribedPrivileges ensures a follow-up on a subscribed thread never escalates
// the original task's authorization or mandate privileges (e.g. read_only / auto_reply=false).
func (e *Engine) clampSubscribedPrivileges(p *dispatchPipeline) {
	if p == nil || p.subscription == nil || p.subscription.Kind != intake.SubscriptionMatchOwner || len(p.origTaskMeta) == 0 {
		return
	}
	if p.meta == nil {
		p.meta = make(map[string]string)
	}
	if p.origTaskMeta[guard.MetaKeyReadOnly] == guard.MetaFlagTrue || p.origTaskMeta[guard.MetaKeyCodeFixDowngraded] == guard.MetaFlagTrue {
		p.route.ReadOnly = true
		p.route.PolicyDowngraded = true
		p.route.StopBoundary = ""
		p.route.Intent = guard.IntentTriage
		if strings.TrimSpace(p.route.PolicyReason) == "" {
			p.route.PolicyReason = guard.NonEmpty(p.origTaskMeta[guard.MetaKeyCodeFixPolicyReason], guard.ReasonCodeFixUnauthorizedDowngraded)
		}
		p.meta[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
		p.meta[guard.MetaKeyCodeFixDowngraded] = guard.MetaFlagTrue
		p.meta["intent"] = guard.IntentTriage
		p.meta[guard.MetaKeyCodeFixPolicyReason] = p.route.PolicyReason
		delete(p.meta, guard.MetaKeyStopBoundary)
		delete(p.meta, guard.MetaKeyAutoFixStopBoundary)
	}
	if p.origTaskMeta[guard.MetaKeyAutoReply] == guard.MetaFlagFalse {
		v := false
		p.route.AutoReply = &v
		p.meta[guard.MetaKeyAutoReply] = guard.MetaFlagFalse
	}
}

func isHandbackSignal(status string, meta map[string]string) bool {
	if strings.EqualFold(strings.TrimSpace(status), sdk.MetaKeyHandback) {
		return true
	}
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyHandback]), guard.MetaFlagTrue) {
		return true
	}
	return false
}

func (e *Engine) releaseSubscriptionOnHandback(ctx context.Context, p *dispatchPipeline, taskID, reason string, releaseSub bool) {
	if e == nil || p == nil {
		return
	}
	if releaseSub {
		if subStore := e.threadSubscriptionStore(); subStore != nil && strings.TrimSpace(p.ev.Channel) != "" && strings.TrimSpace(p.ev.ThreadID) != "" {
			_, _ = subStore.DeleteThreadSubscription(ctx, strings.TrimSpace(p.ev.Channel), strings.TrimSpace(p.ev.ThreadID), strings.TrimSpace(taskID))
		}
		e.detachAsyncTaskSubscription(ctx, p.ev.Channel, p.ev.ThreadID, taskID)
	}
	e.recordAudit(ctx, guard.NonEmpty(p.ev.ActorID, "executor"), "subscription.handback", guard.NonEmpty(taskID, p.ev.ThreadID), "ok",
		fmt.Sprintf("channel=%s thread=%s release=%v reason=%s", p.ev.Channel, p.ev.ThreadID, releaseSub, guard.NonEmpty(strings.TrimSpace(reason), "handback")), 0)

	baseMeta := cloneMap(p.rawMeta)
	delete(baseMeta, guard.MetaTrustedControlPlane)
	delete(baseMeta, intake.MetaKeySubscribedFollowup)
	delete(baseMeta, intake.MetaKeySubscribedTaskID)
	delete(baseMeta, intake.MetaKeySubscriptionRole)
	delete(baseMeta, "followup_task_id")
	delete(baseMeta, "followup_external_id")
	baseMeta[intake.MetaKeyHandbackReleased] = guard.MetaFlagTrue
	baseMeta["force_new_task"] = guard.MetaFlagTrue

	p.ev = p.rawEvent
	p.text = p.rawText
	p.meta = baseMeta
	p.route = intake.RouteResult{}
	p.gate = store.GateState{}
	p.untrusted = ""
	p.overrideAgent = ""
	p.subscription = nil
	p.origTaskMeta = nil
	p.skipAdmissionNoise = false
}

func (e *Engine) detachAsyncTaskSubscription(ctx context.Context, channel, threadID, taskID string) {
	if e == nil || e.store == nil {
		return
	}
	tid := strings.TrimSpace(taskID)
	if tid != "" {
		if ac, ok := e.loadAsyncDispatchContext(ctx, tid); ok {
			ac.SubscriptionDetached = true
			e.saveAsyncDispatchContext(ctx, ac)
		}
		return
	}
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	if ch == "" || th == "" {
		return
	}
	tasks, err := e.store.ListTasks(ctx, 100)
	if err != nil {
		return
	}
	for _, t := range tasks {
		ac, ok := e.loadAsyncDispatchContext(ctx, t.ID)
		if !ok {
			continue
		}
		taskCh := strings.TrimSpace(guard.NonEmpty(ac.Channel, t.Channel))
		taskTh := strings.TrimSpace(guard.NonEmpty(ac.ThreadID, ac.SourceChatID))
		if strings.EqualFold(taskCh, ch) && taskTh == th {
			ac.SubscriptionDetached = true
			e.saveAsyncDispatchContext(ctx, ac)
		}
	}
}

func (e *Engine) canThreadParticipantRevokeSubscription(ctx context.Context, ev sdk.Event) bool {
	if e == nil || strings.TrimSpace(ev.ActorID) == "" || strings.TrimSpace(ev.ThreadID) == "" {
		return false
	}
	ch := strings.TrimSpace(ev.Channel)
	th := strings.TrimSpace(ev.ThreadID)
	if subStore := e.threadSubscriptionStore(); subStore != nil {
		if subs, err := subStore.ListThreadSubscriptions(ctx, ch, th); err == nil && len(subs) > 0 {
			return true
		}
	}
	_, _, hasActive := e.findActiveThreadExternalTask(ctx, ch, th, "")
	return hasActive
}

func (e *Engine) hasResumableOwnerSubscription(ctx context.Context, ev sdk.Event) bool {
	res := e.resolveThreadSubscription(ctx, ev, ev.Metadata)
	return res.Kind == intake.SubscriptionMatchOwner
}

func (e *Engine) stopThreadSubscriptionsControl(ctx context.Context, ev sdk.Event, taskID string) (int64, error) {
	subStore := e.threadSubscriptionStore()
	if subStore == nil {
		return 0, errcode.ErrConfigInvalid.WithMsg("thread subscription store is not configured")
	}
	ch := strings.TrimSpace(ev.Channel)
	th := strings.TrimSpace(ev.ThreadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, errcode.ErrParamMissing.WithMsg("channel and thread_id are required to stop thread subscription")
	}

	n, err := subStore.StopThreadSubscriptions(ctx, ch, th, tid)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		targetTaskID := tid
		agentName := ""
		if targetTaskID == "" {
			if activeTask, _, found := e.findActiveThreadExternalTask(ctx, ch, th, ""); found {
				targetTaskID = activeTask.ID
				agentName = activeTask.AgentName
			}
		} else if e.store != nil {
			if t, getErr := e.store.GetTask(ctx, targetTaskID); getErr == nil {
				agentName = t.AgentName
			}
		}
		if targetTaskID != "" {
			if _, upErr := subStore.UpsertThreadSubscription(ctx, store.ThreadSubscription{
				Channel:        ch,
				ThreadID:       th,
				TaskID:         targetTaskID,
				Role:           store.ThreadSubscriptionRoleOwner,
				AgentName:      agentName,
				StoppedByHuman: true,
			}); upErr != nil {
				return 0, upErr
			}
			n = 1
		}
	}
	e.detachAsyncTaskSubscription(ctx, ch, th, tid)
	return n, nil
}

func (e *Engine) unsubscribeThreadControl(ctx context.Context, ev sdk.Event, taskID string) (int64, error) {
	subStore := e.threadSubscriptionStore()
	if subStore == nil {
		return 0, errcode.ErrConfigInvalid.WithMsg("thread subscription store is not configured")
	}
	ch := strings.TrimSpace(ev.Channel)
	th := strings.TrimSpace(ev.ThreadID)
	tid := strings.TrimSpace(taskID)
	if ch == "" || th == "" {
		return 0, errcode.ErrParamMissing.WithMsg("channel and thread_id are required to unsubscribe thread")
	}
	n, err := subStore.DeleteThreadSubscription(ctx, ch, th, tid)
	if err != nil {
		return 0, err
	}
	e.detachAsyncTaskSubscription(ctx, ch, th, tid)
	return n, nil
}

// isAffirmativeSubscribedAck reports whether utterance is a short affirmative continuation reply
// (e.g. "yes", "ok", "sure") rather than an explicit task-closure phrase.
func isAffirmativeSubscribedAck(raw string) bool {
	switch intake.NormalizeAckText(raw) {
	case "yes", "yep", "yup", "sure", "ok", "okay", "k", "kk", "lgtm", "sgtm", "好", "好的", "好哒", "好嘞", "可以", "行":
		return true
	default:
		return false
	}
}

func (e *Engine) reopenEndedTaskForOwnerSubscription(ctx context.Context, task store.Task, ev sdk.Event) bool {
	if e == nil || e.store == nil || task.ID == "" {
		return false
	}
	if intake.IsActiveSubscriptionTaskStatus(task.Status) {
		return true
	}
	if reval := e.RevalidateMandate(ctx, task, ev); !reval.Valid {
		e.recordAudit(ctx, ev.ActorID, "mandate.revalidate_rejected", task.ID, "rejected",
			fmt.Sprintf("reason=%s %s", guard.NonEmpty(reval.ReasonCode, "invalid"), logger.RedactSecrets(reval.Reason)), 0)
		return false
	}
	if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskStatusInProgress, "", 0, "", ""); err != nil {
		logger.Warn(ctx, "failed reopening ended task for owner subscription",
			zap.String("task_id", task.ID),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return false
	}
	e.recordAudit(ctx, "system", "task.subscription_resumed", task.ID, store.TaskStatusInProgress,
		fmt.Sprintf("previous_status=%s", task.Status), 0)
	return true
}

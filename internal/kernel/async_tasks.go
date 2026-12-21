package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// TaskStatusDispatched marks a task that has been accepted by an async external orchestrator
	// and is awaiting completion report callback/polling.
	TaskStatusDispatched = "dispatched"

	defaultFallbackAgent   = "assistant"
	asyncTaskSessionPrefix = "async_task:"
)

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
	TaskID               string            `json:"task_id,omitempty"`
	ExternalID           string            `json:"external_id,omitempty"`
	Executor             string            `json:"executor,omitempty"`
	AgentName            string            `json:"agent_name,omitempty"`
	Channel              string            `json:"channel,omitempty"`
	ThreadID             string            `json:"thread_id,omitempty"`
	ActorID              string            `json:"actor_id,omitempty"`
	SourceKind           string            `json:"source_kind,omitempty"`
	SourceChatID         string            `json:"source_chat_id,omitempty"`
	SourceMessageID      string            `json:"source_message_id,omitempty"`
	SourceURL            string            `json:"source_url,omitempty"`
	OriginalText         string            `json:"original_text,omitempty"`
	HandoffTarget        string            `json:"handoff_target,omitempty"`
	RequestID            string            `json:"request_id,omitempty"`
	SubscriptionDetached bool              `json:"subscription_detached,omitempty"`
	Metadata             map[string]string `json:"metadata,omitempty"`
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
	taskID := strings.TrimSpace(guard.NonEmpty(meta[sdk.MetaKeyTaskID], dispRes.Metadata[sdk.MetaKeyTaskID]))
	sourceRef := strings.TrimSpace(guard.NonEmpty(meta["source_ref"], meta["record_id"]))
	effAgent := strings.TrimSpace(guard.NonEmpty(agentName, dispRes.AgentName))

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
		title := guard.TruncateRunes(guard.NonEmpty(meta["title"], guard.NonEmpty(ev.Text, extID)), 120)
		if title == "" {
			title = fmt.Sprintf("Async task (%s)", guard.NonEmpty(effAgent, "agent"))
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

	if task.ID != "" {
		var gate store.GateState
		if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
			gate = gs
		}
		if snapped, snapErr := e.attachTaskMandateSnapshot(ctx, task.ID, effAgent, gate, ev.ActorID, ev.Channel, ev.ThreadID, meta); snapErr == nil && snapped.ID != "" {
			task = snapped
		}
	}

	_, sourceKind := isRadarInterceptSource(ev)
	if sourceKind == "" && meta != nil {
		sourceKind = strings.TrimSpace(meta[sdk.MetaKeySourceKind])
	}
	if sourceKind == "" && ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) {
		sourceKind = sdk.SourceKindIMDirect
	}
	mergedMeta := cloneMap(meta)
	delete(mergedMeta, guard.MetaTrustedControlPlane)
	for k, v := range dispRes.Metadata {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(k) != guard.MetaTrustedControlPlane {
			mergedMeta[k] = v
		}
	}
	mergedMeta[sdk.MetaKeyTaskID] = task.ID
	if extID != "" {
		mergedMeta[sdk.MetaKeyExternalID] = extID
	}

	asyncCtx := asyncDispatchContext{
		TaskID:          task.ID,
		ExternalID:      guard.NonEmpty(extID, task.ExternalID),
		Executor:        strings.TrimSpace(guard.NonEmpty(dispRes.Executor, meta["executor"])),
		AgentName:       effAgent,
		Channel:         strings.TrimSpace(guard.NonEmpty(ev.Channel, task.Channel)),
		ThreadID:        strings.TrimSpace(guard.NonEmpty(meta[sdk.MetaKeySourceChatID], ev.ThreadID)),
		ActorID:         strings.TrimSpace(ev.ActorID),
		SourceKind:      sourceKind,
		SourceChatID:    strings.TrimSpace(guard.NonEmpty(meta[sdk.MetaKeySourceChatID], ev.ThreadID)),
		SourceMessageID: strings.TrimSpace(guard.NonEmpty(meta[sdk.MetaKeyMessageID], meta[sdk.MetaKeyReplyTo])),
		SourceURL:       strings.TrimSpace(meta[sdk.MetaKeySourceURL]),
		OriginalText:    ev.Text,
		HandoffTarget:   strings.TrimSpace(guard.NonEmpty(dispRes.Metadata[sdk.MetaKeyHandoffTarget], meta[sdk.MetaKeyHandoffTarget])),
		RequestID:       ev.RequestID,
		Metadata:        mergedMeta,
	}
	e.saveAsyncDispatchContext(ctx, asyncCtx)
	e.ensureOwnerThreadSubscription(ctx, ev, task.ID, effAgent, mergedMeta)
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
	subStore := e.threadSubscriptionStore()
	for _, t := range tasks {
		if store.IsTerminalTaskStatus(t.Status) || strings.TrimSpace(t.ExternalID) == "" {
			continue
		}
		if wantAgent != "" && strings.TrimSpace(t.AgentName) != "" && !strings.EqualFold(strings.TrimSpace(t.AgentName), wantAgent) {
			continue
		}
		ac, ok := e.loadAsyncDispatchContext(ctx, t.ID)
		if !ok || ac.SubscriptionDetached {
			continue
		}
		taskCh := strings.TrimSpace(guard.NonEmpty(ac.Channel, t.Channel))
		taskThread := strings.TrimSpace(guard.NonEmpty(ac.ThreadID, ac.SourceChatID))
		if strings.EqualFold(taskCh, ch) && taskThread == tid {
			if subStore != nil {
				if sub, found, err := subStore.GetThreadSubscription(ctx, ch, tid, t.ID); err == nil && found {
					if sub.StoppedByHuman || sub.Role == store.ThreadSubscriptionRoleContextOnly {
						continue
					}
				}
			}
			return t, ac, true
		}
	}
	return store.Task{}, asyncDispatchContext{}, false
}

// HasActiveThreadTask reports whether a non-terminal task or unstopped active owner subscription
// is currently bound to (channel, threadID).
func (e *Engine) HasActiveThreadTask(ctx context.Context, channel, threadID string) bool {
	if e == nil || e.store == nil {
		return false
	}
	ch := strings.TrimSpace(channel)
	tid := strings.TrimSpace(threadID)
	if ch == "" || tid == "" {
		return false
	}
	if subStore := e.threadSubscriptionStore(); subStore != nil {
		if subs, err := subStore.ListThreadSubscriptions(ctx, ch, tid); err == nil && len(subs) > 0 {
			for _, sub := range subs {
				if sub.StoppedByHuman || sub.Role != store.ThreadSubscriptionRoleOwner {
					continue
				}
				if t, tErr := e.store.GetTask(ctx, sub.TaskID); tErr == nil && !store.IsTerminalTaskStatus(t.Status) {
					return true
				}
			}
		}
	}
	_, _, found := e.findActiveThreadExternalTask(ctx, ch, tid, "")
	return found
}

// IngestTrackerRecord ingests a structured WatchableTracker completion record directly into
// the kernel approval pipeline, emitting an owner DM draft_reply approval card.
func (e *Engine) IngestTrackerRecord(ctx context.Context, trackerName string, rec sdk.TrackerRecord) (HandleResult, error) {
	start := time.Now()
	ctx, reqID := logger.EnsureRequestID(ctx, "trp")
	raw, _ := json.Marshal(rec)
	ev := sdk.Event{
		ID:               fmt.Sprintf("tracker_report:%s:%s:%s", trackerName, guard.NonEmpty(rec.RecordID, guard.NonEmpty(rec.ExternalID, rec.TaskID)), rec.Hash),
		RequestID:        reqID,
		Channel:          trackerName,
		ActorID:          "tracker_watcher",
		Kind:             sdk.EventKindTrackerReport,
		Text:             rec.Title,
		UntrustedPayload: string(raw),
		Metadata: map[string]string{
			"tracker_name":        trackerName,
			"record_id":           rec.RecordID,
			sdk.MetaKeyTaskID:     rec.TaskID,
			sdk.MetaKeyExternalID: rec.ExternalID,
			"status":              rec.Status,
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
		rec.TaskID = ev.Metadata[sdk.MetaKeyTaskID]
	}
	if rec.ExternalID == "" && ev.Metadata != nil {
		rec.ExternalID = ev.Metadata[sdk.MetaKeyExternalID]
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
			HandoffTarget: ev.Metadata[sdk.MetaKeyHandoffTarget],
			ArtifactURL:   rec.URL,
		}
	}
	trackerName := ev.Channel
	if ev.Metadata != nil {
		trackerName = guard.NonEmpty(ev.Metadata["tracker_name"], ev.Channel)
	}
	return e.ingestTrackerReport(ctx, trackerName, rec, ev, start)
}

func (e *Engine) handleTrackerStatusEvent(ctx context.Context, ev sdk.Event, start time.Time) (HandleResult, error) {
	if e == nil || e.store == nil {
		return HandleResult{}, errcode.ErrConfigInvalid.WithMsg("store is required to ingest tracker status events")
	}
	var rec sdk.TrackerRecord
	if raw := strings.TrimSpace(ev.UntrustedPayload); raw != "" {
		_ = json.Unmarshal([]byte(raw), &rec)
	}
	if ev.Metadata != nil {
		if rec.RecordID == "" {
			rec.RecordID = ev.Metadata["record_id"]
		}
		if rec.TaskID == "" {
			rec.TaskID = ev.Metadata[sdk.MetaKeyTaskID]
		}
		if rec.ExternalID == "" {
			rec.ExternalID = ev.Metadata[sdk.MetaKeyExternalID]
		}
		if rec.Status == "" {
			rec.Status = ev.Metadata["status"]
		}
	}
	trackerName := ev.Channel
	if ev.Metadata != nil {
		trackerName = guard.NonEmpty(ev.Metadata["tracker_name"], ev.Channel)
	}

	taskID := strings.TrimSpace(rec.TaskID)
	externalID := strings.TrimSpace(rec.ExternalID)
	task, hasTask := e.lookupAsyncTask(ctx, taskID, externalID)
	if !hasTask || store.IsTerminalTaskStatus(task.Status) {
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "ignored",
			SuppressSourceReply: true,
			DurationMS:          time.Since(start).Milliseconds(),
		}, nil
	}

	if store.IsCancelledStatus(rec.Status) {
		if _, err := e.store.UpdateTask(ctx, task.ID, store.TaskPatch{Status: store.TaskStatusCancelled}); err != nil {
			return HandleResult{}, err
		}
		e.detachTaskSubscriptionsAndPendingApprovals(ctx, task.ID, guard.NonEmpty(ev.ActorID, "tracker_watcher"))

		reason := "external_cancelled"
		if r, ok := rec.Fields["reason"].(string); ok && strings.TrimSpace(r) != "" {
			reason = strings.TrimSpace(r)
		}
		durationMS := time.Since(start).Milliseconds()
		e.recordAudit(
			ctx,
			guard.NonEmpty(ev.ActorID, "tracker_watcher"),
			"tracker.external_cancelled",
			task.ID,
			store.TaskStatusCancelled,
			fmt.Sprintf("tracker=%s external_id=%s reason=%s", guard.NonEmpty(trackerName, "-"), guard.NonEmpty(externalID, "-"), reason),
			durationMS,
		)
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              store.TaskStatusCancelled,
			SuppressSourceReply: true,
			DurationMS:          durationMS,
		}, nil
	}

	var lastActivityRaw string
	if rec.Fields != nil {
		if s, ok := rec.Fields["last_activity_at"].(string); ok {
			lastActivityRaw = strings.TrimSpace(s)
		}
	}
	if lastActivityRaw == "" && ev.Metadata != nil {
		lastActivityRaw = strings.TrimSpace(ev.Metadata["last_activity_at"])
	}

	shouldTouch := true
	if lastActivityRaw != "" {
		if actTS, actErr := store.ParseTimestampFlexible(lastActivityRaw); actErr == nil {
			if updTS, updErr := store.ParseTimestampFlexible(task.UpdatedAt); updErr == nil && !actTS.After(updTS) {
				shouldTouch = false
			}
		}
	}
	if shouldTouch {
		if _, err := e.store.UpdateTask(ctx, task.ID, store.TaskPatch{}); err != nil {
			return HandleResult{}, err
		}
	}
	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              "progress_recorded",
		SuppressSourceReply: true,
		DurationMS:          time.Since(start).Milliseconds(),
	}, nil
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
			Summary:     guard.NonEmpty(ev.Text, rec.Title),
			DraftReply:  guard.NonEmpty(ev.Text, rec.Title),
			ArtifactURL: rec.URL,
		}
	}

	taskID := strings.TrimSpace(guard.NonEmpty(rec.TaskID, ev.Metadata[sdk.MetaKeyTaskID]))
	externalID := strings.TrimSpace(guard.NonEmpty(rec.ExternalID, ev.Metadata[sdk.MetaKeyExternalID]))
	task, hasTask := e.lookupAsyncTask(ctx, taskID, externalID)
	var asyncCtx asyncDispatchContext
	if hasTask {
		taskID = task.ID
		externalID = guard.NonEmpty(externalID, task.ExternalID)
		asyncCtx, _ = e.loadAsyncDispatchContext(ctx, task.ID)
	}

	targetChannel := strings.TrimSpace(guard.NonEmpty(asyncCtx.Channel, guard.NonEmpty(task.Channel, ev.Metadata["source_channel"])))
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
		} else if cfg := e.currentConfig(); cfg != nil {
			if canonical, _, ok := guard.LookupAgentConfigNamedCaseInsensitive(cfg.Agents, trimmed); ok {
				agentName = canonical
				break
			}
		}
	}
	if agentName == "" {
		defaultAgent := defaultFallbackAgent
		if cfg := e.currentConfig(); cfg != nil {
			defaultAgent = guard.NonEmpty(cfg.Roles.Default, defaultFallbackAgent)
		}
		agentName = strings.TrimSpace(guard.NonEmpty(asyncCtx.AgentName, guard.NonEmpty(task.AgentName, guard.NonEmpty(ev.Metadata["agent_name"], guard.NonEmpty(report.AgentName, defaultAgent)))))
	}

	dmThread := e.Radar().ResolveOwnerDMThread(ctx, targetChannel)
	draftReply := strings.TrimSpace(guard.NonEmpty(report.DraftReply, guard.NonEmpty(report.Summary, guard.NonEmpty(ev.Text, rec.Title))))
	subject := guard.TruncateRunes(guard.NonEmpty(rec.Title, guard.NonEmpty(task.Title, guard.NonEmpty(asyncCtx.OriginalText, fmt.Sprintf("Task %s completed", guard.NonEmpty(taskID, externalID))))), 120)

	payloadMeta := cloneMap(asyncCtx.Metadata)
	delete(payloadMeta, guard.MetaTrustedControlPlane)
	if taskID != "" {
		payloadMeta[sdk.MetaKeyTaskID] = taskID
	}
	if externalID != "" {
		payloadMeta[sdk.MetaKeyExternalID] = externalID
	}
	if asyncCtx.Executor != "" {
		payloadMeta["executor"] = asyncCtx.Executor
	}
	if strings.TrimSpace(trackerName) != "" {
		payloadMeta["tracker_name"] = strings.TrimSpace(trackerName)
	}
	if ht := strings.TrimSpace(guard.NonEmpty(report.HandoffTarget, asyncCtx.HandoffTarget)); ht != "" {
		payloadMeta[sdk.MetaKeyHandoffTarget] = ht
	}
	if trackerAgent := strings.TrimSpace(report.AgentName); trackerAgent != "" && !strings.EqualFold(trackerAgent, agentName) {
		payloadMeta["tracker_agent_name"] = trackerAgent
	}
	if targetChannel != "" {
		payloadMeta["source_channel"] = targetChannel
	}
	sourceChatID := strings.TrimSpace(guard.NonEmpty(asyncCtx.SourceChatID, guard.NonEmpty(asyncCtx.ThreadID, ev.Metadata[sdk.MetaKeySourceChatID])))
	if sourceChatID != "" {
		payloadMeta[sdk.MetaKeySourceChatID] = sourceChatID
	}

	sourceKind := strings.TrimSpace(asyncCtx.SourceKind)
	if sourceKind == "" {
		switch {
		case strings.EqualFold(strings.TrimSpace(payloadMeta[sdk.MetaKeyChatType]), sdk.ChatTypeDirect):
			sourceKind = sdk.SourceKindIMDirect
		case sourceChatID != "":
			sourceKind = sdk.SourceKindIMGroup
		default:
			sourceKind = sdk.SourceKindTrackerReport
		}
	}
	isComment := strings.EqualFold(sourceKind, sdk.SourceKindDocComment) ||
		strings.EqualFold(sourceKind, sdk.SourceKindCommentMention) ||
		(strings.TrimSpace(ev.Metadata["file_token"]) != "" && strings.TrimSpace(ev.Metadata["comment_id"]) != "")
	hasReplyTarget := isComment || sourceChatID != ""
	payloadMeta[sdk.MetaKeyHasExternalReplyTarget] = strconv.FormatBool(hasReplyTarget)

	options := make([]string, 0, len(report.Options))
	for _, opt := range report.Options {
		if clean := strings.TrimSpace(opt); clean != "" {
			options = append(options, clean)
		}
	}
	if len(options) == 0 {
		hasExtRef := externalID != "" || taskID != "" || strings.TrimSpace(report.HandoffTarget) != ""
		if polDec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
			Stage:          sdk.DispatchPolicyStageDraftOptions,
			Event:          ev,
			AgentName:      agentName,
			HasExternalRef: hasExtRef,
			Metadata: map[string]string{
				sdk.MetaKeyTaskID:                 taskID,
				sdk.MetaKeyExternalID:             externalID,
				sdk.MetaKeyHandoffTarget:          strings.TrimSpace(report.HandoffTarget),
				sdk.MetaKeySourceChatID:           sourceChatID,
				sdk.MetaKeySourceKind:             sourceKind,
				sdk.MetaKeyHasExternalReplyTarget: strconv.FormatBool(hasReplyTarget),
			},
		}); handled && len(polDec.DraftOptions) > 0 {
			options = append(options, polDec.DraftOptions...)
		}
	}

	payload := ApprovalPayload{
		TaskID:          taskID,
		SourceKind:      sourceKind,
		SourceChatID:    sourceChatID,
		SourceMessageID: strings.TrimSpace(guard.NonEmpty(asyncCtx.SourceMessageID, ev.Metadata["source_message_id"])),
		SourceURL:       strings.TrimSpace(guard.NonEmpty(report.ArtifactURL, guard.NonEmpty(rec.URL, guard.NonEmpty(asyncCtx.SourceURL, ev.Metadata[sdk.MetaKeySourceURL])))),
		OriginalText:    guard.NonEmpty(asyncCtx.OriginalText, rec.Title),
		DraftReply:      draftReply,
		Options:         options,
		Metadata:        payloadMeta,
	}

	if res, handled := e.tryDeliverOwnerDirectCompletion(ctx, ev, task, hasTask, taskID, externalID, agentName, targetChannel, dmThread, subject, asyncCtx, payload, report, rec, start); handled {
		return res, nil
	}

	if res, handled := e.tryAsyncAutoReplyCompletion(ctx, ev, task, hasTask, taskID, externalID, agentName, targetChannel, dmThread, subject, payload, rec, start); handled {
		return res, nil
	}

	apr, err := e.RequestApproval(ctx, store.ApprovalKindDraftReply, agentName, subject, payload, targetChannel, dmThread)
	if err != nil {
		return HandleResult{}, err
	}
	e.Radar().DeliverRadarDraftCard(ctx, &apr, payload, dmThread)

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
		guard.NonEmpty(ev.ActorID, "tracker_watcher"),
		"tracker.completion_report",
		apr.ID,
		metricStatusPendingApproval,
		fmt.Sprintf("ingested completion report external_id=%s task_id=%s -> dm=%s", guard.NonEmpty(externalID, "-"), guard.NonEmpty(taskID, "-"), guard.NonEmpty(dmThread, "-")),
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

func (e *Engine) tryDeliverOwnerDirectCompletion(
	ctx context.Context,
	ev sdk.Event,
	task store.Task,
	hasTask bool,
	taskID, externalID, agentName, targetChannel, dmThread, subject string,
	asyncCtx asyncDispatchContext,
	payload ApprovalPayload,
	report *sdk.TrackerCompletionReport,
	rec sdk.TrackerRecord,
	start time.Time,
) (HandleResult, bool) {
	if e == nil || e.store == nil {
		return HandleResult{}, false
	}
	isDirect := strings.EqualFold(strings.TrimSpace(payload.SourceKind), sdk.SourceKindIMDirect) ||
		strings.EqualFold(strings.TrimSpace(payload.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect)
	if !isDirect {
		return HandleResult{}, false
	}

	ownerActor := strings.TrimSpace(guard.NonEmpty(asyncCtx.ActorID, payload.Metadata["actor_id"]))
	if !e.Radar().IsConfiguredOwner(ownerActor) {
		return HandleResult{}, false
	}

	ch := e.Radar().ResolveChannelWithContext(ctx, targetChannel)
	deliverTarget := strings.TrimSpace(guard.NonEmpty(payload.SourceChatID, dmThread))
	if ch == nil || deliverTarget == "" {
		return HandleResult{}, false
	}

	fullBody := ""
	if report != nil {
		fullBody = report.FullBody
	}
	directBody := strings.TrimSpace(guard.NonEmpty(fullBody, payload.DraftReply))
	if directBody == "" {
		return HandleResult{}, false
	}

	idemKey := fmt.Sprintf("owner_dm_completion:%s:%s", guard.NonEmpty(taskID, externalID), guard.NonEmpty(rec.Hash, ev.ID))
	sendMeta := map[string]string{
		sdk.MetaKeyChatType:       sdk.ChatTypeDirect,
		sdk.MetaKeyIdempotencyKey: idemKey,
	}
	if replyTo := strings.TrimSpace(payload.SourceMessageID); replyTo != "" {
		sendMeta[sdk.MetaKeyReplyTo] = replyTo
	}

	sendCtx := e.AttachSubprocessContext(ctx, ev)
	var sendErr error
	if e.outbox != nil {
		effPayload := map[string]string{
			"channel":     ch.Name(),
			"thread_id":   deliverTarget,
			"task_id":     taskID,
			"external_id": externalID,
			"agent":       agentName,
		}
		_, sendErr = e.outbox.RunWithOptions(sendCtx, "channel.owner_dm_completion", idemKey, effPayload, execrt.EffectRunOptions{MaxAttempts: 1}, func(runCtx context.Context) (string, error) {
			if cErr := ch.Send(runCtx, deliverTarget, directBody, sendMeta); cErr != nil {
				return "", cErr
			}
			return outboxSentOKJSON, nil
		})
	} else {
		sendErr = ch.Send(sendCtx, deliverTarget, directBody, sendMeta)
	}
	if sendErr != nil {
		logger.Warn(ctx, "owner direct completion delivery failed; falling back to draft_reply approval",
			zap.String("agent", agentName),
			zap.String("task_id", taskID),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
		return HandleResult{}, false
	}

	if hasTask && task.ID != "" && !guard.IsTerminalStage2TaskStatus(task.Status) {
		e.maybeAutoCurateAsyncTask(ctx, taskID, externalID, agentName, subject, payload)
	}
	e.closeAndSyncExternalTask(ctx, taskID, externalID, "owner_dm_delivered", ownerActor)

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		ownerActor,
		"tracker.owner_dm_delivered",
		guard.NonEmpty(taskID, externalID),
		"ok",
		fmt.Sprintf("agent=%s thread=%s", agentName, deliverTarget),
		durationMS,
	)
	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              "owner_dm_delivered",
		Reply:               directBody,
		SuppressSourceReply: true,
		DurationMS:          durationMS,
	}, true
}

func (e *Engine) tryAsyncAutoReplyCompletion(
	ctx context.Context,
	ev sdk.Event,
	task store.Task,
	hasTask bool,
	taskID, externalID, agentName, targetChannel, dmThread, subject string,
	payload ApprovalPayload,
	rec sdk.TrackerRecord,
	start time.Time,
) (HandleResult, bool) {
	if e == nil || e.store == nil || strings.TrimSpace(payload.DraftReply) == "" {
		return HandleResult{}, false
	}
	liveGate, err := e.store.GetGateState(ctx)
	if err != nil {
		return HandleResult{}, false
	}
	if !e.Radar().ShouldAutoReplyAsyncCompletion(agentName, liveGate, payload.SourceChatID, payload.SourceKind, payload.Metadata[guard.MetaKeyIntent]) {
		return HandleResult{}, false
	}
	if e.router != nil {
		recordedFP := strings.TrimSpace(payload.Metadata[guard.MetaKeyMandateFingerprint])
		inCfg := false
		if cfg := e.currentConfig(); cfg != nil {
			_, inCfg = guard.LookupAgentConfigCaseInsensitive(cfg.Agents, agentName)
		}
		if recordedFP != "" || inCfg {
			if _, mErr := e.router.VerifyPreSendMandate(agentName, liveGate, recordedFP, true); mErr != nil {
				return HandleResult{}, false
			}
		}
	}

	ch := e.Radar().ResolveChannelWithContext(ctx, targetChannel)
	if ch == nil {
		return HandleResult{}, false
	}

	var sinceTS time.Time
	if hasTask && strings.TrimSpace(task.CreatedAt) != "" {
		if parsed, pErr := time.Parse(time.RFC3339, strings.TrimSpace(task.CreatedAt)); pErr == nil {
			sinceTS = parsed
		}
	}
	if preempted, actor := e.Radar().HasOwnerPreemptedThread(ctx, ch, payload.SourceChatID, payload.SourceMessageID, sinceTS); preempted {
		if hasTask && task.ID != "" && !guard.IsTerminalStage2TaskStatus(task.Status) {
			_, _ = e.store.UpdateTask(ctx, task.ID, store.TaskPatch{Status: store.TaskStatusClosed})
			e.maybeAutoCurateAsyncTask(ctx, taskID, externalID, agentName, subject, payload)
		}
		durationMS := time.Since(start).Milliseconds()
		e.recordAudit(ctx, actor, "event.auto_reply_skipped_owner_replied", agentName, "ok", fmt.Sprintf("task=%s thread=%s", guard.NonEmpty(taskID, externalID), payload.SourceChatID), durationMS)
		return HandleResult{
			RequestID:           ev.RequestID,
			Status:              "skipped_owner_replied",
			Reply:               "",
			SuppressSourceReply: true,
			DurationMS:          durationMS,
		}, true
	}

	idemKey := fmt.Sprintf("async_auto_reply:%s:%s", guard.NonEmpty(taskID, externalID), guard.NonEmpty(rec.Hash, ev.ID))
	sendMeta := map[string]string{
		sdk.MetaKeyIdempotencyKey: idemKey,
	}
	if strings.TrimSpace(payload.SourceMessageID) != "" {
		sendMeta[sdk.MetaKeyReplyTo] = strings.TrimSpace(payload.SourceMessageID)
	}
	if strings.TrimSpace(payload.SourceKind) != "" {
		sendMeta[sdk.MetaKeyChatType] = sdk.ChatTypeGroup
	}

	sendCtx := e.AttachSubprocessContext(ctx, ev)
	var sendErr error
	if e.outbox != nil {
		effPayload := map[string]string{
			"channel":     ch.Name(),
			"thread_id":   payload.SourceChatID,
			"task_id":     taskID,
			"external_id": externalID,
			"agent":       agentName,
		}
		_, sendErr = e.outbox.RunWithOptions(sendCtx, "channel.async_auto_reply", idemKey, effPayload, execrt.EffectRunOptions{MaxAttempts: 1}, func(runCtx context.Context) (string, error) {
			if cErr := ch.Send(runCtx, payload.SourceChatID, payload.DraftReply, sendMeta); cErr != nil {
				return "", cErr
			}
			return `{"sent":true}`, nil
		})
	} else {
		sendErr = ch.Send(sendCtx, payload.SourceChatID, payload.DraftReply, sendMeta)
	}
	if sendErr != nil {
		logger.Warn(ctx, "async auto_reply delivery failed; falling back to draft_reply approval",
			zap.String("agent", agentName),
			zap.String("task_id", taskID),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
		return HandleResult{}, false
	}

	if hasTask && task.ID != "" && !guard.IsTerminalStage2TaskStatus(task.Status) {
		_, _ = e.store.UpdateTask(ctx, task.ID, store.TaskPatch{Status: store.TaskStatusClosed})
		e.maybeAutoCurateAsyncTask(ctx, taskID, externalID, agentName, subject, payload)
	}

	if dm := strings.TrimSpace(dmThread); dm != "" && dm != payload.SourceChatID {
		notice := fmt.Sprintf("Auto-replied to %s for %s (%s):\n%s", payload.SourceChatID, guard.NonEmpty(externalID, taskID), agentName, guard.TruncateRunes(payload.DraftReply, 600))
		if dmErr := ch.Send(sendCtx, dm, notice, map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeDirect}); dmErr != nil {
			logger.Warn(ctx, "failed sending async auto_reply owner notice (non-fatal)", zap.String("error", logger.RedactSecrets(dmErr.Error())))
		}
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(
		ctx,
		guard.NonEmpty(ev.ActorID, "tracker_watcher"),
		"tracker.auto_replied",
		guard.NonEmpty(taskID, externalID),
		"ok",
		fmt.Sprintf("agent=%s thread=%s", agentName, payload.SourceChatID),
		durationMS,
	)
	return HandleResult{
		RequestID:           ev.RequestID,
		Status:              "auto_replied",
		Reply:               payload.DraftReply,
		SuppressSourceReply: true,
		DurationMS:          durationMS,
	}, true
}

func (e *Engine) maybeAutoCurateAsyncTask(ctx context.Context, taskID, externalID, agentName, subject string, payload ApprovalPayload) {
	cfg := e.currentConfig()
	if cfg == nil || !cfg.Knowledge.Enabled {
		return
	}
	proposer := e.getKBDraftProposer()
	if proposer == nil {
		return
	}
	title := guard.TruncateRunes(guard.NonEmpty(subject, guard.NonEmpty(externalID, taskID)), 80)
	if title == "" {
		return
	}
	var body strings.Builder
	body.WriteString("## Summary\n\n")
	body.WriteString(strings.TrimSpace(payload.DraftReply))
	if strings.TrimSpace(payload.OriginalText) != "" {
		body.WriteString("\n\n## Trigger Context\n\n")
		body.WriteString(guard.TruncateRunes(strings.TrimSpace(payload.OriginalText), 600))
	}
	if strings.TrimSpace(payload.SourceURL) != "" {
		body.WriteString("\n\n## Reference\n\n")
		body.WriteString(strings.TrimSpace(payload.SourceURL))
	}
	tags := []string{"auto-curated"}
	if strings.TrimSpace(agentName) != "" {
		tags = append(tags, strings.TrimSpace(agentName))
	}
	if cfg.Knowledge.AutoCurateOnClose {
		if _, err := proposer.ProposeDraft(ctx, KBDraftProposeRequest{
			Title:        title,
			MarkdownBody: body.String(),
			CreatedBy:    "auto_curate_on_close",
			Tags:         tags,
		}); err != nil {
			logger.Warn(ctx, "auto_curate_on_close draft proposal failed (fail-open)",
				zap.String("task_id", taskID),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		}
	}
	if cfg.Knowledge.AutoProposeSkillDrafts && strings.TrimSpace(payload.DraftReply) != "" {
		if sp, ok := proposer.(KBSkillDraftProposer); ok {
			if _, err := sp.ProposeSkillDraft(ctx, KBSkillDraftRequest{
				Title:        title,
				Body:         body.String(),
				Actor:        "auto_propose_skill_drafts",
				SourceTaskID: taskID,
				SourceRef:    guard.NonEmpty(externalID, payload.SourceURL),
			}); err != nil {
				logger.Warn(ctx, "auto_propose_skill_drafts proposal failed (fail-open)",
					zap.String("task_id", taskID),
					zap.String("error", logger.RedactSecrets(err.Error())),
				)
			}
		}
	}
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
	taskID := strings.TrimSpace(guard.NonEmpty(in.TaskID, task.ID))
	externalID := strings.TrimSpace(guard.NonEmpty(in.ExternalID, guard.NonEmpty(task.ExternalID, asyncCtx.ExternalID)))
	if externalID == "" {
		return sdk.FollowupResult{}, errcode.ErrParamMissing.WithMsg("external_id is required to append follow-up to external session")
	}
	agentName := strings.TrimSpace(guard.NonEmpty(in.AgentName, guard.NonEmpty(asyncCtx.AgentName, task.AgentName)))
	cfg := e.currentConfig()
	if agentName == "" && cfg != nil {
		agentName = cfg.Roles.Default
	}
	channel := strings.TrimSpace(guard.NonEmpty(in.Channel, guard.NonEmpty(asyncCtx.Channel, task.Channel)))
	threadID := strings.TrimSpace(guard.NonEmpty(in.ThreadID, asyncCtx.ThreadID))

	orch, _, err := e.resolveOrchestrator(ctx, guard.NonEmpty(in.Executor, asyncCtx.Executor), agentName)
	if err != nil {
		return sdk.FollowupResult{}, err
	}

	renderMode := ""
	if cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	meta := cloneMap(in.Metadata)
	delete(meta, guard.MetaTrustedControlPlane)
	meta["request_id"] = reqID
	if taskID != "" {
		meta[sdk.MetaKeyTaskID] = taskID
	}
	meta[sdk.MetaKeyExternalID] = externalID
	fenced := guard.PromptPayload{
		SourceLabel:      guard.NonEmpty(channel, "followup"),
		UntrustedContent: in.Content,
		Instruction:      fmt.Sprintf("Follow-up context for active external task %s.", guard.NonEmpty(taskID, externalID)),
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
		e.recordAudit(ctx, guard.NonEmpty(in.ActorID, "system"), "task.followup", guard.NonEmpty(taskID, externalID), "error", logger.RedactSecrets(err.Error()), 0)
		return sdk.FollowupResult{}, err
	}
	if in.Wake && hasTask && task.ID != "" && e.store != nil {
		_ = e.store.UpdateTaskStatus(ctx, task.ID, TaskStatusDispatched, "", 0, "", "")
	}
	e.recordAudit(ctx, guard.NonEmpty(in.ActorID, "system"), "task.followup", guard.NonEmpty(taskID, externalID), "ok", fmt.Sprintf("external_id=%s wake=%v", externalID, in.Wake), res.DurationMS)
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
	taskID := strings.TrimSpace(guard.NonEmpty(in.TaskID, task.ID))
	externalID := strings.TrimSpace(guard.NonEmpty(in.ExternalID, guard.NonEmpty(task.ExternalID, asyncCtx.ExternalID)))
	if externalID == "" {
		return sdk.HandoffResult{}, errcode.ErrParamMissing.WithMsg("external_id is required to hand off external task")
	}
	fromAgent := strings.TrimSpace(guard.NonEmpty(in.FromAgent, guard.NonEmpty(asyncCtx.AgentName, task.AgentName)))
	toAgent := strings.TrimSpace(guard.NonEmpty(in.ToAgent, guard.NonEmpty(in.Metadata[sdk.MetaKeyHandoffTarget], asyncCtx.HandoffTarget)))
	if toAgent == "" {
		if cfg := e.currentConfig(); cfg != nil {
			toAgent = guard.NonEmpty(cfg.Roles.Coordinator, cfg.Roles.Default)
		}
	}
	if toAgent == "" {
		return sdk.HandoffResult{}, errcode.ErrParamMissing.WithMsg("to_agent is required to hand off external task")
	}

	orch, execName, err := e.resolveOrchestrator(ctx, guard.NonEmpty(in.Executor, asyncCtx.Executor), fromAgent)
	if err != nil {
		return sdk.HandoffResult{}, err
	}

	meta := cloneMap(in.Metadata)
	delete(meta, guard.MetaTrustedControlPlane)
	meta["request_id"] = reqID
	if taskID != "" {
		meta[sdk.MetaKeyTaskID] = taskID
	}
	meta[sdk.MetaKeyExternalID] = externalID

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
		e.recordAudit(ctx, guard.NonEmpty(in.ActorID, "system"), "task.external_handoff", guard.NonEmpty(taskID, externalID), "error", logger.RedactSecrets(err.Error()), 0)
		return sdk.HandoffResult{}, err
	}

	finalToAgent := guard.NonEmpty(strings.TrimSpace(res.ToAgent), toAgent)
	if hasTask && task.ID != "" && e.store != nil {
		if _, updErr := e.store.UpdateTask(ctx, task.ID, store.TaskPatch{
			AgentName:  finalToAgent,
			Status:     TaskStatusDispatched,
			ExternalID: guard.NonEmpty(strings.TrimSpace(res.ExternalID), externalID),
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
		asyncCtx.Executor = guard.NonEmpty(asyncCtx.Executor, execName)
		asyncCtx.ExternalID = guard.NonEmpty(strings.TrimSpace(res.ExternalID), externalID)
		e.saveAsyncDispatchContext(ctx, asyncCtx)
	}

	e.recordAudit(
		ctx,
		guard.NonEmpty(in.ActorID, "system"),
		"task.external_handoff",
		guard.NonEmpty(taskID, externalID),
		"ok",
		fmt.Sprintf("from=%s to=%s external_id=%s", guard.NonEmpty(fromAgent, "-"), finalToAgent, externalID),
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
	effReason := guard.NonEmpty(strings.TrimSpace(reason), store.ApprovalResolvedByOwner)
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
				ch := e.Radar().ResolveChannelWithContext(ctx, updated.Channel)
				NotifyAutoResolvedCard(ctx, ch, updated, actorID)
			}
		}
	}
	e.syncTrackersSilentClose(ctx, task.ID, task.ExternalID, effReason, actorID)
	e.recordAudit(ctx, guard.NonEmpty(actorID, "owner"), "task.resolved_by_owner", task.ID, store.ApprovalResolvedByOwner, fmt.Sprintf("external_id=%s reason=%s", guard.NonEmpty(task.ExternalID, "-"), effReason), 0)
	return nil
}

func (e *Engine) resolveOrchestrator(ctx context.Context, preferredExec, agentName string) (sdk.SessionOrchestrator, string, error) {
	plugins := e.currentPlugins()
	if plugins == nil {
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
	execImpl, ok := plugins.ResolveExecutor(execName)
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
	if e == nil {
		return nil
	}
	if tp, ok := e.currentPlugins().(TrackerProvider); ok && tp != nil {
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
	e.runSideEffect(ctx, "tracker.sync_silent_close", trackerSilentCloseTimeout, func(bgCtx context.Context) {
		e.syncTrackersSilentClose(bgCtx, tid, extID, reason, actorID)
	})
}

func (e *Engine) detachTaskSubscriptionsAndPendingApprovals(ctx context.Context, taskID, actor string) {
	if e == nil || e.store == nil {
		return
	}
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return
	}
	cleanActor := guard.NonEmpty(strings.TrimSpace(actor), "system")

	if subStore := e.threadSubscriptionStore(); subStore != nil {
		if subs, err := subStore.ListThreadSubscriptionsByTask(ctx, tid); err == nil {
			for _, sub := range subs {
				if sub.StoppedByHuman {
					continue
				}
				_, _ = subStore.DeleteThreadSubscription(ctx, sub.Channel, sub.ThreadID, tid)
			}
		}
	}

	if ac, ok := e.loadAsyncDispatchContext(ctx, tid); ok && !ac.SubscriptionDetached {
		ac.SubscriptionDetached = true
		e.saveAsyncDispatchContext(ctx, ac)
	}

	if pending, err := e.store.ListApprovals(ctx, store.ApprovalPending, 200); err == nil {
		for _, apr := range pending {
			var p ApprovalPayload
			if json.Unmarshal([]byte(apr.PayloadJSON), &p) != nil || strings.TrimSpace(p.TaskID) != tid {
				continue
			}
			_, _, _ = e.store.TransitionApproval(ctx, apr.ID, store.ApprovalExpired, cleanActor)
		}
	}

	if menu := e.Menu(); menu != nil {
		menu.InvalidateMenuCache()
	}
}

func (e *Engine) syncTrackersSilentClose(ctx context.Context, taskID, externalID, reason, actorID string) {
	tid := strings.TrimSpace(taskID)
	extID := strings.TrimSpace(externalID)
	var sourceRef string
	if e.store != nil && (tid != "" || extID != "") {
		if t, ok := e.lookupAsyncTask(ctx, tid, extID); ok {
			tid = guard.NonEmpty(tid, t.ID)
			extID = guard.NonEmpty(extID, t.ExternalID)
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
	syncTargetID := guard.NonEmpty(tid, extID)
	for _, tr := range trackers {
		if tr == nil {
			continue
		}
		syncStart := time.Now()
		if syncErr := tr.SyncTask(ctx, syncTargetID, store.TaskStatusClosed, fields); syncErr != nil {
			logger.Warn(ctx, "failed syncing silent close to tracker",
				zap.String("task_id", syncTargetID),
				zap.String("tracker", tr.Name()),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		} else {
			e.recordAudit(ctx, guard.NonEmpty(actorID, "system"), "tracker.sync_silent_close", syncTargetID, store.TaskStatusClosed, fmt.Sprintf("tracker=%s external_id=%s no_wake=true", tr.Name(), guard.NonEmpty(extID, "-")), time.Since(syncStart).Milliseconds())
		}
	}
}

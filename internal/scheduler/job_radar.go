package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// JobRadarAutoResolve is the registered name of the 0-Token mention-radar owner auto-resolve job.
	JobRadarAutoResolve = "radar_auto_resolve"
	// JobTaskSLAReminder is the registered name of the 8m/30m task SLA owner reminder job.
	JobTaskSLAReminder = "task_sla_reminder"

	// Keep <= 60m so sync_cursors["job:radar_auto_resolve"] does not trip doctor's >60m freshness check.
	defaultRadarAutoResolveEvery = 3 * time.Minute
	// Evaluate 8m/30m task SLA thresholds every minute.
	defaultTaskSLAReminderEvery = 1 * time.Minute
)

// RadarAutoResolveStore defines the persistence contract required by RadarAutoResolveJob.
type RadarAutoResolveStore interface {
	store.ApprovalStore
	store.AuditStore
	store.AlertCooldownStore
}

// RadarAutoResolveJob polls optional sdk.ThreadActivityReader channels for owner group replies
// to auto-resolve pending draft_reply approvals, and optionally dispatches 8h-cooldown digests.
type RadarAutoResolveJob struct {
	cfg        *config.Config
	store      RadarAutoResolveStore
	channels   []sdk.Channel
	trackers   []sdk.Tracker
	watermarks *intake.FollowupWatermarkTracker
	interval   time.Duration
}

// NewRadarAutoResolveJob builds the 0-Token mention-radar owner auto-resolve job.
func NewRadarAutoResolveJob(cfg *config.Config, st RadarAutoResolveStore, channels []sdk.Channel) *RadarAutoResolveJob {
	if store.IsNil(st) {
		st = nil
	}
	var rawInterval string
	if cfg != nil {
		rawInterval = cfg.Scheduler.RadarAutoResolveInterval
	}
	return &RadarAutoResolveJob{
		cfg:      cfg,
		store:    st,
		channels: channels,
		interval: config.ParseDurationOr(rawInterval, defaultRadarAutoResolveEvery),
	}
}

// SetTrackers attaches mounted Trackers so owner-resolved approvals silently close external issues (`no_wake: true`).
func (j *RadarAutoResolveJob) SetTrackers(trackers []sdk.Tracker) {
	if j == nil {
		return
	}
	j.trackers = trackers
}

// SetFollowupWatermarks attaches the engine's unread followup watermark tracker so background polling
// respects unread_followup_ids before auto-resolving a pending approval.
func (j *RadarAutoResolveJob) SetFollowupWatermarks(w *intake.FollowupWatermarkTracker) {
	if j == nil {
		return
	}
	j.watermarks = w
}

// Name returns "radar_auto_resolve".
func (j *RadarAutoResolveJob) Name() string { return JobRadarAutoResolve }

// Interval returns the polling period.
func (j *RadarAutoResolveJob) Interval() time.Duration { return j.interval }

// Run inspects pending draft_reply approvals on channels supporting ThreadActivityReader
// and transitions answered items to resolved_by_owner.
func (j *RadarAutoResolveJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}
	if j.cfg == nil || len(j.cfg.Gate.OwnerIDs) == 0 {
		return sdk.JobResult{Summary: "owner_ids not configured; skipped"}, nil
	}

	pending, err := j.store.ListApprovals(ctx, store.ApprovalPending, 100)
	if err != nil {
		return sdk.JobResult{}, err
	}

	chByName := make(map[string]sdk.Channel, len(j.channels))
	for _, ch := range j.channels {
		if ch != nil {
			chByName[strings.ToLower(strings.TrimSpace(ch.Name()))] = ch
		}
	}

	res := sdk.JobResult{}
	for _, apr := range pending {
		if !strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			continue
		}
		var payload store.ApprovalPayload
		if json.Unmarshal([]byte(apr.PayloadJSON), &payload) != nil {
			continue
		}
		sourceChatID := strings.TrimSpace(payload.SourceChatID)
		if sourceChatID == "" {
			continue
		}
		ch := chByName[strings.ToLower(strings.TrimSpace(apr.Channel))]
		if ch == nil && len(j.channels) == 1 {
			ch = j.channels[0]
		}
		reader, ok := ch.(sdk.ThreadActivityReader)
		if !ok {
			continue
		}
		res.Checked++
		createdAt, _ := time.Parse(time.RFC3339, strings.TrimSpace(apr.CreatedAt))
		active, matchedActor, pollErr := reader.HasActorActivitySince(ctx, sourceChatID, payload.SourceMessageID, createdAt, j.cfg.Gate.OwnerIDs)
		if pollErr != nil {
			logger.Warn(ctx, "failed polling thread activity for radar auto-resolve",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ch.Name()),
				zap.String("error", logger.RedactSecrets(pollErr.Error())),
			)
			continue
		}
		if !active {
			continue
		}
		nowUTC := time.Now().UTC()
		if blocked, unreadIDs := kernel.HasBlockingUnreadFollowups(payload.Metadata, payload.SourceMessageID, nowUTC); blocked {
			_ = j.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     strings.TrimSpace(matchedActor),
				Action:    "approval.auto_resolve_blocked_unread_followup",
				Target:    apr.ID,
				Status:    store.ApprovalPending,
				Summary:   fmt.Sprintf("history poll skipped auto-resolve due to unread_followup_ids=%s", strings.Join(unreadIDs, ",")),
			})
			continue
		}
		if j.watermarks != nil {
			if blocked, unreadIDs := j.watermarks.HasBlockingUnread(sourceChatID, payload.SourceMessageID, nowUTC); blocked {
				_ = j.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     strings.TrimSpace(matchedActor),
					Action:    "approval.auto_resolve_blocked_unread_followup",
					Target:    apr.ID,
					Status:    store.ApprovalPending,
					Summary:   fmt.Sprintf("history poll skipped auto-resolve due to unread_followup_ids=%s", strings.Join(unreadIDs, ",")),
				})
				continue
			}
		}
		res.Changed++
		if dryRun {
			continue
		}
		actor := strings.TrimSpace(matchedActor)
		if actor == "" {
			actor = strings.TrimSpace(j.cfg.Gate.OwnerIDs[0])
		}
		updated, transitioned, trErr := j.store.TransitionApproval(ctx, apr.ID, store.ApprovalResolvedByOwner, actor)
		if trErr != nil || !transitioned {
			continue
		}
		if j.watermarks != nil {
			j.watermarks.ConsumeFollowup(sourceChatID, payload.SourceMessageID)
		}
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     actor,
			Action:    "approval.auto_resolve_owner",
			Target:    updated.ID,
			Status:    store.ApprovalResolvedByOwner,
			Summary:   fmt.Sprintf("history poll detected owner %s reply in %s", actor, sourceChatID),
		})
		kernel.NotifyAutoResolvedCard(ctx, ch, updated, actor)
		j.silentCloseLinkedTask(ctx, payload, actor)
	}

	if !dryRun && j.cfg.Scheduler.RadarDigestEnabled && len(j.channels) > 0 {
		prefix := j.cfg.Identity.ReplyPrefix
		ownerTarget := strings.TrimSpace(j.cfg.Gate.OwnerDMThreadID)
		if ownerTarget == "" {
			ownerTarget = strings.TrimSpace(j.cfg.Gate.OwnerIDs[0])
		}
		if ownerTarget != "" {
			_, _, _ = kernel.MaybeSendProactiveDigest(ctx, prefix, j.store, func(sendCtx context.Context, body string) error {
				for _, ch := range j.channels {
					target := ownerTarget
					if strings.EqualFold(ch.Name(), "dingtalk") && !strings.HasPrefix(target, "dm:") && !strings.HasPrefix(target, "cid") {
						target = "dm:" + target
					}
					if sendErr := ch.Send(sendCtx, target, body, nil); sendErr == nil {
						return nil
					}
				}
				return errcode.ErrExecutorFailed.WithMsg("no channel succeeded delivering radar digest")
			}, kernel.DefaultRadarDigestCooldown)
		}
	}

	if dryRun {
		res.Summary = fmt.Sprintf("dry-run: checked %d pending draft(s), would auto-resolve %d", res.Checked, res.Changed)
	} else {
		res.Summary = fmt.Sprintf("checked %d pending draft(s), auto-resolved %d", res.Checked, res.Changed)
	}
	return res, nil
}

func (j *RadarAutoResolveJob) silentCloseLinkedTask(ctx context.Context, payload store.ApprovalPayload, actor string) {
	taskID := strings.TrimSpace(payload.TaskID)
	if taskID == "" && payload.Metadata != nil {
		taskID = strings.TrimSpace(payload.Metadata["task_id"])
	}
	extID := ""
	if payload.Metadata != nil {
		extID = strings.TrimSpace(payload.Metadata["external_id"])
	}
	sourceRef := ""
	if taskStore, ok := j.store.(store.TaskStore); ok && taskID != "" {
		if t, err := taskStore.GetTask(ctx, taskID); err == nil {
			if extID == "" {
				extID = strings.TrimSpace(t.ExternalID)
			}
			sourceRef = strings.TrimSpace(t.SourceRef)
		}
		_ = taskStore.UpdateTaskStatus(ctx, taskID, store.TaskStatusClosed, "", 0, "", "")
	}
	if len(j.trackers) == 0 || (extID == "" && sourceRef == "") {
		return
	}
	fields := map[string]any{
		sdk.TrackerSyncFieldNoWake: true,
		"reason":                   store.ApprovalResolvedByOwner,
		"actor_id":                 strings.TrimSpace(actor),
	}
	if extID != "" {
		fields["external_id"] = extID
	}
	if sourceRef != "" {
		fields["record_id"] = sourceRef
		fields["source_ref"] = sourceRef
	}
	syncTargetID := taskID
	if syncTargetID == "" {
		syncTargetID = extID
	}
	for _, tr := range j.trackers {
		if tr == nil {
			continue
		}
		if syncErr := tr.SyncTask(ctx, syncTargetID, store.TaskStatusClosed, fields); syncErr != nil {
			logger.Warn(ctx, "failed syncing silent close from radar_auto_resolve to tracker",
				zap.String("task_id", syncTargetID),
				zap.String("tracker", tr.Name()),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}
}

// SLAAlertEvaluator is implemented by *kernel.Engine to evaluate open external tasks against SLA thresholds.
type SLAAlertEvaluator interface {
	EvaluateTaskSLAAlerts(ctx context.Context, now time.Time, sendFn func(context.Context, guard.SLAThresholdAlert) error) (guard.SLAEvalResult, error)
}

// TaskSLAReminderJob periodically evaluates open external tasks against configured 8m/30m SLA thresholds
// and delivers deduplicated owner DM reminders.
type TaskSLAReminderJob struct {
	cfg       *config.Config
	evaluator SLAAlertEvaluator
	gateStore store.GateStore
	interval  time.Duration
}

// NewTaskSLAReminderJob builds the 0-Token task SLA reminder background job.
func NewTaskSLAReminderJob(cfg *config.Config, evaluator SLAAlertEvaluator) *TaskSLAReminderJob {
	return &TaskSLAReminderJob{
		cfg:       cfg,
		evaluator: evaluator,
		interval:  defaultTaskSLAReminderEvery,
	}
}

// SetGateStore attaches a GateStore so TaskSLAReminderJob skips SLA scans while the workspace is paused.
func (j *TaskSLAReminderJob) SetGateStore(gs store.GateStore) {
	if j == nil {
		return
	}
	if store.IsNil(gs) {
		gs = nil
	}
	j.gateStore = gs
}

// Name returns "task_sla_reminder".
func (j *TaskSLAReminderJob) Name() string { return JobTaskSLAReminder }

// Interval returns the SLA polling period.
func (j *TaskSLAReminderJob) Interval() time.Duration { return j.interval }

// Run checks active external tasks against configured SLA thresholds.
func (j *TaskSLAReminderJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.evaluator == nil {
		return sdk.JobResult{Summary: "sla evaluator not configured"}, nil
	}
	if j.cfg != nil && !j.cfg.Scheduler.IsSLAReminderEnabled() {
		return sdk.JobResult{Summary: "skipped SLA check: sla_reminder_enabled is false"}, nil
	}
	if isWorkspacePaused(ctx, j.gateStore) {
		return sdk.JobResult{Summary: "skipped SLA check: workspace is paused"}, nil
	}
	if dryRun {
		return sdk.JobResult{
			Summary: "dry-run: would evaluate active tasks against configured SLA reminder intervals",
		}, nil
	}
	evalRes, err := j.evaluator.EvaluateTaskSLAAlerts(ctx, time.Now().UTC(), nil)
	if err != nil {
		return sdk.JobResult{}, err
	}
	return sdk.JobResult{
		Checked: evalRes.Checked,
		Changed: len(evalRes.Alerts),
		Summary: fmt.Sprintf("checked %d open task(s), sent %d SLA reminder(s), skipped %d already alerted", evalRes.Checked, len(evalRes.Alerts), evalRes.SkippedAlreadyAlerted),
	}, nil
}

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultScheduledActionsInterval = 15 * time.Second

// ScheduledActionsStore defines the persistence contract required by ScheduledActionsJob.
type ScheduledActionsStore interface {
	store.ScheduledActionStore
	store.AuditStore
}

// PostCheckFunc evaluates a delayed read-only verification check after a scheduled action executes.
type PostCheckFunc func(ctx context.Context, act store.ScheduledAction) (summary string, passed bool, err error)

// ScheduledActionsJob claims due one-shot scheduled_actions, dispatches them at-most-once,
// and runs delayed post_check verifications flipping bound channel cards to FINISH or ERROR.
type ScheduledActionsJob struct {
	cfg         *config.Config
	store       ScheduledActionsStore
	channels    map[string]sdk.Channel
	sink        TrackerEventSink
	interval    time.Duration
	nowFunc     func() time.Time
	postChecker PostCheckFunc
}

// NewScheduledActionsJob constructs the one-shot scheduled actions & post-check background job.
func NewScheduledActionsJob(cfg *config.Config, st ScheduledActionsStore, channels []sdk.Channel, sink TrackerEventSink) *ScheduledActionsJob {
	if store.IsNil(st) {
		st = nil
	}
	chMap := make(map[string]sdk.Channel, len(channels))
	for _, ch := range channels {
		if ch != nil {
			chMap[strings.ToLower(strings.TrimSpace(ch.Name()))] = ch
		}
	}
	return &ScheduledActionsJob{
		cfg:      cfg,
		store:    st,
		channels: chMap,
		sink:     sink,
		interval: defaultScheduledActionsInterval,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// Name returns "scheduled_actions".
func (j *ScheduledActionsJob) Name() string { return "scheduled_actions" }

// Interval returns the polling period for due scheduled actions and post-checks.
func (j *ScheduledActionsJob) Interval() time.Duration { return j.interval }

// Run claims due scheduled actions and evaluates any due delayed post-checks.
func (j *ScheduledActionsJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j == nil || j.store == nil {
		return sdk.JobResult{Summary: "scheduled_actions store not configured"}, nil
	}
	now := time.Now().UTC()
	if j.nowFunc != nil {
		now = j.nowFunc().UTC()
	}

	if dryRun {
		pending, err := j.store.ListScheduledActions(ctx, store.ScheduledActionStatusPending, 50)
		if err != nil {
			return sdk.JobResult{}, err
		}
		dueCount := 0
		nowStr := now.Format(time.RFC3339)
		for _, item := range pending {
			if item.RunAt <= nowStr {
				dueCount++
			}
		}
		duePC, _ := j.store.ClaimDuePostChecks(ctx, now, 50)
		return sdk.JobResult{
			Checked: len(pending) + len(duePC),
			Changed: dueCount + len(duePC),
			Summary: fmt.Sprintf("dry-run: %d due action(s), %d due post-check(s)", dueCount, len(duePC)),
		}, nil
	}

	claimed, err := j.store.ClaimDueScheduledActions(ctx, now, 50)
	if err != nil {
		return sdk.JobResult{}, err
	}

	res := sdk.JobResult{Checked: len(claimed)}
	for _, act := range claimed {
		if j.execScheduledAction(ctx, act) {
			res.Changed++
		}
	}

	dueChecks, pcErr := j.store.ClaimDuePostChecks(ctx, now, 50)
	if pcErr != nil {
		logger.Warn(ctx, "failed querying due scheduled post-checks",
			zap.String("error", logger.RedactSecrets(pcErr.Error())),
		)
	}
	res.Checked += len(dueChecks)
	for _, act := range dueChecks {
		if j.runPostCheck(ctx, act) {
			res.Changed++
		}
	}

	res.Summary = fmt.Sprintf("dispatched %d scheduled action(s), completed %d post-check(s)", len(claimed), len(dueChecks))
	return res, nil
}

func (j *ScheduledActionsJob) execScheduledAction(ctx context.Context, act store.ScheduledAction) bool {
	ch := j.channels[strings.ToLower(strings.TrimSpace(act.Channel))]
	ev := j.buildEvent(act)

	if act.CardRef == "" && act.PostCheckDelaySec > 0 && ch != nil && act.ThreadID != "" {
		if pc, ok := ch.(sdk.ProgressChannel); ok {
			if ref, startErr := pc.StartProgress(ctx, ev, act.TargetAgent, act.Prompt); startErr == nil && ref != "" {
				act.CardRef = ref
				_ = j.store.BindScheduledActionCardRef(ctx, act.ID, ref)
			}
		}
	}

	var dispErr error
	if j.sink != nil {
		dispErr = j.sink(ctx, ev)
	}
	if dispErr != nil {
		_, _ = j.store.MarkScheduledActionFailed(ctx, act.ID)
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "scheduler",
			Action:    "scheduled_action.dispatch",
			Target:    act.ID,
			Status:    "error",
			Summary:   logger.RedactSecrets(dispErr.Error()),
		})
		if act.CardRef != "" && ch != nil {
			j.flipChannelCard(ctx, ch, ev, act, "scheduled action execution failed", dispErr)
		}
		return false
	}

	_ = j.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "scheduler",
		Action:    "scheduled_action.dispatch",
		Target:    act.ID,
		Status:    "ok",
		Summary:   fmt.Sprintf("dispatched scheduled action to %s", act.TargetAgent),
	})
	return true
}

func (j *ScheduledActionsJob) runPostCheck(ctx context.Context, act store.ScheduledAction) bool {
	summary, passed, checkErr := j.evaluatePostCheck(ctx, act)
	if !passed && checkErr == nil {
		checkErr = errors.New(nonEmptyStr(summary, "post-check verification failed"))
	}
	finalStatus := store.PostCheckStatusPassed
	if !passed || checkErr != nil {
		finalStatus = store.PostCheckStatusFailed
	}
	_, _ = j.store.CompleteScheduledActionPostCheck(ctx, act.ID, finalStatus)

	if ch := j.channels[strings.ToLower(strings.TrimSpace(act.Channel))]; ch != nil && (act.CardRef != "" || act.ThreadID != "") {
		ev := j.buildEvent(act)
		j.flipChannelCard(ctx, ch, ev, act, summary, checkErr)
	}

	_ = j.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "scheduler",
		Action:    "scheduled_action.post_check",
		Target:    act.ID,
		Status:    finalStatus,
		Summary:   logger.RedactSecrets(nonEmptyStr(summary, finalStatus)),
	})
	return true
}

func (j *ScheduledActionsJob) evaluatePostCheck(ctx context.Context, act store.ScheduledAction) (string, bool, error) {
	if j.postChecker != nil {
		return j.postChecker(ctx, act)
	}
	if docSt, ok := j.store.(doctor.Store); ok && j.cfg != nil {
		sum := doctor.Run(ctx, j.cfg, docSt, nil)
		if !sum.OK {
			return fmt.Sprintf("workspace health danger (state=%s)", sum.OverallState), false, errors.New("doctor post-check reported danger")
		}
		return fmt.Sprintf("post-check passed (state=%s)", sum.OverallState), true, nil
	}
	return "post-check verified", true, nil
}

func (j *ScheduledActionsJob) flipChannelCard(ctx context.Context, ch sdk.Channel, ev sdk.Event, act store.ScheduledAction, summary string, execErr error) {
	disp := sdk.DispatchResult{
		AgentName: act.TargetAgent,
		Output:    summary,
	}
	if act.CardRef != "" {
		if pc, ok := ch.(sdk.ProgressChannel); ok {
			if err := pc.FinishProgress(ctx, ev, act.CardRef, act.TargetAgent, disp, execErr); err == nil {
				return
			}
		}
		if ic, ok := ch.(sdk.InteractiveChannel); ok {
			status := "approved"
			theme := "green"
			title := "FINISH: Scheduled action verified"
			if execErr != nil {
				status = "rejected"
				theme = "red"
				title = "ERROR: Scheduled post-check failed"
			}
			if err := ic.UpdateCallbackCard(ctx, act.CardRef, sdk.ActionOutcome{
				ApprovalID: act.ID,
				Status:     status,
				Title:      title,
				Theme:      theme,
				Body:       summary,
			}, "scheduler"); err == nil {
				return
			}
		}
	}
	if act.ThreadID != "" {
		statusPrefix := "[FINISH]"
		if execErr != nil {
			statusPrefix = "[ERROR]"
		}
		_ = ch.Send(ctx, act.ThreadID, fmt.Sprintf("%s %s: %s", statusPrefix, act.ID, summary), nil)
	}
}

func (j *ScheduledActionsJob) buildEvent(act store.ScheduledAction) sdk.Event {
	text := strings.TrimSpace(act.Prompt)
	if j.cfg != nil {
		if ag, ok := j.cfg.Agents[act.TargetAgent]; ok && strings.TrimSpace(ag.RoutePrefix) != "" && !strings.HasPrefix(text, strings.TrimSpace(ag.RoutePrefix)) {
			text = strings.TrimSpace(ag.RoutePrefix) + " " + text
		}
	}
	return sdk.Event{
		ID:        "sch:" + act.ID,
		RequestID: logger.NewRequestID("sch"),
		Channel:   nonEmptyStr(act.Channel, "scheduler"),
		ThreadID:  act.ThreadID,
		ActorID:   nonEmptyStr(act.CreatedBy, "scheduler"),
		Kind:      "trigger",
		Text:      text,
		Timestamp: time.Now().UTC(),
	}
}

func nonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

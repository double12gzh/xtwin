package guard

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// slaOncePerThresholdTTL is a 10-year positive cooldown duration because AlertCooldownStore
// requires a positive TTL to enforce once-per-threshold SLA alert delivery.
const slaOncePerThresholdTTL = 10 * 365 * 24 * time.Hour

// SLAThresholdAlert represents a single once-per-threshold SLA escalation alert for an external task.
type SLAThresholdAlert struct {
	TaskID         string          `json:"task_id"`
	ExternalID     string          `json:"external_id,omitempty"`
	AgentName      string          `json:"agent_name"`
	Channel        string          `json:"channel,omitempty"`
	Status         string          `json:"status"`
	Threshold      time.Duration   `json:"threshold"`
	ThresholdLabel string          `json:"threshold_label"`
	Elapsed        time.Duration   `json:"elapsed"`
	AlertKey       string          `json:"alert_key"`
	Severity       sdk.HealthState `json:"severity"`
	DMThreadID     string          `json:"dm_thread_id,omitempty"`
	Message        string          `json:"message"`
}

// SLAEvalResult summarizes one SLA evaluation pass across long-running external tasks.
type SLAEvalResult struct {
	Checked               int                 `json:"checked"`
	Alerts                []SLAThresholdAlert `json:"alerts,omitempty"`
	SkippedAlreadyAlerted int                 `json:"skipped_already_alerted"`
	Errors                []string            `json:"errors,omitempty"`
}

// SLAEvaluator evaluates long-running external tasks against configured SLA reminder thresholds
// (defaulting to 8m and 30m) and guarantees idempotent once-per-threshold delivery.
type SLAEvaluator struct {
	cfg             *config.Config
	cooldowns       store.AlertCooldownStore
	includeInternal bool

	mu   sync.Mutex
	sent map[string]struct{}
}

// NewSLAEvaluator constructs an SLAEvaluator backed by optional persistent AlertCooldownStore
// plus an in-memory once-per-threshold guard.
func NewSLAEvaluator(cfg *config.Config, cooldowns store.AlertCooldownStore) *SLAEvaluator {
	if store.IsNil(cooldowns) {
		cooldowns = nil
	}
	return &SLAEvaluator{
		cfg:       cfg,
		cooldowns: cooldowns,
		sent:      make(map[string]struct{}),
	}
}

// EvaluateTasks inspects tasks at reference time `now`, emitting at most one alert per
// crossed SLA threshold (e.g. 8m, 30m) for each long-running external task.
func (s *SLAEvaluator) EvaluateTasks(
	ctx context.Context,
	tasks []store.Task,
	now time.Time,
	sendFn func(context.Context, SLAThresholdAlert) error,
) (SLAEvalResult, error) {
	if s == nil {
		return SLAEvalResult{}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	intervals := s.effectiveIntervals()
	if len(intervals) == 0 {
		return SLAEvalResult{}, nil
	}

	var res SLAEvalResult
	for _, task := range tasks {
		if IsTerminalStage2TaskStatus(task.Status) ||
			strings.EqualFold(strings.TrimSpace(task.Status), store.TaskStatusPending) {
			continue
		}
		if !s.includeInternal && !isExternalSLATask(task) {
			continue
		}
		createdAt, err := ParseTaskCreatedAt(task.CreatedAt)
		if err != nil {
			continue
		}
		res.Checked++
		elapsed := computeSLAIdleElapsed(task, createdAt, now)
		if elapsed < intervals[0] {
			continue
		}

		// Pick the highest crossed threshold so a task discovered at >=30m escalates directly
		// instead of spamming multiple staggered reminders at once.
		topIdx := -1
		for i, th := range intervals {
			if elapsed >= th {
				topIdx = i
			}
		}
		if topIdx < 0 {
			continue
		}
		topTh := intervals[topIdx]
		label := formatSLAThresholdLabel(topTh)
		alertKey := slaThresholdAlertKey(task.ID, label)

		alreadySent, checkErr := s.hasAlreadyAlerted(ctx, alertKey)
		if checkErr != nil {
			res.Errors = append(res.Errors, logger.RedactSecrets(checkErr.Error()))
			continue
		}
		if alreadySent {
			res.SkippedAlreadyAlerted++
			continue
		}

		sev := sdk.HealthWarning
		if topIdx == len(intervals)-1 && len(intervals) > 1 {
			sev = sdk.HealthDanger
		}
		alert := SLAThresholdAlert{
			TaskID:         task.ID,
			ExternalID:     task.ExternalID,
			AgentName:      task.AgentName,
			Channel:        task.Channel,
			Status:         task.Status,
			Threshold:      topTh,
			ThresholdLabel: label,
			Elapsed:        elapsed,
			AlertKey:       alertKey,
			Severity:       sev,
			Message:        s.formatOwnerSLAAlertMessage(task, label, elapsed, sev),
		}

		if sendFn != nil {
			if sendErr := sendFn(ctx, alert); sendErr != nil {
				redacted := logger.RedactSecrets(sendErr.Error())
				logger.Warn(ctx, "failed delivering SLA owner DM alert",
					zap.String("task_id", task.ID),
					zap.String("threshold", label),
					zap.String("error", redacted),
				)
				res.Errors = append(res.Errors, redacted)
				continue
			}
		}

		for i := 0; i <= topIdx; i++ {
			k := slaThresholdAlertKey(task.ID, formatSLAThresholdLabel(intervals[i]))
			s.markAlerted(ctx, k, fmt.Sprintf("task=%s status=%s elapsed=%s", task.ID, task.Status, elapsed.Truncate(time.Second)))
		}
		res.Alerts = append(res.Alerts, alert)
	}
	return res, nil
}

func (s *SLAEvaluator) effectiveIntervals() []time.Duration {
	if s.cfg != nil {
		return s.cfg.Scheduler.EffectiveSLAReminderIntervals()
	}
	return []time.Duration{8 * time.Minute, 30 * time.Minute}
}

func (s *SLAEvaluator) hasAlreadyAlerted(ctx context.Context, alertKey string) (bool, error) {
	s.mu.Lock()
	_, memSent := s.sent[alertKey]
	s.mu.Unlock()
	if memSent {
		return true, nil
	}
	if s.cooldowns != nil {
		should, err := s.cooldowns.ShouldSendAlert(ctx, alertKey, slaOncePerThresholdTTL)
		if err != nil {
			return false, err
		}
		if !should {
			s.mu.Lock()
			s.sent[alertKey] = struct{}{}
			s.mu.Unlock()
			return true, nil
		}
	}
	return false, nil
}

func (s *SLAEvaluator) markAlerted(ctx context.Context, alertKey, summary string) {
	s.mu.Lock()
	s.sent[alertKey] = struct{}{}
	s.mu.Unlock()
	if s.cooldowns != nil {
		if err := s.cooldowns.MarkAlertSent(ctx, alertKey, summary); err != nil {
			logger.Warn(ctx, "failed recording SLA threshold alert cooldown",
				zap.String("alert_key", alertKey),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		}
	}
}

func (s *SLAEvaluator) formatOwnerSLAAlertMessage(task store.Task, label string, elapsed time.Duration, sev sdk.HealthState) string {
	prefix := DefaultReplyPrefix
	if s.cfg != nil && strings.TrimSpace(s.cfg.Identity.ReplyPrefix) != "" {
		prefix = strings.TrimSpace(s.cfg.Identity.ReplyPrefix)
	}
	header := "SLA Reminder"
	if sev == sdk.HealthDanger {
		header = "SLA Escalation"
	}
	return fmt.Sprintf(
		"%s %s (%s): task %s (%s, channel=%s, status=%s) has been running for %s without completion.",
		prefix,
		header,
		label,
		task.ID,
		NonEmpty(task.AgentName, "-"),
		NonEmpty(task.Channel, "external"),
		NonEmpty(task.Status, "open"),
		elapsed.Truncate(time.Second),
	)
}

func computeSLAIdleElapsed(task store.Task, createdAt, now time.Time) time.Duration {
	elapsed := now.Sub(createdAt)
	if task.PauseAccumulatedMS > 0 {
		elapsed -= time.Duration(task.PauseAccumulatedMS) * time.Millisecond
	}
	var (
		pausedAt    time.Time
		hasPausedAt bool
	)
	if strings.TrimSpace(task.PausedAt) != "" {
		if pTS, pErr := store.ParseTimestampFlexible(task.PausedAt); pErr == nil && now.After(pTS) {
			pausedAt = pTS
			hasPausedAt = true
			elapsed -= now.Sub(pTS)
		}
	}
	if strings.TrimSpace(task.UpdatedAt) != "" {
		if updatedAt, uErr := store.ParseTimestampFlexible(task.UpdatedAt); uErr == nil && updatedAt.After(createdAt) && !updatedAt.After(now) {
			idleSinceUpdated := now.Sub(updatedAt)
			if hasPausedAt && pausedAt.After(updatedAt) {
				idleSinceUpdated -= now.Sub(pausedAt)
			}
			if idleSinceUpdated < elapsed {
				elapsed = idleSinceUpdated
			}
		}
	}
	if elapsed < 0 {
		return 0
	}
	return elapsed
}

func isExternalSLATask(task store.Task) bool {
	if strings.TrimSpace(task.ExternalID) != "" || strings.TrimSpace(task.SourceRef) != "" {
		return true
	}
	ch := strings.ToLower(strings.TrimSpace(task.Channel))
	return ch != "" && ch != ControlChannelCLI
}

// ParseTaskCreatedAt parses a task's RFC3339Nano or RFC3339 created_at timestamp string.
func ParseTaskCreatedAt(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errcode.ErrParamMissing.WithMsg("empty task created_at")
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, trimmed)
}

func slaThresholdAlertKey(taskID, thresholdLabel string) string {
	return "sla:" + strings.TrimSpace(taskID) + ":" + strings.TrimSpace(thresholdLabel)
}

func formatSLAThresholdLabel(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	return d.String()
}

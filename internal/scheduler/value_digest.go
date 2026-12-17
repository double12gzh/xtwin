package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// JobValueDigest is the registered name of the built-in 0-Token periodic value digest job.
	JobValueDigest = "value_digest"

	// Keep <= 60m so sync_cursors["job:value_digest"] stays fresh for doctor checks.
	defaultValueDigestInterval = 15 * time.Minute
	valueDigestCursorKey       = "value_digest:slot"
	valueDigestMaxScanLimit    = 200
)

// ValueDigestStore defines the minimal store contract required by ValueDigestJob.
// store.Repository satisfies this interface; stores additionally implementing
// store.UsageWindowStore provide exact arbitrary-window usage_logs aggregation.
type ValueDigestStore interface {
	store.TaskStore
	store.ApprovalStore
	store.UsageStore
	store.AlertCooldownStore
	store.CursorStore
}

// ValueDigestSender delivers a formatted value digest message to a target channel/recipient.
type ValueDigestSender func(ctx context.Context, channel, target, body string) error

// ValueDigestMetrics holds deterministic 0-Token metrics aggregated for one digest window.
type ValueDigestMetrics struct {
	PeriodLabel      string    `json:"period_label"` // "Daily" | "Weekly"
	WindowStart      time.Time `json:"window_start"`
	WindowEnd        time.Time `json:"window_end"`
	TasksTotal       int       `json:"tasks_total"`
	TasksCompleted   int       `json:"tasks_completed"`
	ApprovalsDecided int       `json:"approvals_decided"`
	ApprovalsBlocked int       `json:"approvals_blocked"`
	UsageCalls       int       `json:"usage_calls"`
	TotalTokens      int       `json:"total_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	TotalCostUSD     float64   `json:"total_cost_usd"`
	CacheSavingsUSD  float64   `json:"cache_savings_usd"`
}

// ValueDigestJob is a built-in 0-Token background job that summarizes workspace activity,
// high-risk approvals blocked, and LLM token spend/cache savings without making any LLM calls.
type ValueDigestJob struct {
	cfg      *config.Config
	store    ValueDigestStore
	channels []sdk.Channel
	sender   ValueDigestSender
	interval time.Duration
	nowFunc  func() time.Time
}

// NewValueDigestJob constructs the 0-Token periodic value digest job.
// When sender is nil, the job dispatches via configured channels / owner DM.
func NewValueDigestJob(
	cfg *config.Config,
	st ValueDigestStore,
	channels []sdk.Channel,
	sender ValueDigestSender,
) *ValueDigestJob {
	if store.IsNil(st) {
		st = nil
	}
	return &ValueDigestJob{
		cfg:      cfg,
		store:    st,
		channels: channels,
		sender:   sender,
		interval: defaultValueDigestInterval,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// SetSender overrides the outbound delivery callback for the value digest job.
func (j *ValueDigestJob) SetSender(sender ValueDigestSender) {
	if j == nil {
		return
	}
	j.sender = sender
}

// SetNowFunc injects a deterministic clock function for testing.
func (j *ValueDigestJob) SetNowFunc(fn func() time.Time) {
	if j == nil {
		return
	}
	if fn == nil {
		j.nowFunc = func() time.Time { return time.Now().UTC() }
		return
	}
	j.nowFunc = fn
}

// Name returns "value_digest".
func (j *ValueDigestJob) Name() string { return JobValueDigest }

// Interval returns the evaluation polling interval.
func (j *ValueDigestJob) Interval() time.Duration { return j.interval }

type digestScheduleSlot struct {
	periodLabel string
	period      time.Duration
	slotKey     string
	slotStart   time.Time
	cooldown    time.Duration
	due         bool
	nextDue     time.Time
}

func (j *ValueDigestJob) now() time.Time {
	if j != nil && j.nowFunc != nil {
		return j.nowFunc()
	}
	return time.Now().UTC()
}

func (j *ValueDigestJob) evaluateScheduleSlot(now time.Time) digestScheduleSlot {
	var vdCfg config.ValueDigestConfig
	var qhTZ string
	if j.cfg != nil {
		vdCfg = j.cfg.Notifications.ValueDigest
		qhTZ = j.cfg.Notifications.QuietHours.Timezone
	}

	loc, err := vdCfg.ResolveLocation(qhTZ)
	if err != nil || loc == nil {
		loc = time.Local
	}

	localNow := now.In(loc)
	hour := vdCfg.EffectiveHour()
	schedule := vdCfg.EffectiveSchedule()

	if schedule == config.ValueDigestScheduleDaily {
		slotStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), hour, 0, 0, 0, loc)
		due := !localNow.Before(slotStart)
		nextDue := slotStart
		if due {
			nextDue = slotStart.AddDate(0, 0, 1)
		}
		return digestScheduleSlot{
			periodLabel: "Daily",
			period:      24 * time.Hour,
			slotKey:     fmt.Sprintf("value_digest:daily:%s", slotStart.Format("2006-01-02")),
			slotStart:   slotStart,
			cooldown:    23 * time.Hour,
			due:         due,
			nextDue:     nextDue,
		}
	}

	targetWD := vdCfg.EffectiveWeekday()
	todaySlot := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), hour, 0, 0, 0, loc)
	due := localNow.Weekday() == targetWD && !localNow.Before(todaySlot)
	var nextDue time.Time
	if !due {
		daysAhead := (int(targetWD) - int(localNow.Weekday()) + 7) % 7
		if daysAhead == 0 && !localNow.Before(todaySlot) {
			daysAhead = 7
		}
		nextDue = todaySlot.AddDate(0, 0, daysAhead)
	} else {
		nextDue = todaySlot.AddDate(0, 0, 7)
	}

	return digestScheduleSlot{
		periodLabel: "Weekly",
		period:      7 * 24 * time.Hour,
		slotKey:     fmt.Sprintf("value_digest:weekly:%s", todaySlot.Format("2006-01-02")),
		slotStart:   todaySlot,
		cooldown:    6 * 24 * time.Hour,
		due:         due,
		nextDue:     nextDue,
	}
}

// Run evaluates whether a periodic value digest is due, aggregates 0-Token store metrics,
// formats a concise one-paragraph digest, guards against double-firing via sync_cursors and
// alert_cooldowns, and dispatches the digest.
func (j *ValueDigestJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}
	if j.cfg != nil && !j.cfg.Notifications.ValueDigest.Enabled && !dryRun {
		return sdk.JobResult{Summary: "skipped: value_digest is disabled"}, nil
	}

	now := j.now().UTC()
	slot := j.evaluateScheduleSlot(now)

	if !dryRun {
		if !slot.due {
			return sdk.JobResult{
				Summary: fmt.Sprintf("not due yet; next %s digest at %s", strings.ToLower(slot.periodLabel), slot.nextDue.Format(time.RFC3339)),
			}, nil
		}
		sent, err := j.alreadySentForSlot(ctx, slot)
		if err != nil {
			return sdk.JobResult{}, err
		}
		if sent {
			return sdk.JobResult{
				Summary: fmt.Sprintf("skipped: already sent for %s", slot.slotKey),
			}, nil
		}
	}

	metrics, err := j.CollectMetrics(ctx, now)
	if err != nil {
		return sdk.JobResult{}, err
	}
	displayName := "XTwin"
	if j.cfg != nil && strings.TrimSpace(j.cfg.Identity.DisplayName) != "" {
		displayName = strings.TrimSpace(j.cfg.Identity.DisplayName)
	}
	digestText := FormatValueDigest(displayName, metrics)

	meta := map[string]string{
		"slot_key":          slot.slotKey,
		"period":            strings.ToLower(metrics.PeriodLabel),
		"tasks_total":       fmt.Sprintf("%d", metrics.TasksTotal),
		"tasks_completed":   fmt.Sprintf("%d", metrics.TasksCompleted),
		"approvals_decided": fmt.Sprintf("%d", metrics.ApprovalsDecided),
		"approvals_blocked": fmt.Sprintf("%d", metrics.ApprovalsBlocked),
		"total_cost_usd":    fmt.Sprintf("%.4f", metrics.TotalCostUSD),
		"cache_savings_usd": fmt.Sprintf("%.4f", metrics.CacheSavingsUSD),
	}

	if dryRun {
		return sdk.JobResult{
			Checked:  1,
			Summary:  "dry-run: " + digestText,
			Metadata: meta,
		}, nil
	}

	if err := j.dispatch(ctx, digestText); err != nil {
		logger.Warn(ctx, "failed dispatching periodic value digest",
			zap.String("slot_key", slot.slotKey),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return sdk.JobResult{Checked: 1, Metadata: meta}, err
	}

	if err := j.store.MarkAlertSent(ctx, slot.slotKey, digestText); err != nil {
		logger.Warn(ctx, "failed recording value digest alert cooldown",
			zap.String("slot_key", slot.slotKey),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
	slotTimeRFC := slot.slotStart.UTC().Format(time.RFC3339)
	if _, err := j.store.AdvanceCursor(ctx, valueDigestCursorKey, slotTimeRFC, slot.slotKey); err != nil {
		logger.Warn(ctx, "failed advancing value digest cursor",
			zap.String("slot_key", slot.slotKey),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}

	return sdk.JobResult{
		Checked:        1,
		Changed:        1,
		Summary:        digestText,
		NextCursorTime: slotTimeRFC,
		NextCursorID:   slot.slotKey,
		Metadata:       meta,
	}, nil
}

func (j *ValueDigestJob) alreadySentForSlot(ctx context.Context, slot digestScheduleSlot) (bool, error) {
	cursors, err := j.store.ListCursors(ctx)
	if err != nil {
		return false, err
	}
	slotTimeRFC := slot.slotStart.UTC().Format(time.RFC3339)
	for _, c := range cursors {
		if c.Key == valueDigestCursorKey {
			if c.CursorID == slot.slotKey || (c.CursorTime != "" && c.CursorTime >= slotTimeRFC) {
				return true, nil
			}
			break
		}
	}

	should, err := j.store.ShouldSendAlert(ctx, slot.slotKey, slot.cooldown)
	if err != nil {
		return false, err
	}
	return !should, nil
}

// CollectMetrics aggregates 0-Token workspace metrics over the configured daily (24h) or
// weekly (7d) window ending at now.
func (j *ValueDigestJob) CollectMetrics(ctx context.Context, now time.Time) (ValueDigestMetrics, error) {
	if j == nil || j.store == nil {
		return ValueDigestMetrics{}, errcode.ErrConfigInvalid.WithMsg("value digest store is not configured")
	}
	if now.IsZero() {
		now = j.now()
	}
	nowUTC := now.UTC()
	slot := j.evaluateScheduleSlot(nowUTC)
	windowEnd := nowUTC
	windowStart := nowUTC.Add(-slot.period)

	m := ValueDigestMetrics{
		PeriodLabel: slot.periodLabel,
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
	}

	tasks, err := j.store.ListTasks(ctx, valueDigestMaxScanLimit)
	if err != nil {
		return ValueDigestMetrics{}, err
	}
	for _, t := range tasks {
		if !anyTimestampInWindow(windowStart, windowEnd, t.UpdatedAt, t.CreatedAt) {
			continue
		}
		m.TasksTotal++
		if isCompletedTaskStatus(t.Status) {
			m.TasksCompleted++
		}
	}

	approvals, err := j.store.ListApprovals(ctx, "", valueDigestMaxScanLimit)
	if err != nil {
		return ValueDigestMetrics{}, err
	}
	for _, apr := range approvals {
		if !isDecidedApprovalStatus(apr.Status) {
			continue
		}
		if !anyTimestampInWindow(windowStart, windowEnd, apr.DecidedAt, apr.UpdatedAt) {
			continue
		}
		m.ApprovalsDecided++
		if strings.EqualFold(strings.TrimSpace(apr.Status), store.ApprovalRejected) && isHighRiskApproval(apr) {
			m.ApprovalsBlocked++
		}
	}

	if err := j.collectUsageMetrics(ctx, windowStart, windowEnd, &m); err != nil {
		return ValueDigestMetrics{}, err
	}
	return m, nil
}

func (j *ValueDigestJob) collectUsageMetrics(ctx context.Context, windowStart, windowEnd time.Time, m *ValueDigestMetrics) error {
	var budgetCfg config.BudgetConfig
	if j.cfg != nil {
		budgetCfg = j.cfg.Budget
	}

	if ws, ok := j.store.(store.UsageWindowStore); ok {
		win, err := ws.UsageSummaryWindow(ctx, windowStart, windowEnd)
		if err != nil {
			return err
		}
		m.UsageCalls = win.Calls
		m.TotalTokens = win.TotalTokens
		m.CacheReadTokens = win.CacheReadTokens
		m.TotalCostUSD = roundUSD6(win.TotalCostUSD)
		var savings float64
		for _, mw := range win.ByModel {
			savings += budgetCfg.CalculateCacheSavings(mw.Model, mw.CacheReadTokens)
		}
		m.CacheSavingsUSD = roundUSD6(savings)
		return nil
	}

	// Fallback for minimal store.Repository implementations without UsageWindowStore.
	ym := windowEnd.UTC().Format("2006-01")
	sum, err := j.store.MonthlyUsageSummary(ctx, ym, budgetCfg.MonthlyLimitUSD, budgetCfg.WarnPercent)
	if err != nil {
		return err
	}
	m.UsageCalls = sum.Calls
	m.TotalTokens = sum.TotalTokens
	m.CacheReadTokens = sum.CacheReadTokens
	m.TotalCostUSD = roundUSD6(sum.TotalCostUSD)

	profiles, profErr := j.store.AgentUsageProfiles(ctx, ym)
	if profErr == nil {
		var savings float64
		for _, p := range profiles {
			savings += budgetCfg.CalculateCacheSavings(p.PrimaryModel, p.TotalCacheReadTokens)
		}
		m.CacheSavingsUSD = roundUSD6(savings)
	}
	return nil
}

func (j *ValueDigestJob) dispatch(ctx context.Context, body string) error {
	var cfgChannel, cfgTarget string
	if j.cfg != nil {
		cfgChannel = strings.TrimSpace(j.cfg.Notifications.ValueDigest.Channel)
		cfgTarget = strings.TrimSpace(j.cfg.Notifications.ValueDigest.Target)
	}

	if j.sender != nil {
		return j.sender(ctx, cfgChannel, cfgTarget, body)
	}

	candidates := make([]sdk.Channel, 0, len(j.channels))
	for _, ch := range j.channels {
		if ch == nil {
			continue
		}
		if cfgChannel != "" && !strings.EqualFold(strings.TrimSpace(ch.Name()), cfgChannel) {
			continue
		}
		candidates = append(candidates, ch)
	}
	if len(candidates) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("no matching channel available for value digest delivery")
	}

	var lastErr error
	for _, ch := range candidates {
		targets := j.resolveChannelTargets(ch, cfgTarget)
		for _, target := range targets {
			err := ch.Send(ctx, target, body, nil)
			if err == nil {
				return nil
			}
			lastErr = err
		}
	}
	if lastErr != nil {
		return errcode.ErrExecutorFailed.WithMsg("failed delivering value digest: " + logger.RedactSecrets(lastErr.Error())).Wrap(lastErr)
	}
	return errcode.ErrConfigInvalid.WithMsg("no target or owner recipient configured for value digest delivery")
}

func (j *ValueDigestJob) resolveChannelTargets(ch sdk.Channel, explicitTarget string) []string {
	if explicitTarget != "" {
		return []string{explicitTarget}
	}
	if j.cfg != nil {
		if dmThread := strings.TrimSpace(j.cfg.Gate.OwnerDMThreadID); dmThread != "" {
			return []string{dmThread}
		}
		if len(j.cfg.Gate.OwnerIDs) > 0 {
			out := make([]string, 0, len(j.cfg.Gate.OwnerIDs))
			ownerDM, hasOwnerDM := ch.(sdk.OwnerDMChannel)
			for _, rawOwner := range j.cfg.Gate.OwnerIDs {
				owner := strings.TrimSpace(rawOwner)
				if owner == "" {
					continue
				}
				if hasOwnerDM {
					if dmID, ok := ownerDM.OwnerDMThreadID(owner); ok && strings.TrimSpace(dmID) != "" {
						out = append(out, strings.TrimSpace(dmID))
						continue
					}
				}
				out = append(out, owner)
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	if ownerDM, ok := ch.(sdk.OwnerDMChannel); ok {
		if def := strings.TrimSpace(ownerDM.DefaultThreadID()); def != "" {
			return []string{def}
		}
	}
	return nil
}

// FormatValueDigest renders a crisp, one-paragraph human-friendly digest summarizing workspace value.
func FormatValueDigest(displayName string, m ValueDigestMetrics) string {
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = "XTwin"
	}
	period := strings.TrimSpace(m.PeriodLabel)
	if period == "" {
		period = "Weekly"
	}

	taskPart := fmt.Sprintf("handled %d %s", m.TasksTotal, pluralizeWord(m.TasksTotal, "task", "tasks"))
	if m.TasksCompleted > 0 && m.TasksCompleted < m.TasksTotal {
		taskPart = fmt.Sprintf("handled %d %s (%d completed)", m.TasksTotal, pluralizeWord(m.TasksTotal, "task", "tasks"), m.TasksCompleted)
	}

	var approvalPart string
	switch {
	case m.ApprovalsBlocked > 0 && m.ApprovalsDecided > m.ApprovalsBlocked:
		approvalPart = fmt.Sprintf(
			"decided %d %s (blocked %d high-risk %s)",
			m.ApprovalsDecided,
			pluralizeWord(m.ApprovalsDecided, "approval", "approvals"),
			m.ApprovalsBlocked,
			pluralizeWord(m.ApprovalsBlocked, "action", "actions"),
		)
	case m.ApprovalsBlocked > 0:
		approvalPart = fmt.Sprintf("blocked %d high-risk %s", m.ApprovalsBlocked, pluralizeWord(m.ApprovalsBlocked, "action", "actions"))
	case m.ApprovalsDecided > 0:
		approvalPart = fmt.Sprintf("decided %d %s", m.ApprovalsDecided, pluralizeWord(m.ApprovalsDecided, "approval", "approvals"))
	default:
		approvalPart = "blocked 0 high-risk actions"
	}

	costPart := fmt.Sprintf("spent $%.2f", m.TotalCostUSD)
	if m.CacheSavingsUSD >= 0.005 {
		costPart = fmt.Sprintf("spent $%.2f (cache saved $%.2f)", m.TotalCostUSD, m.CacheSavingsUSD)
	}

	return fmt.Sprintf("%s %s Digest: %s, %s, %s.", name, period, taskPart, approvalPart, costPart)
}

func pluralizeWord(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func anyTimestampInWindow(start, end time.Time, rawTimestamps ...string) bool {
	for _, raw := range rawTimestamps {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		ts, err := store.ParseTimestampFlexible(trimmed)
		if err != nil {
			continue
		}
		if !ts.Before(start) && !ts.After(end) {
			return true
		}
	}
	return false
}

func isCompletedTaskStatus(status string) bool {
	if !store.IsTerminalTaskStatus(status) || store.IsCancelledStatus(status) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusExpired, store.ScheduledActionStatusFailed:
		return false
	default:
		return true
	}
}

func isDecidedApprovalStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.ApprovalApproved, store.ApprovalRejected, store.ApprovalDeferred, store.ApprovalResolvedByOwner:
		return true
	default:
		return false
	}
}

func isHighRiskApproval(apr store.Approval) bool {
	var payload store.ApprovalPayload
	if json.Unmarshal([]byte(apr.PayloadJSON), &payload) == nil && payload.Metadata != nil {
		for _, key := range []string{"risk_level", "risk", "severity"} {
			if val := strings.TrimSpace(payload.Metadata[key]); val != "" {
				return isHighRiskLevel(val)
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(apr.Kind)) {
	case store.ApprovalKindToolApproval, store.ApprovalKindTaskDispatch, store.ApprovalKindDecisionGate:
		return true
	default:
		return false
	}
}

func roundUSD6(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}

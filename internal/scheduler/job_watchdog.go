package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// HealthWatchdogJob periodically runs doctor diagnostics and raises cooldown-guarded alerts.
type HealthWatchdogJob struct {
	cfg      *config.Config
	store    doctor.Store
	host     *pluginhost.Host
	tools    sdk.ToolProvider
	interval time.Duration
}

// NewHealthWatchdogJob builds the periodic health watchdog job.
func NewHealthWatchdogJob(cfg *config.Config, st doctor.Store, host *pluginhost.Host, tools sdk.ToolProvider) *HealthWatchdogJob {
	if store.IsNil(st) {
		st = nil
	}
	return &HealthWatchdogJob{
		cfg:      cfg,
		store:    st,
		host:     host,
		tools:    tools,
		interval: config.ParseDurationOr(cfg.Scheduler.WatchdogInterval, 30*time.Minute),
	}
}

// Name returns "health_watchdog".
func (j *HealthWatchdogJob) Name() string { return "health_watchdog" }

// Interval returns the polling period.
func (j *HealthWatchdogJob) Interval() time.Duration { return j.interval }

// Run executes doctor checks and emits alerts for warning/danger findings.
func (j *HealthWatchdogJob) Run(ctx context.Context, _ bool) (sdk.JobResult, error) {
	sum := doctor.RunWithTools(ctx, j.cfg, j.store, j.host, j.tools)
	res := sdk.JobResult{
		Checked: len(sum.Checks),
	}
	for _, chk := range sum.Checks {
		if chk.State == sdk.HealthWarning || chk.State == sdk.HealthDanger {
			res.Changed++
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:        fmt.Sprintf("health:%s:%s", chk.Name, chk.State),
				Severity:   chk.State,
				Title:      fmt.Sprintf("XTwin Health %s: %s", strings.ToUpper(string(chk.State)), chk.Name),
				Body:       chk.Detail,
				ActionHint: chk.ActionHint,
			})
		}
	}
	res.Summary = fmt.Sprintf("checked %d component(s), %d alert(s) (overall=%s)", res.Checked, len(res.Alerts), sum.OverallState)
	return res, nil
}

const (
	// JobDeferredReplayer is the registered name of the deferred event replay job.
	JobDeferredReplayer = "deferred_replayer"
	// JobDataRetentionPruner is the registered name of the reliability data retention pruner job.
	JobDataRetentionPruner = "data_retention_pruner"
	// JobDeadlineExpiry is the registered name of the task & approval deadline expiry job.
	JobDeadlineExpiry = "deadline_expiry"

	defaultRetentionDays         = 30
	defaultDeferredBatchLimit    = 200
	defaultDeferredReplayEvery   = 2 * time.Minute
	defaultDeadlineExpiryEvery   = 1 * time.Minute
	defaultRateLimitBackoffBase  = 15 * time.Second
	maxDeferredRateLimitBackoff  = 15 * time.Minute
	maxExplicitRetryAfterBackoff = 1 * time.Hour
	// Keep <= 60m so sync_cursors["job:data_retention_pruner"] does not trip doctor's >60m freshness check.
	defaultRetentionPruneEvery = 30 * time.Minute
)

// SourceHealthFunc overrides dependency health probing for a deferred event source in tests.
type SourceHealthFunc func(ctx context.Context, source string) (healthy bool, detail string)

// DeferredReplayerStore defines the persistence contract required by DeferredReplayerJob.
type DeferredReplayerStore interface {
	store.DeferredEventStore
	store.AuditStore
}

// DeferredReplayerJob replays queued deferred inbound events in FIFO order once dependencies recover.
type DeferredReplayerJob struct {
	cfg         *config.Config
	store       DeferredReplayerStore
	host        *pluginhost.Host
	sink        TrackerEventSink
	interval    time.Duration
	healthCheck SourceHealthFunc
	nowFunc     func() time.Time
}

// NewDeferredReplayerJob builds the 0-Token deferred event replay job.
func NewDeferredReplayerJob(cfg *config.Config, st DeferredReplayerStore, host *pluginhost.Host, sink TrackerEventSink) *DeferredReplayerJob {
	if store.IsNil(st) {
		st = nil
	}
	return &DeferredReplayerJob{
		cfg:      cfg,
		store:    st,
		host:     host,
		sink:     sink,
		interval: defaultDeferredReplayEvery,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// SetNowFunc overrides the reference clock used when scheduling retry backoff timestamps.
func (j *DeferredReplayerJob) SetNowFunc(fn func() time.Time) {
	if j == nil {
		return
	}
	j.nowFunc = fn
}

func (j *DeferredReplayerJob) now() time.Time {
	if j != nil && j.nowFunc != nil {
		return j.nowFunc().UTC()
	}
	return time.Now().UTC()
}

// Name returns "deferred_replayer".
func (j *DeferredReplayerJob) Name() string { return JobDeferredReplayer }

// Interval returns the polling period.
func (j *DeferredReplayerJob) Interval() time.Duration { return j.interval }

// Run checks pending deferred events in FIFO order and replays them when their source dependency is healthy.
func (j *DeferredReplayerJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}
	limit := defaultDeferredBatchLimit
	if j.cfg != nil && j.cfg.Outbox.DeferredMaxItems > 0 && j.cfg.Outbox.DeferredMaxItems < limit {
		limit = j.cfg.Outbox.DeferredMaxItems
	}

	var (
		pending []store.DeferredEvent
		err     error
	)
	if !dryRun {
		if claimer, ok := j.store.(store.DistributedDeferredClaimer); ok {
			pending, err = claimer.ClaimPendingDeferredEvents(ctx, limit)
		} else {
			pending, err = j.store.ListPendingDeferredEvents(ctx, limit)
		}
	} else {
		pending, err = j.store.ListPendingDeferredEvents(ctx, limit)
	}
	if err != nil {
		return sdk.JobResult{}, err
	}

	res := sdk.JobResult{}
	healthCache := make(map[string]sourceHealthResult)

	for _, def := range pending {
		res.Checked++
		srcKey := strings.ToLower(strings.TrimSpace(def.Source))
		hc, cached := healthCache[srcKey]
		if !cached {
			healthy, reason := j.probeSourceHealth(ctx, def.Source)
			hc = sourceHealthResult{healthy: healthy, reason: reason}
			healthCache[srcKey] = hc
		}
		if !hc.healthy {
			if !dryRun {
				reason := hc.reason
				if strings.TrimSpace(reason) == "" {
					reason = "dependency unhealthy"
				}
				_ = j.recordReplayFailure(ctx, def, reason, errors.New(reason))
			}
			continue
		}

		var ev sdk.Event
		if unmarshalErr := json.Unmarshal([]byte(def.EventJSON), &ev); unmarshalErr != nil {
			if !dryRun {
				_ = j.store.IncrementDeferredAttempt(ctx, def.ID, fmt.Sprintf("invalid event_json: %v", unmarshalErr))
			}
			continue
		}
		if strings.TrimSpace(ev.ID) == "" {
			ev.ID = def.ExternalEventID
		}
		if strings.TrimSpace(ev.Channel) == "" {
			ev.Channel = def.Source
		}

		if dryRun {
			res.Changed++
			continue
		}
		if j.sink == nil {
			_ = j.store.IncrementDeferredAttempt(ctx, def.ID, "deferred replay sink not configured")
			return res, errcode.ErrInternal.WithMsg("deferred replay sink not configured")
		}
		replayCtx := guard.WithDeferredReplay(ctx)
		if sinkErr := j.sink(replayCtx, ev); sinkErr != nil {
			_ = j.recordReplayFailure(ctx, def, sinkErr.Error(), sinkErr)
			continue
		}
		if markErr := j.store.MarkDeferredReplayed(ctx, def.ID); markErr != nil {
			_ = j.store.IncrementDeferredAttempt(ctx, def.ID, markErr.Error())
			continue
		}
		res.Changed++
	}

	if dryRun {
		res.Summary = fmt.Sprintf("dry-run: checked %d pending deferred event(s), would replay %d", res.Checked, res.Changed)
	} else {
		res.Summary = fmt.Sprintf("checked %d pending deferred event(s), replayed %d", res.Checked, res.Changed)
	}
	return res, nil
}

type sourceHealthResult struct {
	healthy bool
	reason  string
}

type retryAfterError interface {
	RetryAfter() time.Duration
}

var reRetryAfterToken = regexp.MustCompile(`(?i)\bretry[-_ ]after\s*[:=]\s*(\d+(?:[a-z]+)?)\b`)

func (j *DeferredReplayerJob) recordReplayFailure(ctx context.Context, def store.DeferredEvent, reason string, err error) error {
	if bs, ok := j.store.(store.DeferredBackoffStore); ok && !store.IsNil(bs) {
		now := j.now()
		if backoff, isRateLimited := computeDeferredRetryBackoff(def.Attempts, err, now); isRateLimited && backoff > 0 {
			return bs.ScheduleDeferredRetry(ctx, def.ID, reason, now.Add(backoff))
		}
	}
	return j.store.IncrementDeferredAttempt(ctx, def.ID, reason)
}

func computeDeferredRetryBackoff(attempts int, err error, now time.Time) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	var ra retryAfterError
	if errors.As(err, &ra) {
		if d := ra.RetryAfter(); d > 0 {
			return clampDeferredBackoff(d, maxExplicitRetryAfterBackoff), true
		}
	}
	msg := err.Error()
	if d := parseRetryAfterFromText(msg, now); d > 0 {
		return clampDeferredBackoff(d, maxExplicitRetryAfterBackoff), true
	}
	if isRateLimitErrorMessage(msg) {
		shift := attempts
		if shift < 0 {
			shift = 0
		}
		if shift > 6 {
			shift = 6
		}
		backoff := defaultRateLimitBackoffBase << shift
		return clampDeferredBackoff(backoff, maxDeferredRateLimitBackoff), true
	}
	return 0, false
}

func clampDeferredBackoff(d, maxDur time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d < time.Second {
		d = time.Second
	}
	if maxDur > 0 && d > maxDur {
		d = maxDur
	}
	return d
}

func parseRetryAfterFromText(msg string, now time.Time) time.Duration {
	m := reRetryAfterToken.FindStringSubmatch(msg)
	if len(m) == 2 {
		raw := strings.TrimSpace(m[1])
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	// Also support HTTP-date style "Retry-After: Wed, 21 Oct 2015 07:28:00 GMT".
	lower := strings.ToLower(msg)
	if idx := strings.Index(lower, "retry-after:"); idx >= 0 {
		rest := strings.TrimSpace(msg[idx+len("retry-after:"):])
		if len(rest) >= 29 {
			if ts, err := http.ParseTime(rest[:29]); err == nil {
				if now.IsZero() {
					now = time.Now().UTC()
				}
				if d := ts.UTC().Sub(now.UTC()); d > 0 {
					return d
				}
			}
		}
	}
	return 0
}

func isRateLimitErrorMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "http 429") ||
		strings.Contains(lower, "status 429") ||
		strings.Contains(lower, "429 too many requests") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "too many requests")
}

func (j *DeferredReplayerJob) probeSourceHealth(ctx context.Context, source string) (bool, string) {
	if j.healthCheck != nil {
		return j.healthCheck(ctx, source)
	}
	if j.host == nil {
		return true, ""
	}
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "" {
		return true, ""
	}
	for _, ch := range j.host.Channels() {
		if strings.EqualFold(strings.TrimSpace(ch.Name()), src) {
			rep := ch.Health(ctx)
			if rep.State == sdk.HealthDanger {
				return false, rep.Detail
			}
			return true, ""
		}
	}
	for _, tr := range j.host.Trackers() {
		if strings.EqualFold(strings.TrimSpace(tr.Name()), src) {
			rep := tr.Health(ctx)
			if rep.State == sdk.HealthDanger {
				return false, rep.Detail
			}
			return true, ""
		}
	}
	if fg, ok := j.host.ResolveForge(src); ok {
		rep := fg.Health(ctx)
		if rep.State == sdk.HealthDanger {
			return false, rep.Detail
		}
	}
	return true, ""
}

// PrunerStore defines the persistence contract required by DataRetentionPrunerJob.
type PrunerStore interface {
	store.InboundDedupStore
	store.DeferredEventStore
	store.EffectStore
}

// DataRetentionPrunerJob prunes expired inbound_dedup, expired deferred_events, and old terminal effects.
// It permanently excludes active/uncertain ('running', 'unknown') effects.
type DataRetentionPrunerJob struct {
	cfg      *config.Config
	store    PrunerStore
	interval time.Duration
}

// NewDataRetentionPrunerJob builds the 0-Token data retention pruning job.
func NewDataRetentionPrunerJob(cfg *config.Config, st PrunerStore) *DataRetentionPrunerJob {
	if store.IsNil(st) {
		st = nil
	}
	return &DataRetentionPrunerJob{
		cfg:      cfg,
		store:    st,
		interval: defaultRetentionPruneEvery,
	}
}

// Name returns "data_retention_pruner".
func (j *DataRetentionPrunerJob) Name() string { return JobDataRetentionPruner }

// Interval returns the polling period (<= 60m to preserve sync_freshness).
func (j *DataRetentionPrunerJob) Interval() time.Duration { return j.interval }

// IsExpiryCheckJob reports that DataRetentionPrunerJob performs TTL expiry pruning and must be
// exempted while the workspace gate is paused.
func (j *DataRetentionPrunerJob) IsExpiryCheckJob() bool { return true }

// Run prunes expired dedup keys, expired deferred events, and aged terminal effects.
func (j *DataRetentionPrunerJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if isWorkspacePaused(ctx, j.store) {
		return sdk.JobResult{Summary: "skipped expiry pruning: workspace is paused"}, nil
	}
	retentionDays := defaultRetentionDays
	if j.cfg != nil && j.cfg.Outbox.RetentionDays > 0 {
		retentionDays = j.cfg.Outbox.RetentionDays
	}
	if dryRun {
		return sdk.JobResult{
			Checked: 3,
			Changed: 0,
			Summary: fmt.Sprintf("dry-run: would prune expired inbound_dedup, expired deferred_events, and terminal effects older than %dd", retentionDays),
		}, nil
	}
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}

	olderThan := time.Duration(retentionDays) * 24 * time.Hour
	dedupDeleted, err := j.store.PruneExpiredDedup(ctx)
	if err != nil {
		return sdk.JobResult{}, err
	}
	deferredDeleted, err := j.store.PruneExpiredDeferredEvents(ctx)
	if err != nil {
		return sdk.JobResult{}, err
	}
	effectsDeleted, err := j.store.PruneTerminalEffects(ctx, olderThan)
	if err != nil {
		return sdk.JobResult{}, err
	}
	var resourcesDeleted int64
	if j.cfg != nil && strings.TrimSpace(j.cfg.Workspace.DataDir) != "" {
		resourcesDeleted = pruneExpiredResourceFiles(j.cfg.Workspace.DataDir, olderThan, time.Now().UTC())
	}
	var awaitingCluesExpired int64
	if clueStore, ok := j.store.(store.AwaitingClueStore); ok {
		prunedClues, clueErr := clueStore.PruneExpiredAwaitingClues(ctx, time.Now().UTC())
		if clueErr != nil {
			logger.Warn(ctx, "failed pruning expired awaiting_clues",
				zap.String("error", logger.RedactSecrets(clueErr.Error())),
			)
		} else {
			awaitingCluesExpired = prunedClues
		}
	}

	totalDeleted := int(dedupDeleted + deferredDeleted + effectsDeleted + resourcesDeleted + awaitingCluesExpired)
	return sdk.JobResult{
		Checked: 5,
		Changed: totalDeleted,
		Summary: fmt.Sprintf(
			"pruned %d record(s) (dedup=%d, deferred=%d, terminal_effects=%d, resources=%d, awaiting_clues=%d, retention_days=%d)",
			totalDeleted, dedupDeleted, deferredDeleted, effectsDeleted, resourcesDeleted, awaitingCluesExpired, retentionDays,
		),
	}, nil
}

func pruneExpiredResourceFiles(dataDir string, olderThan time.Duration, now time.Time) int64 {
	if strings.TrimSpace(dataDir) == "" || olderThan <= 0 {
		return 0
	}
	resDir := filepath.Clean(filepath.Join(dataDir, "resources"))
	dirInfo, err := os.Lstat(resDir)
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return 0
	}
	entries, err := os.ReadDir(resDir)
	if err != nil {
		return 0
	}
	cutoff := now.Add(-olderThan)
	var deleted int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if strings.ContainsAny(name, `/\`) || !strings.HasSuffix(strings.ToLower(name), ".txt") {
			continue
		}
		target := filepath.Join(resDir, name)
		if filepath.Dir(target) != resDir {
			continue
		}
		fi, statErr := os.Lstat(target)
		if statErr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		if !fi.ModTime().After(cutoff) {
			if rmErr := os.Remove(target); rmErr == nil {
				deleted++
			}
		}
	}
	return deleted
}

// DeadlineExpiryJob scans active tasks and pending approvals with explicit deadlines and
// transitions overdue items to `expired` when the workspace is not paused.
type DeadlineExpiryJob struct {
	cfg      *config.Config
	store    store.DeadlineExpiryStore
	interval time.Duration
	nowFunc  func() time.Time
}

// NewDeadlineExpiryJob builds the 0-Token task & approval deadline expiry background job.
func NewDeadlineExpiryJob(cfg *config.Config, st store.DeadlineExpiryStore) *DeadlineExpiryJob {
	if store.IsNil(st) {
		st = nil
	}
	return &DeadlineExpiryJob{
		cfg:      cfg,
		store:    st,
		interval: defaultDeadlineExpiryEvery,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// SetNowFunc overrides the reference clock used by DeadlineExpiryJob (for deterministic tests).
func (j *DeadlineExpiryJob) SetNowFunc(fn func() time.Time) {
	if j == nil {
		return
	}
	j.nowFunc = fn
}

// Name returns "deadline_expiry".
func (j *DeadlineExpiryJob) Name() string { return JobDeadlineExpiry }

// Interval returns the polling period.
func (j *DeadlineExpiryJob) Interval() time.Duration { return j.interval }

// IsExpiryCheckJob reports that DeadlineExpiryJob must be exempted while the workspace is paused.
func (j *DeadlineExpiryJob) IsExpiryCheckJob() bool { return true }

// Run expires overdue unpaused task and approval deadlines unless the workspace is paused.
func (j *DeadlineExpiryJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j == nil || j.store == nil {
		return sdk.JobResult{Summary: "deadline expiry store not configured"}, nil
	}
	if isWorkspacePaused(ctx, j.store) {
		return sdk.JobResult{Summary: "skipped expiry checks: workspace is paused"}, nil
	}
	if dryRun {
		return sdk.JobResult{
			Summary: "dry-run: would expire overdue task and approval deadlines",
		}, nil
	}
	now := time.Now().UTC()
	if j.nowFunc != nil {
		now = j.nowFunc().UTC()
	}
	expTasks, err := j.store.ExpireOverdueTasks(ctx, now)
	if err != nil {
		return sdk.JobResult{}, err
	}
	expApprovals, err := j.store.ExpireOverdueApprovals(ctx, now)
	if err != nil {
		return sdk.JobResult{}, err
	}
	changed := int(expTasks + expApprovals)
	if changed > 0 {
		if auditSt, ok := j.store.(store.AuditStore); ok {
			_ = auditSt.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     "scheduler",
				Action:    "deadline.expire",
				Target:    "deadlines",
				Status:    "expired",
				Summary:   fmt.Sprintf("expired %d task(s) and %d approval(s)", expTasks, expApprovals),
			})
		}
	}
	return sdk.JobResult{
		Checked: changed,
		Changed: changed,
		Summary: fmt.Sprintf("expired %d task(s) and %d approval(s)", expTasks, expApprovals),
	}, nil
}

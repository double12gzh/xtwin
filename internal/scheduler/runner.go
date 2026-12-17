// Package scheduler implements XTwin's unified 0-Token background job runner with
// single-flight overlap protection, automatic sync_cursors freshness tracking,
// cooldown-guarded alerting, and standard 5-field timezone-aware cron scheduling.
package scheduler

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// JobInfo summarizes a registered background or cron job.
type JobInfo struct {
	Name     string `json:"name"`
	Interval string `json:"interval"`
	Cron     string `json:"cron,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

// ExpiryCheckJob is an optional interface implemented by background jobs that scan and
// expire overdue records (tasks, approvals, scheduled actions, retention records).
// Runner exempts ExpiryCheckJobs while the workspace gate is paused.
type ExpiryCheckJob interface {
	IsExpiryCheckJob() bool
}

func isWorkspacePaused(ctx context.Context, st any) bool {
	if st == nil {
		return false
	}
	gs, ok := st.(store.GateStore)
	if !ok || store.IsNil(gs) {
		return false
	}
	gate, err := gs.GetGateState(ctx)
	if err != nil {
		return false
	}
	return gate.Paused
}

// OverlapGuard provides non-blocking per-key mutual exclusion so overlapping
// background or cron ticks are skipped instead of piling up concurrently.
type OverlapGuard struct {
	locks sync.Map // map[string]*sync.Mutex
}

// TryAcquire attempts to acquire the exclusive slot for key without blocking.
// When acquired is true, the caller must invoke release when the run finishes.
func (g *OverlapGuard) TryAcquire(key string) (release func(), acquired bool) {
	if g == nil {
		return func() {}, true
	}
	norm := strings.ToLower(strings.TrimSpace(key))
	val, _ := g.locks.LoadOrStore(norm, &sync.Mutex{})
	mu, _ := val.(*sync.Mutex)
	if !mu.TryLock() {
		return nil, false
	}
	return sync.OnceFunc(mu.Unlock), true
}

// CronJobSpec configures a named 5-field timezone-aware cron job managed by Runner.
type CronJobSpec struct {
	Name     string
	Schedule string
	Timezone string
	Fn       func(ctx context.Context, dryRun bool) (sdk.JobResult, error)
}

type cronJobEntry struct {
	name     string
	schedule *CronSchedule
	fn       func(ctx context.Context, dryRun bool) (sdk.JobResult, error)
}

func (c *cronJobEntry) Name() string            { return c.name }
func (c *cronJobEntry) Interval() time.Duration { return 0 }
func (c *cronJobEntry) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	return c.fn(ctx, dryRun)
}

// RunnerStore defines the persistence contract required by Runner for audit recording,
// job freshness cursors, and alert cooldowns.
type RunnerStore interface {
	store.AuditStore
	store.CursorStore
	store.AlertCooldownStore
}

// Runner executes registered sdk.Jobs periodically, on cron schedules, or on-demand via CLI.
type Runner struct {
	store             RunnerStore
	channels          []sdk.Channel
	ownerIDs          []string
	alertCooldown     time.Duration
	mu                sync.RWMutex
	jobs              map[string]sdk.Job
	cronJobs          map[string]*cronJobEntry
	lastCronMinute    map[string]string
	subprocessLimiter sdk.SubprocessAcquireFunc
	quietEval         *QuietHoursEvaluator
	quietQueue        *QuietBatchQueue
	overlap           OverlapGuard
	nowFunc           func() time.Time
}

// NewRunner constructs a Scheduler Runner.
func NewRunner(st RunnerStore, channels []sdk.Channel, ownerIDs []string, alertCooldown time.Duration) *Runner {
	if store.IsNil(st) {
		st = nil
	}
	if alertCooldown <= 0 {
		alertCooldown = 12 * time.Hour
	}
	return &Runner{
		store:          st,
		channels:       channels,
		ownerIDs:       ownerIDs,
		alertCooldown:  alertCooldown,
		jobs:           make(map[string]sdk.Job),
		cronJobs:       make(map[string]*cronJobEntry),
		lastCronMinute: make(map[string]string),
		nowFunc:        func() time.Time { return time.Now().UTC() },
	}
}

// SetSubprocessLimiter configures the OS child subprocess slot limiter attached to background job contexts.
func (r *Runner) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.subprocessLimiter = fn
	r.mu.Unlock()
}

// SetQuietHours attaches a QuietHoursEvaluator and QuietBatchQueue so non-urgent operational
// alerts arriving during quiet hours are deferred and flushed as a batched digest afterward.
func (r *Runner) SetQuietHours(eval *QuietHoursEvaluator, queue *QuietBatchQueue) {
	if r == nil {
		return
	}
	if eval != nil && queue == nil {
		queue = NewQuietBatchQueue(0)
	}
	r.mu.Lock()
	r.quietEval = eval
	r.quietQueue = queue
	r.mu.Unlock()
}

// FlushQuietAlerts delivers any due deferred quiet-hours alerts to configured channels and owners.
func (r *Runner) FlushQuietAlerts(ctx context.Context) (int, error) {
	if r == nil || len(r.channels) == 0 || len(r.ownerIDs) == 0 {
		return 0, nil
	}
	r.mu.RLock()
	queue := r.quietQueue
	r.mu.RUnlock()
	if queue == nil || queue.Len() == 0 {
		return 0, nil
	}
	return queue.FlushDue(ctx, r.now(), func(sendCtx context.Context, _ string, _ string, digest string, _ []DeferredNotification) error {
		sent := false
		var lastErr error
		for _, ch := range r.channels {
			for _, owner := range r.ownerIDs {
				if sendErr := ch.Send(sendCtx, owner, digest, nil); sendErr == nil {
					sent = true
				} else {
					lastErr = sendErr
				}
			}
		}
		if !sent {
			if lastErr != nil {
				return lastErr
			}
			return errcode.ErrExecutorFailed.WithMsg("no channel delivered quiet-hours batch digest")
		}
		return nil
	})
}

func (r *Runner) backgroundJobContext(ctx context.Context) context.Context {
	ctx = sdk.WithInteractiveExecution(ctx, false)
	if r == nil {
		return ctx
	}
	r.mu.RLock()
	fn := r.subprocessLimiter
	r.mu.RUnlock()
	if fn != nil {
		ctx = sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
}

// Register adds a Job to the Runner.
func (r *Runner) Register(j sdk.Job) {
	if j == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(j.Name()))
	if name == "" {
		return
	}
	r.mu.Lock()
	r.jobs[name] = j
	r.mu.Unlock()
}

// RegisterHostJobs registers all L2 and L3 jobs mounted on host onto the Runner.
func (r *Runner) RegisterHostJobs(host *pluginhost.Host) {
	if r == nil || host == nil {
		return
	}
	for _, j := range host.Jobs() {
		r.Register(j)
	}
}

// RegisterCron validates and registers a 5-field timezone-aware cron job on Runner.
func (r *Runner) RegisterCron(spec CronJobSpec) error {
	if r == nil {
		return errcode.ErrConfigInvalid.WithMsg("scheduler runner is nil")
	}
	name := strings.ToLower(strings.TrimSpace(spec.Name))
	if name == "" {
		return errcode.ErrParamMissing.WithMsg("cron job name is required")
	}
	if spec.Fn == nil {
		return errcode.ErrParamMissing.WithMsg("cron job handler function is required")
	}
	sched, err := ParseCronWithTimezone(spec.Schedule, spec.Timezone)
	if err != nil {
		return err
	}
	entry := &cronJobEntry{
		name:     name,
		schedule: sched,
		fn:       spec.Fn,
	}
	r.mu.Lock()
	r.jobs[name] = entry
	r.cronJobs[name] = entry
	r.mu.Unlock()
	return nil
}

// List returns metadata for all registered jobs sorted by name.
func (r *Runner) List() []JobInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.jobs))
	for name := range r.jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]JobInfo, 0, len(names))
	for _, name := range names {
		j := r.jobs[name]
		info := JobInfo{
			Name:     name,
			Interval: j.Interval().String(),
		}
		if cj, ok := r.cronJobs[name]; ok && cj.schedule != nil {
			info.Interval = "cron"
			info.Cron = cj.schedule.Expr()
			info.Timezone = cj.schedule.Location().String()
		}
		out = append(out, info)
	}
	return out
}

// RunOnce executes a single named job with overlap guard, cursor advance, audit, and cooldown alerts.
func (r *Runner) RunOnce(ctx context.Context, name string, dryRun bool) (sdk.JobResult, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	job, ok := r.jobs[key]
	r.mu.RUnlock()
	if !ok {
		return sdk.JobResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown background job %q", name))
	}

	releaseOverlap, acquired := r.overlap.TryAcquire(key)
	if !acquired {
		return sdk.JobResult{
			JobName: key,
			DryRun:  dryRun,
			Summary: "skipped: previous run still in progress",
		}, nil
	}
	defer releaseOverlap()

	if !dryRun && r.store != nil {
		if locker, ok := r.store.(store.DistributedJobLocker); ok {
			release, acquired, lockErr := locker.TryAcquireJobLock(ctx, key)
			if lockErr != nil {
				return sdk.JobResult{JobName: key, DryRun: dryRun}, lockErr
			}
			if !acquired {
				return sdk.JobResult{
					JobName: key,
					DryRun:  dryRun,
					Summary: "skipped: job already running on another cluster node",
				}, nil
			}
			defer func() { _ = release(context.WithoutCancel(ctx)) }()
		}
	}

	start := time.Now()
	jobCtx, reqID := logger.EnsureRequestID(r.backgroundJobContext(ctx), "job-"+key)

	if ej, isExpiry := job.(ExpiryCheckJob); isExpiry && ej.IsExpiryCheckJob() && isWorkspacePaused(jobCtx, r.store) {
		res := sdk.JobResult{
			JobName:    key,
			DryRun:     dryRun,
			Summary:    "skipped: workspace is paused",
			DurationMS: time.Since(start).Milliseconds(),
		}
		if r.store != nil && !dryRun {
			_, _ = r.store.AdvanceCursor(jobCtx, "job:"+key, time.Now().UTC().Format(time.RFC3339), reqID)
		}
		return res, nil
	}

	res, err := runJobSafely(jobCtx, job, dryRun)
	res.JobName = key
	res.DryRun = dryRun
	res.DurationMS = time.Since(start).Milliseconds()

	if err != nil {
		logger.Warn(jobCtx, "background job failed", zap.String("job", key), zap.Error(err))
		if r.store != nil && !dryRun {
			_ = r.store.RecordAudit(jobCtx, store.AuditEntry{
				RequestID:  reqID,
				Actor:      "scheduler",
				Action:     "job." + key,
				Target:     key,
				Status:     "error",
				Summary:    err.Error(),
				DurationMS: res.DurationMS,
			})
		}
		return res, err
	}

	if r.store != nil && !dryRun {
		cursorTime := res.NextCursorTime
		if cursorTime == "" {
			cursorTime = time.Now().UTC().Format(time.RFC3339)
		}
		cursorID := res.NextCursorID
		if cursorID == "" {
			cursorID = reqID
		}
		_, _ = r.store.AdvanceCursor(jobCtx, "job:"+key, cursorTime, cursorID)

		if res.Changed > 0 {
			_ = r.store.RecordAudit(jobCtx, store.AuditEntry{
				RequestID:  reqID,
				Actor:      "scheduler",
				Action:     "job." + key,
				Target:     key,
				Status:     "ok",
				Summary:    res.Summary,
				DurationMS: res.DurationMS,
			})
		}
		r.dispatchAlerts(jobCtx, res.Alerts)
	}
	return res, nil
}

// RunDueCron evaluates all registered cron jobs at now and executes any matching job
// once per calendar minute (in its configured timezone), guarded by OverlapGuard.
func (r *Runner) RunDueCron(ctx context.Context, now time.Time, dryRun bool) ([]sdk.JobResult, error) {
	if r == nil {
		return nil, nil
	}
	if now.IsZero() {
		now = r.now()
	}

	r.mu.RLock()
	names := make([]string, 0, len(r.cronJobs))
	for name := range r.cronJobs {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]*cronJobEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, r.cronJobs[name])
	}
	r.mu.RUnlock()

	results := make([]sdk.JobResult, 0, len(entries))
	var firstErr error
	for _, entry := range entries {
		if !entry.schedule.Matches(now) {
			continue
		}
		minuteKey := now.In(entry.schedule.Location()).Format("2006-01-02T15:04")
		if !r.claimCronMinute(entry.name, minuteKey) {
			continue
		}
		res, err := r.RunOnce(ctx, entry.name, dryRun)
		results = append(results, res)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return results, firstErr
}

func (r *Runner) claimCronMinute(name, minuteKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastCronMinute[name] == minuteKey {
		return false
	}
	r.lastCronMinute[name] = minuteKey
	return true
}

func (r *Runner) now() time.Time {
	if r != nil && r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now().UTC()
}

// Start launches periodic ticker goroutines for all registered interval jobs and
// timezone-aware cron loops for all registered cron jobs until ctx is canceled.
// runJobSafely isolates a panicking job into a structured error so one faulty
// reconciler cannot crash the daemon from its ticker goroutine.
func runJobSafely(ctx context.Context, job sdk.Job, dryRun bool) (res sdk.JobResult, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = errcode.ErrInternal.WithMsg(fmt.Sprintf("background job %q panicked: %s", job.Name(), logger.RedactSecrets(fmt.Sprint(rec))))
		}
	}()
	return job.Run(ctx, dryRun)
}

func (r *Runner) Start(ctx context.Context) {
	ctx = r.backgroundJobContext(ctx)
	r.mu.RLock()
	jobs := make([]sdk.Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		if j.Interval() > 0 {
			jobs = append(jobs, j)
		}
	}
	cronEntries := make([]*cronJobEntry, 0, len(r.cronJobs))
	for _, cj := range r.cronJobs {
		cronEntries = append(cronEntries, cj)
	}
	r.mu.RUnlock()

	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(job sdk.Job) {
			defer wg.Done()
			ticker := time.NewTicker(job.Interval())
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					r.invokeJobTick(ctx, job.Name())
				}
			}
		}(j)
	}

	for _, cj := range cronEntries {
		wg.Add(1)
		go func(entry *cronJobEntry) {
			defer wg.Done()
			for {
				now := r.now()
				next := entry.schedule.Next(now)
				if next.IsZero() {
					return
				}
				wait := next.Sub(now)
				if wait < 0 {
					wait = 0
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				minuteKey := next.In(entry.schedule.Location()).Format("2006-01-02T15:04")
				if !r.claimCronMinute(entry.name, minuteKey) {
					continue
				}
				wg.Add(1)
				go func(jobName string) {
					defer wg.Done()
					r.invokeJobTick(ctx, jobName)
				}(entry.name)
			}
		}(cj)
	}

	wg.Wait()
}

func (r *Runner) invokeJobTick(ctx context.Context, jobName string) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error(ctx, "background job tick panicked",
				zap.String("job", jobName),
				zap.String("panic", logger.RedactSecrets(fmt.Sprint(rec))),
			)
		}
	}()
	res, err := r.RunOnce(ctx, jobName, false)
	if err == nil && res.Changed > 0 {
		logger.Info(ctx, "background job completed with changes",
			zap.String("job", jobName),
			zap.Int("checked", res.Checked),
			zap.Int("changed", res.Changed),
			zap.String("summary", res.Summary),
		)
	}
}

func (r *Runner) dispatchAlerts(ctx context.Context, alerts []sdk.AlertNotice) {
	if len(r.channels) == 0 || len(r.ownerIDs) == 0 {
		return
	}
	r.mu.RLock()
	quietEval := r.quietEval
	quietQueue := r.quietQueue
	r.mu.RUnlock()

	if quietQueue != nil && quietQueue.Len() > 0 {
		if _, flushErr := r.FlushQuietAlerts(ctx); flushErr != nil {
			logger.Warn(ctx, "failed flushing quiet-hours alert batch",
				zap.String("error", logger.RedactSecrets(flushErr.Error())),
			)
		}
	}
	if len(alerts) == 0 {
		return
	}

	now := r.now()
	for _, alert := range alerts {
		key := strings.TrimSpace(alert.Key)
		if key == "" {
			continue
		}
		should, err := r.store.ShouldSendAlert(ctx, key, r.alertCooldown)
		if err != nil || !should {
			continue
		}
		if quietEval != nil && quietQueue != nil {
			if deferAlert, releaseAt := quietEval.ShouldDefer(now, string(alert.Severity)); deferAlert {
				quietQueue.Enqueue(DeferredNotification{
					Key:        key,
					RiskLevel:  string(alert.Severity),
					Title:      alert.Title,
					Body:       alert.Body,
					ActionHint: alert.ActionHint,
					QueuedAt:   now,
					ReleaseAt:  releaseAt,
				})
				_ = r.store.MarkAlertSent(ctx, key, alert.Title)
				continue
			}
		}
		msg := fmt.Sprintf("[%s] %s\n%s", strings.ToUpper(string(alert.Severity)), alert.Title, alert.Body)
		if alert.ActionHint != "" {
			msg += "\nAction: " + alert.ActionHint
		}
		sent := false
		for _, ch := range r.channels {
			for _, owner := range r.ownerIDs {
				if sendErr := ch.Send(ctx, owner, msg, nil); sendErr == nil {
					sent = true
				}
			}
		}
		if sent {
			_ = r.store.MarkAlertSent(ctx, key, alert.Title)
		}
	}
}

// NewAgentWakeupCronSpec builds a CronJobSpec that dispatches a local agent trigger event via sink.
func NewAgentWakeupCronSpec(name, expr, timezone, targetAgent, prompt, channel, threadID string, sink TrackerEventSink) CronJobSpec {
	return CronJobSpec{
		Name:     name,
		Schedule: expr,
		Timezone: timezone,
		Fn: func(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
			if dryRun {
				return sdk.JobResult{Checked: 1, Summary: fmt.Sprintf("dry-run: would wake agent %q", targetAgent)}, nil
			}
			if sink == nil {
				return sdk.JobResult{}, errcode.ErrConfigInvalid.WithMsg("cron agent wakeup sink is not configured")
			}
			ch := strings.TrimSpace(channel)
			if ch == "" {
				ch = "cron"
			}
			ev := sdk.Event{
				ID:        fmt.Sprintf("cron:%s:%d", strings.TrimSpace(name), time.Now().UTC().UnixNano()),
				RequestID: logger.RequestIDFromContext(ctx),
				Channel:   ch,
				ThreadID:  strings.TrimSpace(threadID),
				ActorID:   "scheduler",
				Kind:      "trigger",
				Text:      strings.TrimSpace(prompt),
				Metadata: map[string]string{
					"cron_job":     strings.TrimSpace(name),
					"target_agent": strings.TrimSpace(targetAgent),
				},
				Timestamp: time.Now().UTC(),
			}
			if err := sink(ctx, ev); err != nil {
				return sdk.JobResult{}, err
			}
			return sdk.JobResult{Checked: 1, Changed: 1, Summary: fmt.Sprintf("woke agent %q", targetAgent)}, nil
		},
	}
}

// NewCommandCronSpec builds a CronJobSpec that executes a local script/command on schedule
// under the runner's subprocess limiter with sanitized git env.
func NewCommandCronSpec(name, expr, timezone, workDir string, command []string) CronJobSpec {
	cmdCopy := append([]string(nil), command...)
	return CronJobSpec{
		Name:     name,
		Schedule: expr,
		Timezone: timezone,
		Fn: func(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
			if len(cmdCopy) == 0 || strings.TrimSpace(cmdCopy[0]) == "" {
				return sdk.JobResult{}, errcode.ErrConfigInvalid.WithMsg("cron command must not be empty")
			}
			if dryRun {
				return sdk.JobResult{Checked: 1, Summary: fmt.Sprintf("dry-run: would run %s", cmdCopy[0])}, nil
			}
			release, err := sdk.AcquireSubprocess(ctx)
			if err != nil {
				return sdk.JobResult{}, err
			}
			defer release()

			cmd := exec.CommandContext(ctx, cmdCopy[0], cmdCopy[1:]...) // #nosec G204 -- user-configured local cron command
			if wd := strings.TrimSpace(workDir); wd != "" {
				cmd.Dir = wd
			}
			cmd.Env = gitutil.CleanGitEnv(cmd.Environ())
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			if runErr := cmd.Run(); runErr != nil {
				return sdk.JobResult{}, errcode.ErrExecutorFailed.
					WithMsg(fmt.Sprintf("cron command %q failed: %s", cmdCopy[0], logger.RedactSecrets(strings.TrimSpace(out.String())))).
					Wrap(runErr)
			}
			return sdk.JobResult{Checked: 1, Changed: 1, Summary: fmt.Sprintf("ran %s", cmdCopy[0])}, nil
		},
	}
}

// ─── Pure-Go 5-Field Timezone Cron Parser ────────────────────────────────────

// CronSchedule represents a parsed 5-field cron expression bound to an IANA timezone.
type CronSchedule struct {
	expr        string
	location    *time.Location
	minutes     uint64
	hours       uint64
	dom         uint64
	months      uint64
	dow         uint64
	domWildcard bool
	dowWildcard bool
}

var cronAliases = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

var cronMonthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var cronDOWNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// ParseCron parses a standard 5-field cron expression in UTC.
func ParseCron(expr string) (*CronSchedule, error) {
	return ParseCronWithTimezone(expr, "UTC")
}

// ParseCronWithTimezone parses a standard 5-field cron expression bound to timezone (via time.LoadLocation).
func ParseCronWithTimezone(expr, timezone string) (*CronSchedule, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return nil, errcode.ErrParamMissing.WithMsg("cron expression must not be empty")
	}

	loc, err := loadCronLocation(timezone)
	if err != nil {
		return nil, err
	}

	normalized := raw
	if alias, ok := cronAliases[strings.ToLower(raw)]; ok {
		normalized = alias
	}
	fields := strings.Fields(normalized)
	if len(fields) != 5 {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("cron expression %q must have exactly 5 fields (minute hour dom month dow)", expr))
	}

	minutes, _, err := parseCronField(fields[0], 0, 59, nil, false)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron minute field %q: %v", fields[0], err))
	}
	hours, _, err := parseCronField(fields[1], 0, 23, nil, false)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron hour field %q: %v", fields[1], err))
	}
	dom, domWildcard, err := parseCronField(fields[2], 1, 31, nil, false)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron day-of-month field %q: %v", fields[2], err))
	}
	months, _, err := parseCronField(fields[3], 1, 12, cronMonthNames, false)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron month field %q: %v", fields[3], err))
	}
	dow, dowWildcard, err := parseCronField(fields[4], 0, 6, cronDOWNames, true)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron day-of-week field %q: %v", fields[4], err))
	}

	return &CronSchedule{
		expr:        raw,
		location:    loc,
		minutes:     minutes,
		hours:       hours,
		dom:         dom,
		months:      months,
		dow:         dow,
		domWildcard: domWildcard,
		dowWildcard: dowWildcard,
	}, nil
}

func loadCronLocation(timezone string) (*time.Location, error) {
	tz := strings.TrimSpace(timezone)
	if tz == "" {
		return time.UTC, nil
	}
	if strings.EqualFold(tz, "local") {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cron timezone %q: %v", timezone, err)).Wrap(err)
	}
	return loc, nil
}

// Expr returns the original cron expression string.
func (s *CronSchedule) Expr() string {
	if s == nil {
		return ""
	}
	return s.expr
}

// Location returns the timezone location bound to this schedule.
func (s *CronSchedule) Location() *time.Location {
	if s == nil || s.location == nil {
		return time.UTC
	}
	return s.location
}

// Matches reports whether t (converted to s.Location()) satisfies all 5 cron fields.
func (s *CronSchedule) Matches(t time.Time) bool {
	if s == nil {
		return false
	}
	lt := t.In(s.Location())
	if (s.minutes&(1<<uint(lt.Minute()))) == 0 ||
		(s.hours&(1<<uint(lt.Hour()))) == 0 ||
		(s.months&(1<<uint(lt.Month()))) == 0 {
		return false
	}
	return s.matchesDay(lt)
}

func (s *CronSchedule) matchesDay(lt time.Time) bool {
	domMatch := (s.dom & (1 << uint(lt.Day()))) != 0
	dowMatch := (s.dow & (1 << uint(lt.Weekday()))) != 0
	if !s.domWildcard && !s.dowWildcard {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

// Next returns the earliest time strictly after after (at minute granularity) matching s,
// or zero time if no match exists within 4 years.
func (s *CronSchedule) Next(after time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	loc := s.Location()
	base := after.In(loc)
	cur := time.Date(base.Year(), base.Month(), base.Day(), base.Hour(), base.Minute()+1, 0, 0, loc)
	limit := cur.AddDate(4, 0, 0)

	for cur.Before(limit) {
		if (s.months & (1 << uint(cur.Month()))) == 0 {
			cur = time.Date(cur.Year(), cur.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.matchesDay(cur) {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if (s.hours & (1 << uint(cur.Hour()))) == 0 {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if (s.minutes & (1 << uint(cur.Minute()))) == 0 {
			cur = cur.Add(time.Minute)
			continue
		}
		return cur
	}
	return time.Time{}
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, allowSunday7 bool) (uint64, bool, error) {
	trimmed := strings.TrimSpace(field)
	if trimmed == "" {
		return 0, false, fmt.Errorf("empty field")
	}
	if trimmed == "*" {
		return bitmaskRange(minVal, maxVal, 1), true, nil
	}

	var mask uint64
	parts := strings.Split(trimmed, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return 0, false, fmt.Errorf("empty list element")
		}
		rangeExpr, stepExpr, hasSlash := strings.Cut(part, "/")
		step := 1
		if hasSlash {
			if strings.Contains(stepExpr, "/") || stepExpr == "" {
				return 0, false, fmt.Errorf("invalid step %q", part)
			}
			parsedStep, err := strconv.Atoi(stepExpr)
			if err != nil || parsedStep <= 0 {
				return 0, false, fmt.Errorf("step must be a positive integer in %q", part)
			}
			step = parsedStep
		}

		if rangeExpr == "*" {
			mask |= bitmaskRange(minVal, maxVal, step)
			continue
		}

		if startStr, endStr, hasDash := strings.Cut(rangeExpr, "-"); hasDash {
			start, err := parseCronAtom(startStr, minVal, maxVal, names, allowSunday7)
			if err != nil {
				return 0, false, err
			}
			end, err := parseCronAtom(endStr, minVal, maxVal, names, allowSunday7)
			if err != nil {
				return 0, false, err
			}
			if allowSunday7 && end == 0 && start > 0 {
				// Allow weekday ranges like mon-sun (1-0) where sun is 7.
				end = 7
			}
			if start > end {
				return 0, false, fmt.Errorf("range start %d exceeds end %d", start, end)
			}
			for v := start; v <= end; v += step {
				bitVal := v
				if allowSunday7 && bitVal == 7 {
					bitVal = 0
				}
				mask |= 1 << uint(bitVal)
			}
			continue
		}

		val, err := parseCronAtom(rangeExpr, minVal, maxVal, names, allowSunday7)
		if err != nil {
			return 0, false, err
		}
		if allowSunday7 && val == 7 {
			val = 0
		}
		if hasSlash {
			mask |= bitmaskRange(val, maxVal, step)
		} else {
			mask |= 1 << uint(val)
		}
	}
	return mask, false, nil
}

func parseCronAtom(raw string, minVal, maxVal int, names map[string]int, allowSunday7 bool) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, fmt.Errorf("empty token")
	}
	if names != nil {
		if v, ok := names[s]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	upper := maxVal
	if allowSunday7 && upper == 6 {
		upper = 7
	}
	if v < minVal || v > upper {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, upper)
	}
	return v, nil
}

func bitmaskRange(start, end, step int) uint64 {
	var mask uint64
	for v := start; v <= end; v += step {
		mask |= 1 << uint(v)
	}
	return mask
}

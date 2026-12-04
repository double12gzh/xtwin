// Package scheduler implements XTwin's unified 0-Token background job runner with
// single-flight overlap protection, automatic sync_cursors freshness tracking, and cooldown-guarded alerting.
package scheduler

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// JobInfo summarizes a registered background job.
type JobInfo struct {
	Name     string `json:"name"`
	Interval string `json:"interval"`
}

// RunnerStore defines the persistence contract required by Runner for audit recording,
// job freshness cursors, and alert cooldowns.
type RunnerStore interface {
	store.AuditStore
	store.CursorStore
	store.AlertCooldownStore
}

// Runner executes registered sdk.Jobs periodically or on-demand via CLI.
type Runner struct {
	store             RunnerStore
	channels          []sdk.Channel
	ownerIDs          []string
	alertCooldown     time.Duration
	mu                sync.RWMutex
	jobs              map[string]sdk.Job
	subprocessLimiter sdk.SubprocessAcquireFunc
	running           sync.Map // map[string]*sync.Mutex for single-flight overlap protection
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
		store:         st,
		channels:      channels,
		ownerIDs:      ownerIDs,
		alertCooldown: alertCooldown,
		jobs:          make(map[string]sdk.Job),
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
		out = append(out, JobInfo{
			Name:     name,
			Interval: j.Interval().String(),
		})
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

	lockVal, _ := r.running.LoadOrStore(key, &sync.Mutex{})
	jobMu, _ := lockVal.(*sync.Mutex)
	if !jobMu.TryLock() {
		return sdk.JobResult{
			JobName: key,
			DryRun:  dryRun,
			Summary: "skipped: previous run still in progress",
		}, nil
	}
	defer jobMu.Unlock()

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

// Start launches periodic ticker goroutines for all registered jobs until ctx is canceled.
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
					func() {
						defer func() {
							if rec := recover(); rec != nil {
								logger.Error(ctx, "background job tick panicked",
									zap.String("job", job.Name()),
									zap.String("panic", logger.RedactSecrets(fmt.Sprint(rec))),
								)
							}
						}()
						res, err := r.RunOnce(ctx, job.Name(), false)
						if err == nil && res.Changed > 0 {
							logger.Info(ctx, "background job completed with changes",
								zap.String("job", job.Name()),
								zap.Int("checked", res.Checked),
								zap.Int("changed", res.Changed),
								zap.String("summary", res.Summary),
							)
						}
					}()
				}
			}
		}(j)
	}
	wg.Wait()
}

func (r *Runner) dispatchAlerts(ctx context.Context, alerts []sdk.AlertNotice) {
	if len(alerts) == 0 || len(r.channels) == 0 || len(r.ownerIDs) == 0 {
		return
	}
	for _, alert := range alerts {
		key := strings.TrimSpace(alert.Key)
		if key == "" {
			continue
		}
		should, err := r.store.ShouldSendAlert(ctx, key, r.alertCooldown)
		if err != nil || !should {
			continue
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

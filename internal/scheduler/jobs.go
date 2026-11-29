package scheduler

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PRFetcher overrides remote Forge PR lookup in tests.
type PRFetcher func(ctx context.Context, repoCfg config.RepoConfig, prNumber int) (sdk.PRSummary, error)

// ForgePRReconcilerJob polls local `pr_open` tasks against GitHub/GitCode and archives merged/closed PRs.
type ForgePRReconcilerJob struct {
	cfg      *config.Config
	store    *store.Store
	trackers []sdk.Tracker
	interval time.Duration
	fetcher  PRFetcher
}

// NewForgePRReconcilerJob builds the 0-Token Forge PR reconciliation job.
func NewForgePRReconcilerJob(cfg *config.Config, st *store.Store, trackers []sdk.Tracker) *ForgePRReconcilerJob {
	return &ForgePRReconcilerJob{
		cfg:      cfg,
		store:    st,
		trackers: trackers,
		interval: config.ParseDurationOr(cfg.Scheduler.PRReconcileInterval, 5*time.Minute),
	}
}

// Name returns "forge_pr_reconciler".
func (j *ForgePRReconcilerJob) Name() string { return "forge_pr_reconciler" }

// Interval returns the polling period.
func (j *ForgePRReconcilerJob) Interval() time.Duration { return j.interval }

// Run checks all `pr_open` tasks and reconciles merged/closed PRs across store, slots, and trackers.
func (j *ForgePRReconcilerJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	openTasks, err := j.store.ListTasksByStatus(ctx, store.TaskStatusPROpen, 50)
	if err != nil {
		return sdk.JobResult{}, err
	}
	res := sdk.JobResult{}
	for _, task := range openTasks {
		if task.PRNumber <= 0 || strings.TrimSpace(task.Repo) == "" {
			continue
		}
		repoName, repoCfg, ok := j.cfg.ResolveRepo(task.Repo)
		if !ok {
			continue
		}
		res.Checked++
		pr, fetchErr := j.fetchPR(ctx, repoCfg, task.PRNumber)
		if fetchErr != nil {
			continue
		}
		isMerged := pr.Merged || strings.EqualFold(pr.State, "merged")
		isClosed := !isMerged && strings.EqualFold(pr.State, "closed")
		if !isMerged && !isClosed {
			continue
		}
		newStatus := store.TaskStatusClosed
		if isMerged {
			newStatus = store.TaskStatusMerged
		}
		res.Changed++
		if dryRun {
			continue
		}
		_ = j.store.UpdateTaskStatus(ctx, task.ID, newStatus, repoName, task.PRNumber, pr.HTMLURL, "")
		_ = j.store.ReleaseSlot(ctx, repoName, task.ID)
		for _, tr := range j.trackers {
			_ = tr.SyncTask(ctx, task.ID, newStatus, map[string]any{
				"repo":      repoName,
				"pr_number": task.PRNumber,
				"pr_url":    pr.HTMLURL,
			})
		}
		// Conservative opt-in worktree cleanup (strictly confined inside <workspace_root>/.worktrees).
		if j.cfg.Scheduler.CleanupWorktree && task.Worktree != "" && repoCfg.Path != "" {
			cleanConfinedWorktree(ctx, j.cfg.WorkspaceRoot, repoCfg.Path, task.Worktree)
		}
	}
	res.Summary = fmt.Sprintf("checked %d open PR task(s), archived %d", res.Checked, res.Changed)
	return res, nil
}

func (j *ForgePRReconcilerJob) fetchPR(ctx context.Context, repoCfg config.RepoConfig, prNum int) (sdk.PRSummary, error) {
	if j.fetcher != nil {
		return j.fetcher(ctx, repoCfg, prNum)
	}
	fg, err := forge.ForRepo(repoCfg)
	if err != nil {
		return sdk.PRSummary{}, err
	}
	return fg.GetPR(ctx, repoCfg.Owner, repoCfg.Repo, prNum)
}

func cleanConfinedWorktree(ctx context.Context, wsRoot, repoPath, worktreePath string) {
	allowedRoot, err := filepath.Abs(filepath.Join(wsRoot, ".worktrees"))
	if err != nil {
		return
	}
	target, err := filepath.Abs(worktreePath)
	if err != nil {
		return
	}
	rel, err := filepath.Rel(allowedRoot, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "worktree", "remove", "--force", target) // #nosec G204 -- strictly confined inside .worktrees
	_ = cmd.Run()
}

// TrackerEventSink handles canonical events emitted by TrackerWatcherJob.
type TrackerEventSink func(ctx context.Context, ev sdk.Event) error

// TrackerWatcherJob polls WatchableTrackers (e.g. Feishu Base) and emits deduplicated events.
type TrackerWatcherJob struct {
	cfg      *config.Config
	store    *store.Store
	trackers []sdk.WatchableTracker
	sink     TrackerEventSink
	interval time.Duration
}

// NewTrackerWatcherJob constructs a generic 0-Token tracker polling job.
func NewTrackerWatcherJob(cfg *config.Config, st *store.Store, trackers []sdk.WatchableTracker, sink TrackerEventSink) *TrackerWatcherJob {
	return &TrackerWatcherJob{
		cfg:      cfg,
		store:    st,
		trackers: trackers,
		sink:     sink,
		interval: config.ParseDurationOr(cfg.Scheduler.TrackerWatchInterval, 2*time.Minute),
	}
}

// Name returns "tracker_watcher".
func (j *TrackerWatcherJob) Name() string { return "tracker_watcher" }

// Interval returns the polling period.
func (j *TrackerWatcherJob) Interval() time.Duration { return j.interval }

// Run polls all WatchableTrackers and emits new/updated matching rows.
func (j *TrackerWatcherJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	res := sdk.JobResult{}
	triggerSet := make(map[string]struct{})
	if j.cfg.Trackers.FeishuBase != nil {
		for _, s := range j.cfg.Trackers.FeishuBase.TriggerStatuses {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				triggerSet[strings.ToLower(trimmed)] = struct{}{}
			}
		}
	}

	for _, tr := range j.trackers {
		records, err := tr.PollRecords(ctx, 50)
		if err != nil {
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      "tracker_poll:" + tr.Name(),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("Tracker %s poll failed", tr.Name()),
				Body:     err.Error(),
			})
			continue
		}
		for _, rec := range records {
			res.Checked++
			if len(triggerSet) > 0 {
				if _, ok := triggerSet[strings.ToLower(strings.TrimSpace(rec.Status))]; !ok {
					continue
				}
			}
			cursorKey := fmt.Sprintf("tracker_row:%s:%s", tr.Name(), rec.RecordID)
			if dryRun {
				res.Changed++
				continue
			}
			advanced, err := j.store.AdvanceCursor(ctx, cursorKey, rec.Hash, rec.RecordID)
			if err != nil || !advanced {
				continue
			}
			res.Changed++
			if j.sink != nil {
				_ = j.sink(ctx, sdk.Event{
					ID:        cursorKey + ":" + rec.Hash,
					Channel:   tr.Name(),
					ActorID:   "tracker_watcher",
					Kind:      "tracker_row",
					Text:      fmt.Sprintf("%s (status=%s)", rec.Title, rec.Status),
					Metadata:  map[string]string{"record_id": rec.RecordID, "source_url": rec.URL, "status": rec.Status},
					Timestamp: time.Now().UTC(),
				})
			}
		}
	}
	res.Summary = fmt.Sprintf("checked %d tracker record(s), triggered %d", res.Checked, res.Changed)
	return res, nil
}

// HealthWatchdogJob periodically runs doctor diagnostics and raises cooldown-guarded alerts.
type HealthWatchdogJob struct {
	cfg      *config.Config
	store    *store.Store
	host     *pluginhost.Host
	tools    sdk.ToolProvider
	interval time.Duration
}

// NewHealthWatchdogJob builds the periodic health watchdog job.
func NewHealthWatchdogJob(cfg *config.Config, st *store.Store, host *pluginhost.Host, tools sdk.ToolProvider) *HealthWatchdogJob {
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

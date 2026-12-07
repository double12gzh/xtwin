package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PRFetcher overrides remote Forge PR lookup in tests.
type PRFetcher func(ctx context.Context, repoCfg config.RepoConfig, prNumber int) (sdk.PRSummary, error)

// ResolvedTaskCurator curates a knowledge candidate draft when a Forge PR merges.
type ResolvedTaskCurator interface {
	CurateFromResolvedTask(ctx context.Context, task store.Task, resolutionSummary string) (knowledge.DraftProposeResult, error)
}

// ReconcilerStore defines the persistence contract required by ForgePRReconcilerJob.
type ReconcilerStore interface {
	store.TaskStore
	store.SlotStore
	store.AuditStore
}

// ForgePRReconcilerJob polls local `pr_open` (and completed tasks with pending linked issues)
// against GitHub/GitCode/GitLab, archives merged/closed PRs, auto-closes linked issues under
// dual-condition (MR merged AND local task done), and syncs trackers silently (`no_wake: true`).
type ForgePRReconcilerJob struct {
	cfg          *config.Config
	store        ReconcilerStore
	trackers     []sdk.Tracker
	channels     []sdk.Channel
	interval     time.Duration
	fetcher      PRFetcher
	forgeFactory func(config.RepoConfig) (sdk.Forge, error)
	issueForge   sdk.IssueForge
	curator      ResolvedTaskCurator
}

// NewForgePRReconcilerJob builds the 0-Token Forge PR reconciliation job.
func NewForgePRReconcilerJob(cfg *config.Config, st ReconcilerStore, trackers []sdk.Tracker) *ForgePRReconcilerJob {
	if store.IsNil(st) {
		st = nil
	}
	return &ForgePRReconcilerJob{
		cfg:      cfg,
		store:    st,
		trackers: trackers,
		interval: config.ParseDurationOr(cfg.Scheduler.PRReconcileInterval, 5*time.Minute),
	}
}

// SetCurator attaches a custom ResolvedTaskCurator (used for dependency injection and testing).
func (j *ForgePRReconcilerJob) SetCurator(c ResolvedTaskCurator) {
	if j == nil {
		return
	}
	j.curator = c
}

// SetChannels attaches mounted IM channels so curated 3-way runbook approvals can be pushed to owner DM.
func (j *ForgePRReconcilerJob) SetChannels(channels []sdk.Channel) {
	if j == nil {
		return
	}
	j.channels = channels
}

// Name returns "forge_pr_reconciler".
func (j *ForgePRReconcilerJob) Name() string { return "forge_pr_reconciler" }

// Interval returns the polling period.
func (j *ForgePRReconcilerJob) Interval() time.Duration { return j.interval }

// Run checks all `pr_open` tasks and reconciles merged/closed PRs across store, slots,
// linked Forge issues (dual-condition: MR merged AND local task completed), and trackers.
func (j *ForgePRReconcilerJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	openTasks, err := j.store.ListTasksByStatus(ctx, store.TaskStatusPROpen, 50)
	if err != nil {
		return sdk.JobResult{}, err
	}
	res := sdk.JobResult{}
	handledTaskIDs := make(map[string]struct{}, len(openTasks))
	closedAuditKeys := j.loadAutoClosedIssueKeys(ctx)

	for _, task := range openTasks {
		handledTaskIDs[task.ID] = struct{}{}
		if task.PRNumber <= 0 || strings.TrimSpace(task.Repo) == "" {
			continue
		}
		repoName, repoCfg, ok := j.cfg.ResolveRepo(task.Repo)
		if !ok {
			logger.Warn(ctx, "skipping pr_open task with unknown repo",
				zap.String("task_id", task.ID),
				zap.String("repo", task.Repo),
			)
			continue
		}
		res.Checked++
		pr, fetchErr := j.fetchPR(ctx, repoCfg, task.PRNumber)
		if fetchErr != nil {
			logger.Warn(ctx, "failed fetching remote PR state during reconciliation",
				zap.String("task_id", task.ID),
				zap.String("repo", repoName),
				zap.Int("pr_number", task.PRNumber),
				zap.String("error", logger.RedactSecrets(fetchErr.Error())),
			)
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
		prURL := strings.TrimSpace(pr.HTMLURL)
		if prURL == "" {
			prURL = strings.TrimSpace(task.PRURL)
		}
		res.Changed++
		if dryRun {
			continue
		}
		if err := j.store.UpdateTaskStatus(ctx, task.ID, newStatus, repoName, task.PRNumber, prURL, ""); err != nil {
			redacted := logger.RedactSecrets(err.Error())
			logger.Warn(ctx, "failed updating reconciled task status",
				zap.String("task_id", task.ID),
				zap.String("status", newStatus),
				zap.String("error", redacted),
			)
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      fmt.Sprintf("pr_reconcile_store:%s", task.ID),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("Failed persisting reconciled status for %s", task.ID),
				Body:     redacted,
			})
			continue
		}
		task.Status = newStatus
		_ = j.store.ReleaseSlot(ctx, repoName, task.ID)
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "scheduler",
			Action:    "forge.pr_reconcile",
			Target:    task.ID,
			Status:    newStatus,
			Summary:   fmt.Sprintf("reconciled %s PR #%d -> %s (%s)", repoName, task.PRNumber, newStatus, prURL),
		})
		j.syncTaskTrackers(ctx, task, repoName, newStatus, prURL, pr.Head, &res)

		if isMerged && isLocalTaskCompleted(task) {
			j.autoCloseLinkedIssues(ctx, task, repoName, repoCfg, pr, prURL, closedAuditKeys, &res)
		}
		if isMerged {
			j.curateMergedTask(ctx, task, repoName, pr, prURL)
		}

		// Conservative opt-in worktree cleanup (strictly confined inside <workspace_root>/.worktrees).
		if j.cfg.Scheduler.CleanupWorktree && task.Worktree != "" && repoCfg.Path != "" {
			outcome := cleanConfinedWorktree(ctx, j.cfg.WorkspaceRoot, repoCfg.Path, task.Worktree)
			if outcome.Dirty {
				logger.Warn(ctx, "refused deleting dirty worktree during pr reconciliation",
					zap.String("task_id", task.ID),
					zap.String("worktree", task.Worktree),
					zap.String("detail", outcome.Detail),
				)
				res.Alerts = append(res.Alerts, sdk.AlertNotice{
					Key:        "dirty_worktree:" + task.ID,
					Severity:   sdk.HealthWarning,
					Title:      fmt.Sprintf("Dirty worktree preserved for %s", task.ID),
					Body:       outcome.Detail,
					ActionHint: "inspect uncommitted files in the worktree manually before removing",
				})
				_ = j.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     "scheduler",
					Action:    "worktree.cleanup_skipped",
					Target:    task.ID,
					Status:    "dirty_worktree",
					Summary:   outcome.Detail,
				})
			}
		}
	}

	// Second pass: reconcile already-completed local tasks (`merged` / `done` / `completed`)
	// that carry explicit linked Forge issue refs not yet auto-closed.
	for _, doneStatus := range []string{store.TaskStatusMerged, "done", "completed"} {
		doneTasks, listErr := j.store.ListTasksByStatus(ctx, doneStatus, 50)
		if listErr != nil {
			continue
		}
		for _, task := range doneTasks {
			if _, seen := handledTaskIDs[task.ID]; seen {
				continue
			}
			handledTaskIDs[task.ID] = struct{}{}
			if task.PRNumber <= 0 || strings.TrimSpace(task.Repo) == "" || !isLocalTaskCompleted(task) {
				continue
			}
			repoName, repoCfg, ok := j.cfg.ResolveRepo(task.Repo)
			if !ok {
				continue
			}
			refs := collectLinkedIssueRefs(task, "", repoCfg)
			if len(refs) == 0 || !hasUnclosedIssueRef(task.ID, refs, closedAuditKeys) {
				continue
			}
			res.Checked++
			pr, fetchErr := j.fetchPR(ctx, repoCfg, task.PRNumber)
			if fetchErr != nil {
				logger.Warn(ctx, "failed fetching remote PR state for completed task issue sync",
					zap.String("task_id", task.ID),
					zap.String("repo", repoName),
					zap.Int("pr_number", task.PRNumber),
					zap.String("error", logger.RedactSecrets(fetchErr.Error())),
				)
				continue
			}
			isMerged := pr.Merged || strings.EqualFold(pr.State, "merged")
			if !isMerged {
				continue
			}
			prURL := strings.TrimSpace(pr.HTMLURL)
			if prURL == "" {
				prURL = strings.TrimSpace(task.PRURL)
			}
			if dryRun {
				res.Changed++
				continue
			}
			closedCount := j.autoCloseLinkedIssues(ctx, task, repoName, repoCfg, pr, prURL, closedAuditKeys, &res)
			if closedCount > 0 {
				res.Changed++
				j.syncTaskTrackers(ctx, task, repoName, store.TaskStatusMerged, prURL, pr.Head, &res)
			}
		}
	}

	res.Summary = fmt.Sprintf("checked %d open PR task(s), archived %d", res.Checked, res.Changed)
	return res, nil
}

func (j *ForgePRReconcilerJob) resolveCurator() ResolvedTaskCurator {
	if j == nil {
		return nil
	}
	if j.curator != nil {
		return j.curator
	}
	if j.cfg == nil || !j.cfg.Knowledge.Enabled || !j.cfg.Knowledge.AutoCurateOnClose || len(j.cfg.Knowledge.Vaults) == 0 {
		return nil
	}
	govStore, govOK := j.store.(knowledge.GovernStore)
	kbStore, kbOK := j.store.(store.KnowledgeStore)
	if !govOK || !kbOK || store.IsNil(j.store) {
		return nil
	}
	var gitOpts []knowledge.GitVaultOption
	if cs, ok := j.store.(store.CursorStore); ok && !store.IsNil(cs) {
		gitOpts = append(gitOpts, knowledge.WithGitStore(cs))
	}
	vaults, _, err := knowledge.BuildVaults(j.cfg.Knowledge, gitOpts...)
	if err != nil || len(vaults) == 0 {
		return nil
	}
	syncer := knowledge.NewConfiguredSyncer(kbStore, j.cfg.Knowledge)
	searcher := knowledge.NewConfiguredSearcher(kbStore, j.cfg.Knowledge, vaults...)
	gov := knowledge.NewGovernor(j.cfg.Knowledge, govStore, searcher, syncer, vaults...)
	if pluginsDir := strings.TrimSpace(j.cfg.Workspace.PluginsDir); pluginsDir != "" {
		gov.SetPluginsDir(pluginsDir)
	}
	return gov
}

func (j *ForgePRReconcilerJob) curateMergedTask(ctx context.Context, task store.Task, repoName string, pr sdk.PRSummary, prURL string) {
	curator := j.resolveCurator()
	if curator == nil {
		return
	}
	summaryParts := []string{fmt.Sprintf("PR #%d merged in %s", task.PRNumber, repoName)}
	if prURL != "" {
		summaryParts = append(summaryParts, prURL)
	}
	if title := strings.TrimSpace(pr.Title); title != "" {
		summaryParts = append(summaryParts, title)
	}
	curated, err := curator.CurateFromResolvedTask(ctx, task, strings.Join(summaryParts, " — "))
	if err != nil {
		logger.Warn(ctx, "failed curating resolved task after pr merge",
			zap.String("task_id", task.ID),
			zap.String("repo", repoName),
			zap.Int("pr_number", task.PRNumber),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return
	}
	logger.Debug(ctx, "curated resolved task candidate draft after pr merge",
		zap.String("task_id", task.ID),
		zap.String("draft_id", curated.DraftID),
		zap.String("vault_id", curated.VaultID),
		zap.String("rel_path", curated.DraftRelPath),
	)
	j.notifyOwnerCuratedApproval(ctx, curated.ApprovalID)
}

func (j *ForgePRReconcilerJob) notifyOwnerCuratedApproval(ctx context.Context, approvalID string) {
	aid := strings.TrimSpace(approvalID)
	if aid == "" || len(j.channels) == 0 || j.cfg == nil {
		return
	}
	aprStore, ok := j.store.(store.ApprovalStore)
	if !ok {
		return
	}
	apr, err := aprStore.GetApproval(ctx, aid)
	if err != nil {
		return
	}
	ownerTarget := strings.TrimSpace(j.cfg.Gate.OwnerDMThreadID)
	if ownerTarget == "" && len(j.cfg.Gate.OwnerIDs) > 0 {
		ownerTarget = strings.TrimSpace(j.cfg.Gate.OwnerIDs[0])
	}
	if ownerTarget == "" {
		return
	}
	var payload store.ApprovalPayload
	_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	req := sdk.ApprovalCard{
		ApprovalID: apr.ID,
		Kind:       apr.Kind,
		Subject:    apr.Subject,
		AgentName:  apr.TargetAgent,
		Summary:    payload.Prompt,
		Question:   payload.Question,
		Options:    payload.Options,
		Metadata:   payload.Metadata,
	}
	for _, ch := range j.channels {
		if ch == nil {
			continue
		}
		target := ownerTarget
		if dmCh, ok := ch.(sdk.OwnerDMChannel); ok {
			for _, oid := range j.cfg.Gate.OwnerIDs {
				if resolved, okDM := dmCh.OwnerDMThreadID(oid); okDM && strings.TrimSpace(resolved) != "" {
					target = strings.TrimSpace(resolved)
					break
				}
			}
		}
		if ic, ok := ch.(sdk.InteractiveChannel); ok {
			if _, sendErr := ic.SendApprovalCard(ctx, target, req); sendErr == nil {
				return
			}
		}
		view := sdk.BuildApprovalCardView(req)
		if sendErr := ch.Send(ctx, target, fmt.Sprintf("%s\n\n%s", view.Title, view.Summary), nil); sendErr == nil {
			return
		}
	}
}

func (j *ForgePRReconcilerJob) syncTaskTrackers(ctx context.Context, task store.Task, repoName, status, prURL, prHead string, res *sdk.JobResult) {
	syncFields := map[string]any{
		sdk.TrackerSyncFieldNoWake: true,
		"repo":                     repoName,
		"pr_number":                task.PRNumber,
		"pr_url":                   prURL,
		"progress":                 fmt.Sprintf("PR #%d %s (%s)", task.PRNumber, status, prURL),
	}
	if strings.TrimSpace(prHead) != "" {
		syncFields["head"] = strings.TrimSpace(prHead)
	}
	if strings.TrimSpace(task.SourceRef) != "" {
		syncFields["record_id"] = strings.TrimSpace(task.SourceRef)
		syncFields["source_ref"] = strings.TrimSpace(task.SourceRef)
	}
	if strings.TrimSpace(task.ExternalID) != "" {
		syncFields["external_id"] = strings.TrimSpace(task.ExternalID)
	}
	for _, tr := range j.trackers {
		if syncErr := tr.SyncTask(ctx, task.ID, status, syncFields); syncErr != nil {
			redacted := logger.RedactSecrets(syncErr.Error())
			logger.Warn(ctx, "failed syncing reconciled task to tracker",
				zap.String("task_id", task.ID),
				zap.String("tracker", tr.Name()),
				zap.String("error", redacted),
			)
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      fmt.Sprintf("tracker_sync:%s:%s", tr.Name(), task.ID),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("Tracker %s sync failed for %s", tr.Name(), task.ID),
				Body:     redacted,
			})
		}
	}
}

func (j *ForgePRReconcilerJob) autoCloseLinkedIssues(
	ctx context.Context,
	task store.Task,
	repoName string,
	repoCfg config.RepoConfig,
	pr sdk.PRSummary,
	prURL string,
	closedAuditKeys map[string]struct{},
	res *sdk.JobResult,
) int {
	refs := collectLinkedIssueRefs(task, pr.Title, repoCfg)
	if len(refs) == 0 {
		return 0
	}
	closedCount := 0
	for _, ref := range refs {
		auditKey := issueCloseAuditKey(task.ID, ref)
		if _, already := closedAuditKeys[auditKey]; already {
			continue
		}
		targetCfg := j.resolveRepoConfigForIssue(ref, repoCfg)
		if ref.HTMLURL != "" && strings.TrimSpace(targetCfg.APIBase) != "" {
			if originErr := forge.ValidateSameOrigin(ref.HTMLURL, targetCfg.APIBase); originErr != nil {
				redacted := logger.RedactSecrets(originErr.Error())
				logger.Warn(ctx, "refused cross-origin linked issue auto-close",
					zap.String("task_id", task.ID),
					zap.String("issue", ref.ProjectPath()),
					zap.Int("issue_number", ref.Number),
					zap.String("error", redacted),
				)
				res.Alerts = append(res.Alerts, sdk.AlertNotice{
					Key:      fmt.Sprintf("issue_auto_close_origin:%s:%s#%d", task.ID, ref.ProjectPath(), ref.Number),
					Severity: sdk.HealthWarning,
					Title:    fmt.Sprintf("Refused cross-origin issue close for %s", task.ID),
					Body:     redacted,
				})
				continue
			}
		}
		ifg, ok := j.resolveIssueForge(targetCfg)
		if !ok {
			continue
		}
		closeNote := fmt.Sprintf("Auto-closed: %s PR #%d merged (%s) and local task %s completed.", repoName, task.PRNumber, prURL, task.ID)
		if _, closeErr := ifg.CloseIssue(ctx, sdk.CloseIssueRequest{
			Owner:  ref.Owner,
			Repo:   ref.Repo,
			Number: ref.Number,
			Note:   closeNote,
		}); closeErr != nil {
			redacted := logger.RedactSecrets(closeErr.Error())
			logger.Warn(ctx, "failed auto-closing linked forge issue",
				zap.String("task_id", task.ID),
				zap.String("issue_project", ref.ProjectPath()),
				zap.Int("issue_number", ref.Number),
				zap.String("error", redacted),
			)
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      fmt.Sprintf("issue_auto_close:%s:%s#%d", task.ID, ref.ProjectPath(), ref.Number),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("Failed auto-closing %s#%d for %s", ref.ProjectPath(), ref.Number, task.ID),
				Body:     redacted,
			})
			continue
		}
		closedAuditKeys[auditKey] = struct{}{}
		closedCount++
		_ = j.store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "scheduler",
			Action:    "forge.issue_auto_close",
			Target:    task.ID,
			Status:    "closed",
			Summary:   fmt.Sprintf("%s#%d closed after %s PR #%d merged", ref.ProjectPath(), ref.Number, repoName, task.PRNumber),
		})
	}
	return closedCount
}

func (j *ForgePRReconcilerJob) resolveRepoConfigForIssue(ref forge.IssueRef, fallback config.RepoConfig) config.RepoConfig {
	if j.cfg != nil {
		for _, rc := range j.cfg.Repos {
			if strings.EqualFold(strings.Trim(rc.Owner, "/"), strings.Trim(ref.Owner, "/")) &&
				strings.EqualFold(strings.Trim(rc.Repo, "/"), strings.Trim(ref.Repo, "/")) {
				return rc
			}
		}
	}
	return fallback
}

func (j *ForgePRReconcilerJob) resolveIssueForge(repoCfg config.RepoConfig) (sdk.IssueForge, bool) {
	if j.issueForge != nil {
		return j.issueForge, true
	}
	fg, err := j.buildForge(repoCfg)
	if err != nil {
		return nil, false
	}
	ifg, ok := fg.(sdk.IssueForge)
	return ifg, ok
}

func (j *ForgePRReconcilerJob) buildForge(repoCfg config.RepoConfig) (sdk.Forge, error) {
	if j.forgeFactory != nil {
		return j.forgeFactory(repoCfg)
	}
	return forge.ForRepo(repoCfg)
}

func (j *ForgePRReconcilerJob) fetchPR(ctx context.Context, repoCfg config.RepoConfig, prNum int) (sdk.PRSummary, error) {
	if j.fetcher != nil {
		return j.fetcher(ctx, repoCfg, prNum)
	}
	fg, err := j.buildForge(repoCfg)
	if err != nil {
		return sdk.PRSummary{}, err
	}
	return fg.GetPR(ctx, repoCfg.Owner, repoCfg.Repo, prNum)
}

func (j *ForgePRReconcilerJob) loadAutoClosedIssueKeys(ctx context.Context) map[string]struct{} {
	out := make(map[string]struct{})
	audits, err := j.store.ListAudits(ctx, 200)
	if err != nil {
		return out
	}
	for _, a := range audits {
		if a.Action != "forge.issue_auto_close" || a.Status != "closed" {
			continue
		}
		if projNum, _, ok := strings.Cut(a.Summary, " "); ok {
			out[a.Target+"|"+strings.ToLower(projNum)] = struct{}{}
		}
	}
	return out
}

func isLocalTaskCompleted(task store.Task) bool {
	verdict := strings.ToUpper(strings.TrimSpace(task.ReviewVerdict))
	if verdict == store.ReviewVerdictRequestChanges || verdict == store.ReviewVerdictBlocked {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(task.Status)) {
	case store.TaskStatusMerged, "done", "completed":
		return true
	default:
		return false
	}
}

func collectLinkedIssueRefs(task store.Task, prTitle string, repoCfg config.RepoConfig) []forge.IssueRef {
	seen := make(map[string]struct{})
	var refs []forge.IssueRef
	appendRefs := func(items []forge.IssueRef) {
		for _, item := range items {
			key := strings.ToLower(item.ProjectPath()) + "#" + fmt.Sprintf("%d", item.Number)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			refs = append(refs, item)
		}
	}
	appendRefs(forge.ParseLinkedIssueRefs(task.SourceRef, repoCfg.Owner, repoCfg.Repo))
	appendRefs(forge.ParseLinkedIssueRefs(task.ExternalID, repoCfg.Owner, repoCfg.Repo))
	appendRefs(forge.ParseLinkedIssueRefs(task.Title, "", ""))
	appendRefs(forge.ParseLinkedIssueRefs(prTitle, "", ""))
	return refs
}

func hasUnclosedIssueRef(taskID string, refs []forge.IssueRef, closedAuditKeys map[string]struct{}) bool {
	for _, ref := range refs {
		if _, ok := closedAuditKeys[issueCloseAuditKey(taskID, ref)]; !ok {
			return true
		}
	}
	return false
}

func issueCloseAuditKey(taskID string, ref forge.IssueRef) string {
	return taskID + "|" + strings.ToLower(ref.ProjectPath()) + "#" + fmt.Sprintf("%d", ref.Number)
}

type worktreeCleanupOutcome struct {
	Removed bool
	Dirty   bool
	Detail  string
}

func cleanConfinedWorktree(ctx context.Context, wsRoot, repoPath, worktreePath string) worktreeCleanupOutcome {
	allowedRoot, err := filepath.Abs(filepath.Join(wsRoot, ".worktrees"))
	if err != nil {
		return worktreeCleanupOutcome{}
	}
	evalAllowedRoot, err := filepath.EvalSymlinks(allowedRoot)
	if err != nil {
		return worktreeCleanupOutcome{}
	}
	lfi, err := os.Lstat(worktreePath)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 {
		return worktreeCleanupOutcome{}
	}
	evalTarget, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		return worktreeCleanupOutcome{}
	}
	rel, err := filepath.Rel(evalAllowedRoot, evalTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return worktreeCleanupOutcome{}
	}

	if scanErr := gitutil.ScanDangerousRepoConfig(repoPath); scanErr != nil {
		return worktreeCleanupOutcome{
			Dirty:  true,
			Detail: fmt.Sprintf("repository %s rejected by security scan: %s", repoPath, logger.RedactSecrets(scanErr.Error())),
		}
	}

	cleanEnv := gitutil.CleanGitEnv(os.Environ())
	listOut, err := runConfinedWorktreeGit(ctx, cleanEnv, false, "-C", repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return worktreeCleanupOutcome{}
	}
	evalRepo, _ := filepath.EvalSymlinks(repoPath)
	registered := false
	for _, rawLine := range strings.Split(string(listOut), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		wtPath := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		if resolved, rErr := filepath.EvalSymlinks(wtPath); rErr == nil {
			wtPath = resolved
		}
		if wtPath == evalTarget && evalTarget != evalRepo {
			registered = true
			break
		}
	}
	if !registered {
		return worktreeCleanupOutcome{}
	}

	if scanErr := gitutil.ScanDangerousRepoConfig(evalTarget); scanErr != nil {
		return worktreeCleanupOutcome{
			Dirty:  true,
			Detail: fmt.Sprintf("worktree %s rejected by security scan: %s", evalTarget, logger.RedactSecrets(scanErr.Error())),
		}
	}

	statusOut, err := runConfinedWorktreeGit(ctx, cleanEnv, true, "-C", evalTarget, "status", "--porcelain")
	if err != nil {
		return worktreeCleanupOutcome{
			Dirty:  true,
			Detail: fmt.Sprintf("worktree %s git status failed: %s", evalTarget, logger.RedactSecrets(strings.TrimSpace(string(statusOut)))),
		}
	}
	if trimmedStatus := strings.TrimSpace(string(statusOut)); trimmedStatus != "" {
		firstLine, _, _ := strings.Cut(trimmedStatus, "\n")
		return worktreeCleanupOutcome{
			Dirty:  true,
			Detail: fmt.Sprintf("worktree %s has uncommitted changes (%s)", evalTarget, logger.RedactSecrets(strings.TrimSpace(firstLine))),
		}
	}

	if _, err := runConfinedWorktreeGit(ctx, cleanEnv, false, "-C", repoPath, "worktree", "remove", "--", evalTarget); err != nil {
		return worktreeCleanupOutcome{}
	}
	return worktreeCleanupOutcome{Removed: true}
}

func runConfinedWorktreeGit(ctx context.Context, cleanEnv []string, combined bool, args ...string) ([]byte, error) {
	release, err := sdk.AcquireSubprocess(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- strictly confined git worktree arguments
	cmd.Env = cleanEnv
	if combined {
		return cmd.CombinedOutput()
	}
	return cmd.Output()
}

// TrackerEventSink handles canonical events emitted by TrackerWatcherJob.
type TrackerEventSink func(ctx context.Context, ev sdk.Event) error

// WatcherStore defines the persistence contract required by TrackerWatcherJob.
type WatcherStore interface {
	store.CursorStore
	store.AuditStore
}

// TrackerWatcherJob polls WatchableTrackers (e.g. Feishu Base) and emits deduplicated events.
type TrackerWatcherJob struct {
	cfg      *config.Config
	store    WatcherStore
	trackers []sdk.WatchableTracker
	sink     TrackerEventSink
	interval time.Duration
}

// NewTrackerWatcherJob constructs a generic 0-Token tracker polling job.
func NewTrackerWatcherJob(cfg *config.Config, st WatcherStore, trackers []sdk.WatchableTracker, sink TrackerEventSink) *TrackerWatcherJob {
	if store.IsNil(st) {
		st = nil
	}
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

// Run polls all WatchableTrackers and emits new/updated matching rows, async completion reports,
// and external orchestrator failure alerts.
func (j *TrackerWatcherJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	res := sdk.JobResult{}
	triggerSet := make(map[string]struct{})
	if j.cfg != nil && j.cfg.Trackers.FeishuBase != nil {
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
				Body:     logger.RedactSecrets(err.Error()),
			})
			continue
		}
		for _, rec := range records {
			res.Checked++
			taskID := strings.TrimSpace(nonEmptyStr(rec.TaskID, trackerFieldString(rec.Fields, "task_id")))
			externalID := strings.TrimSpace(nonEmptyStr(rec.ExternalID, trackerFieldString(rec.Fields, "external_id")))
			report := extractTrackerCompletionReport(rec)
			alert := extractTrackerAlertNotice(tr.Name(), rec, taskID, externalID)
			isAsync := report != nil || alert != nil || externalID != "" || taskID != ""

			if !isAsync {
				if len(triggerSet) > 0 {
					if _, ok := triggerSet[strings.ToLower(strings.TrimSpace(rec.Status))]; !ok {
						continue
					}
				}
			} else if alert == nil && report == nil {
				if isTrackerCompletionStatus(rec.Status) {
					report = &sdk.TrackerCompletionReport{
						Summary:     nonEmptyStr(trackerFieldString(rec.Fields, "summary"), rec.Title),
						DraftReply:  trackerFieldString(rec.Fields, "draft_reply"),
						AgentName:   trackerFieldString(rec.Fields, "agent_name"),
						ArtifactURL: rec.URL,
					}
				} else {
					continue
				}
			}

			recKey := nonEmptyStr(strings.TrimSpace(rec.RecordID), externalID, taskID)
			if recKey == "" {
				continue
			}
			cursorKey := fmt.Sprintf("tracker_row:%s:%s", tr.Name(), recKey)
			cursorVal := nonEmptyStr(strings.TrimSpace(rec.Hash), fmt.Sprintf("%s:%s", rec.Status, recKey))
			if dryRun {
				res.Changed++
				continue
			}
			if j.store != nil {
				advanced, advErr := j.store.AdvanceCursor(ctx, cursorKey, cursorVal, recKey)
				if advErr != nil || !advanced {
					continue
				}
			}
			res.Changed++

			if alert != nil {
				res.Alerts = append(res.Alerts, *alert)
				if j.store != nil {
					_ = j.store.RecordAudit(ctx, store.AuditEntry{
						RequestID: logger.RequestIDFromContext(ctx),
						Actor:     "tracker_watcher",
						Action:    "tracker.alert",
						Target:    nonEmptyStr(taskID, externalID, recKey),
						Status:    string(alert.Severity),
						Summary:   logger.RedactSecrets(alert.Title + ": " + alert.Body),
					})
				}
				if report == nil {
					continue
				}
			}

			if report != nil {
				if j.sink != nil {
					ev := buildTrackerReportEvent(tr.Name(), cursorKey, cursorVal, rec, taskID, externalID, report)
					if sinkErr := j.sink(ctx, ev); sinkErr != nil {
						redacted := logger.RedactSecrets(sinkErr.Error())
						logger.Warn(ctx, "failed handling tracker completion report",
							zap.String("tracker", tr.Name()),
							zap.String("record_id", recKey),
							zap.String("error", redacted),
						)
						res.Alerts = append(res.Alerts, sdk.AlertNotice{
							Key:      fmt.Sprintf("tracker_report:%s:%s", tr.Name(), recKey),
							Severity: sdk.HealthWarning,
							Title:    fmt.Sprintf("Failed ingesting completion report from %s", tr.Name()),
							Body:     redacted,
						})
					}
				}
				continue
			}

			if j.sink != nil {
				_ = j.sink(ctx, sdk.Event{
					ID:        cursorKey + ":" + cursorVal,
					Channel:   tr.Name(),
					ActorID:   "tracker_watcher",
					Kind:      "tracker_row",
					Text:      fmt.Sprintf("%s (status=%s)", rec.Title, rec.Status),
					Metadata:  map[string]string{"record_id": rec.RecordID, sdk.MetaKeySourceURL: rec.URL, "status": rec.Status},
					Timestamp: time.Now().UTC(),
				})
			}
		}
	}
	res.Summary = fmt.Sprintf("checked %d tracker record(s), triggered %d", res.Checked, res.Changed)
	return res, nil
}

func buildTrackerReportEvent(
	trackerName, cursorKey, cursorVal string,
	rec sdk.TrackerRecord,
	taskID, externalID string,
	report *sdk.TrackerCompletionReport,
) sdk.Event {
	normRec := rec
	normRec.TaskID = taskID
	normRec.ExternalID = externalID
	normRec.Report = report
	rawPayload, _ := json.Marshal(normRec)

	meta := map[string]string{
		"record_id":          rec.RecordID,
		"tracker_name":       trackerName,
		"status":             rec.Status,
		sdk.MetaKeySourceURL: nonEmptyStr(report.ArtifactURL, rec.URL),
	}
	if taskID != "" {
		meta["task_id"] = taskID
	}
	if externalID != "" {
		meta["external_id"] = externalID
	}
	if strings.TrimSpace(report.AgentName) != "" {
		meta["agent_name"] = strings.TrimSpace(report.AgentName)
	}
	if strings.TrimSpace(report.HandoffTarget) != "" {
		meta["handoff_target"] = strings.TrimSpace(report.HandoffTarget)
	}
	return sdk.Event{
		ID:               cursorKey + ":" + cursorVal,
		Channel:          trackerName,
		ActorID:          "tracker_watcher",
		Kind:             sdk.EventKindTrackerReport,
		Text:             nonEmptyStr(report.DraftReply, report.Summary, rec.Title),
		UntrustedPayload: string(rawPayload),
		Metadata:         meta,
		Timestamp:        time.Now().UTC(),
	}
}

func extractTrackerCompletionReport(rec sdk.TrackerRecord) *sdk.TrackerCompletionReport {
	if rec.Report != nil {
		cp := *rec.Report
		cp.Options = append([]string(nil), rec.Report.Options...)
		return &cp
	}
	if rec.Fields == nil {
		return nil
	}
	raw, exists := rec.Fields["report"]
	if !exists || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *sdk.TrackerCompletionReport:
		if v == nil {
			return nil
		}
		cp := *v
		cp.Options = append([]string(nil), v.Options...)
		return &cp
	case sdk.TrackerCompletionReport:
		cp := v
		cp.Options = append([]string(nil), v.Options...)
		return &cp
	case map[string]any:
		rep := &sdk.TrackerCompletionReport{
			Summary:       trackerFieldString(v, "summary"),
			DraftReply:    trackerFieldString(v, "draft_reply"),
			AgentName:     trackerFieldString(v, "agent_name"),
			HandoffTarget: trackerFieldString(v, "handoff_target"),
			ArtifactURL:   nonEmptyStr(trackerFieldString(v, "artifact_url"), rec.URL),
			CompletedAt:   trackerFieldString(v, "completed_at"),
			Options:       trackerFieldStringSlice(v, "options"),
		}
		if rep.Summary == "" && rep.DraftReply == "" && len(rep.Options) == 0 && rep.HandoffTarget == "" {
			return nil
		}
		return rep
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return &sdk.TrackerCompletionReport{
				Summary:     trimmed,
				DraftReply:  trimmed,
				ArtifactURL: rec.URL,
			}
		}
	}
	return nil
}

func extractTrackerAlertNotice(trackerName string, rec sdk.TrackerRecord, taskID, externalID string) *sdk.AlertNotice {
	defaultKey := fmt.Sprintf("tracker_alert:%s:%s", trackerName, nonEmptyStr(externalID, taskID, rec.RecordID))
	if rec.Alert != nil {
		cp := *rec.Alert
		cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
		if cp.Severity == "" {
			if isTrackerFailureStatus(rec.Status) {
				cp.Severity = sdk.HealthDanger
			} else {
				cp.Severity = sdk.HealthWarning
			}
		}
		cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
		cp.Body = nonEmptyStr(strings.TrimSpace(cp.Body), rec.URL, rec.Status)
		return &cp
	}
	if rec.Fields != nil {
		if raw, exists := rec.Fields["alert"]; exists && raw != nil {
			switch v := raw.(type) {
			case *sdk.AlertNotice:
				if v != nil {
					cp := *v
					cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
					if cp.Severity == "" {
						cp.Severity = sdk.HealthWarning
					}
					cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
					return &cp
				}
			case sdk.AlertNotice:
				cp := v
				cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
				if cp.Severity == "" {
					cp.Severity = sdk.HealthWarning
				}
				cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
				return &cp
			case map[string]any:
				sev := sdk.HealthState(strings.ToLower(strings.TrimSpace(trackerFieldString(v, "severity"))))
				if sev == "" {
					sev = sdk.HealthWarning
				}
				return &sdk.AlertNotice{
					Key:        nonEmptyStr(trackerFieldString(v, "key"), defaultKey),
					Severity:   sev,
					Title:      nonEmptyStr(trackerFieldString(v, "title"), rec.Title, "External task alert"),
					Body:       nonEmptyStr(trackerFieldString(v, "body"), rec.URL, rec.Status),
					ActionHint: trackerFieldString(v, "action_hint"),
				}
			case string:
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return &sdk.AlertNotice{
						Key:      defaultKey,
						Severity: sdk.HealthWarning,
						Title:    nonEmptyStr(rec.Title, "External task alert"),
						Body:     trimmed,
					}
				}
			}
		}
	}
	if isTrackerFailureStatus(rec.Status) && (externalID != "" || taskID != "") {
		return &sdk.AlertNotice{
			Key:      defaultKey,
			Severity: sdk.HealthDanger,
			Title:    nonEmptyStr(rec.Title, fmt.Sprintf("External task %s failed", nonEmptyStr(externalID, taskID))),
			Body:     nonEmptyStr(trackerFieldString(rec.Fields, "error"), trackerFieldString(rec.Fields, "detail"), rec.URL, rec.Status),
		}
	}
	return nil
}

func isTrackerCompletionStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "done", "finished", "resolved":
		return true
	default:
		return false
	}
}

func isTrackerFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "fail", "error", "errored", "crashed", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func trackerFieldString(fields map[string]any, key string) string {
	if fields == nil {
		return ""
	}
	v, ok := fields[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func trackerFieldStringSlice(fields map[string]any, key string) []string {
	if fields == nil {
		return nil
	}
	v, ok := fields[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if clean := strings.TrimSpace(item); clean != "" {
				out = append(out, clean)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if clean := strings.TrimSpace(str); clean != "" {
					out = append(out, clean)
				}
			}
		}
		return out
	}
	return nil
}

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
	// JobKBVaultSync is the registered name of the 0-Token incremental knowledge vault sync job.
	JobKBVaultSync = "kb_vault_sync"
	// JobRadarAutoResolve is the registered name of the 0-Token mention-radar owner auto-resolve job.
	JobRadarAutoResolve = "radar_auto_resolve"
	// JobTaskSLAReminder is the registered name of the 8m/30m task SLA owner reminder job.
	JobTaskSLAReminder = "task_sla_reminder"

	defaultRetentionDays       = 30
	defaultDeferredBatchLimit  = 200
	defaultDeferredReplayEvery = 2 * time.Minute
	// Keep <= 60m so sync_cursors["job:data_retention_pruner"] does not trip doctor's >60m freshness check.
	defaultRetentionPruneEvery = 30 * time.Minute
	// Keep <= 60m so sync_cursors["job:kb_vault_sync"] does not trip doctor's >60m freshness check.
	defaultKBVaultSyncEvery = 5 * time.Minute
	// Keep <= 60m so sync_cursors["job:radar_auto_resolve"] does not trip doctor's >60m freshness check.
	defaultRadarAutoResolveEvery = 3 * time.Minute
	// Evaluate 8m/30m task SLA thresholds every minute.
	defaultTaskSLAReminderEvery = 1 * time.Minute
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
	}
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
				_ = j.store.IncrementDeferredAttempt(ctx, def.ID, reason)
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
		replayCtx := kernel.WithDeferredReplay(ctx)
		if sinkErr := j.sink(replayCtx, ev); sinkErr != nil {
			_ = j.store.IncrementDeferredAttempt(ctx, def.ID, sinkErr.Error())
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

// Run prunes expired dedup keys, expired deferred events, and aged terminal effects.
func (j *DataRetentionPrunerJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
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

// KBVaultSyncStore defines the persistence contract required by KBVaultSyncJob.
type KBVaultSyncStore interface {
	store.KnowledgeStore
	store.CursorStore
}

// KBVaultSyncJob runs 0-Token incremental knowledge vault synchronization across configured vaults.
type KBVaultSyncJob struct {
	cfg      *config.Config
	store    KBVaultSyncStore
	interval time.Duration
}

// NewKBVaultSyncJob builds the 0-Token incremental knowledge vault sync job.
func NewKBVaultSyncJob(cfg *config.Config, st KBVaultSyncStore) *KBVaultSyncJob {
	if store.IsNil(st) {
		st = nil
	}
	return &KBVaultSyncJob{
		cfg:      cfg,
		store:    st,
		interval: defaultKBVaultSyncEvery,
	}
}

// Name returns "kb_vault_sync".
func (j *KBVaultSyncJob) Name() string { return JobKBVaultSync }

// Interval returns the polling period (<= 60m to preserve sync_freshness).
func (j *KBVaultSyncJob) Interval() time.Duration { return j.interval }

// Run incrementally syncs all configured local and git vaults (or no-ops cleanly when knowledge.enabled is false).
func (j *KBVaultSyncJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.cfg == nil || !j.cfg.Knowledge.Enabled {
		return sdk.JobResult{Summary: "knowledge engine disabled; skipped"}, nil
	}
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}
	vaults, _, err := knowledge.BuildVaults(
		j.cfg.Knowledge,
		knowledge.WithGitStore(j.store),
		knowledge.WithGitDataDir(j.cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.JobResult{}, err
	}
	if len(vaults) == 0 {
		return sdk.JobResult{Summary: "no knowledge vaults configured"}, nil
	}

	if dryRun {
		return j.previewDryRun(ctx, vaults)
	}

	syncer := knowledge.NewConfiguredSyncer(j.store, j.cfg.Knowledge)
	res := sdk.JobResult{}
	var totalIndexed, totalSkipped, totalDeleted, failedVaults int
	var failedMsgs []string
	for _, v := range vaults {
		stats, syncErr := syncer.SyncVault(ctx, v, false)
		if syncErr != nil {
			failedVaults++
			redactedErr := logger.RedactSecrets(syncErr.Error())
			failedMsgs = append(failedMsgs, fmt.Sprintf("%s: %s", v.ID(), redactedErr))
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      "kb_vault_sync:" + v.ID(),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("KB vault %s sync failed", v.ID()),
				Body:     redactedErr,
			})
			continue
		}
		res.Checked += stats.Scanned
		res.Changed += stats.Indexed + stats.Deleted
		totalIndexed += stats.Indexed
		totalSkipped += stats.Skipped
		totalDeleted += stats.Deleted
	}
	res.Summary = fmt.Sprintf(
		"synced %d vault(s): scanned=%d indexed=%d skipped=%d deleted=%d",
		len(vaults), res.Checked, totalIndexed, totalSkipped, totalDeleted,
	)
	if failedVaults > 0 {
		res.Summary = fmt.Sprintf("%s failed=%d", res.Summary, failedVaults)
	}
	if len(vaults) > 0 && failedVaults == len(vaults) {
		return res, fmt.Errorf("all %d knowledge vault(s) failed to sync: %s", failedVaults, strings.Join(failedMsgs, "; "))
	}
	return res, nil
}

func (j *KBVaultSyncJob) previewDryRun(ctx context.Context, vaults []knowledge.VaultProvider) (sdk.JobResult, error) {
	res := sdk.JobResult{}
	for _, v := range vaults {
		existing, err := j.store.ListKBNotes(ctx, v.ID())
		if err != nil {
			return sdk.JobResult{}, err
		}
		existingMap := make(map[string]store.KBNote, len(existing))
		for _, n := range existing {
			existingMap[n.RelPath] = n
		}
		files, err := v.ListFiles(ctx)
		if err != nil {
			return sdk.JobResult{}, err
		}
		seen := make(map[string]struct{}, len(files))
		for _, vf := range files {
			if knowledge.IsCatalogIndexPath(vf.RelPath) {
				continue
			}
			res.Checked++
			seen[vf.RelPath] = struct{}{}
			prev, ok := existingMap[vf.RelPath]
			if !ok || prev.FileModTimeNS != vf.ModTimeNS || (vf.ContentSHA256 != "" && prev.ContentSHA256 != vf.ContentSHA256) {
				res.Changed++
			}
		}
		for relPath := range existingMap {
			if _, ok := seen[relPath]; !ok {
				res.Changed++
			}
		}
	}
	res.Summary = fmt.Sprintf("dry-run: checked %d vault(s), %d file(s), %d pending change(s)", len(vaults), res.Checked, res.Changed)
	return res, nil
}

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
	watermarks *kernel.FollowupWatermarkTracker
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
func (j *RadarAutoResolveJob) SetFollowupWatermarks(w *kernel.FollowupWatermarkTracker) {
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
	EvaluateTaskSLAAlerts(ctx context.Context, now time.Time, sendFn func(context.Context, kernel.SLAThresholdAlert) error) (kernel.SLAEvalResult, error)
}

// TaskSLAReminderJob periodically evaluates open external tasks against configured 8m/30m SLA thresholds
// and delivers deduplicated owner DM reminders.
type TaskSLAReminderJob struct {
	cfg       *config.Config
	evaluator SLAAlertEvaluator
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

// Name returns "task_sla_reminder".
func (j *TaskSLAReminderJob) Name() string { return JobTaskSLAReminder }

// Interval returns the SLA polling period.
func (j *TaskSLAReminderJob) Interval() time.Duration { return j.interval }

// Run checks active external tasks against configured SLA thresholds.
func (j *TaskSLAReminderJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.evaluator == nil {
		return sdk.JobResult{Summary: "sla evaluator not configured"}, nil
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

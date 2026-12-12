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
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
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
	cfg           *config.Config
	store         ReconcilerStore
	trackers      []sdk.Tracker
	channels      []sdk.Channel
	interval      time.Duration
	fetcher       PRFetcher
	forgeFactory  func(config.RepoConfig) (sdk.Forge, error)
	forgeResolver func(string) (sdk.Forge, bool)
	issueForge    sdk.IssueForge
	curator       ResolvedTaskCurator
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

// SetForgeResolver attaches a plugin host resolver so L2/L3 mounted Forges participate in PR reconciliation.
func (j *ForgePRReconcilerJob) SetForgeResolver(fn func(string) (sdk.Forge, bool)) {
	if j == nil {
		return
	}
	j.forgeResolver = fn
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
	if j.forgeResolver != nil {
		if key := strings.ToLower(strings.TrimSpace(repoCfg.Forge)); key != "" {
			if fg, ok := j.forgeResolver(key); ok {
				return fg, nil
			}
		}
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

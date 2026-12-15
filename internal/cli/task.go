package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newTaskCmd() *cobra.Command {
	taskCmd := &cobra.Command{
		Use:   "task",
		Short: "Manage local SQLite source-of-truth tasks and concurrency resource slots",
	}
	taskCmd.AddCommand(
		a.newTaskListCmd(),
		a.newTaskCreateCmd(),
		a.newTaskUpdateCmd(),
		a.newTaskReviewCmd(),
		a.newTaskReviewInspectCmd(),
		a.newTaskSlotAcquireCmd(),
		a.newTaskSlotReleaseCmd(),
	)
	return taskCmd
}

func (a *app) newTaskListCmd() *cobra.Command {
	var listLimit int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List tracked workspace tasks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListTasks(ctx, listLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"tasks": items,
			})
		},
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum number of tasks to return")
	return listCmd
}

func (a *app) newTaskCreateCmd() *cobra.Command {
	var (
		title            string
		agent            string
		status           string
		createRepo       string
		createSourceRef  string
		createExternalID string
		createWorktree   string
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new task using the workspace's configured task_id_prefix",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			validatedStatus, statusErr := validateTaskStatus(status)
			if statusErr != nil {
				return statusErr
			}
			if validatedStatus == "" {
				validatedStatus = store.TaskStatusOpen
			}
			resolvedRepo, repoErr := resolveValidatedRepoName(deps, createRepo)
			if repoErr != nil {
				return repoErr
			}
			if agent == "" {
				agent = deps.cfg.Roles.Default
			}
			task, err := deps.store.CreateTask(ctx, title, agent, validatedStatus, "cli", strings.TrimSpace(createExternalID), logger.RequestIDFromContext(ctx))
			if err != nil {
				return err
			}
			if resolvedRepo != "" || strings.TrimSpace(createSourceRef) != "" || strings.TrimSpace(createWorktree) != "" {
				updated, updErr := deps.store.UpdateTask(ctx, task.ID, store.TaskPatch{
					Repo:      resolvedRepo,
					SourceRef: strings.TrimSpace(createSourceRef),
					Worktree:  strings.TrimSpace(createWorktree),
				})
				if updErr != nil {
					return updErr
				}
				task = updated
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     "cli",
				Action:    "task.create",
				Target:    task.ID,
				Status:    "ok",
				Summary:   task.Title,
			})
			return response.OK(ctx, map[string]any{"task": task})
		},
	}
	createCmd.Flags().StringVar(&title, "title", "", "Task title")
	createCmd.Flags().StringVar(&agent, "agent", "", "Target agent (defaults to roles.default)")
	createCmd.Flags().StringVar(&status, "status", "open", "Initial task status")
	createCmd.Flags().StringVar(&createRepo, "repo", "", "Optional target repository key or short alias")
	createCmd.Flags().StringVar(&createSourceRef, "source-ref", "", "Optional external tracker record ID (e.g. Feishu Base record_id)")
	createCmd.Flags().StringVar(&createExternalID, "external-id", "", "Optional external execution/issue ID")
	createCmd.Flags().StringVar(&createWorktree, "worktree", "", "Optional Git worktree path")
	_ = createCmd.MarkFlagRequired("title")
	return createCmd
}

func (a *app) newTaskUpdateCmd() *cobra.Command {
	var (
		updID          string
		updStatus      string
		updRepo        string
		updPRNumber    int
		updPRURL       string
		updWorktree    string
		updSourceRef   string
		updExternalID  string
		updHead        string
		updProgress    string
		updSyncTracker bool
	)
	updateCmd := &cobra.Command{
		Use:   "update [task_id]",
		Short: "Update status, repository, PR, worktree, or external reference metadata on an existing task",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			taskID, err := resolveTaskUpdateID(args, updID)
			if err != nil {
				return err
			}
			if updPRNumber < 0 {
				return errcode.ErrParamInvalid.WithMsg("pr-number must be >= 0")
			}

			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			validatedStatus, statusErr := validateTaskStatus(updStatus)
			if statusErr != nil {
				return statusErr
			}
			resolvedRepo, repoErr := resolveValidatedRepoName(deps, updRepo)
			if repoErr != nil {
				return repoErr
			}
			patch := store.TaskPatch{
				Status:     validatedStatus,
				Repo:       resolvedRepo,
				PRNumber:   updPRNumber,
				PRURL:      strings.TrimSpace(updPRURL),
				Worktree:   strings.TrimSpace(updWorktree),
				SourceRef:  strings.TrimSpace(updSourceRef),
				ExternalID: strings.TrimSpace(updExternalID),
			}
			if patch.Status == "" && patch.Repo == "" && patch.PRNumber == 0 && patch.PRURL == "" &&
				patch.Worktree == "" && patch.SourceRef == "" && patch.ExternalID == "" {
				return errcode.ErrParamInvalid.WithMsg("at least one field (--status, --repo, --pr-number, --pr-url, --worktree, --source-ref, --external-id) must be provided")
			}

			prevTask, err := deps.store.GetTask(ctx, taskID)
			if err != nil {
				return err
			}
			wasTerminal := prevTask.Status == store.TaskStatusClosed || prevTask.Status == store.TaskStatusMerged

			task, err := deps.store.UpdateTask(ctx, taskID, patch)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     "cli",
				Action:    "task.update",
				Target:    task.ID,
				Status:    "ok",
				Summary:   fmt.Sprintf("status=%s repo=%s pr=#%d", task.Status, task.Repo, task.PRNumber),
			})

			out := map[string]any{
				"task":         task,
				"task_updated": true,
			}
			maybeAutoCurateClosedTask(ctx, deps, wasTerminal, task, updProgress, out)
			if updSyncTracker {
				syncResults, syncErr := syncTaskTrackers(ctx, deps, task, strings.TrimSpace(updHead), strings.TrimSpace(updProgress))
				out["tracker_sync"] = syncResults
				if syncErr != nil {
					hint := fmt.Sprintf("task %s was updated locally, but tracker sync failed; retry with 'xtwin task update %s --status %s --sync-tracker'", task.ID, task.ID, task.Status)
					return emitPartialFailure(ctx, out, hint, syncErr)
				}
			}
			return response.OK(ctx, out)
		},
	}
	updateCmd.Flags().StringVar(&updID, "id", "", "Task ID to update (optional when passed as positional argument)")
	updateCmd.Flags().StringVar(&updStatus, "status", "", "Updated canonical task status (open|pending_approval|in_progress|pr_open|merged|closed|cancelled)")
	updateCmd.Flags().StringVar(&updRepo, "repo", "", "Repository key or short alias from config.yaml")
	updateCmd.Flags().IntVar(&updPRNumber, "pr-number", 0, "Associated Pull Request / Merge Request number")
	updateCmd.Flags().StringVar(&updPRURL, "pr-url", "", "Associated Pull Request / Merge Request URL")
	updateCmd.Flags().StringVar(&updWorktree, "worktree", "", "Git worktree path used for this task")
	updateCmd.Flags().StringVar(&updSourceRef, "source-ref", "", "External tracker record ID (e.g. Feishu Base record_id)")
	updateCmd.Flags().StringVar(&updExternalID, "external-id", "", "External execution/issue ID (e.g. Multica issue UUID)")
	updateCmd.Flags().StringVar(&updHead, "head", "", "Optional Git branch name forwarded when --sync-tracker is set")
	updateCmd.Flags().StringVar(&updProgress, "progress", "", "Optional progress note forwarded when --sync-tracker is set")
	updateCmd.Flags().BoolVar(&updSyncTracker, "sync-tracker", false, "Sync updated task state to mounted trackers (e.g. feishu_base)")
	return updateCmd
}

func (a *app) newTaskSlotAcquireCmd() *cobra.Command {
	var (
		slotResource string
		slotHolder   string
		slotAgent    string
		slotStage    string
	)
	acqCmd := &cobra.Command{
		Use:   "slot-acquire",
		Short: "Acquire an exclusive concurrency lock for a resource",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if err := deps.store.AcquireSlot(ctx, slotResource, slotHolder, slotAgent, slotStage); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"resource": slotResource,
				"holder":   slotHolder,
				"locked":   true,
			})
		},
	}
	acqCmd.Flags().StringVar(&slotResource, "resource", "", "Resource identifier (e.g. repo name)")
	acqCmd.Flags().StringVar(&slotHolder, "holder", "", "Lock holder task/subtask ID")
	acqCmd.Flags().StringVar(&slotAgent, "agent", "", "Agent acquiring the lock")
	acqCmd.Flags().StringVar(&slotStage, "stage", "work", "Execution stage label")
	_ = acqCmd.MarkFlagRequired("resource")
	_ = acqCmd.MarkFlagRequired("holder")
	return acqCmd
}

func (a *app) newTaskSlotReleaseCmd() *cobra.Command {
	var (
		relResource string
		relHolder   string
	)
	relCmd := &cobra.Command{
		Use:   "slot-release",
		Short: "Release a resource concurrency lock held by holder",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if err := deps.store.ReleaseSlot(ctx, relResource, relHolder); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"resource": relResource,
				"holder":   relHolder,
				"locked":   false,
			})
		},
	}
	relCmd.Flags().StringVar(&relResource, "resource", "", "Resource identifier")
	relCmd.Flags().StringVar(&relHolder, "holder", "", "Lock holder task/subtask ID")
	_ = relCmd.MarkFlagRequired("resource")
	_ = relCmd.MarkFlagRequired("holder")
	return relCmd
}

func (a *app) newTaskReviewCmd() *cobra.Command {
	var (
		revTaskID    string
		revToAgent   string
		revReviewer  string
		revCommitSHA string
		revVerdict   string
		revSummary   string
		revIdemKey   string
	)
	reviewCmd := &cobra.Command{
		Use:   "review",
		Short: "Record a three-state independent review verdict (APPROVE | REQUEST_CHANGES | BLOCKED) via Outbox",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			idemKey := strings.TrimSpace(revIdemKey)
			if idemKey == "" {
				idemKey = fmt.Sprintf("review:%s:%s:%s:%s", strings.TrimSpace(revTaskID), strings.TrimSpace(revReviewer), strings.TrimSpace(revCommitSHA), strings.ToUpper(strings.TrimSpace(revVerdict)))
			}
			outbox := execrt.NewEffectRunner(deps.store)
			outcome, effOut, err := execrt.RecordReviewVerdictWithOutbox(ctx, outbox, deps.store, idemKey, store.TaskHandoffRequest{
				TaskID:     strings.TrimSpace(revTaskID),
				ToAgent:    strings.TrimSpace(revToAgent),
				ActorAgent: strings.TrimSpace(revReviewer),
				CommitSHA:  strings.TrimSpace(revCommitSHA),
				Verdict:    strings.TrimSpace(revVerdict),
				Summary:    strings.TrimSpace(revSummary),
				MaxHops:    deps.cfg.Gate.EffectiveMaxHandoffHops(),
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"outcome": outcome,
				"effect":  effOut.Effect,
				"cached":  effOut.Cached,
			})
		},
	}
	reviewCmd.Flags().StringVar(&revTaskID, "task-id", "", "Task ID under independent review")
	reviewCmd.Flags().StringVar(&revToAgent, "to-agent", "", "Next agent to hand off to after review")
	reviewCmd.Flags().StringVar(&revReviewer, "reviewer", "", "Distinct reviewer agent ID recording the verdict")
	reviewCmd.Flags().StringVar(&revCommitSHA, "commit-sha", "", "Reviewed HEAD commit SHA")
	reviewCmd.Flags().StringVar(&revVerdict, "verdict", "", "Three-state verdict: APPROVE | REQUEST_CHANGES | BLOCKED")
	reviewCmd.Flags().StringVar(&revSummary, "summary", "", "Review summary notes")
	reviewCmd.Flags().StringVar(&revIdemKey, "idempotency-key", "", "Optional explicit Outbox idempotency key")
	_ = reviewCmd.MarkFlagRequired("task-id")
	_ = reviewCmd.MarkFlagRequired("to-agent")
	_ = reviewCmd.MarkFlagRequired("reviewer")
	_ = reviewCmd.MarkFlagRequired("commit-sha")
	_ = reviewCmd.MarkFlagRequired("verdict")
	return reviewCmd
}

func (a *app) newTaskReviewInspectCmd() *cobra.Command {
	var (
		inspRepo     string
		inspPath     string
		inspBase     string
		inspHead     string
		inspMaxBytes int
	)
	reviewInspectCmd := &cobra.Command{
		Use:   "review-inspect",
		Short: "Inspect a bare/normal Git diff range without checkout and classify review risk tier",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			targetPath := strings.TrimSpace(inspPath)
			if targetPath == "" && strings.TrimSpace(inspRepo) != "" {
				_, repoCfg, ok := deps.cfg.ResolveRepo(inspRepo)
				if !ok {
					return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", inspRepo))
				}
				targetPath = strings.TrimSpace(repoCfg.Path)
			}
			review, err := execrt.InspectBareGitDiffReview(ctx, targetPath, inspBase, inspHead, inspMaxBytes)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"review": review})
		},
	}
	reviewInspectCmd.Flags().StringVar(&inspRepo, "repo", "", "Configured workspace repo key or short alias")
	reviewInspectCmd.Flags().StringVar(&inspPath, "path", "", "Explicit local or bare repository path")
	reviewInspectCmd.Flags().StringVar(&inspBase, "base", "", "Base Git ref or SHA")
	reviewInspectCmd.Flags().StringVar(&inspHead, "head", "HEAD", "Head Git ref or SHA")
	reviewInspectCmd.Flags().IntVar(&inspMaxBytes, "max-bytes", 0, "Optional maximum diff patch bytes")
	_ = reviewInspectCmd.MarkFlagRequired("base")
	return reviewInspectCmd
}

func resolveTaskUpdateID(args []string, updID string) (string, error) {
	taskID := strings.TrimSpace(updID)
	if len(args) == 1 {
		argID := strings.TrimSpace(args[0])
		if taskID != "" && !strings.EqualFold(taskID, argID) {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("conflicting task IDs: arg=%q --id=%q", argID, taskID))
		}
		taskID = argID
	}
	if taskID == "" {
		return "", errcode.ErrParamMissing.WithMsg("task id is required (pass positional <task_id> or --id)")
	}
	return taskID, nil
}

func maybeAutoCurateClosedTask(
	ctx context.Context,
	deps *runtimeDeps,
	wasTerminal bool,
	task store.Task,
	progress string,
	out map[string]any,
) {
	if wasTerminal || (task.Status != store.TaskStatusClosed && task.Status != store.TaskStatusMerged) {
		return
	}
	if deps.cfg == nil || !deps.cfg.Knowledge.Enabled || !deps.cfg.Knowledge.AutoCurateOnClose {
		return
	}
	vaults, err := resolveRuntimeKBVaults(deps)
	if err != nil || len(vaults) == 0 {
		return
	}
	syncer := knowledge.NewConfiguredSyncer(deps.store, deps.cfg.Knowledge)
	searcher := knowledge.NewConfiguredSearcher(deps.store, deps.cfg.Knowledge, vaults...)
	gov := knowledge.NewGovernor(deps.cfg.Knowledge, deps.store, searcher, syncer, vaults...)
	gov.SetPluginsDir(deps.cfg.Workspace.PluginsDir)
	if curated, curErr := gov.CurateFromResolvedTask(ctx, task, strings.TrimSpace(progress)); curErr == nil {
		out["curated_draft"] = curated
	}
}

func validateTaskStatus(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	switch s {
	case store.TaskStatusOpen,
		store.TaskStatusPending,
		store.TaskStatusInProgress,
		store.TaskStatusPROpen,
		store.TaskStatusMerged,
		store.TaskStatusClosed,
		store.TaskStatusCancelled:
		return s, nil
	case "canceled":
		return store.TaskStatusCancelled, nil
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf(
			"unsupported task status %q (expected open|pending_approval|in_progress|pr_open|merged|closed|cancelled)",
			s,
		))
	}
}

func resolveValidatedRepoName(deps *runtimeDeps, rawRepo string) (string, error) {
	trimmed := strings.TrimSpace(rawRepo)
	if trimmed == "" {
		return "", nil
	}
	if deps != nil && deps.cfg != nil && len(deps.cfg.Repos) > 0 {
		if canonical, _, ok := deps.cfg.ResolveRepo(trimmed); ok {
			return canonical, nil
		}
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", rawRepo))
	}
	return trimmed, nil
}

func emitPartialFailure(ctx context.Context, out map[string]any, hint string, cause error) error {
	code := errcode.ErrInternal.Code
	category := errcode.ErrInternal.Category
	msg := errcode.ErrInternal.Msg
	exitCode := 1
	if cause != nil {
		msg = logger.RedactSecrets(cause.Error())
		var ec *errcode.ErrCode
		if errors.As(cause, &ec) && ec != nil {
			code = ec.Code
			if ec.Category != "" {
				category = ec.Category
			}
			if ec.Msg != "" {
				msg = logger.RedactSecrets(ec.Msg)
			}
			exitCode = ec.EffectiveExitCode()
		}
	}
	out["ok"] = false
	out["code"] = code
	out["category"] = category
	out["error"] = msg
	if strings.TrimSpace(hint) != "" {
		out["action_hint"] = hint
	}
	_ = response.JSON(ctx, out)
	return &ExitError{
		Code:    exitCode,
		Printed: true,
		Err:     cause,
	}
}

func syncTaskTrackers(ctx context.Context, deps *runtimeDeps, task store.Task, head, progress string) ([]map[string]any, error) {
	if deps == nil || deps.host == nil {
		return nil, nil
	}
	trackers := deps.host.Trackers()
	if len(trackers) == 0 {
		return nil, nil
	}
	fields := make(map[string]any, 6)
	if task.Repo != "" {
		fields["repo"] = task.Repo
	}
	if task.PRNumber > 0 {
		fields["pr_number"] = task.PRNumber
	}
	if task.PRURL != "" {
		fields["pr_url"] = task.PRURL
	}
	if head != "" {
		fields["head"] = head
	}
	if progress != "" {
		fields["progress"] = progress
	}
	if task.SourceRef != "" {
		fields["record_id"] = task.SourceRef
		fields["source_ref"] = task.SourceRef
	}
	if task.ExternalID != "" {
		fields[sdk.MetaKeyExternalID] = task.ExternalID
	}

	results := make([]map[string]any, 0, len(trackers))
	var firstErr error
	for _, tr := range trackers {
		err := tr.SyncTask(ctx, task.ID, task.Status, fields)
		entry := map[string]any{
			"tracker": tr.Name(),
			"synced":  err == nil,
		}
		if err != nil {
			entry["error"] = logger.RedactSecrets(err.Error())
			if firstErr == nil {
				firstErr = err
			}
		}
		results = append(results, entry)
	}
	return results, firstErr
}

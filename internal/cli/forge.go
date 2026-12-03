package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newForgeCmd() *cobra.Command {
	forgeCmd := &cobra.Command{
		Use:   "forge",
		Short: "Unified Git Forge CLI across GitHub, GitCode, and GitLab repositories",
	}

	prCmd := &cobra.Command{
		Use:   "pr",
		Short: "List, inspect, or create pull requests on configured repositories",
	}

	var (
		listRepo  string
		listState string
		listLimit int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List pull requests for a configured workspace repo",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			name, repoCfg, ok := deps.cfg.ResolveRepo(listRepo)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", listRepo))
			}
			fg, err := forge.ForRepo(repoCfg)
			if err != nil {
				return err
			}
			prs, err := fg.ListPRs(ctx, repoCfg.Owner, repoCfg.Repo, listState, listLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":  name,
				"forge": fg.Name(),
				"count": len(prs),
				"prs":   prs,
			})
		},
	}
	listCmd.Flags().StringVar(&listRepo, "repo", "", "Repository key or short alias from config.yaml")
	listCmd.Flags().StringVar(&listState, "state", "open", "PR state: open | closed | all")
	listCmd.Flags().IntVar(&listLimit, "limit", 20, "Maximum number of PRs")
	_ = listCmd.MarkFlagRequired("repo")

	var (
		createRepo        string
		createHead        string
		createBase        string
		createTitle       string
		createBody        string
		createDraft       bool
		createTaskID      string
		createHeadSHA     string
		createWorktree    string
		createSourceRef   string
		createSyncTracker bool
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a pull request on the repo's configured Forge",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			name, repoCfg, ok := deps.cfg.ResolveRepo(createRepo)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", createRepo))
			}
			taskID := strings.TrimSpace(createTaskID)
			if taskID == "" && (createSyncTracker || strings.TrimSpace(createWorktree) != "" || strings.TrimSpace(createSourceRef) != "") {
				return errcode.ErrParamInvalid.WithMsg("--worktree, --source-ref, and --sync-tracker require --task-id")
			}
			if repoCfg.RequireDistinctReviewer && !createDraft && taskID == "" {
				return errcode.ErrGateBlocked.
					WithMsg(fmt.Sprintf("repo %q sets require_distinct_reviewer=true; --task-id is required for non-draft PRs", name)).
					WithHint("pass --task-id <id> with a distinct reviewer handoff or pass --draft")
			}
			if taskID != "" {
				// Pre-validate task existence (and optional distinct-reviewer gate) before mutating remote Forge state.
				existingTask, getErr := deps.store.GetTask(ctx, taskID)
				if getErr != nil {
					return getErr
				}
				if repoCfg.RequireDistinctReviewer && !createDraft {
					headSHA := strings.TrimSpace(createHeadSHA)
					if headSHA == "" {
						for _, dir := range []string{strings.TrimSpace(createWorktree), strings.TrimSpace(existingTask.Worktree), strings.TrimSpace(repoCfg.Path)} {
							if dir == "" {
								continue
							}
							revCmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD") // #nosec G204 -- configured repo/worktree dir
							revCmd.Env = gitutil.CleanGitEnv(os.Environ())
							if outBytes, revErr := revCmd.Output(); revErr == nil {
								headSHA = strings.TrimSpace(string(outBytes))
								break
							}
						}
					}
					if revGateErr := kernel.VerifyTaskReviewGate(existingTask, headSHA); revGateErr != nil {
						return revGateErr
					}
				}
			}
			base := strings.TrimSpace(createBase)
			if base == "" {
				base = repoCfg.DefaultBranch
			}
			fg, err := forge.ForRepo(repoCfg)
			if err != nil {
				return err
			}
			pr, err := fg.CreatePR(ctx, sdk.CreatePRRequest{
				Owner: repoCfg.Owner,
				Repo:  repoCfg.Repo,
				Head:  createHead,
				Base:  base,
				Title: createTitle,
				Body:  createBody,
				Draft: createDraft,
			})
			if err != nil {
				return err
			}

			out := map[string]any{
				"repo":  name,
				"forge": fg.Name(),
				"pr":    pr,
			}
			if taskID != "" {
				updatedTask, updErr := deps.store.UpdateTask(ctx, taskID, store.TaskPatch{
					Status:    store.TaskStatusPROpen,
					Repo:      name,
					PRNumber:  pr.Number,
					PRURL:     pr.HTMLURL,
					Worktree:  strings.TrimSpace(createWorktree),
					SourceRef: strings.TrimSpace(createSourceRef),
				})
				if updErr != nil {
					out["task_updated"] = false
					hint := fmt.Sprintf("PR #%d was created (%s), but updating local task %s failed; bind it manually via 'xtwin task update %s --status pr_open --repo %s --pr-number %d --pr-url %s'", pr.Number, pr.HTMLURL, taskID, taskID, name, pr.Number, pr.HTMLURL)
					return emitPartialFailure(ctx, out, hint, updErr)
				}
				_ = deps.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     "cli",
					Action:    "forge.pr_create",
					Target:    updatedTask.ID,
					Status:    "ok",
					Summary:   fmt.Sprintf("opened %s PR #%d (%s)", name, pr.Number, pr.HTMLURL),
				})
				out["task"] = updatedTask
				out["task_updated"] = true
				if createSyncTracker {
					headRef := strings.TrimSpace(pr.Head)
					if headRef == "" {
						headRef = strings.TrimSpace(createHead)
					}
					progress := fmt.Sprintf("PR #%d opened (%s)", pr.Number, pr.HTMLURL)
					syncResults, syncErr := syncTaskTrackers(ctx, deps, updatedTask, headRef, progress)
					out["tracker_sync"] = syncResults
					if syncErr != nil {
						hint := fmt.Sprintf("PR #%d was created (%s) and task %s updated to pr_open, but tracker sync failed; do NOT recreate the PR — retry tracker sync with 'xtwin task update %s --status pr_open --sync-tracker'", pr.Number, pr.HTMLURL, updatedTask.ID, updatedTask.ID)
						return emitPartialFailure(ctx, out, hint, syncErr)
					}
				}
			}
			return response.OK(ctx, out)
		},
	}
	createCmd.Flags().StringVar(&createRepo, "repo", "", "Repository key or short alias")
	createCmd.Flags().StringVar(&createHead, "head", "", "Source branch name")
	createCmd.Flags().StringVar(&createBase, "base", "", "Target base branch (defaults to repo default_branch)")
	createCmd.Flags().StringVar(&createTitle, "title", "", "Pull Request title")
	createCmd.Flags().StringVar(&createBody, "body", "", "Pull Request body")
	createCmd.Flags().BoolVar(&createDraft, "draft", false, "Open as draft PR")
	createCmd.Flags().StringVar(&createTaskID, "task-id", "", "Optional local task ID to automatically bind as pr_open with repo/PR metadata")
	createCmd.Flags().StringVar(&createHeadSHA, "head-sha", "", "Optional explicit HEAD commit SHA for require_distinct_reviewer verification")
	createCmd.Flags().StringVar(&createWorktree, "worktree", "", "Optional Git worktree path to record on --task-id")
	createCmd.Flags().StringVar(&createSourceRef, "source-ref", "", "Optional external tracker record ID to record on --task-id")
	createCmd.Flags().BoolVar(&createSyncTracker, "sync-tracker", false, "Sync bound --task-id to mounted trackers after PR creation")
	_ = createCmd.MarkFlagRequired("repo")
	_ = createCmd.MarkFlagRequired("head")
	_ = createCmd.MarkFlagRequired("title")

	var (
		chkRepo   string
		chkBranch string
	)
	checkCmd := &cobra.Command{
		Use:   "check-branch",
		Short: "Validate a branch name against the repo's configured prefix & issue conventions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			name, repoCfg, ok := deps.cfg.ResolveRepo(chkRepo)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", chkRepo))
			}
			if err := forge.ValidateBranchName(chkBranch, repoCfg.BranchPrefix, repoCfg.IssuePrefix); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":   name,
				"branch": chkBranch,
				"valid":  true,
			})
		},
	}
	checkCmd.Flags().StringVar(&chkRepo, "repo", "", "Repository key or short alias")
	checkCmd.Flags().StringVar(&chkBranch, "branch", "", "Branch name to validate")
	_ = checkCmd.MarkFlagRequired("repo")
	_ = checkCmd.MarkFlagRequired("branch")

	prCmd.AddCommand(listCmd, createCmd)
	forgeCmd.AddCommand(prCmd, checkCmd)
	return forgeCmd
}

package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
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
	forgeCmd.AddCommand(
		a.newForgePRCmd(),
		a.newForgeIssueCmd(),
		a.newForgeCheckBranchCmd(),
		a.newForgeDiffCmd(),
	)
	return forgeCmd
}

func (a *app) newForgePRCmd() *cobra.Command {
	prCmd := &cobra.Command{
		Use:   "pr",
		Short: "List, inspect, or create pull requests on configured repositories",
	}
	prCmd.AddCommand(
		a.newForgePRListCmd(),
		a.newForgePRCreateCmd(),
		a.newForgePRInspectCmd(),
	)
	return prCmd
}

func (a *app) newForgePRListCmd() *cobra.Command {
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
			fg, err := resolveRepoForge(deps, repoCfg)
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
	return listCmd
}

func (a *app) newForgePRCreateCmd() *cobra.Command {
	var (
		createRepo        string
		createHead        string
		createBase        string
		createContext     string
		createTitle       string
		createBody        string
		createLinkedIssue string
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
			if err := validateForgePRCreateTask(ctx, deps, name, repoCfg, taskID, createWorktree, createHeadSHA); err != nil {
				return err
			}
			baseRes, baseErr := forge.ResolveBaseBranch(repoCfg, createBase, createContext, nil)
			if baseErr != nil {
				return baseErr
			}
			body := appendLinkedIssueRefs(createBody, createLinkedIssue, repoCfg.Owner, repoCfg.Repo)
			fg, err := resolveRepoForge(deps, repoCfg)
			if err != nil {
				return err
			}
			createRes, err := createOrReuseForgePR(ctx, fg, sdk.CreatePRRequest{
				Owner: repoCfg.Owner,
				Repo:  repoCfg.Repo,
				Head:  createHead,
				Base:  baseRes.Base,
				Title: createTitle,
				Body:  body,
				Draft: createDraft,
			})
			if err != nil {
				return err
			}
			pr := createRes.PR
			out := map[string]any{
				"repo":                name,
				"forge":               fg.Name(),
				"base":                baseRes.Base,
				"base_reason":         baseRes.Reason,
				"status":              createRes.Status,
				"reused":              createRes.Reused,
				"credentials_missing": createRes.CredentialsMissing,
				"pr":                  pr,
			}
			if createRes.PrefilledURL != "" {
				out["prefilled_url"] = createRes.PrefilledURL
			}
			if taskID != "" && !createRes.CredentialsMissing {
				if bindErr := bindForgePRTask(ctx, deps, out, name, pr, taskID, createWorktree, createSourceRef, createHead, createSyncTracker); bindErr != nil {
					return bindErr
				}
			}
			return response.OK(ctx, out)
		},
	}
	createCmd.Flags().StringVar(&createRepo, "repo", "", "Repository key or short alias")
	createCmd.Flags().StringVar(&createHead, "head", "", "Source branch name")
	createCmd.Flags().StringVar(&createBase, "base", "", "Target base branch (validated against repo allowed_bases)")
	createCmd.Flags().StringVar(&createContext, "context", "", "Optional thread/env context used for repo context_rules base branch resolution")
	createCmd.Flags().StringVar(&createTitle, "title", "", "Pull Request title")
	createCmd.Flags().StringVar(&createBody, "body", "", "Pull Request body")
	createCmd.Flags().StringVar(&createLinkedIssue, "linked-issue", "", "Optional linked Forge issue ref (e.g. group/proj#123 or URL) injected as 'Refs <proj>#<iid>'")
	createCmd.Flags().BoolVar(&createDraft, "draft", false, "Open as draft PR")
	createCmd.Flags().StringVar(&createTaskID, "task-id", "", "Optional local task ID to automatically bind as pr_open with repo/PR metadata")
	createCmd.Flags().StringVar(&createHeadSHA, "head-sha", "", "Optional explicit HEAD commit SHA for require_distinct_reviewer verification")
	createCmd.Flags().StringVar(&createWorktree, "worktree", "", "Optional Git worktree path to record on --task-id")
	createCmd.Flags().StringVar(&createSourceRef, "source-ref", "", "Optional external tracker record ID to record on --task-id")
	createCmd.Flags().BoolVar(&createSyncTracker, "sync-tracker", false, "Sync bound --task-id to mounted trackers after PR creation")
	_ = createCmd.MarkFlagRequired("repo")
	_ = createCmd.MarkFlagRequired("head")
	_ = createCmd.MarkFlagRequired("title")
	return createCmd
}

func (a *app) newForgeCheckBranchCmd() *cobra.Command {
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
	return checkCmd
}

func (a *app) newForgePRInspectCmd() *cobra.Command {
	var (
		inspPRRepo string
		inspPRURL  string
	)
	inspectPRCmd := &cobra.Command{
		Use:   "inspect",
		Short: "Inspect an external PR/MR URL after enforcing same-origin credential validation",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			name, repoCfg, ok := deps.cfg.ResolveRepo(inspPRRepo)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", inspPRRepo))
			}
			fg, err := resolveRepoForge(deps, repoCfg)
			if err != nil {
				return err
			}
			byURL, ok := fg.(interface {
				GetPRByURL(context.Context, string) (sdk.PRSummary, error)
			})
			if !ok {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("forge %q does not support URL inspection", fg.Name()))
			}
			pr, err := byURL.GetPRByURL(ctx, inspPRURL)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":  name,
				"forge": fg.Name(),
				"pr":    pr,
			})
		},
	}
	inspectPRCmd.Flags().StringVar(&inspPRRepo, "repo", "", "Repository key or short alias from config.yaml")
	inspectPRCmd.Flags().StringVar(&inspPRURL, "url", "", "External PR/MR URL to validate same-origin and inspect")
	_ = inspectPRCmd.MarkFlagRequired("repo")
	_ = inspectPRCmd.MarkFlagRequired("url")
	return inspectPRCmd
}

func validateForgePRCreateTask(
	ctx context.Context,
	deps *runtimeDeps,
	repoName string,
	repoCfg config.RepoConfig,
	taskID, worktree, headSHA string,
) error {
	if repoCfg.RequireDistinctReviewer && taskID == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("repo %q sets require_distinct_reviewer=true; --task-id is required before creating PR/Draft MR", repoName)).
			WithHint("pass --task-id <id> with a distinct reviewer APPROVE handoff")
	}
	if taskID == "" {
		return nil
	}
	// Pre-validate task existence (and optional distinct-reviewer gate) before mutating remote Forge state.
	existingTask, err := deps.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if !repoCfg.RequireDistinctReviewer {
		return nil
	}
	sha := strings.TrimSpace(headSHA)
	if sha == "" {
		for _, dir := range []string{strings.TrimSpace(worktree), strings.TrimSpace(existingTask.Worktree), strings.TrimSpace(repoCfg.Path)} {
			if dir == "" {
				continue
			}
			revCmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD") // #nosec G204 -- configured repo/worktree dir
			revCmd.Env = gitutil.CleanGitEnv(os.Environ())
			if outBytes, revErr := revCmd.Output(); revErr == nil {
				sha = strings.TrimSpace(string(outBytes))
				break
			}
		}
	}
	return execrt.VerifyTaskReviewGate(existingTask, sha)
}

func appendLinkedIssueRefs(body, rawIssue, owner, repo string) string {
	trimmed := strings.TrimSpace(rawIssue)
	if trimmed == "" {
		return body
	}
	refs := forge.ParseLinkedIssueRefs(trimmed, owner, repo)
	for _, ref := range refs {
		marker := ref.CrossRepoRef()
		if !strings.Contains(body, marker) {
			if strings.TrimSpace(body) != "" {
				body += "\n\n"
			}
			body += marker
		}
	}
	return body
}

func createOrReuseForgePR(ctx context.Context, fg sdk.Forge, prReq sdk.CreatePRRequest) (sdk.PRCreateResult, error) {
	if reusable, ok := fg.(interface {
		CreateOrReusePR(context.Context, sdk.CreatePRRequest) (sdk.PRCreateResult, error)
	}); ok {
		return reusable.CreateOrReusePR(ctx, prReq)
	}
	created, err := fg.CreatePR(ctx, prReq)
	if err != nil {
		return sdk.PRCreateResult{}, err
	}
	return sdk.PRCreateResult{PR: created, Status: "created"}, nil
}

func bindForgePRTask(
	ctx context.Context,
	deps *runtimeDeps,
	out map[string]any,
	repoName string,
	pr sdk.PRSummary,
	taskID, worktree, sourceRef, head string,
	syncTracker bool,
) error {
	updatedTask, updErr := deps.store.UpdateTask(ctx, taskID, store.TaskPatch{
		Status:    store.TaskStatusPROpen,
		Repo:      repoName,
		PRNumber:  pr.Number,
		PRURL:     pr.HTMLURL,
		Worktree:  strings.TrimSpace(worktree),
		SourceRef: strings.TrimSpace(sourceRef),
	})
	if updErr != nil {
		out["task_updated"] = false
		hint := fmt.Sprintf("PR #%d was created (%s), but updating local task %s failed; bind it manually via 'xtwin task update %s --status pr_open --repo %s --pr-number %d --pr-url %s'", pr.Number, pr.HTMLURL, taskID, taskID, repoName, pr.Number, pr.HTMLURL)
		return emitPartialFailure(ctx, out, hint, updErr)
	}
	_ = deps.store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "cli",
		Action:    "forge.pr_create",
		Target:    updatedTask.ID,
		Status:    "ok",
		Summary:   fmt.Sprintf("opened %s PR #%d (%s)", repoName, pr.Number, pr.HTMLURL),
	})
	out["task"] = updatedTask
	out["task_updated"] = true
	if syncTracker {
		headRef := strings.TrimSpace(pr.Head)
		if headRef == "" {
			headRef = strings.TrimSpace(head)
		}
		progress := fmt.Sprintf("PR #%d opened (%s)", pr.Number, pr.HTMLURL)
		syncResults, syncErr := syncTaskTrackers(ctx, deps, updatedTask, headRef, progress)
		out["tracker_sync"] = syncResults
		if syncErr != nil {
			hint := fmt.Sprintf("PR #%d was created (%s) and task %s updated to pr_open, but tracker sync failed; do NOT recreate the PR — retry tracker sync with 'xtwin task update %s --status pr_open --sync-tracker'", pr.Number, pr.HTMLURL, updatedTask.ID, updatedTask.ID)
			return emitPartialFailure(ctx, out, hint, syncErr)
		}
	}
	return nil
}

func resolveRepoForge(deps *runtimeDeps, repoCfg config.RepoConfig) (sdk.Forge, error) {
	if deps != nil && deps.host != nil {
		if key := strings.ToLower(strings.TrimSpace(repoCfg.Forge)); key != "" {
			if fg, ok := deps.host.ResolveForge(key); ok {
				return fg, nil
			}
		}
	}
	return forge.ForRepo(repoCfg)
}

func (a *app) newForgeIssueCmd() *cobra.Command {
	issueCmd := &cobra.Command{
		Use:   "issue",
		Short: "Create, list, inspect, comment, link, or close Forge issues",
	}
	issueCmd.AddCommand(
		a.newForgeIssueCreateCmd(),
		a.newForgeIssueListCmd(),
		a.newForgeIssueGetCmd(),
		a.newForgeIssueCommentCmd(),
		a.newForgeIssueLinkCmd(),
		a.newForgeIssueCloseCmd(),
	)
	return issueCmd
}

func resolveIssueTrackerForge(deps *runtimeDeps, repoCfg config.RepoConfig) (sdk.IssueTrackerForge, error) {
	fg, err := resolveRepoForge(deps, repoCfg)
	if err != nil {
		return nil, err
	}
	it, ok := fg.(sdk.IssueTrackerForge)
	if !ok {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("forge %q does not implement IssueTrackerForge", fg.Name()))
	}
	return it, nil
}

func (a *app) newForgeIssueCreateCmd() *cobra.Command {
	var (
		repoName string
		title    string
		body     string
		labels   []string
		idemKey  string
		taskID   string
		dryRun   bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Idempotently create or reuse a Forge issue and record local issue link",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			trimmedIdem := strings.TrimSpace(idemKey)
			req := sdk.CreateIssueRequest{
				Owner:          repoCfg.Owner,
				Repo:           repoCfg.Repo,
				Title:          strings.TrimSpace(title),
				Description:    strings.TrimSpace(body),
				Labels:         labels,
				IdempotencyKey: trimmedIdem,
			}
			if dryRun {
				return response.OK(ctx, map[string]any{
					"dry_run": true,
					"repo":    canonRepo,
					"request": req,
				})
			}

			linkStore, _ := deps.store.(store.ForgeIssueLinkStore)
			if trimmedIdem != "" && linkStore != nil && !store.IsNil(linkStore) {
				if existingLink, found, lErr := linkStore.GetForgeIssueLinkByIdempotencyKey(ctx, canonRepo, trimmedIdem); lErr == nil && found {
					return response.OK(ctx, map[string]any{
						"repo":   canonRepo,
						"forge":  existingLink.ForgeKind,
						"reused": true,
						"issue": sdk.IssueSummary{
							Forge:   existingLink.ForgeKind,
							Owner:   existingLink.Owner,
							Repo:    existingLink.Repo,
							Number:  existingLink.IssueNumber,
							State:   existingLink.Status,
							HTMLURL: existingLink.IssueURL,
						},
						"link": existingLink,
					})
				}
			}

			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			res, err := it.CreateOrReuseIssue(ctx, req)
			if err != nil {
				return err
			}
			out := map[string]any{
				"repo":   canonRepo,
				"forge":  it.Name(),
				"reused": res.Reused,
				"status": res.Status,
				"issue":  res.Issue,
			}
			if linkStore != nil && !store.IsNil(linkStore) {
				saved, uErr := linkStore.UpsertForgeIssueLink(ctx, store.ForgeIssueLink{
					TaskID:         strings.TrimSpace(taskID),
					RepoKey:        canonRepo,
					ForgeKind:      it.Name(),
					Owner:          repoCfg.Owner,
					Repo:           repoCfg.Repo,
					IssueNumber:    res.Issue.Number,
					IssueURL:       res.Issue.HTMLURL,
					IdempotencyKey: trimmedIdem,
					Status:         res.Issue.State,
				})
				if uErr == nil {
					out["link"] = saved
				}
			}
			return response.OK(ctx, out)
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().StringVar(&title, "title", "", "Issue title")
	cmd.Flags().StringVar(&body, "body", "", "Issue Markdown description")
	cmd.Flags().StringSliceVar(&labels, "labels", nil, "Optional issue labels")
	cmd.Flags().StringVar(&idemKey, "idempotency-key", "", "Optional idempotency key preventing duplicate issues")
	cmd.Flags().StringVar(&taskID, "task-id", "", "Optional XTwin task ID to associate in forge_issue_links")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview issue payload without remote API mutation")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("title")
	return cmd
}

func (a *app) newForgeIssueListCmd() *cobra.Command {
	var (
		repoName string
		state    string
		limit    int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List issues on a configured workspace repo",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			issues, err := it.ListIssues(ctx, repoCfg.Owner, repoCfg.Repo, state, limit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":   canonRepo,
				"forge":  it.Name(),
				"count":  len(issues),
				"issues": issues,
			})
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().StringVar(&state, "state", "open", "Issue state: open | closed | all")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum number of issues")
	_ = cmd.MarkFlagRequired("repo")
	return cmd
}

func (a *app) newForgeIssueGetCmd() *cobra.Command {
	var (
		repoName string
		number   int
	)
	cmd := &cobra.Command{
		Use:   "get",
		Short: "Fetch details for a single Forge issue",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			iss, err := it.GetIssue(ctx, repoCfg.Owner, repoCfg.Repo, number)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":  canonRepo,
				"forge": it.Name(),
				"issue": iss,
			})
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().IntVar(&number, "number", 0, "Issue number / IID")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("number")
	return cmd
}

func (a *app) newForgeIssueCommentCmd() *cobra.Command {
	var (
		repoName string
		number   int
		body     string
	)
	cmd := &cobra.Command{
		Use:   "comment",
		Short: "Add a sanitized comment to a Forge issue",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			if err := it.AddIssueComment(ctx, repoCfg.Owner, repoCfg.Repo, number, body); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":   canonRepo,
				"forge":  it.Name(),
				"number": number,
				"ok":     true,
			})
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().IntVar(&number, "number", 0, "Issue number / IID")
	cmd.Flags().StringVar(&body, "body", "", "Comment body")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("number")
	_ = cmd.MarkFlagRequired("body")
	return cmd
}

func (a *app) newForgeIssueLinkCmd() *cobra.Command {
	var (
		repoName   string
		number     int
		refProject string
		refNumber  int
		refURL     string
		note       string
		taskID     string
	)
	cmd := &cobra.Command{
		Use:   "link",
		Short: "Link a Forge issue with a cross-repo reference or XTwin task",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			if err := it.LinkIssue(ctx, sdk.LinkIssueRequest{
				Owner:      repoCfg.Owner,
				Repo:       repoCfg.Repo,
				Number:     number,
				RefProject: refProject,
				RefNumber:  refNumber,
				RefURL:     refURL,
				Note:       note,
			}); err != nil {
				return err
			}
			out := map[string]any{
				"repo":   canonRepo,
				"forge":  it.Name(),
				"number": number,
				"linked": true,
			}
			if linkStore, ok := deps.store.(store.ForgeIssueLinkStore); ok && !store.IsNil(linkStore) && strings.TrimSpace(taskID) != "" {
				if saved, uErr := linkStore.UpsertForgeIssueLink(ctx, store.ForgeIssueLink{
					TaskID:      strings.TrimSpace(taskID),
					RepoKey:     canonRepo,
					ForgeKind:   it.Name(),
					Owner:       repoCfg.Owner,
					Repo:        repoCfg.Repo,
					IssueNumber: number,
					IssueURL:    strings.TrimSpace(refURL),
					Status:      "open",
				}); uErr == nil {
					out["link"] = saved
				}
			}
			return response.OK(ctx, out)
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().IntVar(&number, "number", 0, "Issue number / IID")
	cmd.Flags().StringVar(&refProject, "ref-project", "", "Referenced project path (group/repo)")
	cmd.Flags().IntVar(&refNumber, "ref-number", 0, "Referenced PR/MR/Issue number")
	cmd.Flags().StringVar(&refURL, "ref-url", "", "Referenced URL")
	cmd.Flags().StringVar(&note, "note", "", "Optional link note")
	cmd.Flags().StringVar(&taskID, "task-id", "", "Optional XTwin task ID to bind in forge_issue_links")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("number")
	return cmd
}

func (a *app) newForgeIssueCloseCmd() *cobra.Command {
	var (
		repoName string
		number   int
		note     string
		labels   []string
	)
	cmd := &cobra.Command{
		Use:   "close",
		Short: "Idempotently close a Forge issue with optional closing note and labels",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			canonRepo, repoCfg, ok := deps.cfg.ResolveRepo(repoName)
			if !ok {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace config", repoName))
			}
			it, err := resolveIssueTrackerForge(deps, repoCfg)
			if err != nil {
				return err
			}
			iss, err := it.CloseIssue(ctx, sdk.CloseIssueRequest{
				Owner:     repoCfg.Owner,
				Repo:      repoCfg.Repo,
				Number:    number,
				Note:      note,
				AddLabels: labels,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"repo":  canonRepo,
				"forge": it.Name(),
				"issue": iss,
			})
		},
	}
	cmd.Flags().StringVar(&repoName, "repo", "", "Repository key or short alias from config.yaml")
	cmd.Flags().IntVar(&number, "number", 0, "Issue number / IID")
	cmd.Flags().StringVar(&note, "note", "", "Optional closing audit comment")
	cmd.Flags().StringSliceVar(&labels, "labels", nil, "Optional labels to apply on close")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("number")
	return cmd
}

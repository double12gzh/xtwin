package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/pkg/errcode"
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
		createRepo  string
		createHead  string
		createBase  string
		createTitle string
		createBody  string
		createDraft bool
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
			return response.OK(ctx, map[string]any{
				"repo":  name,
				"forge": fg.Name(),
				"pr":    pr,
			})
		},
	}
	createCmd.Flags().StringVar(&createRepo, "repo", "", "Repository key or short alias")
	createCmd.Flags().StringVar(&createHead, "head", "", "Source branch name")
	createCmd.Flags().StringVar(&createBase, "base", "", "Target base branch (defaults to repo default_branch)")
	createCmd.Flags().StringVar(&createTitle, "title", "", "Pull Request title")
	createCmd.Flags().StringVar(&createBody, "body", "", "Pull Request body")
	createCmd.Flags().BoolVar(&createDraft, "draft", false, "Open as draft PR")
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

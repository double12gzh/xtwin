package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (a *app) newNodeCmd() *cobra.Command {
	var (
		stdioFlag            bool
		allowedRoot          string
		allowedRepoRoots     []string
		allowedWorktreeRoots []string
		readonly             bool
	)
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Run XTwin controlled remote node server (--stdio --allowed-root <dir> | --allowed-repo-roots <dir> --allowed-worktree-roots <dir> [--readonly])",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdioFlag {
				return errcode.ErrParamMissing.
					WithMsg("xtwin node requires --stdio").
					WithHint("invoke 'xtwin node --stdio --allowed-root /path/to/dir [--readonly]'")
			}
			if strings.TrimSpace(allowedRoot) == "" && len(allowedRepoRoots) == 0 && len(allowedWorktreeRoots) == 0 {
				return errcode.ErrParamMissing.
					WithMsg("--allowed-root or --allowed-repo-roots/--allowed-worktree-roots is required when running xtwin node --stdio")
			}
			return node.ServeStdio(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), node.ServerOptions{
				AllowedRoot:          allowedRoot,
				AllowedRepoRoots:     allowedRepoRoots,
				AllowedWorktreeRoots: allowedWorktreeRoots,
				Readonly:             readonly,
			})
		},
	}
	cmd.Flags().BoolVar(&stdioFlag, "stdio", false, "Serve NDJSON-RPC 2.0 over stdin/stdout")
	cmd.Flags().StringVar(&allowedRoot, "allowed-root", "", "Legacy single confined directory root for all fs.* and git.* operations")
	cmd.Flags().StringSliceVar(&allowedRepoRoots, "allowed-repo-roots", nil, "Read-only confined repository roots for inspection and base repos")
	cmd.Flags().StringSliceVar(&allowedWorktreeRoots, "allowed-worktree-roots", nil, "Writable confined worktree roots for worktree creation and cleanup")
	cmd.Flags().BoolVar(&readonly, "readonly", false, "Block mutating git operations (e.g. git.SwitchOrWorktree, git.worktree_add, git.push)")
	return cmd
}

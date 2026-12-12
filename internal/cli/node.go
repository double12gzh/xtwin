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
		unixSocket           string
		allowedRoot          string
		allowedRepoRoots     []string
		allowedWorktreeRoots []string
		allowedTaskCommands  []string
		readonly             bool
	)
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Run XTwin controlled node host (--stdio | --unix-socket <path>) with confined roots",
		RunE: func(cmd *cobra.Command, _ []string) error {
			trimmedSock := strings.TrimSpace(unixSocket)
			if stdioFlag && trimmedSock != "" {
				return errcode.ErrParamInvalid.
					WithMsg("cannot specify both --stdio and --unix-socket").
					WithHint("choose either '--stdio' for SSH/stdio RPC or '--unix-socket <path>' for local socket hosting")
			}
			if !stdioFlag && trimmedSock == "" {
				return errcode.ErrParamMissing.
					WithMsg("xtwin node requires --stdio or --unix-socket").
					WithHint("invoke 'xtwin node --stdio --allowed-root /path/to/dir' or 'xtwin node --unix-socket /path/to/node.sock --allowed-root /path/to/dir'")
			}
			if strings.TrimSpace(allowedRoot) == "" && len(allowedRepoRoots) == 0 && len(allowedWorktreeRoots) == 0 {
				return errcode.ErrParamMissing.
					WithMsg("--allowed-root or --allowed-repo-roots/--allowed-worktree-roots is required when running xtwin node")
			}
			opts := node.ServerOptions{
				AllowedRoot:          allowedRoot,
				AllowedRepoRoots:     allowedRepoRoots,
				AllowedWorktreeRoots: allowedWorktreeRoots,
				Readonly:             readonly,
				UnixSocket:           trimmedSock,
				AllowedTaskCommands:  allowedTaskCommands,
			}
			if trimmedSock != "" {
				return node.ServeUnixSocket(cmd.Context(), trimmedSock, opts)
			}
			return node.ServeStdio(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().BoolVar(&stdioFlag, "stdio", false, "Serve NDJSON-RPC 2.0 over stdin/stdout")
	cmd.Flags().StringVar(&unixSocket, "unix-socket", "", "Serve NDJSON-RPC 2.0 over a local 0600 Unix domain socket with detached task retention")
	cmd.Flags().StringVar(&allowedRoot, "allowed-root", "", "Legacy single confined directory root for all fs.*, git.*, and node.task_* operations")
	cmd.Flags().StringSliceVar(&allowedRepoRoots, "allowed-repo-roots", nil, "Read-only confined repository roots for inspection and base repos")
	cmd.Flags().StringSliceVar(&allowedWorktreeRoots, "allowed-worktree-roots", nil, "Writable confined worktree roots for worktree creation, cleanup, and hosted tasks")
	cmd.Flags().StringSliceVar(&allowedTaskCommands, "allowed-task-commands", nil, "Optional executable allowlist for node.task_start")
	cmd.Flags().BoolVar(&readonly, "readonly", false, "Block mutating git and detached task operations")
	return cmd
}

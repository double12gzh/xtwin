package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (a *app) newNodeCmd() *cobra.Command {
	var (
		stdioFlag   bool
		allowedRoot string
		readonly    bool
	)
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Run XTwin controlled remote node server (--stdio --allowed-root <dir> [--readonly])",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdioFlag {
				return errcode.ErrParamMissing.
					WithMsg("xtwin node requires --stdio").
					WithHint("invoke 'xtwin node --stdio --allowed-root /path/to/dir [--readonly]'")
			}
			if strings.TrimSpace(allowedRoot) == "" {
				return errcode.ErrParamMissing.
					WithMsg("--allowed-root is required when running xtwin node --stdio")
			}
			return node.ServeStdio(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), node.ServerOptions{
				AllowedRoot: allowedRoot,
				Readonly:    readonly,
			})
		},
	}
	cmd.Flags().BoolVar(&stdioFlag, "stdio", false, "Serve NDJSON-RPC 2.0 over stdin/stdout")
	cmd.Flags().StringVar(&allowedRoot, "allowed-root", "", "Confined directory root for all fs.* and git.* operations")
	cmd.Flags().BoolVar(&readonly, "readonly", false, "Block mutating git operations (e.g. git.SwitchOrWorktree)")
	return cmd
}

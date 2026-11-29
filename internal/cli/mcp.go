package cli

import (
	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newMCPCmd() *cobra.Command {
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Inspect and call tools exposed by workspace MCP servers",
	}

	mcpCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "Connect to configured MCP servers and list discovered tools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			tools, err := deps.mcp.ListTools(ctx)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"server_count": len(deps.cfg.MCPServers),
				"tool_count":   len(tools),
				"tools":        tools,
			})
		},
	})

	var (
		toolName string
		argsJSON string
	)
	callCmd := &cobra.Command{
		Use:   "call",
		Short: "Invoke a qualified MCP tool (<server>__<tool>) directly for testing",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			res, err := deps.mcp.CallTool(ctx, toolName, argsJSON)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"tool":     toolName,
				"is_error": res.IsError,
				"content":  res.Content,
			})
		},
	}
	callCmd.Flags().StringVar(&toolName, "tool", "", "Qualified MCP tool name (<server>__<tool>)")
	callCmd.Flags().StringVar(&argsJSON, "args", "{}", "JSON object of tool arguments")
	_ = callCmd.MarkFlagRequired("tool")

	mcpCmd.AddCommand(callCmd)
	return mcpCmd
}

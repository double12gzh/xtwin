package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newChannelCmd() *cobra.Command {
	channelCmd := &cobra.Command{
		Use:   "channel",
		Short: "Inspect mounted messaging channels and synchronize native slash commands",
	}

	channelCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List mounted messaging channels and their health status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			channels := deps.host.Channels()
			items := make([]map[string]any, 0, len(channels))
			for _, ch := range channels {
				rep := ch.Health(ctx)
				items = append(items, map[string]any{
					"name":        ch.Name(),
					"state":       rep.State,
					"detail":      rep.Detail,
					"action_hint": rep.ActionHint,
				})
			}
			return response.OK(ctx, map[string]any{
				"count":    len(items),
				"channels": items,
			})
		},
	})

	var (
		channelName string
		dryRun      bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync-commands",
		Short: "Synchronize workspace slash commands to a channel (e.g. Feishu native '/' menu)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			target := strings.ToLower(strings.TrimSpace(channelName))
			for _, ch := range deps.host.Channels() {
				if target != "" && ch.Name() != target {
					continue
				}
				if fc, ok := ch.(*feishu.Channel); ok {
					cmds, syncErr := fc.SyncSlashCommands(ctx, deps.cfg, dryRun)
					if syncErr != nil {
						return syncErr
					}
					return response.OK(ctx, map[string]any{
						"channel":  fc.Name(),
						"dry_run":  dryRun,
						"count":    len(cmds),
						"commands": cmds,
					})
				}
			}
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("no slash-command-capable channel matched %q", channelName))
		},
	}
	syncCmd.Flags().StringVar(&channelName, "channel", "feishu", "Target channel name to sync slash commands to")
	syncCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview slash commands without mutating remote app menu")

	channelCmd.AddCommand(syncCmd)
	return channelCmd
}

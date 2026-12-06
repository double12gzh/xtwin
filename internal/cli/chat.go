package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newChatCmd() *cobra.Command {
	var (
		actor    string
		channel  string
		threadID string
		eventID  string
	)
	cmd := &cobra.Command{
		Use:   "chat <message>",
		Short: "Send a message through the full XTwin microkernel pipeline (Hooks -> Router -> Gate -> Executor -> Audit)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			text := strings.TrimSpace(strings.Join(args, " "))
			if text == "" {
				return errcode.ErrParamMissing.WithMsg("message must not be empty")
			}

			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if !cmd.Flags().Changed("actor") && !cmd.Flags().Changed("channel") {
				ctx = kernel.WithTrustedControlPlane(ctx)
			}
			eng := deps.newEngine()
			res, err := eng.HandleEvent(ctx, sdk.Event{
				ID:        eventID,
				RequestID: logger.RequestIDFromContext(ctx),
				Channel:   channel,
				ActorID:   actor,
				ThreadID:  threadID,
				Kind:      "cli",
				Text:      text,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"status":      res.Status,
				"route":       res.Route,
				"reply":       res.Reply,
				"dispatch":    res.Dispatch,
				"gate_state":  res.GateState,
				"duration_ms": res.DurationMS,
			})
		},
	}

	cmd.Flags().StringVar(&actor, "actor", "cli-user", "Actor ID for whitelist and audit tracking")
	cmd.Flags().StringVar(&channel, "channel", "cli", "Source channel label")
	cmd.Flags().StringVar(&threadID, "thread", "", "Optional conversation thread ID for stateful executor session continuity")
	cmd.Flags().StringVar(&eventID, "event-id", "", "Optional idempotency event ID")
	return cmd
}

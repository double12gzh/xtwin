package cli

import (
	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newApprovalCmd() *cobra.Command {
	approvalCmd := &cobra.Command{
		Use:   "approval",
		Short: "Inspect, request, and decide channel-agnostic human-in-the-loop approvals",
	}

	var (
		listStatus string
		listLimit  int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted approvals (optionally filtered by status)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListApprovals(ctx, listStatus, listLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	listCmd.Flags().StringVar(&listStatus, "status", "", "Filter by status: pending | approved | deferred | rejected")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum approvals to return")

	var (
		kind        string
		targetAgent string
		subject     string
		taskID      string
		prompt      string
		channel     string
		threadID    string
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a pending approval request (and optionally send an interactive card)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			eng := kernel.NewEngine(deps.cfg, deps.store, deps.host)
			apr, err := eng.RequestApproval(ctx, kind, targetAgent, subject, kernel.ApprovalPayload{
				TaskID: taskID,
				Prompt: prompt,
			}, channel, threadID)
			if err != nil {
				return err
			}
			cardRef := ""
			if channel != "" {
				for _, ch := range deps.host.Channels() {
					if ch.Name() != channel {
						continue
					}
					if ic, ok := ch.(sdk.InteractiveChannel); ok {
						if ref, sendErr := ic.SendApprovalCard(ctx, threadID, sdk.ApprovalCard{
							ApprovalID: apr.ID,
							Kind:       apr.Kind,
							Subject:    apr.Subject,
							AgentName:  apr.TargetAgent,
							Summary:    prompt,
						}); sendErr == nil && ref != "" {
							cardRef = ref
							_ = deps.store.SetApprovalExternalRef(ctx, apr.ID, ref)
						}
					}
				}
			}
			return response.OK(ctx, map[string]any{
				"approval":     apr,
				"external_ref": cardRef,
			})
		},
	}
	createCmd.Flags().StringVar(&kind, "kind", "task_dispatch", "Approval kind: task_dispatch | draft_reply | tool_approval")
	createCmd.Flags().StringVar(&targetAgent, "agent", "", "Target agent or coordinator (defaults to roles.coordinator)")
	createCmd.Flags().StringVar(&subject, "subject", "", "Human-readable approval subject")
	createCmd.Flags().StringVar(&taskID, "task-id", "", "Optional linked task ID")
	createCmd.Flags().StringVar(&prompt, "prompt", "", "Work prompt or draft body executed upon approval")
	createCmd.Flags().StringVar(&channel, "channel", "", "Optional interactive channel name to push an approval card (e.g. feishu, telegram)")
	createCmd.Flags().StringVar(&threadID, "thread", "", "Target chat_id or open_id when pushing an approval card")
	_ = createCmd.MarkFlagRequired("subject")

	makeDecisionCmd := func(verb, short string) *cobra.Command {
		var actor string
		c := &cobra.Command{
			Use:   verb + " <APR-NNN>",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				ctx := cmd.Context()
				deps, err := a.loadRuntime(ctx)
				if err != nil {
					return err
				}
				defer deps.close()

				eng := kernel.NewEngine(deps.cfg, deps.store, deps.host)
				out, err := eng.HandleAction(ctx, sdk.ActionEvent{
					ApprovalID: args[0],
					Action:     verb,
					ActorID:    actor,
					Channel:    "cli",
				})
				if err != nil {
					return err
				}
				return response.OK(ctx, map[string]any{"outcome": out})
			},
		}
		c.Flags().StringVar(&actor, "actor", "cli-operator", "Operator ID checked against owner_ids whitelist")
		return c
	}

	approvalCmd.AddCommand(
		listCmd,
		createCmd,
		makeDecisionCmd("approve", "Approve a pending request and dispatch execution"),
		makeDecisionCmd("defer", "Defer a pending approval request"),
		makeDecisionCmd("reject", "Reject and close a pending approval request"),
	)
	return approvalCmd
}

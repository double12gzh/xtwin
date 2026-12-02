package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newEffectCmd() *cobra.Command {
	effectCmd := &cobra.Command{
		Use:   "effect",
		Short: "Inspect and manually reconcile Outbox side-effect ledger entries",
	}

	var (
		listStatus string
		listLimit  int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List Outbox effects (uncertain, all, or filtered by status)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListEffects(ctx, listStatus, listLimit)
			if err != nil {
				return err
			}
			outStatus := strings.ToLower(strings.TrimSpace(listStatus))
			if outStatus == "" {
				outStatus = store.EffectFilterAll
			}
			return response.OK(ctx, map[string]any{
				"status": outStatus,
				"count":  len(items),
				"items":  items,
			})
		},
	}
	listCmd.Flags().StringVar(&listStatus, "status", store.EffectFilterAll, "Filter by status: all | uncertain | pending | running | succeeded | unknown | dropped")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum Outbox effects to return")

	var (
		reconcileTo       string
		reconcileEvidence string
		reconcileActor    string
	)
	reconcileCmd := &cobra.Command{
		Use:   "reconcile <effect-id>",
		Short: "Manually resolve a running or unknown Outbox effect with evidence",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			eff, err := deps.store.ReconcileEffect(ctx, args[0], reconcileTo, reconcileEvidence, reconcileActor)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     eff.ReconciledBy,
				Action:    "effect.reconcile",
				Target:    eff.ID,
				Status:    "ok",
				Summary:   fmt.Sprintf("reconciled effect %s to %s: %s", eff.ID, eff.Status, logger.RedactSecrets(eff.ReconcileEvidence)),
			})
			return response.OK(ctx, map[string]any{
				"effect": eff,
			})
		},
	}
	reconcileCmd.Flags().StringVar(&reconcileTo, "to", "", "Target terminal status: succeeded | dropped")
	reconcileCmd.Flags().StringVar(&reconcileEvidence, "evidence", "", "Non-empty reconciliation evidence")
	reconcileCmd.Flags().StringVar(&reconcileActor, "actor", "cli-operator", "Operator ActorID recorded on the effect and audit log")

	effectCmd.AddCommand(listCmd, reconcileCmd)
	return effectCmd
}

func (a *app) newDeferredCmd() *cobra.Command {
	deferredCmd := &cobra.Command{
		Use:   "deferred",
		Short: "Inspect and replay queued deferred inbound events",
	}

	var (
		listStatus string
		listLimit  int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List pending or dead-letter deferred events in FIFO order",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			normStatus := strings.ToLower(strings.TrimSpace(listStatus))
			if normStatus == "" {
				normStatus = store.DeferredStatusPending
			}
			var items []store.DeferredEvent
			switch normStatus {
			case store.DeferredStatusPending:
				items, err = deps.store.ListPendingDeferredEvents(ctx, listLimit)
			case store.DeferredStatusDeadLetter:
				items, err = deps.store.ListDeadLetterDeferredEvents(ctx, listLimit)
			default:
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported deferred status %q (expected pending or dead_letter)", listStatus))
			}
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"status": normStatus,
				"count":  len(items),
				"items":  items,
			})
		},
	}
	listCmd.Flags().StringVar(&listStatus, "status", store.DeferredStatusPending, "Filter by status: pending | dead_letter")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum deferred events to return")

	var dryRun bool
	replayCmd := &cobra.Command{
		Use:   "replay",
		Short: "Probe dependency health and replay pending deferred events in FIFO order",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			eng := deps.newEngine()
			runner := buildScheduler(deps, eng)
			res, err := runner.RunOnce(ctx, scheduler.JobDeferredReplayer, dryRun)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"dry_run":  dryRun,
				"checked":  res.Checked,
				"replayed": res.Changed,
				"result":   res,
			})
		},
	}
	replayCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview pending deferred events without replaying or mutating state")

	deferredCmd.AddCommand(listCmd, replayCmd)
	return deferredCmd
}

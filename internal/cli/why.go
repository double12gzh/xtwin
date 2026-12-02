package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newWhyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "why <ref>",
		Short: "Trace the chronological causal chain for any request_id, task_id, approval_id, or effect_id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errcode.ErrParamMissing.WithMsg("causal reference ID is required")
			}
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			trace, err := deps.store.TraceWhy(ctx, ref)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"ref":             trace.Ref,
				"request_ids":     trace.RequestIDs,
				"tasks":           trace.Tasks,
				"approvals":       trace.Approvals,
				"effects":         trace.Effects,
				"kb_hits":         trace.KBHits,
				"usage":           trace.Usage,
				"inbound_dedup":   trace.InboundDedup,
				"deferred_events": trace.DeferredEvents,
				"audits":          trace.Audits,
				"timeline":        trace.Timeline,
				"summary":         trace.Summary,
			})
		},
	}
}

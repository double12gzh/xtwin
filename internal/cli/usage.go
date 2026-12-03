package cli

import (
	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newUsageCmd() *cobra.Command {
	usageCmd := &cobra.Command{
		Use:   "usage",
		Short: "Inspect token consumption, USD cost attribution, and monthly budget projections",
	}

	var month string
	summaryCmd := &cobra.Command{
		Use:   "summary",
		Short: "Show monthly token spend, cache accounting, per-agent attribution, and linear month-end forecast",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rt, err := a.loadRuntime(cmd.Context())
			if err != nil {
				return err
			}
			defer rt.close()

			sum, err := rt.store.MonthlyUsageSummary(cmd.Context(), month, rt.cfg.Budget.MonthlyLimitUSD, rt.cfg.Budget.WarnPercent)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), map[string]any{
				"workspace": rt.cfg.Workspace.Name,
				"hard_stop": rt.cfg.Budget.HardStop,
				"summary":   sum,
			})
		},
	}
	summaryCmd.Flags().StringVar(&month, "month", "", "Target UTC month in YYYY-MM format (defaults to current month)")

	usageCmd.AddCommand(summaryCmd, a.newUsageRecommendCmd())
	return usageCmd
}

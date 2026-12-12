package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newAdmissionCmd() *cobra.Command {
	admissionCmd := &cobra.Command{
		Use:   "admission",
		Short: "Inspect and test Stage-1 admission filtering and deterministic routing offline",
	}

	var (
		channel string
		actor   string
	)
	testCmd := &cobra.Command{
		Use:   "test <text>",
		Short: "Evaluate Stage-1 admission filter, router, and observe mode offline with zero tokens and zero DB writes",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			rawText := strings.Join(args, " ")
			if strings.TrimSpace(rawText) == "" {
				return errcode.ErrParamMissing.WithMsg("text must not be empty")
			}

			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			host, err := pluginhost.LoadWithContext(ctx, cfg, nil)
			if err != nil {
				return err
			}
			router := intake.NewRouter(cfg)
			if host != nil {
				router.RegisterAgents(host.DeclarativeAgents())
			}

			preview, err := intake.EvaluateAdmissionPreview(*cfg, router, host, sdk.Event{
				Channel: strings.TrimSpace(channel),
				ActorID: strings.TrimSpace(actor),
				Text:    rawText,
			})
			if err != nil {
				return err
			}

			return response.OK(ctx, map[string]any{
				"decision":          preview.Decision,
				"matched_rule":      preview.MatchedRule,
				"reason":            preview.Reason,
				"target_agent":      preview.TargetAgent,
				"admission_enabled": preview.AdmissionEnabled,
				"admission_mode":    preview.AdmissionMode,
				"observe_shadow":    preview.ObserveShadow,
				"truncated":         preview.Truncated,
				"channel":           preview.Channel,
				"actor":             preview.Actor,
				"owner_allowed":     preview.OwnerAllowed,
				"route":             preview.Route,
			})
		},
	}
	testCmd.Flags().StringVar(&channel, "channel", "cli", "Source channel label for offline routing/admission preview")
	testCmd.Flags().StringVar(&actor, "actor", "cli-user", "Actor ID checked against gate.owner_ids")

	admissionCmd.AddCommand(testCmd)
	return admissionCmd
}

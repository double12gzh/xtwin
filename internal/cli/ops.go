package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newDoctorCmd() *cobra.Command {
	var fix bool
	doctorCmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run actionable health and freshness diagnostics across the workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if fix {
				return a.runDoctorFix(cmd)
			}
			ctx := cmd.Context()
			prog := a.startProgress("Running doctor")
			defer prog.Stop()

			prog.SetStage("loading workspace runtime")
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			summary := doctor.RunWithOptions(ctx, deps.cfg, deps.store, deps.host, deps.tools, doctor.RunOptions{
				OnProgress: prog.Update,
			})
			prog.Stop()
			if err := response.JSON(ctx, summary); err != nil {
				return err
			}
			if summary.ExitCode != doctor.ExitCodeHealthy {
				exitBase := errcode.ErrDoctorFailed
				if summary.ExitCode == doctor.ExitCodeConfigOrStore {
					exitBase = errcode.ErrStoreCorrupt
				}
				return &ExitError{Code: summary.ExitCode, Printed: true, Err: exitBase}
			}
			return nil
		},
	}
	doctorCmd.Flags().BoolVar(&fix, doctorFixFlagName, false, "Interactively walk through warnings and missing-prerequisite capabilities to configure, skip, or dismiss them")

	var policyPath string
	modelsCmd := &cobra.Command{
		Use:   "models",
		Short: "Inspect Pi/OMP runtime model configs, fallback cycles, telemetry, and optional policy compliance as JSON",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var loadedCfg *config.Config
			if cfg, err := config.Load(a.workspaceDir, a.configPath); err == nil && cfg != nil {
				loadedCfg = cfg
			}
			var policy *doctor.ModelRuntimePolicy
			if p := strings.TrimSpace(policyPath); p != "" {
				var err error
				policy, err = doctor.LoadModelRuntimePolicy(p)
				if err != nil {
					return errcode.ErrParamInvalid.WithMsg(err.Error())
				}
			}
			rep := doctor.InspectModelRuntimeWithPolicy(loadedCfg, policy)
			return response.OK(cmd.Context(), map[string]any{
				"has_catalog":          rep.HasCatalog,
				"sources":              rep.Sources,
				"known_model_count":    rep.KnownModelCount,
				"known_models":         rep.KnownModels,
				"fallback_chain_count": rep.FallbackChainCount,
				"broken_references":    rep.BrokenReferences,
				"cycles":               rep.Cycles,
				"high_error_models":    rep.HighErrorModels,
				"issues":               rep.Issues,
				"policy_findings":      rep.PolicyFindings,
				"omp_providers":        rep.OMPProviders,
				"pi_providers":         rep.PiProviders,
				"omp_model_count":      rep.OMPModelCount,
				"omp_role_count":       rep.OMPRoleCount,
				"pi_model_count":       rep.PiModelCount,
				"pi_default_model":     rep.PiDefaultModel,
				"healthy":              len(rep.Issues) == 0 && len(rep.PolicyFindings) == 0,
			})
		},
	}
	modelsCmd.Flags().StringVar(&policyPath, "policy", "", "Optional YAML/JSON runtime model compliance policy file")
	doctorCmd.AddCommand(modelsCmd)
	return doctorCmd
}

func (a *app) newPluginCmd() *cobra.Command {
	pluginCmd := &cobra.Command{
		Use:   "plugin",
		Short: "Inspect and health-check L1/L2/L3 plugins",
	}

	pluginCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List all built-in, SDK, declarative, and protocol plugins",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items := deps.host.List()
			return response.OK(ctx, map[string]any{
				"plugins_dir": deps.cfg.Workspace.PluginsDir,
				"count":       len(items),
				"plugins":     items,
			})
		},
	})

	pluginCmd.AddCommand(&cobra.Command{
		Use:   "check",
		Short: "Run health probes against mounted plugins",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			prog := a.startProgress("Checking plugins")
			defer prog.Stop()

			prog.SetStage("loading workspace runtime")
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			prog.SetStage("probing mounted plugins")
			reports := deps.host.HealthReports(ctx)
			prog.Stop()
			allOK := true
			for _, rep := range reports {
				if rep.State == sdk.HealthDanger {
					allOK = false
				}
			}
			return response.OK(ctx, map[string]any{
				"ok":      allOK,
				"count":   len(reports),
				"reports": reports,
			})
		},
	})

	pluginCmd.AddCommand(
		a.newPluginLockCmd(),
		a.newPluginVerifyCmd(),
		a.newPluginRollbackCmd(),
	)

	return pluginCmd
}

func (a *app) newGateCmd() *cobra.Command {
	var actor string
	gateCmd := &cobra.Command{
		Use:   "gate",
		Short: "Inspect or control approval gate and emergency pause switches",
	}
	gateCmd.PersistentFlags().StringVar(&actor, "actor", "cli-operator", "Operator ID recorded in audit logs")

	gateCmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show persisted gate mode and pause state",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			gs, err := deps.store.GetGateState(ctx)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"gate": gs})
		},
	})

	gateCmd.AddCommand(&cobra.Command{
		Use:   "set <AUTO|AUTO_LOW_RISK|ALL_MANUAL>",
		Short: "Update the workspace approval gate mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			mode := strings.ToUpper(strings.TrimSpace(args[0]))
			switch mode {
			case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
			default:
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid gate mode %q (expected AUTO, AUTO_LOW_RISK, or ALL_MANUAL)", args[0]))
			}
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			gs, err := deps.store.SetGateMode(ctx, mode, actor)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "gate.set_mode",
				Target:    mode,
				Status:    "ok",
				Summary:   "updated gate mode via CLI",
			})
			return response.OK(ctx, map[string]any{"gate": gs})
		},
	})

	gateCmd.AddCommand(&cobra.Command{
		Use:   "pause",
		Short: "Pause all dispatches in this workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			gs, err := deps.store.SetPaused(ctx, true, actor)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "gate.pause",
				Target:    "workspace",
				Status:    "ok",
				Summary:   "workspace paused via CLI",
			})
			return response.OK(ctx, map[string]any{"gate": gs})
		},
	})

	gateCmd.AddCommand(&cobra.Command{
		Use:   "resume",
		Short: "Resume dispatches in this workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			gs, err := deps.store.SetPaused(ctx, false, actor)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "gate.resume",
				Target:    "workspace",
				Status:    "ok",
				Summary:   "workspace resumed via CLI",
			})
			return response.OK(ctx, map[string]any{"gate": gs})
		},
	})

	return gateCmd
}

func (a *app) newAuditCmd() *cobra.Command {
	var (
		limit     int
		requestID string
		target    string
		actor     string
		action    string
		query     string
	)
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "Query immutable local write & execution audit records",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List or filter recent audit entries",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			var items []store.AuditEntry
			if strings.TrimSpace(requestID) != "" || strings.TrimSpace(target) != "" ||
				strings.TrimSpace(actor) != "" || strings.TrimSpace(action) != "" || strings.TrimSpace(query) != "" {
				items, err = deps.store.QueryAudits(ctx, store.AuditFilter{
					RequestID: requestID,
					Target:    target,
					Actor:     actor,
					Action:    action,
					Query:     query,
					Limit:     limit,
				})
			} else {
				items, err = deps.store.ListAudits(ctx, limit)
			}
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	listCmd.Flags().IntVar(&limit, "limit", 20, "Maximum number of audit records to return")
	listCmd.Flags().StringVar(&requestID, "filter-request-id", "", "Filter audits by exact request_id")
	listCmd.Flags().StringVar(&target, "target", "", "Filter audits by exact target ID")
	listCmd.Flags().StringVar(&actor, "actor", "", "Filter audits by exact actor")
	listCmd.Flags().StringVar(&action, "action", "", "Filter audits by exact action")
	listCmd.Flags().StringVar(&query, "query", "", "Case-insensitive substring search across audit summary, target, action, actor, and request_id")
	auditCmd.AddCommand(listCmd)
	return auditCmd
}

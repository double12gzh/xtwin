package cli

import (
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newSecurityCmd() *cobra.Command {
	secCmd := &cobra.Command{
		Use:   "security",
		Short: "Audit plugins, skill packs, and repositories with the 3-stage security pipeline",
	}

	var (
		withLLM bool
		baseURL string
		model   string
	)
	scanCmd := &cobra.Command{
		Use:   "scan <path>",
		Short: "Run Stage 1 static scan, Stage 2 contextual denoiser, and optional Stage 3 LLM intent review",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			opts := security.ScanOptions{WithLLM: withLLM}

			if withLLM {
				llmOpts := resolveSecurityLLMOptions(a.workspaceDir, a.configPath, baseURL, model)
				opts.LLM = llmOpts
			}

			report, err := security.Scan(ctx, args[0], opts)
			if err != nil {
				return err
			}

			if report.Verdict == security.VerdictHighRisk {
				payload := map[string]any{
					"ok":          false,
					"code":        errcode.ErrSecurityHighRisk.Code,
					"category":    errcode.ErrSecurityHighRisk.Category,
					"error":       errcode.ErrSecurityHighRisk.Msg,
					"action_hint": errcode.ErrSecurityHighRisk.ActionHint,
					"report":      report,
				}
				if writeErr := response.JSON(ctx, payload); writeErr != nil {
					return writeErr
				}
				return &ExitError{
					Code:    errcode.ErrSecurityHighRisk.EffectiveExitCode(),
					Printed: true,
					Err:     errcode.ErrSecurityHighRisk,
				}
			}

			return response.OK(ctx, map[string]any{
				"report": report,
			})
		},
	}
	scanCmd.Flags().BoolVar(&withLLM, "with-llm", false, "Enable Stage 3 budget-capped LLM intent-consistency review (max 6 files / 10,000 chars)")
	scanCmd.Flags().StringVar(&baseURL, "base-url", "", "Override OpenAI-compatible base URL for Stage 3 review")
	scanCmd.Flags().StringVar(&model, "model", "", "Override model name for Stage 3 review")

	secCmd.AddCommand(scanCmd)
	return secCmd
}

func resolveSecurityLLMOptions(wsDir, cfgPath, flagBaseURL, flagModel string) security.LLMReviewOptions {
	opts := security.LLMReviewOptions{}
	if cfg, err := config.Load(wsDir, cfgPath); err == nil && cfg != nil {
		opts.BaseURL = cfg.Executor.BaseURL
		opts.Model = cfg.Executor.Model
		opts.Timeout = cfg.Executor.TimeoutDuration()
		envName := strings.TrimSpace(cfg.Executor.APIKeyEnv)
		if envName == "" {
			envName = "OPENAI_API_KEY"
		}
		opts.APIKey = strings.TrimSpace(os.Getenv(envName))
	}
	if opts.BaseURL == "" {
		opts.BaseURL = strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	}
	if opts.Model == "" {
		opts.Model = strings.TrimSpace(os.Getenv("OPENAI_MODEL"))
	}
	if opts.APIKey == "" {
		opts.APIKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	if strings.TrimSpace(flagBaseURL) != "" {
		opts.BaseURL = strings.TrimSpace(flagBaseURL)
	}
	if strings.TrimSpace(flagModel) != "" {
		opts.Model = strings.TrimSpace(flagModel)
	}
	return opts
}

package cli

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com/v1"
	defaultAPIKeyEnvName = "OPENAI_API_KEY" // #nosec G101 -- environment variable name, not a secret
	maxCatalogBodyBytes  = 8 << 20
	maxProbeBodyBytes    = 4 << 20
)

func (a *app) newUsageCmd() *cobra.Command {
	usageCmd := &cobra.Command{
		Use:   "usage",
		Short: "Inspect token consumption, USD cost attribution, model pricing catalog, and T0-T4 probes",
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

	usageCmd.AddCommand(summaryCmd, a.newUsageTelemetryCmd(), a.newUsageRecommendCmd(), a.newUsageCatalogCmd(), a.newUsageProbeCmd())
	return usageCmd
}

type usageClientOptions struct {
	BaseURL string
	APIKey  string
	KeyEnv  string
	Timeout time.Duration
}

func resolveUsageClientOptions(cfg *config.Config, flagBaseURL, flagAPIKey, flagAPIKeyEnv string, flagTimeout time.Duration) usageClientOptions {
	opts := usageClientOptions{
		Timeout: 15 * time.Second,
		KeyEnv:  defaultAPIKeyEnvName,
	}
	if cfg != nil {
		opts.BaseURL = strings.TrimSpace(cfg.Executor.BaseURL)
		if env := strings.TrimSpace(cfg.Executor.APIKeyEnv); env != "" {
			opts.KeyEnv = env
		}
		if cfg.Executor.TimeoutDuration() > 0 {
			opts.Timeout = cfg.Executor.TimeoutDuration()
		}
	}
	if opts.BaseURL == "" {
		opts.BaseURL = strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	}
	if strings.TrimSpace(flagBaseURL) != "" {
		opts.BaseURL = strings.TrimSpace(flagBaseURL)
	}
	if opts.BaseURL == "" {
		opts.BaseURL = defaultOpenAIBaseURL
	}
	if strings.TrimSpace(flagAPIKeyEnv) != "" {
		opts.KeyEnv = strings.TrimSpace(flagAPIKeyEnv)
	}
	if strings.TrimSpace(flagAPIKey) != "" {
		opts.APIKey = strings.TrimSpace(flagAPIKey)
	} else {
		opts.APIKey = strings.TrimSpace(os.Getenv(opts.KeyEnv))
		if opts.APIKey == "" && opts.KeyEnv != defaultAPIKeyEnvName {
			opts.APIKey = strings.TrimSpace(os.Getenv(defaultAPIKeyEnvName))
		}
	}
	if flagTimeout > 0 {
		opts.Timeout = flagTimeout
	}
	return opts
}

func isLocalEndpointURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func buildModelsCatalogURL(rawBase string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if trimmed == "" {
		trimmed = defaultOpenAIBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid base_url %q", logger.RedactSecrets(rawBase)))
	}
	switch {
	case strings.HasSuffix(u.Path, "/v1/models"), strings.HasSuffix(u.Path, "/models"):
	case strings.HasSuffix(u.Path, "/v1"):
		u.Path += "/models"
	default:
		u.Path = strings.TrimRight(u.Path, "/") + "/v1/models"
	}
	return u.String(), nil
}

func buildProbeChatCompletionsURL(rawBase string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if trimmed == "" {
		trimmed = defaultOpenAIBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid base_url %q", logger.RedactSecrets(rawBase)))
	}
	switch {
	case strings.HasSuffix(u.Path, "/chat/completions"):
	case strings.HasSuffix(u.Path, "/v1"):
		u.Path += "/chat/completions"
	default:
		u.Path = strings.TrimRight(u.Path, "/") + "/v1/chat/completions"
	}
	return u.String(), nil
}

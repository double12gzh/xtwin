package cli

import (
	"context"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

const defaultWebLoginTicketTTL = 30 * time.Second

type webLoginTicketResult struct {
	LoginURL         string
	Path             string
	ExpiresAt        string
	ExpiresInSeconds int
	Tab              string
}

func (a *app) newWebCmd() *cobra.Command {
	webCmd := &cobra.Command{
		Use:   "web",
		Short: "Manage embedded Web Console access and single-use login tickets",
	}

	webCmd.AddCommand(a.newWebLoginURLCmd(), a.newWebOpenCmd(), a.newWebTokenCmd())
	return webCmd
}

func (a *app) newWebLoginURLCmd() *cobra.Command {
	var (
		ttl         time.Duration
		addrFlag    string
		baseURLFlag string
	)
	loginURLCmd := &cobra.Command{
		Use:   "login-url",
		Short: "Mint a 30s single-use Web Console login URL without exposing XTWIN_WEB_TOKEN",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if ttl <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
			}

			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			st, err := openWorkspaceStore(ctx, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			ticketRes, err := mintWebLoginURL(ctx, st, cfg, baseURLFlag, addrFlag, "", ttl)
			if err != nil {
				return err
			}

			return response.OK(ctx, map[string]any{
				"login_url":   ticketRes.LoginURL,
				"path":        ticketRes.Path,
				"expires_at":  ticketRes.ExpiresAt,
				"ttl_seconds": ticketRes.ExpiresInSeconds,
			})
		},
	}
	loginURLCmd.Flags().DurationVar(&ttl, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	loginURLCmd.Flags().StringVar(&addrFlag, "addr", "", "Web Console listen address override (defaults to config web.addr or 127.0.0.1:8080)")
	loginURLCmd.Flags().StringVar(&baseURLFlag, "base-url", "", "Explicit http(s)://host:port base URL override")
	return loginURLCmd
}

func (a *app) newWebOpenCmd() *cobra.Command {
	var (
		ttl         time.Duration
		addrFlag    string
		baseURLFlag string
		tabFlag     string
	)
	openCmd := &cobra.Command{
		Use:   "open",
		Short: "Mint a 30s single-use Web Console login URL and open it in the default browser",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if ttl <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
			}
			if _, err := normalizeConsoleTabFlag(tabFlag); err != nil {
				return err
			}

			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			st, err := openWorkspaceStore(ctx, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			ticketRes, err := mintWebLoginURL(ctx, st, cfg, baseURLFlag, addrFlag, tabFlag, ttl)
			if err != nil {
				return err
			}

			openRes := openBrowserWithFallback(ctx, ticketRes.LoginURL)
			out := map[string]any{
				"opened":             openRes.Opened,
				"url":                ticketRes.LoginURL,
				"path":               ticketRes.Path,
				"expires_at":         ticketRes.ExpiresAt,
				"expires_in_seconds": ticketRes.ExpiresInSeconds,
			}
			if ticketRes.Tab != "" {
				out["tab"] = ticketRes.Tab
			}
			if openRes.Notice != "" {
				out["notice"] = openRes.Notice
			}
			return response.OK(ctx, out)
		},
	}
	openCmd.Flags().DurationVar(&ttl, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	openCmd.Flags().StringVar(&addrFlag, "addr", "", "Web Console listen address override (defaults to config web.addr or 127.0.0.1:8080)")
	openCmd.Flags().StringVar(&baseURLFlag, "base-url", "", "Explicit http(s)://host:port base URL override")
	openCmd.Flags().StringVar(&tabFlag, "tab", "", "Initial Web Console tab to open (e.g. inbox, approvals, chat, tasks, knowledge, usage, doctor)")
	return openCmd
}

func (a *app) newWebTokenCmd() *cobra.Command {
	var revealToken bool
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Inspect the active workspace Web Console Bearer token (masked by default; pass --reveal for raw token)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			tok := web.ReadWorkspaceAuthToken(cfg)
			out := map[string]any{
				"configured":    tok != "",
				"auth_required": !cfg.Web.AllowUnauthenticatedLoopback || tok != "",
			}
			if tok != "" {
				out["masked_token"] = maskWebToken(tok)
				if revealToken {
					out["token"] = tok
				}
			}
			return response.OK(ctx, out)
		},
	}
	tokenCmd.Flags().BoolVar(&revealToken, "reveal", false, "Include the raw Bearer token in JSON output")
	return tokenCmd
}

func normalizeConsoleTabFlag(raw string) (string, error) {
	tab := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if tab == "" {
		return "", nil
	}
	for _, r := range tab {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return "", errcode.ErrParamInvalid.WithMsg("invalid --tab value (expected alphanumeric tab identifier such as inbox, approvals, chat, tasks)")
	}
	return tab, nil
}

func mintWebLoginURL(
	ctx context.Context,
	st store.Repository,
	cfg *config.Config,
	baseURLFlag string,
	addrFlag string,
	tabFlag string,
	ttl time.Duration,
) (webLoginTicketResult, error) {
	if ttl <= 0 {
		return webLoginTicketResult{}, errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
	}
	tab, err := normalizeConsoleTabFlag(tabFlag)
	if err != nil {
		return webLoginTicketResult{}, err
	}

	effectiveBase := strings.TrimSpace(baseURLFlag)
	cfgAddr := ""
	if cfg != nil {
		cfgAddr = cfg.Web.Addr
		if effectiveBase == "" && strings.TrimSpace(addrFlag) == "" && strings.TrimSpace(cfg.Web.PublicURL) != "" {
			effectiveBase = cfg.Web.PublicURL
		}
	}
	baseURL, err := resolveWebLoginBaseURL(effectiveBase, addrFlag, cfgAddr)
	if err != nil {
		return webLoginTicketResult{}, err
	}

	rawTicket, expiresAt, err := st.CreateWebLoginTicket(ctx, ttl)
	if err != nil {
		return webLoginTicketResult{}, err
	}

	loginPath := "/console/login?ticket=" + url.QueryEscape(rawTicket)
	if tab != "" {
		loginPath += "&tab=" + url.QueryEscape(tab)
	}
	return webLoginTicketResult{
		LoginURL:         strings.TrimRight(baseURL, "/") + loginPath,
		Path:             loginPath,
		ExpiresAt:        expiresAt,
		ExpiresInSeconds: int(ttl.Seconds()),
		Tab:              tab,
	}, nil
}

func maskWebToken(tok string) string {
	s := strings.TrimSpace(tok)
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "..." + s[len(s)-4:]
}

func resolveWebLoginBaseURL(baseURLFlag, addrFlag, cfgAddr string) (string, error) {
	if raw := strings.TrimSpace(baseURLFlag); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != urlSchemeHTTP && u.Scheme != urlSchemeHTTPS) || strings.TrimSpace(u.Host) == "" {
			return "", errcode.ErrParamInvalid.WithMsg("invalid --base-url (expected http(s)://host[:port])")
		}
		return strings.TrimRight(raw, "/"), nil
	}

	rawAddr := strings.TrimSpace(addrFlag)
	if rawAddr == "" {
		rawAddr = strings.TrimSpace(cfgAddr)
	}
	if rawAddr == "" {
		rawAddr = web.DefaultAddr
	}
	if strings.HasPrefix(rawAddr, "http://") || strings.HasPrefix(rawAddr, "https://") {
		u, err := url.Parse(rawAddr)
		if err != nil || strings.TrimSpace(u.Host) == "" {
			return "", errcode.ErrParamInvalid.WithMsg("invalid --addr URL")
		}
		return strings.TrimRight(rawAddr, "/"), nil
	}

	host, port, err := net.SplitHostPort(rawAddr)
	if err == nil {
		host = strings.Trim(strings.TrimSpace(host), "[]")
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		port = strings.TrimSpace(port)
		if port == "" || port == "0" {
			port = "8080"
		}
		return "http://" + net.JoinHostPort(host, port), nil
	}

	h := strings.Trim(strings.TrimSpace(rawAddr), "[]")
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(h, "8080"), nil
}

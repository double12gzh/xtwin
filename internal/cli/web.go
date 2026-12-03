package cli

import (
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

const defaultWebLoginTicketTTL = 30 * time.Second

func (a *app) newWebCmd() *cobra.Command {
	webCmd := &cobra.Command{
		Use:   "web",
		Short: "Manage embedded Web Console access and single-use login tickets",
	}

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

			effectiveBase := baseURLFlag
			if strings.TrimSpace(effectiveBase) == "" && strings.TrimSpace(addrFlag) == "" && strings.TrimSpace(cfg.Web.PublicURL) != "" {
				effectiveBase = cfg.Web.PublicURL
			}
			baseURL, err := resolveWebLoginBaseURL(effectiveBase, addrFlag, cfg.Web.Addr)
			if err != nil {
				return err
			}

			st, err := openWorkspaceStore(ctx, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			rawTicket, expiresAt, err := st.CreateWebLoginTicket(ctx, ttl)
			if err != nil {
				return err
			}

			loginPath := "/console/login?ticket=" + url.QueryEscape(rawTicket)
			loginURL := strings.TrimRight(baseURL, "/") + loginPath
			return response.OK(ctx, map[string]any{
				"login_url":   loginURL,
				"path":        loginPath,
				"expires_at":  expiresAt,
				"ttl_seconds": int(ttl.Seconds()),
			})
		},
	}
	loginURLCmd.Flags().DurationVar(&ttl, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	loginURLCmd.Flags().StringVar(&addrFlag, "addr", "", "Web Console listen address override (defaults to config web.addr or 127.0.0.1:8080)")
	loginURLCmd.Flags().StringVar(&baseURLFlag, "base-url", "", "Explicit http(s)://host:port base URL override")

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

	webCmd.AddCommand(loginURLCmd, tokenCmd)
	return webCmd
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
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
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

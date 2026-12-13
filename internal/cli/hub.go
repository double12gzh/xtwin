package cli

import (
	"fmt"
	"net/url"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/hub"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newHubCmd() *cobra.Command {
	hubCmd := &cobra.Command{
		Use:   "hub",
		Short: "Serve or authenticate the read-only multi-workspace Hub Console",
	}

	var (
		serveAddr        string
		allowNonLoopback bool
	)
	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the read-only multi-workspace Hub Console (default 127.0.0.1:8070)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			var srv *hub.Server
			var err error
			srv, err = hub.New(hub.Options{
				Addr:             serveAddr,
				AllowNonLoopback: allowNonLoopback,
				OnListen: func(boundAddr string) {
					baseURL, baseErr := resolveWebLoginBaseURL("", boundAddr, hub.DefaultAddr)
					if baseErr != nil {
						baseURL = "http://" + boundAddr
					}
					errOut := cmd.ErrOrStderr()
					_, _ = fmt.Fprintf(errOut, "XTwin Hub Console listening on %s (press Ctrl+C to stop)\n", baseURL)
					if ticket, _, tErr := hub.MintLoginTicket(srv.AuthToken(), defaultWebLoginTicketTTL); tErr == nil {
						_, _ = fmt.Fprintf(errOut, "One-time login URL (valid 30s): %s/hub/login?ticket=%s\n", strings.TrimRight(baseURL, "/"), url.QueryEscape(ticket))
					}
					_, _ = fmt.Fprintln(errOut, "Run 'xtwin hub login-url' in another terminal whenever you need a fresh link.")
				},
			})
			if err != nil {
				return err
			}
			return srv.Serve(ctx)
		},
	}
	serveCmd.Flags().StringVar(&serveAddr, "addr", hub.DefaultAddr, "Listen address for the Hub Console")
	serveCmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false, "Allow binding the Hub listener on a non-loopback address")

	var (
		loginTTL     time.Duration
		loginAddr    string
		loginBaseURL string
	)
	loginURLCmd := &cobra.Command{
		Use:   "login-url",
		Short: "Mint a 30s single-use Hub Console login URL without exposing XTWIN_HUB_TOKEN",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if loginTTL <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
			}
			baseURL, err := resolveWebLoginBaseURL(loginBaseURL, loginAddr, hub.DefaultAddr)
			if err != nil {
				return err
			}
			tok, err := hub.LoadOrCreateHubToken("")
			if err != nil {
				return err
			}
			ticket, expiresAt, err := hub.MintLoginTicket(tok, loginTTL)
			if err != nil {
				return err
			}
			loginPath := "/hub/login?ticket=" + url.QueryEscape(ticket)
			return response.OK(ctx, map[string]any{
				"login_url":   strings.TrimRight(baseURL, "/") + loginPath,
				"path":        loginPath,
				"expires_at":  expiresAt,
				"ttl_seconds": int(loginTTL.Seconds()),
			})
		},
	}
	loginURLCmd.Flags().DurationVar(&loginTTL, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	loginURLCmd.Flags().StringVar(&loginAddr, "addr", hub.DefaultAddr, "Hub listen address override")
	loginURLCmd.Flags().StringVar(&loginBaseURL, "base-url", "", "Explicit http(s)://host:port base URL override")

	var revealToken bool
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Inspect the Hub Console Bearer token (masked by default; pass --reveal for raw token)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			tok := hub.ReadHubToken("")
			out := map[string]any{
				"configured":    tok != "",
				"auth_required": true,
			}
			if tok != "" {
				out["masked_token"] = maskWebToken(tok)
				if revealToken {
					out["token"] = tok
				}
			}
			return response.OK(cmd.Context(), out)
		},
	}
	tokenCmd.Flags().BoolVar(&revealToken, "reveal", false, "Include the raw Hub Bearer token in JSON output")

	hubCmd.AddCommand(serveCmd, loginURLCmd, tokenCmd)
	return hubCmd
}

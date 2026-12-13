package cli

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/cli/render"
	"github.com/double12gzh/xtwin/internal/hub"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/version"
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
					loginURL := ""
					if ticket, _, tErr := hub.MintLoginTicket(srv.AuthToken(), defaultWebLoginTicketTTL); tErr == nil {
						loginURL = fmt.Sprintf("%s/hub/login?ticket=%s", strings.TrimRight(baseURL, "/"), url.QueryEscape(ticket))
					}
					errOut := cmd.ErrOrStderr()
					if a.shouldShowBanner(cmd, errOut) {
						isTTY := isWriterTTY(errOut)
						banner := render.HubBanner(render.HubBannerOptions{
							Version:         version.Get(),
							ListenURL:       baseURL,
							LoginURL:        loginURL,
							LoginTTLSeconds: int(defaultWebLoginTicketTTL.Seconds()),
							Color:           render.ShouldUseColor(a.noColor, isTTY),
							TrueColor:       render.ShouldUseTrueColor(a.noColor, isTTY),
						})
						_, _ = io.WriteString(errOut, banner)
						return
					}
					_, _ = fmt.Fprintf(errOut, "XTwin Hub Console listening on %s (press Ctrl+C to stop)\n", baseURL)
					if loginURL != "" {
						_, _ = fmt.Fprintf(errOut, "One-time login URL (valid 30s): %s\n", loginURL)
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

	hubCmd.AddCommand(serveCmd, loginURLCmd, tokenCmd, a.newHubServiceCmd())
	return hubCmd
}

func buildHubServiceSpec(targetOS, addr string, allowNonLoopback bool) (service.Spec, error) {
	exe, err := os.Executable()
	if err != nil {
		return service.Spec{}, errcode.ErrInternal.Wrap(err)
	}
	return service.BuildHubSpec(targetOS, exe, addr, allowNonLoopback)
}

func (a *app) newHubServiceCmd() *cobra.Command {
	svcCmd := &cobra.Command{
		Use:   "service",
		Short: "Install, inspect, or remove the background OS daemon for Hub Console (io.xtwin.hub)",
	}

	var (
		svcAddr          string
		allowNonLoopback bool
		dryRun           bool
		loadNow          bool
		targetOS         string
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Generate (and optionally load) a launchd plist or systemd user unit for Hub Console",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			resolvedAddr := strings.TrimSpace(svcAddr)
			if resolvedAddr == "" {
				resolvedAddr = hub.DefaultAddr
			}
			spec, err := buildHubServiceSpec(targetOS, resolvedAddr, allowNonLoopback)
			if err != nil {
				return err
			}
			res, err := service.Install(ctx, spec, dryRun, loadNow)
			if err != nil {
				return err
			}
			if !dryRun {
				res["addr"] = resolvedAddr
				res["login_hint"] = "xtwin hub login-url"
			}
			return response.OK(ctx, res)
		},
	}
	installCmd.Flags().StringVar(&svcAddr, "addr", hub.DefaultAddr, "Listen address for the Hub Console daemon")
	installCmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false, "Allow binding the Hub daemon listener on a non-loopback address")
	installCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview generated service file without writing to OS directories")
	installCmd.Flags().BoolVar(&loadNow, "load", false, "Register and start the Hub daemon immediately via launchctl/systemctl")
	installCmd.Flags().StringVar(&targetOS, "os", runtime.GOOS, "Target OS format: darwin | linux")

	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Clear maintenance sentinel and start the installed Hub OS daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildHubServiceSpec(runtime.GOOS, hub.DefaultAddr, false)
			if err != nil {
				return err
			}
			res, err := service.Start(cmd.Context(), spec)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), res)
		},
	}

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the Hub OS daemon without uninstalling it",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildHubServiceSpec(runtime.GOOS, hub.DefaultAddr, false)
			if err != nil {
				return err
			}
			res, err := service.Stop(cmd.Context(), spec)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), res)
		},
	}

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the installed Hub OS daemon (stop cleanly then start)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildHubServiceSpec(runtime.GOOS, hub.DefaultAddr, false)
			if err != nil {
				return err
			}
			res, err := service.Restart(cmd.Context(), spec)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), res)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether the Hub OS daemon (io.xtwin.hub) is installed and running",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildHubServiceSpec(runtime.GOOS, hub.DefaultAddr, false)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), service.Status(cmd.Context(), spec))
		},
	}

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Unload and delete the Hub OS daemon service file",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildHubServiceSpec(runtime.GOOS, hub.DefaultAddr, false)
			if err != nil {
				return err
			}
			res, err := service.Uninstall(cmd.Context(), spec)
			if err != nil {
				return err
			}
			return response.OK(cmd.Context(), res)
		},
	}

	svcCmd.AddCommand(installCmd, startCmd, stopCmd, restartCmd, statusCmd, uninstallCmd)
	return svcCmd
}

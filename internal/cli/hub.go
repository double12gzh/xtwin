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
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/cli/render"
	"github.com/double12gzh/xtwin/internal/hub"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/version"
)

type hubLoginTicketResult struct {
	LoginURL         string
	Path             string
	ExpiresAt        string
	ExpiresInSeconds int
}

func mintHubLoginURL(baseURL, authToken string, ttl time.Duration) (hubLoginTicketResult, error) {
	if ttl <= 0 {
		return hubLoginTicketResult{}, errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
	}
	ticket, expiresAt, err := hub.MintLoginTicket(authToken, ttl)
	if err != nil {
		return hubLoginTicketResult{}, err
	}
	loginPath := "/hub/login?ticket=" + url.QueryEscape(ticket)
	return hubLoginTicketResult{
		LoginURL:         strings.TrimRight(baseURL, "/") + loginPath,
		Path:             loginPath,
		ExpiresAt:        expiresAt,
		ExpiresInSeconds: int(ttl.Seconds()),
	}, nil
}

func (a *app) newHubCmd() *cobra.Command {
	hubCmd := &cobra.Command{
		Use:   "hub",
		Short: "Serve or authenticate the read-only multi-workspace Hub Console",
	}

	hubCmd.AddCommand(
		a.newHubServeCmd(),
		a.newHubLoginURLCmd(),
		a.newHubOpenCmd(),
		a.newHubTokenCmd(),
		a.newHubServiceCmd(),
	)
	return hubCmd
}

func (a *app) newHubServeCmd() *cobra.Command {
	var (
		serveAddr        string
		allowNonLoopback bool
		openFlag         bool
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
					var ticketRes hubLoginTicketResult
					if minted, tErr := mintHubLoginURL(baseURL, srv.AuthToken(), defaultWebLoginTicketTTL); tErr == nil {
						ticketRes = minted
					}
					errOut := cmd.ErrOrStderr()
					if a.shouldShowBanner(cmd, errOut) {
						isTTY := isWriterTTY(errOut)
						banner := render.HubBanner(render.HubBannerOptions{
							Version:         version.Get(),
							ListenURL:       baseURL,
							LoginURL:        ticketRes.LoginURL,
							LoginTTLSeconds: int(defaultWebLoginTicketTTL.Seconds()),
							Color:           render.ShouldUseColor(a.noColor, isTTY),
							TrueColor:       render.ShouldUseTrueColor(a.noColor, isTTY),
						})
						_, _ = io.WriteString(errOut, banner)
					} else {
						_, _ = fmt.Fprintf(errOut, "XTwin Hub Console listening on %s (press Ctrl+C to stop)\n", baseURL)
						if ticketRes.LoginURL != "" {
							_, _ = fmt.Fprintf(errOut, "One-time login URL (valid 30s): %s\n", ticketRes.LoginURL)
						}
						_, _ = fmt.Fprintln(errOut, "Run 'xtwin hub login-url' in another terminal whenever you need a fresh link.")
					}
					if openFlag && ticketRes.LoginURL != "" {
						openRes := openBrowserWithFallback(ctx, ticketRes.LoginURL)
						if openRes.Opened {
							logger.Info(ctx, "opened hub console in default browser",
								zap.String("addr", boundAddr),
								zap.Int("expires_in_seconds", ticketRes.ExpiresInSeconds),
							)
							_, _ = fmt.Fprintf(errOut, "Opened Hub Console in default browser (valid %ds).\n", ticketRes.ExpiresInSeconds)
						} else {
							logger.Warn(ctx, "skipped or failed opening hub console in default browser",
								zap.String("addr", boundAddr),
								zap.String("notice", openRes.Notice),
							)
							_, _ = fmt.Fprintf(errOut, "%s\n", openRes.Notice)
						}
					}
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
	serveCmd.Flags().BoolVar(&openFlag, "open", false, "Open the Hub Console in the default browser with an auto-minted 30s login link")
	return serveCmd
}

func (a *app) newHubLoginURLCmd() *cobra.Command {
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
			ticketRes, err := mintHubLoginURL(baseURL, tok, loginTTL)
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
	loginURLCmd.Flags().DurationVar(&loginTTL, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	loginURLCmd.Flags().StringVar(&loginAddr, "addr", hub.DefaultAddr, "Hub listen address override")
	loginURLCmd.Flags().StringVar(&loginBaseURL, "base-url", "", "Explicit http(s)://host:port base URL override")
	return loginURLCmd
}

func (a *app) newHubOpenCmd() *cobra.Command {
	var (
		openTTL     time.Duration
		openAddr    string
		openBaseURL string
	)
	openCmd := &cobra.Command{
		Use:   "open",
		Short: "Mint a 30s single-use Hub Console login URL and open it in the default browser",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if openTTL <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--ttl must be positive")
			}
			baseURL, err := resolveWebLoginBaseURL(openBaseURL, openAddr, hub.DefaultAddr)
			if err != nil {
				return err
			}
			tok, err := hub.LoadOrCreateHubToken("")
			if err != nil {
				return err
			}
			ticketRes, err := mintHubLoginURL(baseURL, tok, openTTL)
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
			if openRes.Notice != "" {
				out["notice"] = openRes.Notice
			}
			return response.OK(ctx, out)
		},
	}
	openCmd.Flags().DurationVar(&openTTL, "ttl", defaultWebLoginTicketTTL, "Single-use login ticket time-to-live")
	openCmd.Flags().StringVar(&openAddr, "addr", hub.DefaultAddr, "Hub listen address override")
	openCmd.Flags().StringVar(&openBaseURL, "base-url", "", "Explicit http(s)://host:port base URL override")
	return openCmd
}

func (a *app) newHubTokenCmd() *cobra.Command {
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
	return tokenCmd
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

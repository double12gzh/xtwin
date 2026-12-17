package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	urlSchemeHTTP    = "http"
	urlSchemeHTTPS   = "https"
	browserOSDarwin  = "darwin"
	browserOSLinux   = "linux"
	browserOSWindows = "windows"
)

var (
	// openBrowserFunc is injectable for unit tests.
	openBrowserFunc = defaultOpenBrowser

	browserGOOS     = runtime.GOOS
	browserGetenv   = os.Getenv
	browserLookPath = exec.LookPath
	browserStartCmd = startBrowserCommand
)

type browserOpenResult struct {
	Opened bool
	Notice string
}

type browserHeadlessError struct {
	reason string
}

func (e *browserHeadlessError) Error() string {
	return e.reason
}

func validateBrowserURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errcode.ErrParamInvalid.WithMsg("browser URL must be a single-line http(s) URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != urlSchemeHTTP && parsed.Scheme != urlSchemeHTTPS) || strings.TrimSpace(parsed.Host) == "" {
		return "", errcode.ErrParamInvalid.WithMsg("invalid browser URL (expected http(s)://host[:port]/...)")
	}
	return trimmed, nil
}

func detectHeadlessBrowserReason(goos string, getenv func(string) string) string {
	if getenv == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(getenv("CI"))) {
	case "true", "1", "yes":
		return "CI environment detected"
	}
	if goos == browserOSLinux &&
		strings.TrimSpace(getenv("DISPLAY")) == "" &&
		strings.TrimSpace(getenv("WAYLAND_DISPLAY")) == "" {
		return "headless Linux environment (DISPLAY and WAYLAND_DISPLAY are unset)"
	}
	return ""
}

func browserOpenCommand(goos, targetURL string) (bin string, args []string, err error) {
	switch goos {
	case browserOSDarwin:
		return "open", []string{targetURL}, nil
	case browserOSLinux:
		return "xdg-open", []string{targetURL}, nil
	case browserOSWindows:
		return "rundll32", []string{"url.dll,FileProtocolHandler", targetURL}, nil
	default:
		return "", nil, fmt.Errorf("automatic browser open is unsupported on %s", goos)
	}
}

func startBrowserCommand(ctx context.Context, bin string, args ...string) error {
	if _, err := browserLookPath(bin); err != nil {
		return fmt.Errorf("browser launcher %q not found: %w", bin, err)
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), bin, args...) // #nosec G204 -- controlled OS browser launcher with validated http(s) URL
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed starting browser launcher %q: %w", bin, err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func defaultOpenBrowser(ctx context.Context, rawURL string) error {
	targetURL, err := validateBrowserURL(rawURL)
	if err != nil {
		return err
	}
	if reason := detectHeadlessBrowserReason(browserGOOS, browserGetenv); reason != "" {
		return &browserHeadlessError{reason: reason}
	}
	bin, args, err := browserOpenCommand(browserGOOS, targetURL)
	if err != nil {
		return err
	}
	return browserStartCmd(ctx, bin, args...)
}

func openBrowserWithFallback(ctx context.Context, rawURL string) browserOpenResult {
	if err := openBrowserFunc(ctx, rawURL); err != nil {
		var headlessErr *browserHeadlessError
		if errors.As(err, &headlessErr) {
			return browserOpenResult{
				Opened: false,
				Notice: fmt.Sprintf("browser auto-open skipped (%s); open the URL manually", headlessErr.reason),
			}
		}
		return browserOpenResult{
			Opened: false,
			Notice: fmt.Sprintf("could not open browser automatically (%s); open the URL manually", logger.RedactSecrets(err.Error())),
		}
	}
	return browserOpenResult{Opened: true}
}

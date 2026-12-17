// Package service generates and manages per-workspace OS daemon supervision files
// for macOS (launchd LaunchAgent) and Linux (systemd user units), supporting multi-workspace coexistence.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	osDarwin = "darwin"
	osLinux  = "linux"

	// SentinelFilename marks a workspace daemon as intentionally stopped for maintenance.
	SentinelFilename = ".manually-stopped"
	// HubServiceLabel is the OS service supervisor label used for `xtwin hub service`.
	HubServiceLabel = "io.xtwin.hub"
)

var (
	execCombinedOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput() // #nosec G204 -- controlled service supervisor commands
	}
	darwinBootoutTimeout    = 10 * time.Second
	darwinBootoutPoll       = 150 * time.Millisecond
	darwinBootstrapAttempts = 4
	darwinBootstrapBackoff  = 250 * time.Millisecond
	linuxLingerDir          = "/var/lib/systemd/linger"
	currentUsernameFunc     = defaultCurrentUsername
)

// Spec defines an isolated per-workspace OS daemon definition.
type Spec struct {
	GOOS         string `json:"goos"`
	Label        string `json:"label"`
	BinaryPath   string `json:"binary_path"`
	WorkspaceDir string `json:"workspace_dir"`
	LogDir       string `json:"log_dir"`
	ServiceFile  string `json:"service_file"`
	Content      string `json:"content"`
}

// BuildSpec constructs a cross-platform Spec for the given OS (defaults to runtime.GOOS).
func BuildSpec(goos, label, binPath, workspaceDir, logDir string) (Spec, error) {
	home, _ := os.UserHomeDir()
	return BuildSpecWithHome(goos, label, binPath, workspaceDir, logDir, home)
}

// BuildSpecWithHome constructs a cross-platform Spec using an explicit home directory for paths and tool probing.
func BuildSpecWithHome(goos, label, binPath, workspaceDir, logDir, homeDir string) (Spec, error) {
	return buildSpecArgsWithHome(goos, label, "XTwin Digital Twin Daemon ("+strings.TrimSpace(label)+")", binPath, workspaceDir, logDir, homeDir, []string{"serve", "--workspace", workspaceDir})
}

// BuildHubSpec constructs a cross-platform Spec for the host-local Hub Console daemon (`xtwin hub service`).
func BuildHubSpec(goos, binPath, addr string, allowNonLoopback bool) (Spec, error) {
	home, _ := os.UserHomeDir()
	return BuildHubSpecWithHome(goos, binPath, addr, allowNonLoopback, home)
}

// BuildHubSpecWithHome constructs a Hub Console daemon Spec using an explicit home directory.
func BuildHubSpecWithHome(goos, binPath, addr string, allowNonLoopback bool, homeDir string) (Spec, error) {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		return Spec{}, errcode.ErrParamMissing.WithMsg("home directory must not be empty for hub service")
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		return Spec{}, errcode.ErrParamInvalid.Wrap(err)
	}
	resolvedAddr := strings.TrimSpace(addr)
	if resolvedAddr == "" {
		resolvedAddr = "127.0.0.1:8070"
	}
	workDir := filepath.Join(absHome, ".xtwin", ".hub")
	logDir := filepath.Join(workDir, "logs")
	args := []string{"hub", "serve", "--addr", resolvedAddr}
	if allowNonLoopback {
		args = append(args, "--allow-non-loopback")
	}
	return buildSpecArgsWithHome(goos, HubServiceLabel, "XTwin Multi-Workspace Hub Daemon ("+HubServiceLabel+")", binPath, workDir, logDir, absHome, args)
}

func buildSpecArgsWithHome(goos, label, description, binPath, workspaceDir, logDir, homeDir string, args []string) (Spec, error) {
	if strings.TrimSpace(goos) == "" {
		goos = runtime.GOOS
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return Spec{}, errcode.ErrParamMissing.WithMsg("service label must not be empty")
	}
	absBin, err := filepath.Abs(binPath)
	if err != nil {
		return Spec{}, errcode.ErrParamInvalid.Wrap(err)
	}
	absWS, err := filepath.Abs(workspaceDir)
	if err != nil {
		return Spec{}, errcode.ErrParamInvalid.Wrap(err)
	}
	absLog, err := filepath.Abs(logDir)
	if err != nil {
		return Spec{}, errcode.ErrParamInvalid.Wrap(err)
	}
	home := strings.TrimSpace(homeDir)

	resolvedArgs := make([]string, len(args))
	copy(resolvedArgs, args)
	for i := 0; i < len(resolvedArgs)-1; i++ {
		if resolvedArgs[i] == "--workspace" && resolvedArgs[i+1] == workspaceDir {
			resolvedArgs[i+1] = absWS
		}
	}

	switch goos {
	case osDarwin:
		plistPath := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
		return Spec{
			GOOS:         osDarwin,
			Label:        label,
			BinaryPath:   absBin,
			WorkspaceDir: absWS,
			LogDir:       absLog,
			ServiceFile:  plistPath,
			Content:      renderLaunchdPlistArgsWithHome(label, absBin, absWS, absLog, home, resolvedArgs),
		}, nil
	case osLinux:
		unitPath := filepath.Join(home, ".config", "systemd", "user", label+".service")
		return Spec{
			GOOS:         osLinux,
			Label:        label,
			BinaryPath:   absBin,
			WorkspaceDir: absWS,
			LogDir:       absLog,
			ServiceFile:  unitPath,
			Content:      renderSystemdUnitArgsWithHome(label, description, absBin, absWS, absLog, home, resolvedArgs),
		}, nil
	default:
		return Spec{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported OS %q for service installer (supported: darwin, linux)", goos))
	}
}

// SentinelPath returns the maintenance sentinel lock path inside spec.WorkspaceDir.
func SentinelPath(spec Spec) string {
	ws := strings.TrimSpace(spec.WorkspaceDir)
	if ws == "" {
		return ""
	}
	return filepath.Join(ws, SentinelFilename)
}

// InstallOptions controls OS daemon installation behavior.
type InstallOptions struct {
	DryRun   bool
	Load     bool
	AllowTCC bool
}

// Install writes the OS service file (unless dryRun) and optionally loads/starts it.
// On macOS, TCC-protected paths fail closed unless InstallWithOptions is called with AllowTCC=true.
func Install(ctx context.Context, spec Spec, dryRun, load bool) (map[string]any, error) {
	return InstallWithOptions(ctx, spec, InstallOptions{DryRun: dryRun, Load: load})
}

// InstallWithOptions writes the OS service file using explicit options and the current user's home directory.
func InstallWithOptions(ctx context.Context, spec Spec, opts InstallOptions) (map[string]any, error) {
	home, _ := os.UserHomeDir()
	return InstallWithHomeOptions(ctx, spec, opts, home)
}

// InstallWithHome writes the OS service file using an explicit home directory
// with fail-closed macOS TCC protection and Linux systemd user linger warnings.
func InstallWithHome(ctx context.Context, spec Spec, dryRun, load bool, homeDir string) (map[string]any, error) {
	return InstallWithHomeOptions(ctx, spec, InstallOptions{DryRun: dryRun, Load: load}, homeDir)
}

// InstallWithHomeOptions writes the OS service file using explicit options and home directory.
// On macOS, TCC-protected paths (~/Documents, ~/Desktop, ~/Downloads) fail closed unless opts.AllowTCC is true.
func InstallWithHomeOptions(ctx context.Context, spec Spec, opts InstallOptions, homeDir string) (map[string]any, error) {
	tccPaths := CheckMacOSTCCPathsForOS(spec.GOOS, homeDir, spec.BinaryPath, spec.WorkspaceDir, spec.LogDir)
	if len(tccPaths) > 0 && !opts.AllowTCC {
		return nil, newMacOSTCCInstallError(spec, tccPaths)
	}
	lingerWarning := CheckLinuxLingerWarningForOS(spec.GOOS, currentUsernameFunc(), linuxLingerDir)
	attachWarnings := func(out map[string]any) map[string]any {
		if len(tccPaths) > 0 {
			out["tcc_protected_paths"] = tccPaths
			out["tcc_warning"] = "macOS launchd agents without Full Disk Access fail with EX_NOPERM (126) when accessing ~/Documents, ~/Desktop, or ~/Downloads; relocate workspace (e.g. ~/.xtwin/<name>) or grant Full Disk Access"
		}
		if lingerWarning != "" {
			out["linger_warning"] = lingerWarning
		}
		return out
	}
	if opts.DryRun {
		return attachWarnings(map[string]any{
			"dry_run":      true,
			"goos":         spec.GOOS,
			"label":        spec.Label,
			"service_file": spec.ServiceFile,
			"content":      spec.Content,
		}), nil
	}
	if strings.TrimSpace(spec.WorkspaceDir) != "" {
		if err := os.MkdirAll(spec.WorkspaceDir, 0o750); err != nil {
			return nil, errcode.ErrInternal.Wrap(err)
		}
	}
	if err := os.MkdirAll(spec.LogDir, 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if err := os.MkdirAll(filepath.Dir(spec.ServiceFile), 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if err := os.WriteFile(spec.ServiceFile, []byte(spec.Content), 0o600); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	loaded := false
	if opts.Load {
		if sp := SentinelPath(spec); sp != "" {
			_ = os.Remove(sp)
		}
		if err := loadService(ctx, spec); err != nil {
			return nil, err
		}
		loaded = true
	}
	return attachWarnings(map[string]any{
		"dry_run":      false,
		"goos":         spec.GOOS,
		"label":        spec.Label,
		"service_file": spec.ServiceFile,
		"loaded":       loaded,
	}), nil
}

func newMacOSTCCInstallError(spec Spec, tccPaths []string) error {
	src := strings.TrimSpace(spec.WorkspaceDir)
	if src == "" {
		src = "<src>"
	}
	suggestedName := strings.TrimPrefix(strings.TrimSpace(spec.Label), "io.xtwin.")
	if suggestedName == "" || suggestedName == "xtwin-workspace" {
		if base := filepath.Base(src); base != "" && base != "." && base != string(filepath.Separator) && base != "<src>" {
			suggestedName = base
		} else {
			suggestedName = "workspace"
		}
	}
	return errcode.ErrParamInvalid.
		WithMsg(fmt.Sprintf(
			"refusing to install macOS launchd service referencing TCC-protected path(s) (%s): launchd agents without Full Disk Access fail with EX_NOPERM (126)",
			strings.Join(tccPaths, ", "),
		)).
		WithHint(fmt.Sprintf(
			"publish a non-TCC runtime snapshot first: 'xtwin workspace publish --workspace %s --target ~/.xtwin/%s' (then run 'xtwin service install --workspace ~/.xtwin/%s'), or pass --allow-tcc if Full Disk Access is granted",
			src, suggestedName, suggestedName,
		))
}

// CheckLinuxLingerWarningForOS checks whether systemd user linger is enabled for username on Linux
// and returns an actionable warning when lingering is not detected.
func CheckLinuxLingerWarningForOS(goos, username, lingerDir string) string {
	if !strings.EqualFold(strings.TrimSpace(goos), osLinux) {
		return ""
	}
	cleanUser := strings.TrimSpace(username)
	cleanDir := strings.TrimSpace(lingerDir)
	if cleanUser != "" && cleanDir != "" {
		if _, err := os.Stat(filepath.Join(cleanDir, cleanUser)); err == nil {
			return ""
		}
	}
	if cleanUser != "" {
		return fmt.Sprintf("headless Linux servers require systemd user linger so the daemon survives SSH logout and starts on boot; run: sudo loginctl enable-linger %s", cleanUser)
	}
	return "headless Linux servers require systemd user linger so the daemon survives SSH logout and starts on boot; run: sudo loginctl enable-linger <user>"
}

func defaultCurrentUsername() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
		return strings.TrimSpace(u.Username)
	}
	return strings.TrimSpace(os.Getenv("USER"))
}

// CheckMacOSTCCPaths detects paths resolving inside macOS TCC-protected folders (~/Documents, ~/Desktop, ~/Downloads) on darwin.
func CheckMacOSTCCPaths(paths ...string) []string {
	home, _ := os.UserHomeDir()
	return CheckMacOSTCCPathsForOS(runtime.GOOS, home, paths...)
}

// CheckMacOSTCCPathsForOS detects paths resolving inside ~/Documents, ~/Desktop, or ~/Downloads when goos == "darwin".
func CheckMacOSTCCPathsForOS(goos, homeDir string, paths ...string) []string {
	if !strings.EqualFold(strings.TrimSpace(goos), osDarwin) {
		return nil
	}
	trimmedHome := strings.TrimSpace(homeDir)
	if trimmedHome == "" {
		return nil
	}
	resolvedHome := evalSymlinksWithFallback(trimmedHome)
	protectedRoots := []string{
		evalSymlinksWithFallback(filepath.Join(resolvedHome, "Documents")),
		evalSymlinksWithFallback(filepath.Join(resolvedHome, "Desktop")),
		evalSymlinksWithFallback(filepath.Join(resolvedHome, "Downloads")),
	}

	seen := make(map[string]struct{}, len(paths))
	var flagged []string
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		resolved := evalSymlinksWithFallback(p)
		for _, root := range protectedRoots {
			if resolved == root || strings.HasPrefix(resolved, root+string(filepath.Separator)) {
				cleanOrig := filepath.Clean(p)
				if _, dup := seen[cleanOrig]; !dup {
					seen[cleanOrig] = struct{}{}
					flagged = append(flagged, cleanOrig)
				}
				break
			}
		}
	}
	return flagged
}

func evalSymlinksWithFallback(rawPath string) string {
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		abs = filepath.Clean(rawPath)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return filepath.Clean(resolved)
	}
	// Walk upward to the nearest existing ancestor so symlinks on parent directories are resolved even when child path doesn't exist yet.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

// Stop stops the workspace daemon without uninstalling its service file and creates a `.manually-stopped` sentinel lock.
func Stop(ctx context.Context, spec Spec) (map[string]any, error) {
	sentinelPath := SentinelPath(spec)
	if sentinelPath == "" {
		return nil, errcode.ErrParamMissing.WithMsg("workspace_dir is required to manage maintenance sentinel")
	}

	_, statErr := os.Stat(spec.ServiceFile)
	installed := statErr == nil
	if installed {
		switch spec.GOOS {
		case osDarwin:
			uid := strconv.Itoa(os.Getuid())
			target := "gui/" + uid + "/" + spec.Label
			_, _ = execCombinedOutput(ctx, "launchctl", "bootout", target)
			if err := waitDarwinServiceUnloaded(ctx, target); err != nil {
				return nil, err
			}
		case osLinux:
			if out, err := execCombinedOutput(ctx, "systemctl", "--user", "stop", spec.Label+".service"); err != nil {
				// Confirm whether the service is actually still active before failing.
				if activeOut, activeErr := execCombinedOutput(ctx, "systemctl", "--user", "is-active", spec.Label+".service"); activeErr == nil && strings.TrimSpace(string(activeOut)) == "active" {
					return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("systemctl stop failed: %s", logger.RedactSecrets(strings.TrimSpace(string(out))))).Wrap(err)
				}
			}
		default:
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported OS %q for service stop", spec.GOOS))
		}
	}

	if err := writeSentinelFile(sentinelPath, spec.Label); err != nil {
		return nil, err
	}
	return map[string]any{
		"goos":             spec.GOOS,
		"label":            spec.Label,
		"service_file":     spec.ServiceFile,
		"installed":        installed,
		"stopped":          true,
		"manually_stopped": true,
		"sentinel_file":    sentinelPath,
	}, nil
}

// Start clears the `.manually-stopped` maintenance sentinel and starts the installed workspace daemon.
func Start(ctx context.Context, spec Spec) (map[string]any, error) {
	if _, err := os.Stat(spec.ServiceFile); err != nil {
		if os.IsNotExist(err) {
			return nil, errcode.ErrConfigNotFound.
				WithMsg(fmt.Sprintf("service file not found: %s", spec.ServiceFile)).
				WithHint("run 'xtwin service install' before starting the daemon")
		}
		return nil, errcode.ErrInternal.Wrap(err)
	}

	sentinelPath := SentinelPath(spec)
	wasManuallyStopped := false
	if sentinelPath != "" {
		if _, err := os.Stat(sentinelPath); err == nil {
			wasManuallyStopped = true
		}
		if err := os.Remove(sentinelPath); err != nil && !os.IsNotExist(err) {
			return nil, errcode.ErrInternal.WithMsg("failed removing .manually-stopped sentinel").Wrap(err)
		}
	}

	switch spec.GOOS {
	case osDarwin:
		uid := strconv.Itoa(os.Getuid())
		if err := loadDarwinService(ctx, "gui/"+uid, spec); err != nil {
			return nil, err
		}
	case osLinux:
		_, _ = execCombinedOutput(ctx, "systemctl", "--user", "daemon-reload")
		if out, err := execCombinedOutput(ctx, "systemctl", "--user", "start", spec.Label+".service"); err != nil {
			return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("systemctl start failed: %s", logger.RedactSecrets(strings.TrimSpace(string(out))))).Wrap(err)
		}
	default:
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported OS %q for service start", spec.GOOS))
	}

	return map[string]any{
		"goos":                 spec.GOOS,
		"label":                spec.Label,
		"service_file":         spec.ServiceFile,
		"started":              true,
		"manually_stopped":     false,
		"was_manually_stopped": wasManuallyStopped,
		"sentinel_file":        sentinelPath,
	}, nil
}

// Restart stops an installed workspace daemon cleanly and starts it again.
func Restart(ctx context.Context, spec Spec) (map[string]any, error) {
	if _, err := os.Stat(spec.ServiceFile); err != nil {
		if os.IsNotExist(err) {
			return nil, errcode.ErrConfigNotFound.
				WithMsg(fmt.Sprintf("service file not found: %s", spec.ServiceFile)).
				WithHint("run 'xtwin service install' before restarting the daemon")
		}
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if _, err := Stop(ctx, spec); err != nil {
		return nil, err
	}
	startRes, err := Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	st := Status(ctx, spec)
	out := map[string]any{
		"goos":                 spec.GOOS,
		"label":                spec.Label,
		"service_file":         spec.ServiceFile,
		"restarted":            true,
		"started":              startRes["started"],
		"manually_stopped":     false,
		"was_manually_stopped": startRes["was_manually_stopped"],
		"running":              st["running"],
		"detail":               st["detail"],
	}
	if pid, ok := st["pid"]; ok {
		out["pid"] = pid
	}
	return out, nil
}

func writeSentinelFile(sentinelPath, label string) error {
	dir := filepath.Dir(sentinelPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	payload, _ := json.MarshalIndent(map[string]any{
		"label":      label,
		"stopped_at": time.Now().UTC().Format(time.RFC3339),
		"reason":     "manual_stop",
	}, "", "  ")
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".manually-stopped-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := os.Rename(tmpName, sentinelPath); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return nil
}

// Uninstall unloads (best-effort) and deletes this workspace's OS service file.
func Uninstall(ctx context.Context, spec Spec) (map[string]any, error) {
	switch spec.GOOS {
	case osDarwin:
		uid := strconv.Itoa(os.Getuid())
		_, _ = execCombinedOutput(ctx, "launchctl", "bootout", "gui/"+uid+"/"+spec.Label)
	case osLinux:
		_, _ = execCombinedOutput(ctx, "systemctl", "--user", "disable", "--now", spec.Label+".service")
	}
	removed := false
	if err := os.Remove(spec.ServiceFile); err == nil {
		removed = true
	} else if !os.IsNotExist(err) {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if sp := SentinelPath(spec); sp != "" {
		_ = os.Remove(sp)
	}
	return map[string]any{
		"label":        spec.Label,
		"service_file": spec.ServiceFile,
		"removed":      removed,
	}, nil
}

// Status checks whether this workspace's OS service file exists, whether `.manually-stopped` is present,
// and whether the supervisor reports the daemon as loaded/running.
func Status(ctx context.Context, spec Spec) map[string]any {
	_, statErr := os.Stat(spec.ServiceFile)
	installed := statErr == nil
	sentinelPath := SentinelPath(spec)
	manuallyStopped := false
	if sentinelPath != "" {
		_, sErr := os.Stat(sentinelPath)
		manuallyStopped = sErr == nil
	}
	running := false
	pid := 0
	detail := "not installed"

	if installed {
		switch spec.GOOS {
		case osDarwin:
			uid := strconv.Itoa(os.Getuid())
			out, err := execCombinedOutput(ctx, "launchctl", "print", "gui/"+uid+"/"+spec.Label)
			switch {
			case err == nil:
				running = strings.Contains(string(out), "state = running")
				if running {
					pid = parseLaunchctlPID(string(out))
					detail = "launchd agent running"
				} else {
					detail = "launchd agent loaded"
				}
			case manuallyStopped:
				detail = "manually stopped (maintenance sentinel present)"
			default:
				detail = "plist installed but not loaded"
			}
		case osLinux:
			out, err := execCombinedOutput(ctx, "systemctl", "--user", "is-active", spec.Label+".service")
			detail = strings.TrimSpace(string(out))
			running = err == nil && detail == "active"
			if running {
				if pidOut, pidErr := execCombinedOutput(ctx, "systemctl", "--user", "show", "-p", "MainPID", "--value", spec.Label+".service"); pidErr == nil {
					if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(pidOut))); convErr == nil && parsed > 0 {
						pid = parsed
					}
				}
			}
			if !running && manuallyStopped {
				detail = "manually stopped (maintenance sentinel present)"
			}
		}
	} else if manuallyStopped {
		detail = "not installed (maintenance sentinel present)"
	}
	res := map[string]any{
		"goos":             spec.GOOS,
		"label":            spec.Label,
		"service_file":     spec.ServiceFile,
		"installed":        installed,
		"running":          running,
		"manually_stopped": manuallyStopped,
		"sentinel_file":    sentinelPath,
		"detail":           detail,
	}
	if pid > 0 {
		res["pid"] = pid
	}
	return res
}

func parseLaunchctlPID(output string) int {
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "pid =") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "pid ="))
		if pid, err := strconv.Atoi(val); err == nil && pid > 0 {
			return pid
		}
	}
	return 0
}

func loadService(ctx context.Context, spec Spec) error {
	switch spec.GOOS {
	case osDarwin:
		uid := strconv.Itoa(os.Getuid())
		return loadDarwinService(ctx, "gui/"+uid, spec)
	case osLinux:
		_, _ = execCombinedOutput(ctx, "systemctl", "--user", "daemon-reload")
		if out, err := execCombinedOutput(ctx, "systemctl", "--user", "enable", "--now", spec.Label+".service"); err != nil {
			return errcode.ErrInternal.WithMsg(fmt.Sprintf("systemctl enable failed: %s", logger.RedactSecrets(strings.TrimSpace(string(out))))).Wrap(err)
		}
		return nil
	default:
		return errcode.ErrParamInvalid.WithMsg("unsupported OS")
	}
}

func loadDarwinService(ctx context.Context, domain string, spec Spec) error {
	target := domain + "/" + spec.Label
	_, _ = execCombinedOutput(ctx, "launchctl", "bootout", target)
	if err := waitDarwinServiceUnloaded(ctx, target); err != nil {
		return err
	}

	var (
		lastOut []byte
		lastErr error
	)
	attempts := darwinBootstrapAttempts
	if attempts < 1 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		lastOut, lastErr = execCombinedOutput(ctx, "launchctl", "bootstrap", domain, spec.ServiceFile)
		if lastErr == nil {
			return nil
		}
		if i == attempts-1 || !isTransientLaunchctlBootstrapErr(string(lastOut), lastErr) {
			break
		}
		delay := darwinBootstrapBackoff * time.Duration(i+1)
		if err := sleepWithContext(ctx, delay); err != nil {
			return errcode.ErrInternal.WithMsg("launchctl bootstrap canceled").Wrap(err)
		}
	}
	return errcode.ErrInternal.WithMsg(fmt.Sprintf("launchctl bootstrap failed: %s", logger.RedactSecrets(strings.TrimSpace(string(lastOut))))).Wrap(lastErr)
}

func waitDarwinServiceUnloaded(ctx context.Context, target string) error {
	deadline := time.Now().Add(darwinBootoutTimeout)
	for {
		if !isDarwinServiceLoaded(ctx, target) {
			return nil
		}
		if time.Now().After(deadline) {
			return nil
		}
		if err := sleepWithContext(ctx, darwinBootoutPoll); err != nil {
			return errcode.ErrInternal.WithMsg("launchctl bootout wait canceled").Wrap(err)
		}
	}
}

func isDarwinServiceLoaded(ctx context.Context, target string) bool {
	_, err := execCombinedOutput(ctx, "launchctl", "print", target)
	return err == nil
}

func isTransientLaunchctlBootstrapErr(out string, err error) bool {
	combined := strings.ToLower(out)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(combined, "input/output error") || strings.Contains(combined, "bootstrap failed: 5")
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func renderLaunchdPlistArgsWithHome(label, binPath, wsDir, logDir, home string, args []string) string {
	logPath := filepath.Join(logDir, "daemon.log")
	pathEnv := buildServicePathForHome(home, os.Getenv("PATH"), os.Getenv("NVM_DIR"), os.Getenv("NVM_BIN"))
	progArgs := make([]string, 0, 1+len(args))
	progArgs = append(progArgs, "    <string>"+xmlEscape(binPath)+"</string>")
	for _, a := range args {
		progArgs = append(progArgs, "    <string>"+xmlEscape(a)+"</string>")
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s
  </array>
  <key>WorkingDirectory</key>
  <string>%s</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>%s</string>
    <key>PATH</key>
    <string>%s</string>
    <key>DWS_DISABLE_KEYCHAIN</key>
    <string>1</string>
    <key>LARKSUITE_CLI_NO_UPDATE_NOTIFIER</key>
    <string>1</string>
    <key>LARKSUITE_CLI_NO_SKILLS_NOTIFIER</key>
    <string>1</string>
    <key>XTWIN_LOG_CONSOLE</key>
    <string>false</string>
  </dict>
  <key>Umask</key>
  <integer>63</integer>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, xmlEscape(label), strings.Join(progArgs, "\n"), xmlEscape(wsDir), xmlEscape(home), xmlEscape(pathEnv), xmlEscape(logPath), xmlEscape(logPath))
}

func buildServicePathForHome(homeDir, pathEnv, nvmDirEnv, nvmBinEnv string) string {
	seen := make(map[string]struct{})
	parts := make([]string, 0, 16)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		parts = append(parts, clean)
	}
	for _, seg := range strings.Split(pathEnv, string(os.PathListSeparator)) {
		add(seg)
	}
	if home := strings.TrimSpace(homeDir); home != "" {
		add(filepath.Join(home, ".local", "bin"))
	}
	if nb := strings.TrimSpace(nvmBinEnv); nb != "" {
		add(nb)
	}
	for _, nvmDir := range candidateNVMDirs(homeDir, nvmDirEnv) {
		for _, binDir := range probeNVMNodeBins(nvmDir) {
			add(binDir)
		}
	}
	for _, fallback := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(fallback)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func candidateNVMDirs(homeDir, nvmDirEnv string) []string {
	var dirs []string
	if d := strings.TrimSpace(nvmDirEnv); d != "" {
		dirs = append(dirs, d)
	}
	if home := strings.TrimSpace(homeDir); home != "" {
		defaultNVM := filepath.Join(home, ".nvm")
		if len(dirs) == 0 || filepath.Clean(dirs[0]) != filepath.Clean(defaultNVM) {
			dirs = append(dirs, defaultNVM)
		}
	}
	return dirs
}

func probeNVMNodeBins(nvmDir string) []string {
	var bins []string
	currentBin := filepath.Join(nvmDir, "current", "bin")
	if info, err := os.Stat(currentBin); err == nil && info.IsDir() {
		bins = append(bins, currentBin)
	}
	versionsDir := filepath.Join(nvmDir, "versions", "node")
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return bins
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, ver := range names {
		binDir := filepath.Join(versionsDir, ver, "bin")
		if info, statErr := os.Stat(binDir); statErr == nil && info.IsDir() {
			bins = append(bins, binDir)
		}
	}
	return bins
}

func renderSystemdUnitArgsWithHome(label, description, binPath, wsDir, logDir, home string, args []string) string {
	logPath := filepath.Join(logDir, "daemon.log")
	pathEnv := buildServicePathForHome(home, os.Getenv("PATH"), os.Getenv("NVM_DIR"), os.Getenv("NVM_BIN"))
	if strings.TrimSpace(description) == "" {
		description = fmt.Sprintf("XTwin Digital Twin Daemon (%s)", label)
	}
	cmdParts := make([]string, 0, 1+len(args))
	cmdParts = append(cmdParts, quoteSystemdExecArg(binPath))
	for _, a := range args {
		cmdParts = append(cmdParts, quoteSystemdExecArg(a))
	}
	return fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target

[Service]
Type=simple
UMask=0077
Environment=XTWIN_LOG_CONSOLE=false
Environment=DWS_DISABLE_KEYCHAIN=1
Environment=LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1
Environment=LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1
Environment="PATH=%s"
WorkingDirectory=%s
ExecStart=%s
Restart=on-failure
RestartSec=5
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, description, escapeSystemdEnvValue(pathEnv), wsDir, strings.Join(cmdParts, " "), logPath, logPath)
}

func quoteSystemdExecArg(arg string) string {
	if arg == "" {
		return `""`
	}
	needsQuote := false
	for _, r := range arg {
		if unicode.IsSpace(r) || r == '"' || r == '\'' || r == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return arg
	}
	return `"` + escapeSystemdEnvValue(arg) + `"`
}

func escapeSystemdEnvValue(val string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return replacer.Replace(val)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

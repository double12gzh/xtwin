// Package service generates and manages per-workspace OS daemon supervision files
// for macOS (launchd LaunchAgent) and Linux (systemd user units), supporting multi-workspace coexistence.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	osDarwin = "darwin"
	osLinux  = "linux"
)

var (
	execCombinedOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput() // #nosec G204 -- controlled service supervisor commands
	}
	darwinBootoutTimeout    = 10 * time.Second
	darwinBootoutPoll       = 150 * time.Millisecond
	darwinBootstrapAttempts = 4
	darwinBootstrapBackoff  = 250 * time.Millisecond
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
	home, _ := os.UserHomeDir()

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
			Content:      renderLaunchdPlist(label, absBin, absWS, absLog),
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
			Content:      renderSystemdUnit(label, absBin, absWS, absLog),
		}, nil
	default:
		return Spec{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported OS %q for service installer (supported: darwin, linux)", goos))
	}
}

// Install writes the OS service file (unless dryRun) and optionally loads/starts it.
func Install(ctx context.Context, spec Spec, dryRun, load bool) (map[string]any, error) {
	home, _ := os.UserHomeDir()
	return InstallWithHome(ctx, spec, dryRun, load, home)
}

// InstallWithHome writes the OS service file and attaches macOS TCC protected-path warning metadata when applicable.
func InstallWithHome(ctx context.Context, spec Spec, dryRun, load bool, homeDir string) (map[string]any, error) {
	tccPaths := CheckMacOSTCCPathsForOS(spec.GOOS, homeDir, spec.BinaryPath, spec.WorkspaceDir, spec.LogDir)
	attachTCC := func(out map[string]any) map[string]any {
		if len(tccPaths) > 0 {
			out["tcc_protected_paths"] = tccPaths
			out["tcc_warning"] = "macOS launchd agents without Full Disk Access fail with EX_NOPERM (126) when accessing ~/Documents, ~/Desktop, or ~/Downloads; relocate workspace (e.g. ~/.xtwin/<name>) or grant Full Disk Access"
		}
		return out
	}
	if dryRun {
		return attachTCC(map[string]any{
			"dry_run":      true,
			"goos":         spec.GOOS,
			"label":        spec.Label,
			"service_file": spec.ServiceFile,
			"content":      spec.Content,
		}), nil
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
	if load {
		if err := loadService(ctx, spec); err != nil {
			return nil, err
		}
		loaded = true
	}
	return attachTCC(map[string]any{
		"dry_run":      false,
		"goos":         spec.GOOS,
		"label":        spec.Label,
		"service_file": spec.ServiceFile,
		"loaded":       loaded,
	}), nil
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

// Uninstall unloads (best-effort) and deletes this workspace's OS service file.
func Uninstall(ctx context.Context, spec Spec) (map[string]any, error) {
	switch spec.GOOS {
	case osDarwin:
		uid := strconv.Itoa(os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+uid+"/"+spec.Label).Run() // #nosec G204
	case osLinux:
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", spec.Label+".service").Run() // #nosec G204
	}
	removed := false
	if err := os.Remove(spec.ServiceFile); err == nil {
		removed = true
	} else if !os.IsNotExist(err) {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return map[string]any{
		"label":        spec.Label,
		"service_file": spec.ServiceFile,
		"removed":      removed,
	}, nil
}

// Status checks whether this workspace's OS service file exists and whether the supervisor reports it loaded.
func Status(ctx context.Context, spec Spec) map[string]any {
	_, statErr := os.Stat(spec.ServiceFile)
	installed := statErr == nil
	running := false
	detail := "not installed"

	if installed {
		switch spec.GOOS {
		case osDarwin:
			uid := strconv.Itoa(os.Getuid())
			cmd := exec.CommandContext(ctx, "launchctl", "print", "gui/"+uid+"/"+spec.Label) // #nosec G204
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			if err := cmd.Run(); err == nil {
				running = strings.Contains(out.String(), "state = running")
				detail = "launchd agent loaded"
				if running {
					detail = "launchd agent running"
				}
			} else {
				detail = "plist installed but not loaded"
			}
		case osLinux:
			cmd := exec.CommandContext(ctx, "systemctl", "--user", "is-active", spec.Label+".service") // #nosec G204
			out, err := cmd.CombinedOutput()
			detail = strings.TrimSpace(string(out))
			running = err == nil && detail == "active"
		}
	}
	return map[string]any{
		"goos":         spec.GOOS,
		"label":        spec.Label,
		"service_file": spec.ServiceFile,
		"installed":    installed,
		"running":      running,
		"detail":       detail,
	}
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

func renderLaunchdPlist(label, binPath, wsDir, logDir string) string {
	logPath := filepath.Join(logDir, "daemon.log")
	home, _ := os.UserHomeDir()
	pathEnv := buildServicePath()
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>serve</string>
    <string>--workspace</string>
    <string>%s</string>
  </array>
  <key>WorkingDirectory</key>
  <string>%s</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>%s</string>
    <key>PATH</key>
    <string>%s</string>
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
`, xmlEscape(label), xmlEscape(binPath), xmlEscape(wsDir), xmlEscape(wsDir), xmlEscape(home), xmlEscape(pathEnv), xmlEscape(logPath), xmlEscape(logPath))
}

func buildServicePath() string {
	seen := make(map[string]struct{})
	parts := make([]string, 0, 12)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		parts = append(parts, dir)
	}
	for _, seg := range strings.Split(os.Getenv("PATH"), string(os.PathListSeparator)) {
		add(seg)
	}
	for _, fallback := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(fallback)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func renderSystemdUnit(label, binPath, wsDir, logDir string) string {
	logPath := filepath.Join(logDir, "daemon.log")
	return fmt.Sprintf(`[Unit]
Description=XTwin Digital Twin Daemon (%s)
After=network-online.target

[Service]
Type=simple
UMask=0077
Environment=XTWIN_LOG_CONSOLE=false
WorkingDirectory=%s
ExecStart=%s serve --workspace %s
Restart=on-failure
RestartSec=5
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, label, wsDir, binPath, wsDir, logPath, logPath)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

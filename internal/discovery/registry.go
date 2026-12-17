package discovery

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// RegistryPath returns the path to ~/.xtwin/workspaces.yaml for homeDir (defaulting to os.UserHomeDir).
func RegistryPath(homeDir string) (string, error) {
	home, err := resolveHomeDir(homeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(home, xtwinDotDirName, registryFilename), nil
}

// ReadDefaultWorkspace reads the optional default_workspace setting from ~/.xtwin/workspaces.yaml.
// Returns ("", nil) when the registry file does not exist or default_workspace is unset.
func ReadDefaultWorkspace(homeDir string) (string, error) {
	regPath, err := RegistryPath(homeDir)
	if err != nil {
		return "", err
	}
	rf, exists, err := loadRegistryFile(regPath)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	return strings.TrimSpace(rf.DefaultWorkspace), nil
}

// WriteDefaultWorkspace atomically updates default_workspace in ~/.xtwin/workspaces.yaml
// with 0600 permissions while preserving any existing workspaces entries.
func WriteDefaultWorkspace(homeDir, workspaceRef string) error {
	regPath, err := RegistryPath(homeDir)
	if err != nil {
		return err
	}
	dotDir := filepath.Dir(regPath)
	if fi, lErr := os.Lstat(dotDir); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to write registry under non-directory or symlink %s", dotDir))
		}
	} else if !os.IsNotExist(lErr) {
		return errcode.ErrInternal.Wrap(lErr)
	}
	if err := os.MkdirAll(dotDir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}

	rf, _, err := loadRegistryFile(regPath)
	if err != nil {
		return err
	}
	rf.DefaultWorkspace = strings.TrimSpace(workspaceRef)

	data, err := yaml.Marshal(&rf)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return writeFileAtomic(regPath, data, 0o600)
}

// SetDefaultWorkspaceIfUnset writes workspaceRef as default_workspace only when no default is currently set.
// Returns (true, nil) if it wrote the default, or (false, nil) if a default was already configured.
func SetDefaultWorkspaceIfUnset(homeDir, workspaceRef string) (bool, error) {
	trimmed := strings.TrimSpace(workspaceRef)
	if trimmed == "" {
		return false, errcode.ErrParamMissing.WithMsg("workspace reference must not be empty")
	}
	cur, err := ReadDefaultWorkspace(homeDir)
	if err != nil {
		return false, err
	}
	if cur != "" {
		return false, nil
	}
	if err := WriteDefaultWorkspace(homeDir, trimmed); err != nil {
		return false, err
	}
	return true, nil
}

// ResolveDefaultWorkspace reads and resolves default_workspace from ~/.xtwin/workspaces.yaml.
// It supports absolute/relative paths, ~/... paths, @alias references, and bare aliases.
// Returns empty strings and nil error when default_workspace is unset.
func ResolveDefaultWorkspace(ctx context.Context, opts Options) (rawRef, resolvedDir, alias string, err error) {
	home, err := resolveHomeDir(opts.HomeDir)
	if err != nil {
		return "", "", "", err
	}
	rawRef, err = ReadDefaultWorkspace(home)
	if err != nil || rawRef == "" {
		return rawRef, "", "", err
	}

	opts.HomeDir = home
	if strings.HasPrefix(rawRef, "@") {
		wsInfo, rErr := ResolveAlias(ctx, rawRef, opts)
		if rErr != nil {
			return rawRef, "", "", rErr
		}
		return rawRef, wsInfo.RuntimeDir, wsInfo.Alias, nil
	}
	if looksLikeWorkspacePath(rawRef) {
		return rawRef, expandHome(rawRef, home), "", nil
	}
	wsInfo, rErr := ResolveAlias(ctx, rawRef, opts)
	if rErr == nil {
		return rawRef, wsInfo.RuntimeDir, wsInfo.Alias, nil
	}
	if fi, statErr := os.Stat(canonicalPath(rawRef)); statErr == nil && fi.IsDir() {
		return rawRef, canonicalPath(rawRef), "", nil
	}
	return rawRef, "", "", rErr
}

// ResolveWorkspaceSelector resolves a user-supplied <alias|path> selector (for `xtwin workspace use`)
// and verifies that the target directory contains an XTwin config file.
func ResolveWorkspaceSelector(ctx context.Context, rawSelector string, opts Options) (resolvedDir, alias string, err error) {
	selector := strings.TrimSpace(rawSelector)
	if selector == "" {
		return "", "", errcode.ErrParamMissing.WithMsg("workspace alias or path must not be empty")
	}
	home, err := resolveHomeDir(opts.HomeDir)
	if err != nil {
		return "", "", err
	}
	opts.HomeDir = home

	if strings.HasPrefix(selector, "@") {
		wsInfo, rErr := ResolveAlias(ctx, selector, opts)
		if rErr != nil {
			return "", "", rErr
		}
		if !HasWorkspaceConfig(wsInfo.RuntimeDir) {
			return "", "", errcode.ErrConfigNotFound.
				WithMsg(fmt.Sprintf("workspace %q at %s has no config.yaml", selector, wsInfo.RuntimeDir)).
				WithHint("run 'xtwin init' or pass a valid workspace directory")
		}
		return wsInfo.RuntimeDir, wsInfo.Alias, nil
	}

	if looksLikeWorkspacePath(selector) {
		candidate := expandHome(selector, home)
		if !HasWorkspaceConfig(candidate) {
			return "", "", errcode.ErrConfigNotFound.
				WithMsg(fmt.Sprintf("no XTwin config.yaml found in %s", candidate)).
				WithHint("pass a directory containing config.yaml or run 'xtwin workspace list' to see available workspaces")
		}
		matchedAlias := lookupAliasByDir(ctx, candidate, opts)
		return candidate, matchedAlias, nil
	}

	wsInfo, rErr := ResolveAlias(ctx, selector, opts)
	if rErr == nil {
		if !HasWorkspaceConfig(wsInfo.RuntimeDir) {
			return "", "", errcode.ErrConfigNotFound.
				WithMsg(fmt.Sprintf("workspace %q at %s has no config.yaml", selector, wsInfo.RuntimeDir)).
				WithHint("run 'xtwin init' or pass a valid workspace directory")
		}
		return wsInfo.RuntimeDir, wsInfo.Alias, nil
	}

	candidate := canonicalPath(selector)
	if HasWorkspaceConfig(candidate) {
		matchedAlias := lookupAliasByDir(ctx, candidate, opts)
		return candidate, matchedAlias, nil
	}
	return "", "", rErr
}

// HasWorkspaceConfig reports whether dir contains an XTwin configuration file.
func HasWorkspaceConfig(dir string) bool {
	clean := strings.TrimSpace(dir)
	if clean == "" {
		return false
	}
	for _, rel := range []string{"config.yaml", "config.yml", filepath.Join("config", "config.yaml")} {
		if fi, err := os.Stat(filepath.Join(clean, rel)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// LookupAliasByDir returns the discovered workspace alias for runtimeDir when available.
func LookupAliasByDir(ctx context.Context, runtimeDir string, opts Options) string {
	return lookupAliasByDir(ctx, runtimeDir, opts)
}

func lookupAliasByDir(ctx context.Context, runtimeDir string, opts Options) string {
	target := canonicalPath(runtimeDir)
	if target == "" {
		return ""
	}
	rep, err := Discover(ctx, opts)
	if err != nil || rep == nil {
		return ""
	}
	for _, ws := range rep.Workspaces {
		if canonicalPath(ws.RuntimeDir) == target {
			return ws.Alias
		}
	}
	return ""
}

func looksLikeWorkspacePath(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	return trimmed == "~" || trimmed == "." || trimmed == ".." ||
		strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) ||
		strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") ||
		filepath.IsAbs(trimmed) || strings.ContainsAny(trimmed, `/\`)
}

func resolveHomeDir(homeDir string) (string, error) {
	home := strings.TrimSpace(homeDir)
	if home != "" {
		return home, nil
	}
	resolved, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(resolved) == "" {
		return "", errcode.ErrInternal.WithMsg("failed resolving home directory").Wrap(err)
	}
	return strings.TrimSpace(resolved), nil
}

func loadRegistryFile(path string) (registryFile, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return registryFile{}, false, nil
		}
		return registryFile{}, false, errcode.ErrInternal.Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return registryFile{}, false, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to read non-regular or symlinked registry file %s", path))
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- Lstat-verified regular registry file
	if err != nil {
		return registryFile{}, false, errcode.ErrInternal.Wrap(err)
	}
	var rf registryFile
	if strings.TrimSpace(string(raw)) != "" {
		if err := yaml.Unmarshal(raw, &rf); err != nil {
			return registryFile{}, false, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", path, err)).Wrap(err)
		}
	}
	return rf, true, nil
}

func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".workspaces-*.tmp")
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
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Chmod(perm); err != nil {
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
	if err := os.Rename(tmpName, targetPath); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return nil
}

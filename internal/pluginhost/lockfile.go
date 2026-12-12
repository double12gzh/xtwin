package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// LockfileName is the canonical lockfile filename for XTwin plugins and L1 skill packs.
	LockfileName = "plugins.lock.json"
	// LockfileSchemaVersion is the current JSON schema version for plugins.lock.json.
	LockfileSchemaVersion = 1

	// AuditStatusPassed indicates the locked plugin passed security scanning cleanly.
	AuditStatusPassed = "passed"
	// AuditStatusAttentionRequired indicates the plugin raised non-redline findings requiring attention.
	AuditStatusAttentionRequired = "attention_required"
	// AuditStatusHighRisk indicates the plugin triggered high-risk or redline findings.
	AuditStatusHighRisk = "high_risk"
	// AuditStatusUnaudited indicates the plugin was locked without passing a security audit.
	AuditStatusUnaudited = "unaudited"

	// SourceTypeDir marks a filesystem plugin directory under plugins_dir.
	SourceTypeDir = "dir"
	// SourceTypeInline marks an inline plugin manifest defined in config.yaml.
	SourceTypeInline = "inline"

	// Lock violation reason codes.
	ViolationHashMismatch    = "hash_mismatch"
	ViolationVersionMismatch = "version_mismatch"
	ViolationUnaudited       = "unaudited"
	ViolationUnlocked        = "unlocked"
	ViolationMissingFromDisk = "missing_from_disk"
	ViolationSecurityRedline = "security_redline"
)

// Lockfile represents plugins.lock.json pinning plugin versions, SHA-256 digests, and audit status.
type Lockfile struct {
	SchemaVersion int                     `json:"schema_version"`
	GeneratedAt   string                  `json:"generated_at"`
	Plugins       map[string]LockedPlugin `json:"plugins"`
}

// LockedPlugin captures deterministic integrity and audit metadata for one plugin or L1 skill pack.
type LockedPlugin struct {
	Name        string              `json:"name"`
	Version     string              `json:"version"`
	Kind        sdk.PluginKind      `json:"kind"`
	Transport   sdk.PluginTransport `json:"transport"`
	SourceType  string              `json:"source_type"`
	SourceRel   string              `json:"source_rel,omitempty"`
	SHA256      string              `json:"sha256"`
	Files       map[string]string   `json:"files,omitempty"`
	AuditStatus string              `json:"audit_status"`
	RiskScore   int                 `json:"risk_score"`
	AuditedAt   string              `json:"audited_at,omitempty"`
}

// PluginDigest holds the computed current digest and file map for a discovered plugin manifest.
type PluginDigest struct {
	Name       string
	Version    string
	Kind       sdk.PluginKind
	Transport  sdk.PluginTransport
	SourceType string
	SourceRel  string
	PluginDir  string
	SHA256     string
	Files      map[string]string
}

// LockViolation describes one integrity, audit, or presence mismatch against plugins.lock.json.
type LockViolation struct {
	Plugin   string   `json:"plugin"`
	Reason   string   `json:"reason"`
	Detail   string   `json:"detail"`
	Hint     string   `json:"hint,omitempty"`
	Modified []string `json:"modified,omitempty"`
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
}

// LockVerificationReport summarizes offline verification of workspace plugins against plugins.lock.json.
type LockVerificationReport struct {
	OK             bool            `json:"ok"`
	Lockfile       string          `json:"lockfile"`
	EnforceOnLoad  bool            `json:"enforce_on_load"`
	PluginCount    int             `json:"plugin_count"`
	VerifiedCount  int             `json:"verified_count"`
	ViolationCount int             `json:"violation_count"`
	Violations     []LockViolation `json:"violations,omitempty"`
}

// ResolveLockfilePathForRead resolves the lockfile path to read for cfg.
func ResolveLockfilePathForRead(cfg *config.Config) string {
	return resolveLockfilePath(cfg)
}

// ResolveLockfilePathForWrite resolves the canonical lockfile path to write for cfg.
func ResolveLockfilePathForWrite(cfg *config.Config) string {
	return resolveLockfilePath(cfg)
}

func resolveLockfilePath(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	if explicit := strings.TrimSpace(cfg.Security.LockfilePath); explicit != "" {
		return filepath.Clean(explicit)
	}
	var pluginsCand, wsCand string
	if pDir := strings.TrimSpace(cfg.Workspace.PluginsDir); pDir != "" {
		pluginsCand = filepath.Join(pDir, LockfileName)
	}
	if wsRoot := strings.TrimSpace(cfg.WorkspaceRoot); wsRoot != "" {
		wsCand = filepath.Join(wsRoot, LockfileName)
	}
	if pluginsCand != "" && pathExistsLstat(pluginsCand) {
		return pluginsCand
	}
	if wsCand != "" && pathExistsLstat(wsCand) {
		return wsCand
	}
	if pluginsCand != "" {
		return pluginsCand
	}
	return wsCand
}

func pathExistsLstat(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// ReadLockfile loads and validates plugins.lock.json from path.
// It returns (lockfile, exists, err) so callers can distinguish missing optional lockfiles from corrupt ones.
func ReadLockfile(path string) (Lockfile, bool, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return Lockfile{}, false, nil
	}
	fi, err := os.Lstat(trimmed)
	if err != nil {
		if os.IsNotExist(err) {
			return Lockfile{}, false, nil
		}
		return Lockfile{}, false, errcode.ErrPluginInvalid.
			WithMsg(fmt.Sprintf("failed inspecting lockfile %s: %v", trimmed, err)).
			Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return Lockfile{}, true, errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("lockfile %s must be a regular non-symlink file", trimmed)).
			WithHint("restore a clean lockfile via 'xtwin plugin rollback' or regenerate via 'xtwin plugin lock'")
	}
	raw, readErr := os.ReadFile(trimmed) // #nosec G304 -- Lstat-verified regular lockfile
	if readErr != nil {
		return Lockfile{}, true, errcode.ErrPluginInvalid.
			WithMsg(fmt.Sprintf("failed reading lockfile %s: %v", trimmed, readErr)).
			Wrap(readErr)
	}
	var lf Lockfile
	if jsonErr := json.Unmarshal(raw, &lf); jsonErr != nil {
		return Lockfile{}, true, errcode.ErrPluginInvalid.
			WithMsg(fmt.Sprintf("invalid JSON in lockfile %s: %v", trimmed, jsonErr)).
			WithHint("restore a valid lockfile via 'xtwin plugin rollback' or regenerate via 'xtwin plugin lock'").
			Wrap(jsonErr)
	}
	if lf.SchemaVersion != LockfileSchemaVersion {
		return Lockfile{}, true, errcode.ErrPluginInvalid.
			WithMsg(fmt.Sprintf("unsupported lockfile schema_version %d in %s (expected %d)", lf.SchemaVersion, trimmed, LockfileSchemaVersion)).
			WithHint("regenerate lockfile via 'xtwin plugin lock'")
	}
	if lf.Plugins == nil {
		lf.Plugins = make(map[string]LockedPlugin)
	}
	return lf, true, nil
}

// DiscoverManifests discovers all L1/L2 plugin manifests in plugins_dir and inline config.yaml entries.
func DiscoverManifests(cfg *config.Config) ([]sdk.PluginManifest, error) {
	if cfg == nil {
		return nil, nil
	}
	manifests, err := discoverManifests(cfg.Workspace.PluginsDir)
	if err != nil {
		return nil, err
	}
	for _, inline := range cfg.Plugins {
		if inline.SourcePath == "" {
			inline.SourcePath = cfg.ConfigPath
		}
		manifests = append(manifests, inline)
	}
	return manifests, nil
}

// ComputePluginDigest computes a deterministic SHA-256 digest and normalized metadata for manifest m.
func ComputePluginDigest(m sdk.PluginManifest, cfg *config.Config) (PluginDigest, error) {
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if name == "" {
		return PluginDigest{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin manifest %s missing name", m.SourcePath))
	}
	version := strings.TrimSpace(m.Version)
	if version == "" {
		version = "0.0.0"
	}
	transport := m.Transport
	if transport == "" {
		transport = sdk.TransportDeclarative
	}
	kind := m.Kind
	if kind == "" && transport == sdk.TransportDeclarative {
		kind = sdk.PluginKindPack
	}

	isDirManifest := m.SourcePath != "" && strings.EqualFold(filepath.Base(m.SourcePath), "plugin.yaml")
	if isDirManifest {
		pluginDir := filepath.Dir(m.SourcePath)
		files, aggSHA, err := computeDirDigest(pluginDir, name)
		if err != nil {
			return PluginDigest{}, err
		}
		sourceRel := computePluginSourceRel(pluginDir, cfg)
		return PluginDigest{
			Name:       name,
			Version:    version,
			Kind:       kind,
			Transport:  transport,
			SourceType: SourceTypeDir,
			SourceRel:  sourceRel,
			PluginDir:  pluginDir,
			SHA256:     aggSHA,
			Files:      files,
		}, nil
	}

	normalized := m
	normalized.Name = name
	normalized.Version = version
	normalized.Kind = kind
	normalized.Transport = transport
	normalized.SourcePath = ""
	raw, err := json.Marshal(normalized)
	if err != nil {
		return PluginDigest{}, errcode.ErrInternal.Wrap(err)
	}
	sum := sha256.Sum256(raw)
	return PluginDigest{
		Name:       name,
		Version:    version,
		Kind:       kind,
		Transport:  transport,
		SourceType: SourceTypeInline,
		SourceRel:  "config.yaml",
		SHA256:     hex.EncodeToString(sum[:]),
	}, nil
}

func computePluginSourceRel(pluginDir string, cfg *config.Config) string {
	if cfg != nil {
		if wsRoot := strings.TrimSpace(cfg.WorkspaceRoot); wsRoot != "" {
			if rel, err := filepath.Rel(wsRoot, pluginDir); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
		if pDir := strings.TrimSpace(cfg.Workspace.PluginsDir); pDir != "" {
			if rel, err := filepath.Rel(pDir, pluginDir); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
	}
	return filepath.Base(pluginDir)
}

func computeDirDigest(pluginDir, pluginName string) (map[string]string, string, error) {
	info, err := os.Lstat(pluginDir)
	if err != nil {
		return nil, "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q directory not accessible: %v", pluginName, err)).Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, "", errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("plugin %q directory %s must be a real non-symlink directory", pluginName, pluginDir)).
			WithHint("remove symlinks inside plugins/ and re-lock via 'xtwin plugin lock'")
	}

	files := make(map[string]string)
	walkErr := filepath.WalkDir(pluginDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("symlink %q is disallowed inside plugin %q", path, pluginName)).
				WithHint("replace symlink with a regular file or run 'xtwin plugin rollback'")
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "__pycache__", ".plugin-snapshots":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".DS_Store" {
			return nil
		}
		fi, lErr := os.Lstat(path)
		if lErr != nil {
			return errcode.ErrPluginInvalid.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("non-regular or symlink file %q is disallowed inside plugin %q", path, pluginName)).
				WithHint("replace with a regular file or run 'xtwin plugin rollback'")
		}
		rel, rErr := filepath.Rel(pluginDir, path)
		if rErr != nil {
			return errcode.ErrInternal.Wrap(rErr)
		}
		raw, readErr := os.ReadFile(path) // #nosec G304 -- Lstat-verified regular file within pluginDir
		if readErr != nil {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed reading plugin file %q: %v", path, readErr)).Wrap(readErr)
		}
		sum := sha256.Sum256(raw)
		files[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if walkErr != nil {
		return nil, "", walkErr
	}

	return files, aggregateFilesSHA256(files), nil
}

func aggregateFilesSHA256(files map[string]string) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%s:%s\n", k, files[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func diffDigestFiles(lockedFiles, currentFiles map[string]string) (modified, added, removed []string) {
	for rel, curHash := range currentFiles {
		lockedHash, ok := lockedFiles[rel]
		if !ok {
			added = append(added, rel)
			continue
		}
		if lockedHash != curHash {
			modified = append(modified, rel)
		}
	}
	for rel := range lockedFiles {
		if _, ok := currentFiles[rel]; !ok {
			removed = append(removed, rel)
		}
	}
	sort.Strings(modified)
	sort.Strings(added)
	sort.Strings(removed)
	return modified, added, removed
}

func formatFileDiffSummary(modified, added, removed []string) string {
	var parts []string
	if len(modified) > 0 {
		parts = append(parts, "modified=["+strings.Join(modified, ",")+"]")
	}
	if len(added) > 0 {
		parts = append(parts, "added=["+strings.Join(added, ",")+"]")
	}
	if len(removed) > 0 {
		parts = append(parts, "removed=["+strings.Join(removed, ",")+"]")
	}
	if len(parts) == 0 {
		return "digest mismatch"
	}
	return strings.Join(parts, " ")
}

// VerifyPluginsAgainstLockfile verifies all workspace/config plugins against the specified (or resolved) lockfile.
func VerifyPluginsAgainstLockfile(ctx context.Context, cfg *config.Config, lockfilePath string) (LockVerificationReport, error) {
	resolvedPath := strings.TrimSpace(lockfilePath)
	if resolvedPath == "" {
		resolvedPath = ResolveLockfilePathForRead(cfg)
	}
	enforce := cfg != nil && cfg.Security.EnforceOnLoad
	lf, exists, readErr := ReadLockfile(resolvedPath)
	if readErr != nil {
		return LockVerificationReport{
			OK:            false,
			Lockfile:      resolvedPath,
			EnforceOnLoad: enforce,
		}, readErr
	}
	if !exists {
		return LockVerificationReport{
				OK:            false,
				Lockfile:      resolvedPath,
				EnforceOnLoad: enforce,
			}, errcode.ErrPluginInvalid.
				WithMsg(fmt.Sprintf("lockfile not found: %s", resolvedPath)).
				WithHint("run 'xtwin plugin lock' to audit plugins and generate plugins.lock.json")
	}

	manifests, err := DiscoverManifests(cfg)
	if err != nil {
		return LockVerificationReport{}, err
	}
	violations, _, inspectErr := inspectPluginsAgainstLockfile(ctx, cfg, manifests, lf, true)
	if inspectErr != nil {
		return LockVerificationReport{}, inspectErr
	}

	verifiedCount := len(manifests) - countViolatingManifests(manifests, violations)
	if verifiedCount < 0 {
		verifiedCount = 0
	}
	return LockVerificationReport{
		OK:             len(violations) == 0,
		Lockfile:       resolvedPath,
		EnforceOnLoad:  enforce,
		PluginCount:    len(manifests),
		VerifiedCount:  verifiedCount,
		ViolationCount: len(violations),
		Violations:     violations,
	}, nil
}

func countViolatingManifests(manifests []sdk.PluginManifest, violations []LockViolation) int {
	bad := make(map[string]struct{}, len(violations))
	for _, v := range violations {
		bad[v.Plugin] = struct{}{}
	}
	n := 0
	for _, m := range manifests {
		name := strings.ToLower(strings.TrimSpace(m.Name))
		if _, isBad := bad[name]; isBad {
			n++
		}
	}
	return n
}

func enforceLoadSecurityGate(ctx context.Context, cfg *config.Config, manifests []sdk.PluginManifest, lf Lockfile, lockExists bool) error {
	if len(manifests) == 0 && (!lockExists || len(lf.Plugins) == 0) {
		return nil
	}
	violations, _, err := inspectPluginsAgainstLockfile(ctx, cfg, manifests, lf, lockExists)
	if err != nil {
		return err
	}
	if len(violations) == 0 {
		return nil
	}
	first := violations[0]
	baseErr := errcode.ErrSecurityHighRisk
	if first.Reason == ViolationMissingFromDisk {
		baseErr = errcode.ErrPluginInvalid
	}
	msg := first.Detail
	if len(violations) > 1 {
		msg = fmt.Sprintf("%s (+%d more plugin verification failure(s))", first.Detail, len(violations)-1)
	}
	hint := first.Hint
	if hint == "" {
		hint = "run 'xtwin plugin verify', remediate findings via 'xtwin security scan', or restore via 'xtwin plugin rollback'"
	}
	return baseErr.WithMsg(msg).WithHint(hint)
}

func inspectPluginsAgainstLockfile(
	ctx context.Context,
	cfg *config.Config,
	manifests []sdk.PluginManifest,
	lf Lockfile,
	lockExists bool,
) ([]LockViolation, map[string]PluginDigest, error) {
	digests := make(map[string]PluginDigest, len(manifests))
	var violations []LockViolation
	seen := make(map[string]struct{}, len(manifests))

	for _, m := range manifests {
		dig, err := ComputePluginDigest(m, cfg)
		if err != nil {
			var ec *errcode.ErrCode
			if errors.As(err, &ec) && ec.Code == errcode.ErrSecurityHighRisk.Code {
				name := strings.ToLower(strings.TrimSpace(m.Name))
				if name == "" {
					name = filepath.Base(filepath.Dir(m.SourcePath))
				}
				seen[name] = struct{}{}
				violations = append(violations, LockViolation{
					Plugin: name,
					Reason: ViolationSecurityRedline,
					Detail: ec.Msg,
					Hint:   ec.ActionHint,
				})
				continue
			}
			return nil, nil, err
		}
		digests[dig.Name] = dig
		seen[dig.Name] = struct{}{}

		if !lockExists {
			v := checkUnlockedPlugin(ctx, m, dig)
			violations = append(violations, v)
			continue
		}
		locked, isLocked := lf.Plugins[dig.Name]
		if !isLocked {
			v := checkUnlockedPlugin(ctx, m, dig)
			violations = append(violations, v)
			continue
		}

		if dig.SHA256 != locked.SHA256 {
			mod, add, rem := diffDigestFiles(locked.Files, dig.Files)
			diffSummary := formatFileDiffSummary(mod, add, rem)
			reason := ViolationHashMismatch
			detail := fmt.Sprintf("plugin %q failed lockfile SHA-256 verification (%s): expected %s, got %s",
				dig.Name, diffSummary, shortHex(locked.SHA256), shortHex(dig.SHA256))
			hint := "restore prior locked snapshot with 'xtwin plugin rollback', or audit changes with 'xtwin security scan' and re-lock via 'xtwin plugin lock'"
			if redlineMsg, redlineHint := runStaticGateOnPlugin(ctx, m, dig); redlineMsg != "" {
				reason = ViolationSecurityRedline
				detail = fmt.Sprintf("%s; %s", detail, redlineMsg)
				hint = redlineHint
			}
			violations = append(violations, LockViolation{
				Plugin:   dig.Name,
				Reason:   reason,
				Detail:   detail,
				Hint:     hint,
				Modified: mod,
				Added:    add,
				Removed:  rem,
			})
			continue
		}

		if locked.Version != "" && dig.Version != locked.Version {
			violations = append(violations, LockViolation{
				Plugin: dig.Name,
				Reason: ViolationVersionMismatch,
				Detail: fmt.Sprintf("plugin %q version %q does not match locked version %q", dig.Name, dig.Version, locked.Version),
				Hint:   "re-lock via 'xtwin plugin lock' or restore via 'xtwin plugin rollback'",
			})
			continue
		}

		if locked.AuditStatus != AuditStatusPassed {
			statusLabel := locked.AuditStatus
			if statusLabel == "" {
				statusLabel = AuditStatusUnaudited
			}
			violations = append(violations, LockViolation{
				Plugin: dig.Name,
				Reason: ViolationUnaudited,
				Detail: fmt.Sprintf("plugin %q has un-approved audit status %q in %s", dig.Name, statusLabel, LockfileName),
				Hint:   "audit the plugin via 'xtwin security scan' and re-lock cleanly via 'xtwin plugin lock'",
			})
		}
	}

	if lockExists {
		lockedNames := make([]string, 0, len(lf.Plugins))
		for name := range lf.Plugins {
			lockedNames = append(lockedNames, name)
		}
		sort.Strings(lockedNames)
		for _, name := range lockedNames {
			if _, ok := seen[name]; !ok {
				violations = append(violations, LockViolation{
					Plugin: name,
					Reason: ViolationMissingFromDisk,
					Detail: fmt.Sprintf("locked plugin %q in %s is missing from workspace", name, LockfileName),
					Hint:   "restore missing plugin via 'xtwin plugin rollback' or refresh lockfile via 'xtwin plugin lock'",
				})
			}
		}
	}

	return violations, digests, nil
}

func checkUnlockedPlugin(ctx context.Context, m sdk.PluginManifest, dig PluginDigest) LockViolation {
	if redlineMsg, redlineHint := runStaticGateOnPlugin(ctx, m, dig); redlineMsg != "" {
		return LockViolation{
			Plugin: dig.Name,
			Reason: ViolationSecurityRedline,
			Detail: fmt.Sprintf("unlocked plugin %q blocked: %s", dig.Name, redlineMsg),
			Hint:   redlineHint,
		}
	}
	return LockViolation{
		Plugin: dig.Name,
		Reason: ViolationUnlocked,
		Detail: fmt.Sprintf("plugin %q is not locked or audited in %s", dig.Name, LockfileName),
		Hint:   "audit with 'xtwin security scan' and lock with 'xtwin plugin lock'",
	}
}

func runStaticGateOnPlugin(ctx context.Context, m sdk.PluginManifest, dig PluginDigest) (string, string) {
	if dig.SourceType == SourceTypeDir && dig.PluginDir != "" {
		res, err := security.EvaluateLoadGate(ctx, dig.PluginDir)
		if err != nil {
			var ec *errcode.ErrCode
			if errors.As(err, &ec) {
				return ec.Msg, ec.ActionHint
			}
			return err.Error(), ""
		}
		if !res.Allowed {
			return res.BlockReason, ""
		}
		return "", ""
	}
	if dig.SourceType == SourceTypeInline {
		if uni := guard.DetectInvisibleUnicode(m.Endpoint + " " + m.Description + " " + strings.Join(m.Command, " ")); uni.HasAny() {
			return fmt.Sprintf("invisible or bidirectional Unicode control characters detected in inline plugin %q (%s)",
				dig.Name, strings.Join(uni.CodePoints, ", ")), "remove hidden Unicode control characters from config.yaml and re-lock via 'xtwin plugin lock'"
		}
		if len(m.Command) > 0 {
			cmdPath := strings.TrimSpace(m.Command[0])
			if cmdPath != "" && pathExistsLstat(cmdPath) {
				if _, err := security.EvaluateLoadGate(ctx, cmdPath); err != nil {
					var ec *errcode.ErrCode
					if errors.As(err, &ec) {
						return ec.Msg, ec.ActionHint
					}
					return err.Error(), ""
				}
			}
		}
	}
	return "", ""
}

func shortHex(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}

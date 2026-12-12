package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	pluginSnapshotsDirName  = "plugin-snapshots"
	pluginSnapshotIndexFile = "index.json"
	pluginSnapshotMetaFile  = "snapshot-meta.json"
	defaultKeepSnapshots    = 10
	dirGit                  = ".git"
	dirPluginSnapshotsDot   = ".plugin-snapshots"
)

type pluginSnapshotIndex struct {
	CurrentID string   `json:"current_id,omitempty"`
	Snapshots []string `json:"snapshots"`
}

type pluginSnapshotMeta struct {
	SnapshotID     string            `json:"snapshot_id"`
	CreatedAt      string            `json:"created_at"`
	PluginsDir     string            `json:"plugins_dir,omitempty"`
	LockfileSHA256 string            `json:"lockfile_sha256"`
	PluginCount    int               `json:"plugin_count"`
	PluginDirs     map[string]string `json:"plugin_dirs,omitempty"`
}

func (a *app) newPluginLockCmd() *cobra.Command {
	var (
		lockfileFlag string
		skipAudit    bool
		noSnapshot   bool
		keep         int
	)
	cmd := &cobra.Command{
		Use:   "lock",
		Short: "Audit plugins and L1 skill packs, record plugins.lock.json, and save an atomic rollback snapshot",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if keep < 1 {
				return errcode.ErrParamInvalid.WithMsg("--keep must be >= 1")
			}
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			res, err := executePluginLock(ctx, cfg, lockfileFlag, skipAudit, noSnapshot, keep)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	cmd.Flags().StringVar(&lockfileFlag, "lockfile", "", "Override path to plugins.lock.json")
	cmd.Flags().BoolVar(&skipAudit, "skip-audit", false, "Record digests with audit_status=unaudited without running static security scan")
	cmd.Flags().BoolVar(&noSnapshot, "no-snapshot", false, "Update plugins.lock.json without writing a rollback snapshot")
	cmd.Flags().IntVar(&keep, "keep", defaultKeepSnapshots, "Maximum number of plugin rollback snapshots to retain")
	return cmd
}

func (a *app) newPluginVerifyCmd() *cobra.Command {
	var lockfileFlag string
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify workspace plugins and L1 skill packs against plugins.lock.json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			lockPath := resolveExplicitOrConfigLockfile(cfg, lockfileFlag, false)
			report, err := pluginhost.VerifyPluginsAgainstLockfile(ctx, cfg, lockPath)
			if err != nil {
				return err
			}
			if !report.OK {
				return emitPluginVerifyFailure(ctx, report)
			}
			return response.OK(ctx, map[string]any{
				"lockfile":        report.Lockfile,
				"enforce_on_load": report.EnforceOnLoad,
				"plugin_count":    report.PluginCount,
				"verified_count":  report.VerifiedCount,
				"violation_count": 0,
				"violations":      []pluginhost.LockViolation{},
			})
		},
	}
	cmd.Flags().StringVar(&lockfileFlag, "lockfile", "", "Override path to plugins.lock.json")
	return cmd
}

func (a *app) newPluginRollbackCmd() *cobra.Command {
	var (
		lockfileFlag string
		snapshotID   string
		previous     bool
	)
	cmd := &cobra.Command{
		Use:   "rollback",
		Short: "Atomically restore plugins/ and plugins.lock.json from a prior locked snapshot",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			res, err := executePluginRollback(ctx, cfg, lockfileFlag, snapshotID, previous)
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}
	cmd.Flags().StringVar(&lockfileFlag, "lockfile", "", "Override path to plugins.lock.json")
	cmd.Flags().StringVar(&snapshotID, "snapshot", "", "Restore a specific snapshot ID")
	cmd.Flags().BoolVar(&previous, "previous", false, "Roll back to the snapshot preceding the current active snapshot")
	return cmd
}

func emitPluginVerifyFailure(ctx context.Context, report pluginhost.LockVerificationReport) error {
	errObj := errcode.ErrSecurityHighRisk.
		WithMsg(fmt.Sprintf("plugin lockfile verification failed with %d violation(s)", report.ViolationCount)).
		WithHint("inspect violations; restore locked state with 'xtwin plugin rollback' or audit and re-lock via 'xtwin plugin lock'")

	payload := map[string]any{
		"ok":              false,
		"code":            errObj.Code,
		"category":        errObj.Category,
		"error":           errObj.Msg,
		"action_hint":     errObj.ActionHint,
		"lockfile":        report.Lockfile,
		"enforce_on_load": report.EnforceOnLoad,
		"plugin_count":    report.PluginCount,
		"verified_count":  report.VerifiedCount,
		"violation_count": report.ViolationCount,
		"violations":      report.Violations,
	}
	if writeErr := response.JSON(ctx, payload); writeErr != nil {
		return writeErr
	}
	return &ExitError{
		Code:    errObj.EffectiveExitCode(),
		Printed: true,
		Err:     errObj,
	}
}

func resolveExplicitOrConfigLockfile(cfg *config.Config, flagPath string, forWrite bool) string {
	trimmed := strings.TrimSpace(flagPath)
	if trimmed != "" {
		if !filepath.IsAbs(trimmed) && cfg != nil && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
			return filepath.Clean(filepath.Join(cfg.WorkspaceRoot, trimmed))
		}
		abs, err := filepath.Abs(trimmed)
		if err == nil {
			return abs
		}
		return filepath.Clean(trimmed)
	}
	if forWrite {
		return pluginhost.ResolveLockfilePathForWrite(cfg)
	}
	return pluginhost.ResolveLockfilePathForRead(cfg)
}

func resolvePluginSnapshotRoot(cfg *config.Config, lockPath string) string {
	if cfg != nil {
		if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
			return filepath.Join(dataDir, pluginSnapshotsDirName)
		}
		if wsRoot := strings.TrimSpace(cfg.WorkspaceRoot); wsRoot != "" {
			return filepath.Join(wsRoot, "data", pluginSnapshotsDirName)
		}
	}
	return filepath.Join(filepath.Dir(lockPath), "."+pluginSnapshotsDirName)
}

func executePluginLock(
	ctx context.Context,
	cfg *config.Config,
	lockfileFlag string,
	skipAudit bool,
	noSnapshot bool,
	keep int,
) (map[string]any, error) {
	lockPath := resolveExplicitOrConfigLockfile(cfg, lockfileFlag, true)
	if strings.TrimSpace(lockPath) == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("cannot resolve plugins.lock.json path without workspace_root or plugins_dir")
	}
	if fi, lErr := os.Lstat(lockPath); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("lockfile path %s must be a regular non-symlink file", lockPath))
		}
	}

	manifests, err := pluginhost.DiscoverManifests(cfg)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	lockedPlugins := make(map[string]pluginhost.LockedPlugin, len(manifests))
	digests := make(map[string]pluginhost.PluginDigest, len(manifests))

	for _, m := range manifests {
		dig, digErr := pluginhost.ComputePluginDigest(m, cfg)
		if digErr != nil {
			return nil, digErr
		}
		if _, dup := digests[dig.Name]; dup {
			return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("duplicate plugin name %q discovered while locking", dig.Name))
		}
		digests[dig.Name] = dig

		auditStatus := pluginhost.AuditStatusUnaudited
		riskScore := 0
		auditedAt := ""

		if !skipAudit {
			var scanErr error
			auditStatus, riskScore, scanErr = auditPluginForLock(ctx, m, dig)
			if scanErr != nil {
				return nil, scanErr
			}
			auditedAt = now
		}

		lockedPlugins[dig.Name] = pluginhost.LockedPlugin{
			Name:        dig.Name,
			Version:     dig.Version,
			Kind:        dig.Kind,
			Transport:   dig.Transport,
			SourceType:  dig.SourceType,
			SourceRel:   dig.SourceRel,
			SHA256:      dig.SHA256,
			Files:       dig.Files,
			AuditStatus: auditStatus,
			RiskScore:   riskScore,
			AuditedAt:   auditedAt,
		}
	}

	lf := pluginhost.Lockfile{
		SchemaVersion: pluginhost.LockfileSchemaVersion,
		GeneratedAt:   now,
		Plugins:       lockedPlugins,
	}
	lockBytes, err := marshalIndentedJSON(lf)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	var snapshotID string
	if !noSnapshot {
		snapRoot := resolvePluginSnapshotRoot(cfg, lockPath)
		var snapErr error
		snapshotID, snapErr = savePluginSnapshot(cfg, snapRoot, lockBytes, digests, keep)
		if snapErr != nil {
			return nil, snapErr
		}
	}

	if err := writeFileAtomic(lockPath, lockBytes, 0o600); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(lockedPlugins))
	for name := range lockedPlugins {
		names = append(names, name)
	}
	sort.Strings(names)
	summary := make([]pluginhost.LockedPlugin, 0, len(names))
	for _, name := range names {
		summary = append(summary, lockedPlugins[name])
	}

	return map[string]any{
		"lockfile":        lockPath,
		"lockfile_sha256": sha256HexBytes(lockBytes),
		"snapshot_id":     snapshotID,
		"enforce_on_load": cfg.Security.EnforceOnLoad,
		"plugin_count":    len(lockedPlugins),
		"plugins":         summary,
	}, nil
}

func auditPluginForLock(ctx context.Context, m sdk.PluginManifest, dig pluginhost.PluginDigest) (string, int, error) {
	if dig.SourceType == pluginhost.SourceTypeDir {
		rep, err := security.Scan(ctx, dig.PluginDir, security.ScanOptions{WithLLM: false})
		if err != nil {
			return "", 0, err
		}
		if rep.Verdict != security.VerdictPassed {
			return "", rep.RiskScore, errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("plugin %q failed pre-lock security audit (verdict=%s, risk_score=%d, findings=%d)",
					dig.Name, rep.Verdict, rep.RiskScore, len(rep.Findings))).
				WithHint(fmt.Sprintf("inspect with 'xtwin security scan %s' and remediate findings before locking", dig.PluginDir))
		}
		return pluginhost.AuditStatusPassed, rep.RiskScore, nil
	}

	if uni := guard.DetectInvisibleUnicode(m.Endpoint + " " + m.Description + " " + strings.Join(m.Command, " ")); uni.HasAny() {
		return "", 80, errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("inline plugin %q contains invisible or bidirectional Unicode control characters (%s)",
				dig.Name, strings.Join(uni.CodePoints, ", "))).
			WithHint("remove hidden Unicode control characters from config.yaml before locking")
	}
	if len(m.Command) > 0 {
		cmdPath := strings.TrimSpace(m.Command[0])
		if cmdPath != "" {
			if fi, lErr := os.Lstat(cmdPath); lErr == nil && !fi.IsDir() {
				rep, err := security.Scan(ctx, cmdPath, security.ScanOptions{WithLLM: false})
				if err != nil {
					return "", 0, err
				}
				if rep.Verdict != security.VerdictPassed {
					return "", rep.RiskScore, errcode.ErrSecurityHighRisk.
						WithMsg(fmt.Sprintf("inline plugin %q command %s failed pre-lock security audit (verdict=%s, risk_score=%d)",
							dig.Name, cmdPath, rep.Verdict, rep.RiskScore)).
						WithHint(fmt.Sprintf("inspect with 'xtwin security scan %s' and remediate findings before locking", cmdPath))
				}
				return pluginhost.AuditStatusPassed, rep.RiskScore, nil
			}
		}
	}
	return pluginhost.AuditStatusPassed, 0, nil
}

func savePluginSnapshot(
	cfg *config.Config,
	snapRoot string,
	lockBytes []byte,
	digests map[string]pluginhost.PluginDigest,
	keep int,
) (string, error) {
	if err := validateTargetRoot(snapRoot); err != nil {
		return "", err
	}
	if err := os.MkdirAll(snapRoot, 0o750); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}

	idx, err := loadPluginSnapshotIndex(snapRoot)
	if err != nil {
		return "", err
	}

	snapID := fmt.Sprintf("%s-%04d", time.Now().UTC().Format("20060102T150405.000000000Z"), len(idx.Snapshots)+1)
	stageDir := filepath.Join(snapRoot, ".staging-"+snapID)
	_ = os.RemoveAll(stageDir)
	if err := os.MkdirAll(filepath.Join(stageDir, dirPlugins), 0o750); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	names := make([]string, 0, len(digests))
	for name := range digests {
		names = append(names, name)
	}
	sort.Strings(names)

	pluginDirs := make(map[string]string)
	for _, name := range names {
		dig := digests[name]
		if dig.SourceType != pluginhost.SourceTypeDir || dig.PluginDir == "" {
			continue
		}
		dirRel := resolvePluginDirRel(cfg, dig.PluginDir)
		pluginDirs[name] = dirRel

		dstPluginRoot := filepath.Join(stageDir, dirPlugins, filepath.FromSlash(dirRel))
		if err := copyVerifiedPluginTree(dig.PluginDir, dstPluginRoot, dig.Files); err != nil {
			return "", err
		}
	}

	if err := writeFileAtomic(filepath.Join(stageDir, pluginhost.LockfileName), lockBytes, 0o600); err != nil {
		return "", err
	}
	meta := pluginSnapshotMeta{
		SnapshotID:     snapID,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		PluginsDir:     cfg.Workspace.PluginsDir,
		LockfileSHA256: sha256HexBytes(lockBytes),
		PluginCount:    len(digests),
		PluginDirs:     pluginDirs,
	}
	metaBytes, err := marshalIndentedJSON(meta)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	if err := writeFileAtomic(filepath.Join(stageDir, pluginSnapshotMetaFile), metaBytes, 0o600); err != nil {
		return "", err
	}

	finalDir := filepath.Join(snapRoot, snapID)
	if err := os.Rename(stageDir, finalDir); err != nil {
		return "", errcode.ErrInternal.WithMsg("failed committing plugin snapshot").Wrap(err)
	}
	cleanupStage = false
	syncDirectoryBestEffort(snapRoot)

	idx.Snapshots = append(idx.Snapshots, snapID)
	idx.CurrentID = snapID
	if keep > 0 && len(idx.Snapshots) > keep {
		excess := len(idx.Snapshots) - keep
		pruned := idx.Snapshots[:excess]
		idx.Snapshots = idx.Snapshots[excess:]
		for _, oldID := range pruned {
			if oldID != "" && oldID != idx.CurrentID {
				_ = os.RemoveAll(filepath.Join(snapRoot, oldID))
			}
		}
	}
	if err := savePluginSnapshotIndex(snapRoot, idx); err != nil {
		return "", err
	}
	return snapID, nil
}

func resolvePluginDirRel(cfg *config.Config, pluginDir string) string {
	if cfg != nil && strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
		if rel, err := filepath.Rel(cfg.Workspace.PluginsDir, pluginDir); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(pluginDir)
}

func copyVerifiedPluginTree(srcDir, dstDir string, expectedFiles map[string]string) error {
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	rels := make([]string, 0, len(expectedFiles))
	for rel := range expectedFiles {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	for _, rel := range rels {
		srcPath := filepath.Join(srcDir, filepath.FromSlash(rel))
		fi, lErr := os.Lstat(srcPath)
		if lErr != nil {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to snapshot symlink or non-regular file %s", srcPath))
		}
		data, readErr := os.ReadFile(srcPath) // #nosec G304 -- Lstat-verified regular file within srcDir
		if readErr != nil {
			return errcode.ErrInternal.Wrap(readErr)
		}
		if sha256HexBytes(data) != expectedFiles[rel] {
			return errcode.ErrInternal.WithMsg(fmt.Sprintf("plugin file %s changed concurrently during snapshot", srcPath))
		}
		mode := os.FileMode(0o644)
		if fi.Mode().Perm()&0o111 != 0 || strings.HasSuffix(strings.ToLower(rel), ".sh") {
			mode = 0o755
		}
		dstPath := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := ensureRealDirTree(dstDir, filepath.Dir(dstPath)); err != nil {
			return err
		}
		if err := writeFileAtomic(dstPath, data, mode); err != nil {
			return err
		}
	}
	return nil
}

func executePluginRollback(
	ctx context.Context,
	cfg *config.Config,
	lockfileFlag string,
	requestedSnapshot string,
	forcePrevious bool,
) (map[string]any, error) {
	lockPath := resolveExplicitOrConfigLockfile(cfg, lockfileFlag, true)
	if strings.TrimSpace(lockPath) == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("cannot resolve plugins.lock.json path without workspace_root or plugins_dir")
	}
	snapRoot := resolvePluginSnapshotRoot(cfg, lockPath)
	idx, err := loadPluginSnapshotIndex(snapRoot)
	if err != nil {
		return nil, err
	}
	if len(idx.Snapshots) == 0 {
		return nil, errcode.ErrParamInvalid.
			WithMsg("no plugin lock snapshots found to roll back").
			WithHint("run 'xtwin plugin lock' first to record a verified plugin snapshot")
	}

	targetID, reason, err := selectRollbackTarget(ctx, cfg, lockPath, snapRoot, idx, requestedSnapshot, forcePrevious)
	if err != nil {
		return nil, err
	}

	snapDir := filepath.Join(snapRoot, targetID)
	snapLockPath := filepath.Join(snapDir, pluginhost.LockfileName)
	snapLock, lockExists, lockErr := pluginhost.ReadLockfile(snapLockPath)
	if lockErr != nil {
		return nil, lockErr
	}
	if !lockExists {
		return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("snapshot %q missing %s", targetID, pluginhost.LockfileName))
	}
	snapLockBytes, err := os.ReadFile(snapLockPath) // #nosec G304 -- ReadLockfile verified regular non-symlink file
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	snapPluginsDir := filepath.Join(snapDir, dirPlugins)
	if err := verifySnapshotIntegrity(snapPluginsDir, snapLock); err != nil {
		return nil, err
	}

	pluginsDir := strings.TrimSpace(cfg.Workspace.PluginsDir)
	if pluginsDir == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is not configured")
	}
	if err := validateTargetRoot(pluginsDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if fi, lErr := os.Lstat(lockPath); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("lockfile path %s must be a regular non-symlink file", lockPath))
		}
	}

	entries, expectedRelFiles, err := collectSnapshotPluginFiles(snapPluginsDir)
	if err != nil {
		return nil, err
	}

	type stageOp struct {
		tmpPath string
		dstPath string
		dirPath string
	}
	staged := make([]stageOp, 0, len(entries)+1)
	defer func() {
		for _, op := range staged {
			if op.tmpPath != "" {
				_ = os.Remove(op.tmpPath)
			}
		}
	}()

	for _, ent := range entries {
		dstPath := filepath.Join(pluginsDir, filepath.FromSlash(ent.Rel))
		dstDir := filepath.Dir(dstPath)
		if err := ensureRealDirTree(pluginsDir, dstDir); err != nil {
			return nil, err
		}
		tmpPath, stageErr := stageTempFileFsync(dstDir, ent.Data, ent.Mode)
		if stageErr != nil {
			return nil, stageErr
		}
		staged = append(staged, stageOp{tmpPath: tmpPath, dstPath: dstPath, dirPath: dstDir})
	}

	lockDir := filepath.Dir(lockPath)
	if err := os.MkdirAll(lockDir, 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	tmpLock, err := stageTempFileFsync(lockDir, snapLockBytes, 0o600)
	if err != nil {
		return nil, err
	}
	staged = append(staged, stageOp{tmpPath: tmpLock, dstPath: lockPath, dirPath: lockDir})

	// Phase 2: Atomic swap via os.Rename after all temp files are fsynced.
	syncedDirs := make(map[string]struct{})
	filesRestored := 0
	for i := range staged {
		op := staged[i]
		if err := os.Rename(op.tmpPath, op.dstPath); err != nil {
			return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("atomic rollback replace failed for %s", op.dstPath)).Wrap(err)
		}
		staged[i].tmpPath = ""
		if op.dstPath != lockPath {
			filesRestored++
		}
		if _, seen := syncedDirs[op.dirPath]; !seen {
			syncedDirs[op.dirPath] = struct{}{}
			syncDirectoryBestEffort(op.dirPath)
		}
	}
	staged = nil

	filesRemoved, err := pruneExtraPluginFiles(pluginsDir, lockPath, expectedRelFiles)
	if err != nil {
		return nil, err
	}

	idx.CurrentID = targetID
	if err := savePluginSnapshotIndex(snapRoot, idx); err != nil {
		return nil, err
	}

	return map[string]any{
		"restored_snapshot": targetID,
		"rollback_reason":   reason,
		"lockfile":          lockPath,
		"plugins_dir":       pluginsDir,
		"plugins_restored":  len(snapLock.Plugins),
		"files_restored":    filesRestored,
		"files_removed":     filesRemoved,
	}, nil
}

func selectRollbackTarget(
	ctx context.Context,
	cfg *config.Config,
	lockPath string,
	snapRoot string,
	idx pluginSnapshotIndex,
	requestedSnapshot string,
	forcePrevious bool,
) (string, string, error) {
	if trimmed := strings.TrimSpace(requestedSnapshot); trimmed != "" {
		for _, id := range idx.Snapshots {
			if id == trimmed {
				return id, "explicit_snapshot", nil
			}
		}
		return "", "", errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("snapshot %q not found in %s", trimmed, snapRoot)).
			WithHint("omit --snapshot to roll back automatically or re-lock via 'xtwin plugin lock'")
	}

	curIdx := len(idx.Snapshots) - 1
	if idx.CurrentID != "" {
		for i, id := range idx.Snapshots {
			if id == idx.CurrentID {
				curIdx = i
				break
			}
		}
	}
	curID := idx.Snapshots[curIdx]

	if forcePrevious {
		if curIdx == 0 {
			return "", "", errcode.ErrParamInvalid.
				WithMsg("no earlier plugin snapshot before current").
				WithHint("current snapshot is already the earliest recorded snapshot")
		}
		return idx.Snapshots[curIdx-1], "previous_snapshot", nil
	}

	matchesCurrent := liveMatchesSnapshot(ctx, cfg, lockPath, filepath.Join(snapRoot, curID))
	if !matchesCurrent {
		return curID, "repair_drift_from_current_lock", nil
	}
	if curIdx > 0 {
		return idx.Snapshots[curIdx-1], "rollback_to_previous_version", nil
	}
	return curID, "reapply_current_snapshot", nil
}

func liveMatchesSnapshot(ctx context.Context, cfg *config.Config, lockPath, snapDir string) bool {
	snapLockBytes, err := os.ReadFile(filepath.Join(snapDir, pluginhost.LockfileName)) // #nosec G304 -- controlled snapshot dir
	if err != nil {
		return false
	}
	liveLockBytes, err := os.ReadFile(lockPath) // #nosec G304 -- controlled lockPath
	if err != nil || sha256HexBytes(snapLockBytes) != sha256HexBytes(liveLockBytes) {
		return false
	}
	rep, verErr := pluginhost.VerifyPluginsAgainstLockfile(ctx, cfg, lockPath)
	return verErr == nil && rep.OK
}

func verifySnapshotIntegrity(snapPluginsDir string, snapLock pluginhost.Lockfile) error {
	for name, locked := range snapLock.Plugins {
		if locked.SourceType != pluginhost.SourceTypeDir {
			continue
		}
		dirRel := strings.TrimPrefix(filepath.ToSlash(locked.SourceRel), dirPlugins+"/")
		if dirRel == "" {
			dirRel = name
		}
		candDir := filepath.Join(snapPluginsDir, filepath.FromSlash(dirRel))
		if _, err := os.Lstat(candDir); err != nil {
			candDir = filepath.Join(snapPluginsDir, name)
		}
		dummyCfg := &config.Config{
			Workspace: config.WorkspaceConfig{PluginsDir: snapPluginsDir},
		}
		dig, err := pluginhost.ComputePluginDigest(sdk.PluginManifest{
			Name:       locked.Name,
			Version:    locked.Version,
			Kind:       locked.Kind,
			Transport:  locked.Transport,
			SourcePath: filepath.Join(candDir, filePluginYAML),
		}, dummyCfg)
		if err != nil {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("snapshot integrity check failed for %q: %v", name, err)).Wrap(err)
		}
		if dig.SHA256 != locked.SHA256 {
			return errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("snapshot integrity mismatch for %q (expected %s, got %s)", name, locked.SHA256, dig.SHA256)).
				WithHint("snapshot appears corrupted; select an earlier --snapshot or re-lock via 'xtwin plugin lock'")
		}
	}
	return nil
}

func collectSnapshotPluginFiles(snapPluginsDir string) ([]snapshotFileEntry, map[string]struct{}, error) {
	var entries []snapshotFileEntry
	expected := make(map[string]struct{})

	info, err := os.Lstat(snapPluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, expected, nil
		}
		return nil, nil, errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, errcode.ErrSecurityHighRisk.WithMsg("snapshot plugins directory must be a real directory")
	}

	walkErr := filepath.WalkDir(snapPluginsDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("symlink disallowed in snapshot: %s", path))
		}
		if d.IsDir() {
			return nil
		}
		fi, lErr := os.Lstat(path)
		if lErr != nil {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("non-regular file disallowed in snapshot: %s", path))
		}
		rel, rErr := filepath.Rel(snapPluginsDir, path)
		if rErr != nil {
			return errcode.ErrInternal.Wrap(rErr)
		}
		relSlash := filepath.ToSlash(rel)
		data, readErr := os.ReadFile(path) // #nosec G304 -- Lstat-verified regular file in snapPluginsDir
		if readErr != nil {
			return errcode.ErrInternal.Wrap(readErr)
		}
		mode := os.FileMode(0o644)
		if fi.Mode().Perm()&0o111 != 0 || strings.HasSuffix(strings.ToLower(relSlash), ".sh") {
			mode = 0o755
		}
		expected[relSlash] = struct{}{}
		entries = append(entries, snapshotFileEntry{
			SrcAbs: path,
			Rel:    relSlash,
			Mode:   mode,
			Data:   data,
			SHA256: sha256HexBytes(data),
			SrcFI:  fi,
		})
		return nil
	})
	if walkErr != nil {
		return nil, nil, walkErr
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Rel < entries[j].Rel
	})
	return entries, expected, nil
}

func pruneExtraPluginFiles(pluginsDir, lockPath string, expected map[string]struct{}) (int, error) {
	absLock, _ := filepath.Abs(lockPath)
	removed := 0
	var dirs []string

	err := filepath.WalkDir(pluginsDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if path == pluginsDir {
			return nil
		}
		if d.IsDir() {
			if d.Name() == dirPluginSnapshotsDot || d.Name() == dirGit {
				return filepath.SkipDir
			}
			dirs = append(dirs, path)
			return nil
		}
		absPath, _ := filepath.Abs(path)
		if absLock != "" && absPath == absLock {
			return nil
		}
		rel, rErr := filepath.Rel(pluginsDir, path)
		if rErr != nil {
			return errcode.ErrInternal.Wrap(rErr)
		}
		relSlash := filepath.ToSlash(rel)
		if _, keep := expected[relSlash]; keep {
			return nil
		}
		if remErr := os.Remove(path); remErr == nil {
			removed++
		}
		return nil
	})
	if err != nil {
		return removed, errcode.ErrInternal.Wrap(err)
	}

	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	for _, dir := range dirs {
		_ = os.Remove(dir)
	}
	return removed, nil
}

func loadPluginSnapshotIndex(snapRoot string) (pluginSnapshotIndex, error) {
	idxPath := filepath.Join(snapRoot, pluginSnapshotIndexFile)
	fi, err := os.Lstat(idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pluginSnapshotIndex{}, nil
		}
		return pluginSnapshotIndex{}, errcode.ErrInternal.Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return pluginSnapshotIndex{}, errcode.ErrSecurityHighRisk.WithMsg("plugin snapshot index must be a regular non-symlink file")
	}
	raw, readErr := os.ReadFile(idxPath) // #nosec G304 -- Lstat-verified index file in snapRoot
	if readErr != nil {
		return pluginSnapshotIndex{}, errcode.ErrInternal.Wrap(readErr)
	}
	var idx pluginSnapshotIndex
	if jsonErr := json.Unmarshal(raw, &idx); jsonErr != nil {
		return pluginSnapshotIndex{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid plugin snapshot index: %v", jsonErr)).Wrap(jsonErr)
	}
	return idx, nil
}

func savePluginSnapshotIndex(snapRoot string, idx pluginSnapshotIndex) error {
	raw, err := marshalIndentedJSON(idx)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return writeFileAtomic(filepath.Join(snapRoot, pluginSnapshotIndexFile), raw, 0o600)
}

func writeFileAtomic(dstPath string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpPath, err := stageTempFileFsync(dir, data, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("atomic write failed for %s", dstPath)).Wrap(err)
	}
	cleanup = false
	syncDirectoryBestEffort(dir)
	return nil
}

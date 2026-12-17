package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func publishWorkspaceSnapshot(
	ctx context.Context,
	cfg *config.Config,
	rawTarget string,
	maxPromptChars int,
) (map[string]any, *WorkspaceVerifyReport, error) {
	targetDir, err := resolvePublishTarget(cfg, rawTarget)
	if err != nil {
		return nil, nil, err
	}
	if tcc := service.CheckMacOSTCCPaths(targetDir); len(tcc) > 0 {
		return nil, nil, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("refusing to publish snapshot into macOS TCC-protected path %s", targetDir)).
			WithHint("use a non-TCC directory such as ~/.xtwin/<workspace> to avoid launchd EX_NOPERM (126)")
	}

	// Verify source workspace first and abort before touching targetDir.
	verifyRep := verifyWorkspaceWithContext(ctx, cfg, maxPromptChars)
	if !verifyRep.OK {
		return nil, &verifyRep, errcode.ErrConfigInvalid.WithMsg("workspace verification failed")
	}

	entries, err := collectSnapshotEntries(cfg)
	if err != nil {
		return nil, &verifyRep, err
	}

	if lErr := validateTargetRoot(targetDir); lErr != nil {
		return nil, &verifyRep, lErr
	}
	if err := os.MkdirAll(targetDir, 0o750); err != nil {
		return nil, &verifyRep, errcode.ErrInternal.Wrap(err)
	}

	manifestPath := filepath.Join(targetDir, releaseManifestFilename)
	prevManifest := loadReleaseManifest(manifestPath)

	type stageOp struct {
		tmpPath string
		dstPath string
		dirPath string
	}
	var (
		staged         []stageOp
		publishedCount int
		unchangedCount int
		migratedLinks  int
		newFiles       = make(map[string]string, len(entries))
	)
	defer func() {
		for _, op := range staged {
			_ = os.Remove(op.tmpPath)
		}
	}()

	for _, ent := range entries {
		dstPath := filepath.Join(targetDir, filepath.FromSlash(ent.Rel))
		dstDir := filepath.Dir(dstPath)
		if err := ensureRealDirTree(targetDir, dstDir); err != nil {
			return nil, &verifyRep, err
		}

		needsStage := true
		dstInfo, lErr := os.Lstat(dstPath)
		switch {
		case lErr == nil:
			if dstInfo.IsDir() {
				return nil, &verifyRep, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %s is an existing directory, expected regular file", dstPath))
			}
			switch {
			case dstInfo.Mode()&os.ModeSymlink != 0:
				migratedLinks++
			case os.SameFile(ent.SrcFI, dstInfo):
				// Break shared hardlinks so runtime daemon never reads half-edited workspace files.
				migratedLinks++
			case dstInfo.Mode().Perm() == ent.Mode && dstInfo.Size() == int64(len(ent.Data)):
				if dstBytes, readErr := os.ReadFile(dstPath); readErr == nil && sha256HexBytes(dstBytes) == ent.SHA256 { // #nosec G304 -- Lstat-verified regular file in targetDir
					needsStage = false
					unchangedCount++
				}
			}
		case !os.IsNotExist(lErr):
			return nil, &verifyRep, errcode.ErrInternal.Wrap(lErr)
		}

		if needsStage {
			tmpPath, stageErr := stageTempFileFsync(dstDir, ent.Data, ent.Mode)
			if stageErr != nil {
				return nil, &verifyRep, stageErr
			}
			staged = append(staged, stageOp{tmpPath: tmpPath, dstPath: dstPath, dirPath: dstDir})
		}
		newFiles[ent.Rel] = ent.SHA256
	}

	// Stage updated release manifest with fsync before atomic commit phase.
	manifestObj := releaseManifest{
		WorkspaceName: cfg.Workspace.Name,
		SourceRoot:    cfg.WorkspaceRoot,
		PublishedAt:   time.Now().UTC().Format(time.RFC3339),
		Files:         newFiles,
	}
	manifestBytes, err := marshalIndentedJSON(manifestObj)
	if err != nil {
		return nil, &verifyRep, errcode.ErrInternal.Wrap(err)
	}
	tmpManifest, err := stageTempFileFsync(targetDir, manifestBytes, 0o600)
	if err != nil {
		return nil, &verifyRep, err
	}
	staged = append(staged, stageOp{tmpPath: tmpManifest, dstPath: manifestPath, dirPath: targetDir})

	// Phase 2: Atomic swap via os.Rename after all temp files are written and fsynced.
	syncedDirs := make(map[string]struct{})
	for i := range staged {
		op := staged[i]
		if err := os.Rename(op.tmpPath, op.dstPath); err != nil {
			return nil, &verifyRep, errcode.ErrInternal.WithMsg(fmt.Sprintf("atomic replace failed for %s", op.dstPath)).Wrap(err)
		}
		staged[i].tmpPath = ""
		if op.dstPath != manifestPath {
			publishedCount++
		}
		if _, seen := syncedDirs[op.dirPath]; !seen {
			syncedDirs[op.dirPath] = struct{}{}
			syncDirectoryBestEffort(op.dirPath)
		}
	}
	staged = nil

	// Remove files previously managed by snapshot manifest that no longer exist in source.
	removedCount := 0
	for oldRel := range prevManifest.Files {
		if _, keep := newFiles[oldRel]; keep {
			continue
		}
		oldClean := filepath.ToSlash(filepath.Clean(oldRel))
		if oldClean == "." ||
			strings.HasPrefix(oldClean, "../") ||
			strings.HasPrefix(oldClean, "data/") ||
			strings.HasPrefix(oldClean, "logs/") ||
			oldClean == ".env" ||
			oldClean == "config.local.yaml" ||
			oldClean == "config.local.yml" {
			continue
		}
		oldPath := filepath.Join(targetDir, filepath.FromSlash(oldClean))
		if err := os.Remove(oldPath); err == nil {
			removedCount++
		}
	}

	return map[string]any{
		"workspace":      cfg.Workspace.Name,
		"source_root":    cfg.WorkspaceRoot,
		"target_dir":     targetDir,
		"published":      publishedCount,
		"unchanged":      unchangedCount,
		"removed":        removedCount,
		"migrated_links": migratedLinks,
		"total_files":    len(entries),
		"manifest_file":  manifestPath,
		"verify_ok":      verifyRep.OK,
		"agent_count":    verifyRep.AgentCount,
		"plugin_count":   verifyRep.PluginCount,
	}, &verifyRep, nil
}

func resolvePublishTarget(cfg *config.Config, rawTarget string) (string, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errcode.ErrParamMissing.WithMsg("--target <dir> is required when home directory cannot be resolved")
		}
		safeName := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(cfg.Workspace.Name), " ", "-"))
		if safeName == "" {
			safeName = "xtwin"
		}
		trimmed = filepath.Join(home, ".xtwin", safeName)
	} else if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errcode.ErrParamInvalid.WithMsg("cannot expand '~' in --target without home directory")
		}
		trimmed = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(trimmed, "~/"), "~\\"))
	}

	absTarget, err := filepath.Abs(trimmed)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	absSource, err := filepath.Abs(cfg.WorkspaceRoot)
	if err == nil && filepath.Clean(absTarget) == filepath.Clean(absSource) {
		return "", errcode.ErrParamInvalid.WithMsg("--target directory must be distinct from the source workspace directory")
	}
	return absTarget, nil
}

func validateTargetRoot(targetDir string) error {
	info, err := os.Lstat(targetDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("publish target %s must be a real directory, not a symlink or file", targetDir))
	}
	return nil
}

func ensureRealDirTree(rootDir, leafDir string) error {
	rel, err := filepath.Rel(rootDir, leafDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("target directory %s escapes %s", leafDir, rootDir))
	}
	if rel == "." {
		return nil
	}
	cur := rootDir
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("publish target path %s must be a real directory, not a symlink or file", cur))
			}
			continue
		}
		if !os.IsNotExist(lErr) {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if mkErr := os.Mkdir(cur, 0o750); mkErr != nil && !os.IsExist(mkErr) {
			return errcode.ErrInternal.Wrap(mkErr)
		}
	}
	return nil
}

func collectSnapshotEntries(cfg *config.Config) ([]snapshotFileEntry, error) {
	wsRoot, err := filepath.Abs(cfg.WorkspaceRoot)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	seenRel := make(map[string]struct{})
	var entries []snapshotFileEntry

	addFile := func(srcAbs string, forcedMode os.FileMode) error {
		absFile, absErr := filepath.Abs(srcAbs)
		if absErr != nil {
			return errcode.ErrInternal.Wrap(absErr)
		}
		rel, relErr := filepath.Rel(wsRoot, absFile)
		if relErr != nil {
			return errcode.ErrInternal.Wrap(relErr)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if _, dup := seenRel[relSlash]; dup {
			return nil
		}
		fi, lErr := os.Lstat(absFile)
		if lErr != nil {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to publish symlink or non-regular file %s", absFile))
		}
		data, readErr := os.ReadFile(absFile) // #nosec G304 -- Lstat-verified regular file within wsRoot
		if readErr != nil {
			return errcode.ErrInternal.Wrap(readErr)
		}
		mode := forcedMode
		if mode == 0 {
			if fi.Mode().Perm()&0o111 != 0 || strings.HasSuffix(strings.ToLower(relSlash), ".sh") {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		seenRel[relSlash] = struct{}{}
		entries = append(entries, snapshotFileEntry{
			SrcAbs: absFile,
			Rel:    relSlash,
			Mode:   mode,
			Data:   data,
			SHA256: sha256HexBytes(data),
			SrcFI:  fi,
		})
		return nil
	}

	if strings.TrimSpace(cfg.ConfigPath) != "" {
		if err := addFile(cfg.ConfigPath, 0o600); err != nil {
			return nil, err
		}
	}
	for _, incPath := range cfg.IncludedFiles {
		if strings.TrimSpace(incPath) == "" {
			continue
		}
		if err := addFile(incPath, 0o600); err != nil {
			return nil, err
		}
	}
	envPath := filepath.Join(wsRoot, ".env")
	if fi, lErr := os.Lstat(envPath); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("refusing to publish symlinked .env file")
		}
		if err := addFile(envPath, 0o600); err != nil {
			return nil, err
		}
	}
	syncManifestPath := filepath.Join(wsRoot, filepath.FromSlash(orchsync.DefaultManifestRel))
	if fi, lErr := os.Lstat(syncManifestPath); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("refusing to publish symlinked orchestrator sync manifest")
		}
		if err := addFile(syncManifestPath, 0o644); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(lErr) {
		return nil, errcode.ErrInternal.Wrap(lErr)
	}

	for _, ag := range cfg.Agents {
		if strings.TrimSpace(ag.SoulFile) != "" {
			if _, statErr := os.Lstat(ag.SoulFile); statErr == nil {
				if err := addFile(ag.SoulFile, 0); err != nil {
					return nil, err
				}
			}
		}
		if strings.TrimSpace(ag.MemoryFile) != "" {
			if _, statErr := os.Lstat(ag.MemoryFile); statErr == nil {
				if err := addFile(ag.MemoryFile, 0); err != nil {
					return nil, err
				}
			}
		}
	}

	walkDirs := []string{filepath.Join(wsRoot, dirAgents)}
	if strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
		walkDirs = append(walkDirs, cfg.Workspace.PluginsDir)
	}
	for _, dir := range walkDirs {
		info, lErr := os.Lstat(dir)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				continue
			}
			return nil, errcode.ErrInternal.Wrap(lErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to publish symlinked directory %s", dir))
		}
		walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("symlinks are disallowed in snapshot source: %s", path))
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "__pycache__" || name == "node_modules" || name == "data" || name == "logs" || name == ".plugin-snapshots" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if name == ".DS_Store" {
				return nil
			}
			return addFile(path, 0)
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Rel < entries[j].Rel
	})
	return entries, nil
}

func stageTempFileFsync(dir string, data []byte, mode os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, ".xtwin-snap-*")
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return "", errcode.ErrInternal.Wrap(err)
		}
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return tmpPath, nil
}

func syncDirectoryBestEffort(dirPath string) {
	d, err := os.Open(dirPath) // #nosec G304 -- controlled snapshot target directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func loadReleaseManifest(path string) releaseManifest {
	fi, lErr := os.Lstat(path)
	if lErr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return releaseManifest{}
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- Lstat-verified manifest file
	if err != nil {
		return releaseManifest{}
	}
	var m releaseManifest
	if jsonErr := json.Unmarshal(raw, &m); jsonErr != nil {
		return releaseManifest{}
	}
	return m
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func marshalIndentedJSON(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

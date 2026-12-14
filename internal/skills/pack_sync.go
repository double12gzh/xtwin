package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

var syncPackSubdirs = []string{"references", "scripts", "assets", "config"}

// PackSyncOptions configures syncing declarative workspace skill packs to local agent skill directories.
type PackSyncOptions struct {
	PluginsDir string
	Targets    []string
	CustomDir  string
	DryRun     bool
	VerifyOnly bool
}

// PackSyncItem describes the per-pack sync outcome in one target directory.
type PackSyncItem struct {
	Pack       string `json:"pack"`
	TargetDir  string `json:"target_dir"`
	Path       string `json:"path"`
	Status     string `json:"status"` // up_to_date | updated | drift | dry_run
	Files      int    `json:"files"`
	Updated    int    `json:"updated"`
	Unchanged  int    `json:"unchanged"`
	Removed    int    `json:"removed"`
	DriftFiles int    `json:"drift_files"`
}

// PackSyncReport summarizes validation and synchronization across all target directories.
type PackSyncReport struct {
	OK                bool           `json:"ok"`
	DryRun            bool           `json:"dry_run"`
	VerifyOnly        bool           `json:"verify_only"`
	PackCount         int            `json:"pack_count"`
	Targets           []string       `json:"targets"`
	UpdatedCount      int            `json:"updated_count"`
	UnchangedCount    int            `json:"unchanged_count"`
	RemovedCount      int            `json:"removed_count"`
	DriftCount        int            `json:"drift_count"`
	FrontmatterErrors []string       `json:"frontmatter_errors"`
	Items             []PackSyncItem `json:"items"`
}

type packPluginManifest struct {
	Name      string `yaml:"name"`
	Kind      string `yaml:"kind"`
	Transport string `yaml:"transport"`
	Disabled  bool   `yaml:"disabled"`
}

type workspacePackFile struct {
	rel  string
	mode fs.FileMode
	data []byte
	sum  string
}

type workspacePack struct {
	name  string
	files []workspacePackFile
}

// SyncWorkspacePacks validates all declarative skill packs under opts.PluginsDir (fail-closed)
// and atomically syncs (or verifies) their files as independent regular files into target directories.
func SyncWorkspacePacks(opts PackSyncOptions) (*PackSyncReport, error) {
	pluginsDir := strings.TrimSpace(opts.PluginsDir)
	if pluginsDir == "" {
		return nil, errcode.ErrParamMissing.WithMsg("plugins_dir is required for skill sync")
	}
	targetDirs, err := resolvePackSyncTargets(opts.Targets, opts.CustomDir)
	if err != nil {
		return nil, err
	}

	packs, fmErrors, err := loadWorkspaceSkillPacks(pluginsDir)
	if err != nil {
		return nil, err
	}
	report := &PackSyncReport{
		OK:                len(fmErrors) == 0,
		DryRun:            opts.DryRun,
		VerifyOnly:        opts.VerifyOnly,
		PackCount:         len(packs),
		Targets:           targetDirs,
		FrontmatterErrors: fmErrors,
		Items:             make([]PackSyncItem, 0, len(packs)*len(targetDirs)),
	}
	if len(fmErrors) > 0 {
		return report, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("skill frontmatter validation failed: %s", strings.Join(fmErrors, "; ")))
	}

	for _, targetDir := range targetDirs {
		if !opts.DryRun && !opts.VerifyOnly {
			if mkErr := os.MkdirAll(targetDir, 0o750); mkErr != nil {
				return report, errcode.ErrInternal.WithMsg("failed creating skill target directory").Wrap(mkErr)
			}
		}
		for _, pack := range packs {
			item, syncErr := syncSinglePackToDir(pack, targetDir, opts.DryRun, opts.VerifyOnly)
			if syncErr != nil {
				return report, syncErr
			}
			report.Items = append(report.Items, item)
			report.UpdatedCount += item.Updated
			report.UnchangedCount += item.Unchanged
			report.RemovedCount += item.Removed
			report.DriftCount += item.DriftFiles
		}
	}
	if opts.VerifyOnly && report.DriftCount > 0 {
		report.OK = false
	}
	return report, nil
}

func resolvePackSyncTargets(targets []string, customDir string) ([]string, error) {
	if raw := strings.TrimSpace(customDir); raw != "" {
		dir, err := ResolveTargetDir("", raw)
		if err != nil {
			return nil, err
		}
		return []string{dir}, nil
	}
	if len(targets) == 0 {
		targets = []string{DefaultTarget}
	}
	seen := make(map[string]struct{}, len(targets))
	out := make([]string, 0, len(targets))
	for _, raw := range targets {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			dir, err := ResolveTargetDir(name, "")
			if err != nil {
				return nil, err
			}
			if _, dup := seen[dir]; dup {
				continue
			}
			seen[dir] = struct{}{}
			out = append(out, dir)
		}
	}
	if len(out) == 0 {
		dir, err := ResolveTargetDir(DefaultTarget, "")
		if err != nil {
			return nil, err
		}
		out = append(out, dir)
	}
	return out, nil
}

func loadWorkspaceSkillPacks(pluginsDir string) ([]workspacePack, []string, error) {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, errcode.ErrInternal.WithMsg("failed reading plugins directory").Wrap(err)
	}

	packs := make([]workspacePack, 0, len(entries))
	var fmErrors []string
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		packDir := filepath.Join(pluginsDir, entry.Name())
		manifestPath := filepath.Join(packDir, "plugin.yaml")
		fi, lErr := os.Lstat(manifestPath)
		if lErr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		rawManifest, rErr := os.ReadFile(manifestPath) // #nosec G304 -- Lstat-verified regular file in pluginsDir
		if rErr != nil {
			return nil, nil, errcode.ErrInternal.Wrap(rErr)
		}
		var m packPluginManifest
		if yErr := yaml.Unmarshal(rawManifest, &m); yErr != nil {
			return nil, nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid plugin.yaml in %s", entry.Name())).Wrap(yErr)
		}
		if m.Disabled {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(m.Kind))
		transport := strings.ToLower(strings.TrimSpace(m.Transport))
		if (kind != "" && kind != "pack") || (transport != "" && transport != "declarative") {
			continue
		}

		skillPath := filepath.Join(packDir, skillEntryFile)
		skillFI, sErr := os.Lstat(skillPath)
		if sErr != nil {
			if os.IsNotExist(sErr) {
				continue
			}
			return nil, nil, errcode.ErrInternal.Wrap(sErr)
		}
		if skillFI.Mode()&os.ModeSymlink != 0 || !skillFI.Mode().IsRegular() {
			fmErrors = append(fmErrors, fmt.Sprintf("%s/%s: must be a regular non-symlink file", entry.Name(), skillEntryFile))
			continue
		}
		skillRaw, readSkillErr := os.ReadFile(skillPath) // #nosec G304 -- Lstat-verified regular file
		if readSkillErr != nil {
			return nil, nil, errcode.ErrInternal.Wrap(readSkillErr)
		}
		if _, fmErr := ValidateSkillFrontmatter(skillRaw); fmErr != nil {
			fmErrors = append(fmErrors, fmt.Sprintf("%s/%s: %v", entry.Name(), skillEntryFile, fmErr))
			continue
		}

		files, collectErr := collectWorkspacePackFiles(packDir, skillRaw, skillFI.Mode())
		if collectErr != nil {
			return nil, nil, collectErr
		}
		packName := strings.TrimSpace(m.Name)
		if packName == "" {
			packName = entry.Name()
		}
		packs = append(packs, workspacePack{
			name:  packName,
			files: files,
		})
	}
	slices.SortFunc(packs, func(a, b workspacePack) int {
		return strings.Compare(a.name, b.name)
	})
	return packs, fmErrors, nil
}

func collectWorkspacePackFiles(packDir string, skillRaw []byte, skillMode fs.FileMode) ([]workspacePackFile, error) {
	files := []workspacePackFile{{
		rel:  skillEntryFile,
		mode: normalizeSyncedFileMode(skillMode),
		data: skillRaw,
		sum:  sha256Hex(skillRaw),
	}}
	for _, sub := range syncPackSubdirs {
		subRoot := filepath.Join(packDir, sub)
		fi, err := os.Lstat(subRoot)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, errcode.ErrInternal.Wrap(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		walkErr := filepath.WalkDir(subRoot, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			name := d.Name()
			if d.IsDir() {
				if name == "__pycache__" || name == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 || name == ".DS_Store" || strings.HasSuffix(name, ".pyc") {
				return nil
			}
			info, iErr := os.Lstat(p)
			if iErr != nil {
				return iErr
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			rel, relErr := filepath.Rel(packDir, p)
			if relErr != nil {
				return relErr
			}
			data, rErr := os.ReadFile(p) // #nosec G304 -- Lstat-verified regular file strictly inside packDir
			if rErr != nil {
				return rErr
			}
			files = append(files, workspacePackFile{
				rel:  filepath.ToSlash(rel),
				mode: normalizeSyncedFileMode(info.Mode()),
				data: data,
				sum:  sha256Hex(data),
			})
			return nil
		})
		if walkErr != nil {
			return nil, errcode.ErrInternal.Wrap(walkErr)
		}
	}
	slices.SortFunc(files, func(a, b workspacePackFile) int {
		return strings.Compare(a.rel, b.rel)
	})
	return files, nil
}

func syncSinglePackToDir(pack workspacePack, targetDir string, dryRun, verifyOnly bool) (PackSyncItem, error) {
	destRoot := filepath.Join(targetDir, pack.name)
	item := PackSyncItem{
		Pack:      pack.name,
		TargetDir: targetDir,
		Path:      destRoot,
		Files:     len(pack.files),
		Status:    statusUpToDate,
	}

	destFI, destErr := os.Lstat(destRoot)
	if destErr == nil && destFI.Mode()&os.ModeSymlink != 0 {
		item.DriftFiles += len(pack.files)
		if verifyOnly {
			item.Status = "drift"
			return item, nil
		}
		if !dryRun {
			if rmErr := os.Remove(destRoot); rmErr != nil {
				return item, errcode.ErrInternal.Wrap(rmErr)
			}
		}
	} else if destErr != nil && !os.IsNotExist(destErr) {
		return item, errcode.ErrInternal.Wrap(destErr)
	}

	expected := make(map[string]workspacePackFile, len(pack.files))
	for _, f := range pack.files {
		expected[f.rel] = f
		dstPath := filepath.Join(destRoot, filepath.FromSlash(f.rel))
		matches, err := syncedFileMatches(dstPath, f.sum)
		if err != nil {
			return item, err
		}
		if matches {
			item.Unchanged++
			continue
		}
		item.DriftFiles++
		if verifyOnly {
			continue
		}
		if !dryRun {
			if wrErr := writeRegularFileAtomic(dstPath, f.data, f.mode); wrErr != nil {
				return item, wrErr
			}
		}
		item.Updated++
	}

	staleFiles, err := findStalePackFiles(destRoot, expected)
	if err != nil {
		return item, err
	}
	for _, stale := range staleFiles {
		item.DriftFiles++
		if verifyOnly {
			continue
		}
		if !dryRun {
			if rmErr := os.Remove(stale); rmErr != nil {
				return item, errcode.ErrInternal.Wrap(rmErr)
			}
		}
		item.Removed++
	}
	if !dryRun && !verifyOnly && len(staleFiles) > 0 {
		pruneEmptySubdirs(destRoot)
	}

	switch {
	case verifyOnly && item.DriftFiles > 0:
		item.Status = "drift"
	case dryRun && (item.Updated > 0 || item.Removed > 0):
		item.Status = "dry_run"
	case item.Updated > 0 || item.Removed > 0:
		item.Status = statusUpdated
	}
	return item, nil
}

func syncedFileMatches(dstPath, wantSum string) (bool, error) {
	fi, err := os.Lstat(dstPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, errcode.ErrInternal.Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false, nil
	}
	raw, err := os.ReadFile(dstPath) // #nosec G304 -- Lstat-verified regular file in target skill dir
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return sha256Hex(raw) == wantSum, nil
}

func writeRegularFileAtomic(dstPath string, data []byte, mode fs.FileMode) error {
	parent := filepath.Dir(dstPath)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if fi, err := os.Lstat(dstPath); err == nil && (fi.Mode()&os.ModeSymlink != 0 || fi.IsDir()) {
		if rmErr := os.RemoveAll(dstPath); rmErr != nil {
			return errcode.ErrInternal.Wrap(rmErr)
		}
	}
	tmp, err := os.CreateTemp(parent, ".xtwin-skill-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return nil
}

func findStalePackFiles(destRoot string, expected map[string]workspacePackFile) ([]string, error) {
	fi, err := os.Lstat(destRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	var stale []string
	walkErr := filepath.WalkDir(destRoot, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(destRoot, p)
		if relErr != nil {
			return relErr
		}
		if _, keep := expected[filepath.ToSlash(rel)]; !keep {
			stale = append(stale, p)
		}
		return nil
	})
	return stale, walkErr
}

func pruneEmptySubdirs(root string) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dirs[i])
		}
	}
}

func normalizeSyncedFileMode(m fs.FileMode) fs.FileMode {
	if m&0o111 != 0 {
		return 0o755 // #nosec G302 -- executable scripts in synced skills dir require execute bit
	}
	return 0o644 // #nosec G302 -- non-secret skill docs must be readable by local coding agents
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

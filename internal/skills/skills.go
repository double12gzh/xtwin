// Package skills embeds built-in XTwin agent skills and manages installing them into local agent skill directories.
package skills

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

//go:embed all:bundled
var bundledFS embed.FS

const (
	bundledRootDir = "bundled"
	skillEntryFile = "SKILL.md"

	// DefaultTarget is the cross-agent global skill directory target ("agents" -> ~/.agents/skills).
	DefaultTarget = "agents"
	// TargetAll expands to every supported preset agent skill directory target.
	TargetAll = "all"

	statusUpToDate  = "up_to_date"
	statusOutdated  = "outdated"
	statusMissing   = "missing"
	statusSymlink   = "symlink"
	statusDir       = "dir"
	statusFile      = "file"
	statusInstalled = "installed"
	statusUpdated   = "updated"
	statusRemoved   = "removed"
)

// SkillMeta describes a built-in skill bundled inside the XTwin binary.
type SkillMeta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Files       int    `json:"files"`
	Digest      string `json:"digest"`
}

// InstallOptions controls how bundled skills are synced to a target directory.
type InstallOptions struct {
	TargetDir string
	Names     []string
	DryRun    bool
	Force     bool
}

// SkillInstallItem describes the install outcome for a single skill.
type SkillInstallItem struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	Path           string `json:"path"`
	Files          int    `json:"files"`
	Digest         string `json:"digest"`
	PreviousDigest string `json:"previous_digest,omitempty"`
}

// InstallReport summarizes a skill install operation.
type InstallReport struct {
	TargetDir string             `json:"target_dir"`
	DryRun    bool               `json:"dry_run"`
	Items     []SkillInstallItem `json:"items"`
}

// SkillStatusItem reports sync status of a single bundled skill in a target directory.
type SkillStatusItem struct {
	Name            string `json:"name"`
	Description     string `json:"description"`
	Status          string `json:"status"`
	Path            string `json:"path"`
	BundledDigest   string `json:"bundled_digest"`
	InstalledDigest string `json:"installed_digest,omitempty"`
}

// StatusReport summarizes sync status across bundled skills for a target directory.
type StatusReport struct {
	TargetDir string            `json:"target_dir"`
	Items     []SkillStatusItem `json:"items"`
}

// SkillUninstallItem describes removal status of a bundled skill in a target directory.
type SkillUninstallItem struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Path   string `json:"path"`
}

// UninstallReport summarizes a skill uninstall operation.
type UninstallReport struct {
	TargetDir string               `json:"target_dir"`
	DryRun    bool                 `json:"dry_run"`
	Items     []SkillUninstallItem `json:"items"`
}

type bundledSkill struct {
	meta  SkillMeta
	files []bundledFile
}

type bundledFile struct {
	rel  string
	data []byte
}

// SkillFrontmatter holds the required YAML frontmatter fields of a SKILL.md entrypoint.
type SkillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

// ValidateSkillFrontmatter parses and validates YAML frontmatter from SKILL.md bytes.
// Both non-empty `name` and `description` fields are required.
func ValidateSkillFrontmatter(data []byte) (SkillFrontmatter, error) {
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	raw = strings.TrimPrefix(raw, "\ufeff")
	if !strings.HasPrefix(raw, "---\n") {
		return SkillFrontmatter{}, errcode.ErrConfigInvalid.WithMsg("SKILL.md missing opening YAML frontmatter delimiter '---'")
	}
	rest := raw[len("---\n"):]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		switch {
		case strings.HasSuffix(rest, "\n---"):
			idx = len(rest) - len("\n---")
		case strings.TrimSpace(rest) == "---":
			idx = 0
		default:
			return SkillFrontmatter{}, errcode.ErrConfigInvalid.WithMsg("SKILL.md has unterminated YAML frontmatter")
		}
	}
	var fm SkillFrontmatter
	if err := yaml.Unmarshal([]byte(rest[:idx]), &fm); err != nil {
		return SkillFrontmatter{}, errcode.ErrConfigInvalid.WithMsg("invalid YAML frontmatter in SKILL.md").Wrap(err)
	}
	fm.Name = strings.TrimSpace(fm.Name)
	fm.Description = strings.TrimSpace(fm.Description)
	if fm.Name == "" {
		return SkillFrontmatter{}, errcode.ErrConfigInvalid.WithMsg("SKILL.md frontmatter missing required non-empty 'name'")
	}
	if fm.Description == "" {
		return SkillFrontmatter{}, errcode.ErrConfigInvalid.WithMsg("SKILL.md frontmatter missing required non-empty 'description'")
	}
	return fm, nil
}

// AllTargetNames lists all supported preset skill directory target names in canonical order.
var AllTargetNames = []string{DefaultTarget, "claude", "pi", "codex", "cursor"}

// ResolveTargetDir resolves either an explicit directory path (with ~/ expansion) or a named client target
// ("agents", "claude", "pi", "codex", "cursor"). Defaults to ~/.agents/skills when both are empty.
func ResolveTargetDir(target, customDir string) (string, error) {
	if raw := strings.TrimSpace(customDir); raw != "" {
		return expandHomeDir(raw)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errcode.ErrInternal.WithMsg("failed to resolve home directory").Wrap(err)
	}
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "", DefaultTarget:
		return filepath.Join(home, ".agents", "skills"), nil
	case "claude":
		return filepath.Join(home, ".claude", "skills"), nil
	case "pi":
		return filepath.Join(home, ".pi", "agent", "skills"), nil
	case "codex":
		return filepath.Join(home, ".codex", "skills"), nil
	case "cursor":
		return filepath.Join(home, ".cursor", "skills"), nil
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown skill target %q (supported: agents, claude, pi, codex, cursor)", target))
	}
}

// ResolveTargetDirs resolves one or more target presets (supporting comma-separated values and "all")
// or an explicit custom directory override, deduplicating resolved paths while preserving order.
func ResolveTargetDirs(targets []string, customDir string) ([]string, error) {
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

	seen := make(map[string]struct{}, len(AllTargetNames))
	out := make([]string, 0, len(targets))
	appendTarget := func(name string) error {
		dir, err := ResolveTargetDir(name, "")
		if err != nil {
			return err
		}
		if _, dup := seen[dir]; dup {
			return nil
		}
		seen[dir] = struct{}{}
		out = append(out, dir)
		return nil
	}

	for _, raw := range targets {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if strings.EqualFold(name, TargetAll) {
				for _, preset := range AllTargetNames {
					if err := appendTarget(preset); err != nil {
						return nil, err
					}
				}
				continue
			}
			if err := appendTarget(name); err != nil {
				return nil, err
			}
		}
	}

	if len(out) == 0 {
		if err := appendTarget(DefaultTarget); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// List returns metadata for all built-in skills embedded in the XTwin binary, sorted by name.
func List() ([]SkillMeta, error) {
	items, err := loadAllBundled()
	if err != nil {
		return nil, err
	}
	out := make([]SkillMeta, 0, len(items))
	for _, s := range items {
		out = append(out, s.meta)
	}
	return out, nil
}

// Install installs or updates bundled skills in opts.TargetDir.
func Install(opts InstallOptions) (*InstallReport, error) {
	selected, err := selectBundled(opts.Names)
	if err != nil {
		return nil, err
	}
	targetDir := strings.TrimSpace(opts.TargetDir)
	if targetDir == "" {
		targetDir, err = ResolveTargetDir(DefaultTarget, "")
		if err != nil {
			return nil, err
		}
	}
	if !opts.DryRun {
		if mkErr := os.MkdirAll(targetDir, 0o750); mkErr != nil {
			return nil, errcode.ErrInternal.WithMsg("failed to create skill target directory").Wrap(mkErr)
		}
	}

	report := &InstallReport{
		TargetDir: targetDir,
		DryRun:    opts.DryRun,
		Items:     make([]SkillInstallItem, 0, len(selected)),
	}
	for _, s := range selected {
		destDir := filepath.Join(targetDir, s.meta.Name)
		state, prevDigest, err := inspectInstalledDir(destDir)
		if err != nil {
			return nil, err
		}
		if state == statusSymlink && !opts.Force {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("refusing to overwrite symlinked skill directory %s without --force", destDir))
		}
		if state == statusDir && prevDigest == s.meta.Digest && !opts.Force {
			report.Items = append(report.Items, SkillInstallItem{
				Name:   s.meta.Name,
				Status: statusUpToDate,
				Path:   destDir,
				Files:  s.meta.Files,
				Digest: s.meta.Digest,
			})
			continue
		}

		nextStatus := statusInstalled
		if state != statusMissing {
			nextStatus = statusUpdated
		}
		if !opts.DryRun {
			if err := writeSkillAtomic(targetDir, destDir, state, s.files); err != nil {
				return nil, err
			}
		}
		report.Items = append(report.Items, SkillInstallItem{
			Name:           s.meta.Name,
			Status:         nextStatus,
			Path:           destDir,
			Files:          s.meta.Files,
			Digest:         s.meta.Digest,
			PreviousDigest: prevDigest,
		})
	}
	return report, nil
}

// Status compares bundled skills against what is installed in targetDir.
func Status(targetDir string, names []string) (*StatusReport, error) {
	selected, err := selectBundled(names)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(targetDir) == "" {
		targetDir, err = ResolveTargetDir(DefaultTarget, "")
		if err != nil {
			return nil, err
		}
	}
	report := &StatusReport{
		TargetDir: targetDir,
		Items:     make([]SkillStatusItem, 0, len(selected)),
	}
	for _, s := range selected {
		destDir := filepath.Join(targetDir, s.meta.Name)
		state, installedDigest, err := inspectInstalledDir(destDir)
		if err != nil {
			return nil, err
		}
		itemStatus := statusMissing
		switch state {
		case statusSymlink:
			itemStatus = statusSymlink
		case statusDir:
			if installedDigest == s.meta.Digest {
				itemStatus = statusUpToDate
			} else {
				itemStatus = statusOutdated
			}
		}
		report.Items = append(report.Items, SkillStatusItem{
			Name:            s.meta.Name,
			Description:     s.meta.Description,
			Status:          itemStatus,
			Path:            destDir,
			BundledDigest:   s.meta.Digest,
			InstalledDigest: installedDigest,
		})
	}
	return report, nil
}

// Uninstall removes installed bundled skill directories from targetDir.
func Uninstall(targetDir string, names []string, dryRun bool) (*UninstallReport, error) {
	selected, err := selectBundled(names)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(targetDir) == "" {
		targetDir, err = ResolveTargetDir(DefaultTarget, "")
		if err != nil {
			return nil, err
		}
	}
	report := &UninstallReport{
		TargetDir: targetDir,
		DryRun:    dryRun,
		Items:     make([]SkillUninstallItem, 0, len(selected)),
	}
	for _, s := range selected {
		destDir := filepath.Join(targetDir, s.meta.Name)
		_, lErr := os.Lstat(destDir)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				report.Items = append(report.Items, SkillUninstallItem{
					Name:   s.meta.Name,
					Status: statusMissing,
					Path:   destDir,
				})
				continue
			}
			return nil, errcode.ErrInternal.Wrap(lErr)
		}
		if !dryRun {
			if rmErr := os.RemoveAll(destDir); rmErr != nil {
				return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed to remove skill %s", s.meta.Name)).Wrap(rmErr)
			}
		}
		report.Items = append(report.Items, SkillUninstallItem{
			Name:   s.meta.Name,
			Status: statusRemoved,
			Path:   destDir,
		})
	}
	return report, nil
}

func loadAllBundled() ([]bundledSkill, error) {
	entries, err := fs.ReadDir(bundledFS, bundledRootDir)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to read bundled skills").Wrap(err)
	}
	out := make([]bundledSkill, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillRoot := path.Join(bundledRootDir, entry.Name())
		var files []bundledFile
		walkErr := fs.WalkDir(bundledFS, skillRoot, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				return nil
			}
			rel := strings.TrimPrefix(p, skillRoot+"/")
			data, readErr := fs.ReadFile(bundledFS, p)
			if readErr != nil {
				return readErr
			}
			files = append(files, bundledFile{rel: rel, data: data})
			return nil
		})
		if walkErr != nil {
			return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed to load bundled skill %q", entry.Name())).Wrap(walkErr)
		}
		slices.SortFunc(files, func(a, b bundledFile) int {
			return strings.Compare(a.rel, b.rel)
		})

		fm, err := parseSkillFrontmatter(entry.Name(), files)
		if err != nil {
			return nil, err
		}
		out = append(out, bundledSkill{
			meta: SkillMeta{
				Name:        fm.Name,
				Description: fm.Description,
				Files:       len(files),
				Digest:      computeBundledDigest(files),
			},
			files: files,
		})
	}
	slices.SortFunc(out, func(a, b bundledSkill) int {
		return strings.Compare(a.meta.Name, b.meta.Name)
	})
	return out, nil
}

func selectBundled(names []string) ([]bundledSkill, error) {
	all, err := loadAllBundled()
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return all, nil
	}
	byName := make(map[string]bundledSkill, len(all))
	for _, s := range all {
		byName[s.meta.Name] = s
	}
	selected := make([]bundledSkill, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		s, ok := byName[name]
		if !ok {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown bundled skill %q", name))
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		selected = append(selected, s)
	}
	if len(selected) == 0 {
		return all, nil
	}
	return selected, nil
}

func parseSkillFrontmatter(dirName string, files []bundledFile) (SkillFrontmatter, error) {
	for _, f := range files {
		if f.rel != skillEntryFile {
			continue
		}
		fm, err := ValidateSkillFrontmatter(f.data)
		if err != nil {
			// Bundled skills already enforce name/description, keep clear bundled attribution.
			return SkillFrontmatter{}, errcode.ErrInternal.WithMsg(fmt.Sprintf("bundled skill %q %s: %v", dirName, skillEntryFile, err))
		}
		return fm, nil
	}
	return SkillFrontmatter{}, errcode.ErrInternal.WithMsg(fmt.Sprintf("bundled skill %q missing %s", dirName, skillEntryFile))
}

func computeBundledDigest(files []bundledFile) string {
	h := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", f.rel, len(f.data))
		_, _ = h.Write(f.data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func inspectInstalledDir(destDir string) (state, digest string, err error) {
	fi, lErr := os.Lstat(destDir)
	if lErr != nil {
		if os.IsNotExist(lErr) {
			return statusMissing, "", nil
		}
		return "", "", errcode.ErrInternal.Wrap(lErr)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return statusSymlink, "", nil
	}
	if !fi.IsDir() {
		return statusFile, "", nil
	}
	var files []bundledFile
	walkErr := filepath.WalkDir(destDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, relErr := filepath.Rel(destDir, p)
		if relErr != nil {
			return relErr
		}
		data, readErr := os.ReadFile(p) // #nosec G304 -- reading regular file inside skill target directory
		if readErr != nil {
			return readErr
		}
		files = append(files, bundledFile{
			rel:  filepath.ToSlash(rel),
			data: data,
		})
		return nil
	})
	if walkErr != nil {
		return "", "", errcode.ErrInternal.Wrap(walkErr)
	}
	slices.SortFunc(files, func(a, b bundledFile) int {
		return strings.Compare(a.rel, b.rel)
	})
	return statusDir, computeBundledDigest(files), nil
}

func writeSkillAtomic(targetDir, destDir, existingState string, files []bundledFile) error {
	stageDir, err := os.MkdirTemp(targetDir, ".xtwin-skill-stage-*")
	if err != nil {
		return errcode.ErrInternal.WithMsg("failed to create skill staging directory").Wrap(err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if chErr := os.Chmod(stageDir, 0o750); chErr != nil {
		return errcode.ErrInternal.Wrap(chErr)
	}

	for _, f := range files {
		relOS := filepath.FromSlash(f.rel)
		outPath := filepath.Join(stageDir, relOS)
		if mkErr := os.MkdirAll(filepath.Dir(outPath), 0o750); mkErr != nil {
			return errcode.ErrInternal.Wrap(mkErr)
		}
		// #nosec G306 -- skill documentation files are non-secret and must be readable by local coding agents
		if wrErr := os.WriteFile(outPath, f.data, 0o644); wrErr != nil {
			return errcode.ErrInternal.Wrap(wrErr)
		}
	}

	var backupPath string
	if existingState != statusMissing {
		if existingState == statusSymlink || existingState == statusFile {
			if rmErr := os.Remove(destDir); rmErr != nil {
				return errcode.ErrInternal.Wrap(rmErr)
			}
		} else {
			backupPath = filepath.Join(targetDir, ".xtwin-skill-bak-"+filepath.Base(destDir))
			_ = os.RemoveAll(backupPath)
			if rnErr := os.Rename(destDir, backupPath); rnErr != nil {
				return errcode.ErrInternal.Wrap(rnErr)
			}
		}
	}

	if rnErr := os.Rename(stageDir, destDir); rnErr != nil {
		if backupPath != "" {
			_ = os.Rename(backupPath, destDir)
		}
		return errcode.ErrInternal.WithMsg("failed to activate staged skill directory").Wrap(rnErr)
	}
	cleanupStage = false
	if backupPath != "" {
		_ = os.RemoveAll(backupPath)
	}
	return nil
}

func expandHomeDir(raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errcode.ErrInternal.WithMsg("failed to resolve home directory").Wrap(err)
		}
		if raw == "~" {
			return home, nil
		}
		return filepath.Abs(filepath.Join(home, raw[2:]))
	}
	return filepath.Abs(raw)
}

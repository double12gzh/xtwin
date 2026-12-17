package orchsync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	skillEntryFile      = "SKILL.md"
	pluginManifestFile  = "plugin.yaml"
	maxSkillFiles       = 64
	maxSkillFileBytes   = 256 * 1024
	maxSkillPackBytes   = 1024 * 1024
	defaultSkillKind    = "pack"
	defaultSkillTransit = "declarative"
)

// skillPackSubdirs mirrors the auxiliary directories copied by `xtwin skill sync-packs`.
var skillPackSubdirs = []string{"references", "scripts", "assets", "config"}

type skillPack struct {
	rendered sdk.SyncRenderedSkill
	content  string
	files    []sdk.SyncSkillFile
}

// isSkillPackKind reports whether a plugin.yaml kind denotes an uploadable skill pack.
func isSkillPackKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "pack", "skill":
		return true
	default:
		return false
	}
}

// scanSkillPacks discovers skill packs under dir: subdirectories that contain a regular
// SKILL.md and either no plugin.yaml or a plugin.yaml whose kind is a skill/pack kind.
// Hook/executor (and other non-skill) plugins are skipped silently.
func scanSkillPacks(dir string) ([]skillPack, []sdk.DriftItem, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, nil
	}
	packs := make([]skillPack, 0, len(entries))
	var (
		issues []sdk.DriftItem
		notes  []string
	)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		packDir := filepath.Join(dir, entry.Name())
		skillPath := filepath.Join(packDir, skillEntryFile)
		sInfo, sErr := os.Lstat(skillPath)
		if sErr != nil || sInfo.Mode()&os.ModeSymlink != 0 || !sInfo.Mode().IsRegular() {
			continue
		}

		var pm struct {
			Name      string `yaml:"name"`
			Kind      string `yaml:"kind"`
			Transport string `yaml:"transport"`
			Disabled  bool   `yaml:"disabled"`
		}
		pyaml := filepath.Join(packDir, pluginManifestFile)
		if pInfo, pErr := os.Lstat(pyaml); pErr == nil {
			if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.Mode().IsRegular() {
				continue
			}
			raw, rErr := os.ReadFile(pyaml) // #nosec G304 -- Lstat-verified plugin manifest inside skills dir
			if rErr != nil {
				continue
			}
			if yErr := yaml.Unmarshal(raw, &pm); yErr != nil {
				issues = append(issues, sdk.DriftItem{
					Kind:   "invalid_plugin_manifest",
					Target: entry.Name(),
					Detail: yErr.Error(),
				})
				continue
			}
			if pm.Disabled || !isSkillPackKind(pm.Kind) {
				continue
			}
		}

		skillRaw, rErr := os.ReadFile(skillPath) // #nosec G304 -- Lstat-verified SKILL.md inside skills dir
		if rErr != nil {
			continue
		}
		fm, fmErr := skills.ValidateSkillFrontmatter(skillRaw)
		name := firstNonEmpty(pm.Name, fm.Name, entry.Name())
		if fmErr != nil {
			issues = append(issues, sdk.DriftItem{
				Kind:   "invalid_skill_frontmatter",
				Target: name,
				Detail: fmErr.Error(),
			})
		}
		files, fileIssues, fileNotes := collectSkillFiles(name, packDir)
		issues = append(issues, fileIssues...)
		notes = append(notes, fileNotes...)

		content := string(skillRaw)
		packs = append(packs, skillPack{
			rendered: sdk.SyncRenderedSkill{
				Name:        name,
				Transport:   firstNonEmpty(pm.Transport, defaultSkillTransit),
				Kind:        firstNonEmpty(pm.Kind, defaultSkillKind),
				Description: fm.Description,
				FileCount:   len(files),
				SkillSHA256: SHA256Hex(content),
			},
			content: content,
			files:   files,
		})
	}
	sort.Slice(packs, func(i, j int) bool { return packs[i].rendered.Name < packs[j].rendered.Name })
	return packs, issues, notes
}

func collectSkillFiles(name, packDir string) ([]sdk.SyncSkillFile, []sdk.DriftItem, []string) {
	var (
		files  []sdk.SyncSkillFile
		issues []sdk.DriftItem
		notes  []string
		total  int
	)
	for _, sub := range skillPackSubdirs {
		subRoot := filepath.Join(packDir, sub)
		fi, err := os.Lstat(subRoot)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		walkErr := filepath.WalkDir(subRoot, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			base := d.Name()
			if d.IsDir() {
				if base == "__pycache__" || (strings.HasPrefix(base, ".") && p != subRoot) {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 || strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".pyc") {
				return nil
			}
			info, iErr := os.Lstat(p)
			if iErr != nil || !info.Mode().IsRegular() {
				return nil //nolint:nilerr // unreadable or non-regular entries are skipped
			}
			rel, relErr := filepath.Rel(packDir, p)
			if relErr != nil {
				return relErr
			}
			rel = filepath.ToSlash(rel)
			if info.Size() > maxSkillFileBytes {
				issues = append(issues, sdk.DriftItem{
					Kind:   "skill_pack_too_large",
					Target: name,
					Detail: fmt.Sprintf("File %s exceeds %d bytes", rel, maxSkillFileBytes),
				})
				return nil
			}
			data, rErr := os.ReadFile(p) // #nosec G304 -- Lstat-verified regular file strictly inside packDir
			if rErr != nil {
				return rErr
			}
			if !utf8.Valid(data) {
				notes = append(notes, fmt.Sprintf("skill %s: non-UTF-8 file %s is not uploaded", name, rel))
				return nil
			}
			total += len(data)
			files = append(files, sdk.SyncSkillFile{Path: rel, Content: string(data)})
			return nil
		})
		if walkErr != nil {
			issues = append(issues, sdk.DriftItem{
				Kind:   "invalid_skill_file",
				Target: name,
				Detail: walkErr.Error(),
			})
		}
	}
	if len(files) > maxSkillFiles {
		issues = append(issues, sdk.DriftItem{
			Kind:   "skill_pack_too_large",
			Target: name,
			Detail: fmt.Sprintf("Skill pack has %d auxiliary files (max %d)", len(files), maxSkillFiles),
		})
	}
	if total > maxSkillPackBytes {
		issues = append(issues, sdk.DriftItem{
			Kind:   "skill_pack_too_large",
			Target: name,
			Detail: fmt.Sprintf("Skill pack auxiliary files total %d bytes (max %d)", total, maxSkillPackBytes),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, issues, notes
}

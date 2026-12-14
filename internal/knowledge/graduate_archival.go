package knowledge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Canonical 3-way archival destinations, option labels, and approval metadata keys.
const (
	DefaultArchiveKBDir       = "01-Project-Knowledge"
	DefaultArchiveRunbooksDir = "02-Runbooks"

	ArchiveModeKB             = "kb"
	ArchiveModeRunbook        = "runbook"
	ArchiveModeSkillReference = "skill_reference"
	ArchiveModeSkillPack      = "skill_pack"

	ArchiveOptionKB             = "Write to KB (01-Project-Knowledge)"
	ArchiveOptionRunbook        = "Write 5-Section Runbook (02-Runbooks)"
	ArchiveOptionSkillReference = "Update L1 Skill Reference"

	defaultDraftSlugStem = "draft"

	ApprovalMetaArchiveKBDir      = "archive_kb_dir"
	ApprovalMetaArchiveRunbookDir = "archive_runbook_dir"
	ApprovalMetaTargetSkill       = "target_skill"
	ApprovalMetaTargetRefFile     = "target_ref_file"
	ApprovalMetaSkillOverlapJSON  = "skill_overlap_json"
)

var (
	reValidPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)
	reSafeRefTopic  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}\.md$`)
)

// DeriveSkillPackSlug builds a deterministic confined L1 pack slug from a note path and ID.
func DeriveSkillPackSlug(relPath, noteID string) string {
	stem := slugifyFilename(filenameStem(relPath))
	shortID := strings.ToLower(strings.TrimSpace(noteID))
	if len(shortID) > 6 {
		shortID = shortID[:6]
	}
	var slug string
	if shortID != "" {
		slug = fmt.Sprintf("kb-skill-%s-%s", stem, shortID)
	} else {
		slug = fmt.Sprintf("kb-skill-%s", stem)
	}
	if len(slug) > 62 {
		slug = strings.TrimRight(slug[:62], "-_")
	}
	return slug
}

// IsValidSkillPackSlug reports whether slug is a safe confined single-segment plugin directory name.
func IsValidSkillPackSlug(slug string) bool {
	return reValidPackSlug.MatchString(strings.TrimSpace(slug))
}

// ValidateConfinedSkillPackTarget verifies pluginsDir and packSlug contain no symlinks or .. escapes via os.Lstat.
func ValidateConfinedSkillPackTarget(pluginsDir, packSlug string, allowOverwrite, createDirs bool) (string, error) {
	slug := strings.TrimSpace(packSlug)
	if !IsValidSkillPackSlug(slug) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid L1 skill pack slug %q", slug))
	}
	rawPlugins := strings.TrimSpace(pluginsDir)
	if rawPlugins == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is required for L1 skill graduation")
	}
	absPlugins, err := filepath.Abs(rawPlugins)
	if err != nil {
		return "", errcode.ErrConfigInvalid.Wrap(err)
	}

	if info, lstatErr := os.Lstat(absPlugins); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir must not be a symlink")
		}
		if !info.IsDir() {
			return "", errcode.ErrConfigInvalid.WithMsg("workspace plugins_dir is not a directory")
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if parentInfo, pErr := os.Lstat(filepath.Dir(absPlugins)); pErr == nil && parentInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir parent must not be a symlink")
		}
		if createDirs {
			if mkErr := os.MkdirAll(absPlugins, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
			chk, chkErr := os.Lstat(absPlugins)
			if chkErr != nil || chk.Mode()&os.ModeSymlink != 0 || !chk.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir failed post-create lstat confinement check")
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	packDir := filepath.Clean(filepath.Join(absPlugins, slug))
	rel, relErr := filepath.Rel(absPlugins, packDir)
	if relErr != nil || rel != slug || strings.Contains(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack_slug %q escapes plugins_dir", slug))
	}

	if pInfo, lstatErr := os.Lstat(packDir); lstatErr == nil {
		if pInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack directory %q must not be a symlink", slug))
		}
		if !pInfo.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack path %q is not a directory", slug))
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if createDirs {
			if mkErr := os.Mkdir(packDir, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	for _, fileName := range []string{"plugin.yaml", "SKILL.md"} {
		fp := filepath.Join(packDir, fileName)
		if fInfo, fErr := os.Lstat(fp); fErr == nil {
			if fInfo.Mode()&os.ModeSymlink != 0 || fInfo.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack file %q must be a regular file, not a symlink or directory", fileName))
			}
			if !allowOverwrite {
				return "", errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("L1 skill pack %q already exists (%s); pass --overwrite to replace", slug, fileName))
			}
		} else if !errors.Is(fErr, os.ErrNotExist) {
			return "", errcode.ErrInternal.Wrap(fErr)
		}
	}
	return packDir, nil
}

// WriteConfinedSkillPack atomically writes plugin.yaml and SKILL.md inside `<pluginsDir>/<packSlug>/` after os.Lstat confinement validation.
func WriteConfinedSkillPack(
	pluginsDir, packSlug, title, description, vaultID, sourceRelPath, skillBody string,
	allowOverwrite bool,
) (packDir, manifestPath, skillPath string, err error) {
	packDir, err = ValidateConfinedSkillPackTarget(pluginsDir, packSlug, allowOverwrite, true)
	if err != nil {
		return "", "", "", err
	}

	manifest := sdk.PluginManifest{
		APIVersion:  "xtwin.io/v1alpha1",
		Name:        strings.TrimSpace(packSlug),
		Version:     "0.1.0",
		Kind:        sdk.PluginKindPack,
		Transport:   sdk.TransportDeclarative,
		Description: sanitizeDraftText(description),
		SkillFiles:  []string{"SKILL.md"},
		AttachTo:    []string{"*"},
	}
	var mfBuf bytes.Buffer
	enc := yaml.NewEncoder(&mfBuf)
	enc.SetIndent(2)
	if encErr := enc.Encode(manifest); encErr != nil {
		_ = enc.Close()
		return "", "", "", errcode.ErrInternal.Wrap(encErr)
	}
	if closeErr := enc.Close(); closeErr != nil {
		return "", "", "", errcode.ErrInternal.Wrap(closeErr)
	}

	var skBuf strings.Builder
	trimmedBody := strings.TrimSpace(sanitizeDraftText(skillBody))
	if strings.HasPrefix(trimmedBody, "---") {
		skBuf.WriteString(trimmedBody)
		skBuf.WriteByte('\n')
	} else {
		fmData := struct {
			Name        string `yaml:"name"`
			Description string `yaml:"description"`
		}{
			Name:        strings.TrimSpace(packSlug),
			Description: nonEmptyStr(strings.TrimSpace(sanitizeDraftText(description)), strings.TrimSpace(sanitizeDraftText(title))),
		}
		if rawFM, fmErr := yaml.Marshal(fmData); fmErr == nil {
			skBuf.WriteString("---\n")
			skBuf.Write(rawFM)
			skBuf.WriteString("---\n\n")
		}
		fmt.Fprintf(&skBuf, "# %s\n\n", strings.TrimSpace(sanitizeDraftText(title)))
		if strings.TrimSpace(sourceRelPath) != "" {
			if strings.TrimSpace(vaultID) != "" {
				fmt.Fprintf(&skBuf, "> Graduated from knowledge vault `%s` note `%s`.\n\n", sanitizeDraftText(vaultID), sanitizeDraftText(sourceRelPath))
			} else {
				fmt.Fprintf(&skBuf, "> Graduated from knowledge note `%s`.\n\n", sanitizeDraftText(sourceRelPath))
			}
		}
		skBuf.WriteString(trimmedBody)
		skBuf.WriteByte('\n')
	}

	manifestPath = filepath.Join(packDir, "plugin.yaml")
	skillPath = filepath.Join(packDir, "SKILL.md")
	if err := atomicWriteRegularFile(packDir, manifestPath, mfBuf.Bytes()); err != nil {
		return "", "", "", err
	}
	if err := atomicWriteRegularFile(packDir, skillPath, []byte(skBuf.String())); err != nil {
		return "", "", "", err
	}
	return packDir, manifestPath, skillPath, nil
}

func atomicWriteRegularFile(dir, destPath string, data []byte) error {
	if info, err := os.Lstat(destPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return errcode.ErrPluginInvalid.WithMsg("refusing to overwrite symlink or directory")
		}
	}
	tmpFile, err := os.CreateTemp(dir, ".xtwin-pack-*.tmp")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if chmodErr := tmpFile.Chmod(0o600); chmodErr != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.Wrap(chmodErr)
	}
	if _, writeErr := tmpFile.Write(data); writeErr != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.Wrap(writeErr)
	}
	if closeErr := tmpFile.Close(); closeErr != nil {
		return errcode.ErrInternal.Wrap(closeErr)
	}
	if renameErr := os.Rename(tmpName, destPath); renameErr != nil {
		return errcode.ErrInternal.Wrap(renameErr)
	}
	cleanup = false
	return nil
}

// ResolveArchiveOption normalizes an owner-selected option label or explicit mode into a canonical archival mode.
func ResolveArchiveOption(selectedOption, explicitMode string) (string, bool) {
	raw := strings.TrimSpace(explicitMode)
	if raw == "" {
		raw = strings.TrimSpace(selectedOption)
	}
	if raw == "" {
		return "", true
	}
	low := strings.ToLower(raw)
	switch {
	case low == ArchiveModeKB || strings.EqualFold(low, DefaultArchiveKBDir) ||
		strings.HasPrefix(low, "write to kb") || strings.Contains(low, "01-project-knowledge"):
		return ArchiveModeKB, true
	case low == ArchiveModeRunbook || strings.EqualFold(low, DefaultArchiveRunbooksDir) ||
		strings.Contains(low, "runbook") || strings.Contains(low, "02-runbooks"):
		return ArchiveModeRunbook, true
	case low == ArchiveModeSkillReference || low == "update_skill_reference" ||
		strings.HasPrefix(low, "update l1 skill reference") || strings.Contains(low, "/references/") || strings.HasPrefix(low, "references/"):
		return ArchiveModeSkillReference, true
	case low == ArchiveModeSkillPack || low == "skill_pack" || strings.HasPrefix(low, "create l1 skill pack"):
		return ArchiveModeSkillPack, true
	default:
		return "", false
	}
}

// Build3WayArchivalOptions returns the 3 canonical owner DM archival card options.
func Build3WayArchivalOptions(kbDir, runbooksDir, targetSkill, targetRefFile string) []string {
	effKB := nonEmptyStr(kbDir, DefaultArchiveKBDir)
	effRB := nonEmptyStr(runbooksDir, DefaultArchiveRunbooksDir)
	opt1 := fmt.Sprintf("Write to KB (%s)", effKB)
	opt2 := fmt.Sprintf("Write 5-Section Runbook (%s)", effRB)
	opt3 := ArchiveOptionSkillReference
	if skill := strings.TrimSpace(targetSkill); skill != "" {
		topic := nonEmptyStr(targetRefFile, "topic.md")
		opt3 = fmt.Sprintf("Update L1 Skill Reference (%s/references/%s)", skill, topic)
	}
	return []string{opt1, opt2, opt3}
}

// BuildGraduationApprovalCard constructs a channel-neutral owner DM ApprovalCard carrying
// the 3-way archival options and detected skills_fts overlap summary.
func BuildGraduationApprovalCard(apr store.Approval, payload store.ApprovalPayload, confirmURL string) sdk.ApprovalCard {
	options := make([]string, 0, len(payload.Options))
	for _, opt := range payload.Options {
		if trimmed := strings.TrimSpace(opt); trimmed != "" {
			options = append(options, trimmed)
		}
	}
	if len(options) == 0 {
		options = Build3WayArchivalOptions(
			payload.Metadata[ApprovalMetaArchiveKBDir],
			payload.Metadata[ApprovalMetaArchiveRunbookDir],
			nonEmptyStr(payload.Metadata[ApprovalMetaTargetSkill], payload.Metadata[store.ApprovalMetaPackSlug]),
			payload.Metadata[ApprovalMetaTargetRefFile],
		)
	}

	var summaryParts []string
	if src := nonEmptyStr(payload.Metadata[store.ApprovalMetaNoteRelPath], payload.Metadata[store.ApprovalMetaDraftRelPath]); src != "" {
		summaryParts = append(summaryParts, "Source: `"+src+"`")
	}
	if rawOverlaps := strings.TrimSpace(payload.Metadata[ApprovalMetaSkillOverlapJSON]); rawOverlaps != "" {
		var overlaps []SkillOverlapMatch
		if json.Unmarshal([]byte(rawOverlaps), &overlaps) == nil && len(overlaps) > 0 {
			top := overlaps[0]
			summaryParts = append(summaryParts, fmt.Sprintf("Overlap (`skills_fts`): `%s` (BM25=%.2f, suggestion=%s)", top.RelPath, top.BM25Score, top.Suggestion))
		}
	}
	if bodyPreview := firstSentence(stripMarkdownHeadings(payload.Prompt), 240); bodyPreview != "" {
		summaryParts = append(summaryParts, sanitizeDraftText(bodyPreview))
	}

	meta := map[string]string{
		store.ApprovalMetaVaultID:     payload.Metadata[store.ApprovalMetaVaultID],
		ApprovalMetaArchiveKBDir:      nonEmptyStr(payload.Metadata[ApprovalMetaArchiveKBDir], DefaultArchiveKBDir),
		ApprovalMetaArchiveRunbookDir: nonEmptyStr(payload.Metadata[ApprovalMetaArchiveRunbookDir], DefaultArchiveRunbooksDir),
	}
	if s := strings.TrimSpace(payload.Metadata[ApprovalMetaTargetSkill]); s != "" {
		meta[ApprovalMetaTargetSkill] = s
	}
	if s := strings.TrimSpace(payload.Metadata[ApprovalMetaTargetRefFile]); s != "" {
		meta[ApprovalMetaTargetRefFile] = s
	}
	if strings.TrimSpace(confirmURL) != "" {
		meta[sdk.MetaKeyConfirmURL] = strings.TrimSpace(confirmURL)
	}

	question := nonEmptyStr(payload.Question, "Choose archival destination:")
	return sdk.ApprovalCard{
		ApprovalID: apr.ID,
		Kind:       apr.Kind,
		Title:      fmt.Sprintf("KB Graduation | %s", apr.ID),
		Subject:    apr.Subject,
		AgentName:  apr.TargetAgent,
		Summary:    strings.Join(summaryParts, "\n"),
		Question:   question,
		Options:    options,
		Metadata:   meta,
	}
}

// ValidateExistingSkillReferenceTarget verifies pluginsDir, existing L1 plugin packDir, references/, and target topic file
// with strict os.Lstat symlink rejection and traversal confinement.
func ValidateExistingSkillReferenceTarget(pluginsDir, packSlug, refFile string) error {
	slug := strings.TrimSpace(packSlug)
	if !IsValidSkillPackSlug(slug) {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid target L1 plugin slug %q", slug))
	}
	cleanRef := strings.TrimSpace(refFile)
	if !reSafeRefTopic.MatchString(cleanRef) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid skill reference filename %q (must match ^[a-z0-9][a-z0-9._-]{0,63}\\.md$)", refFile))
	}
	rawPlugins := strings.TrimSpace(pluginsDir)
	if rawPlugins == "" {
		return errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is required to update an L1 skill reference")
	}
	absPlugins, err := filepath.Abs(rawPlugins)
	if err != nil {
		return errcode.ErrConfigInvalid.Wrap(err)
	}
	pInfo, err := os.Lstat(absPlugins)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errcode.ErrEffectRejected.WithMsg("workspace plugins_dir does not exist")
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
		return errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir must be a real non-symlink directory")
	}

	packDir := filepath.Clean(filepath.Join(absPlugins, slug))
	rel, err := filepath.Rel(absPlugins, packDir)
	if err != nil || rel != slug || strings.Contains(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack_slug %q escapes plugins_dir", slug))
	}
	packInfo, err := os.Lstat(packDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("existing L1 plugin %q not found in plugins_dir", slug))
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if packInfo.Mode()&os.ModeSymlink != 0 || !packInfo.IsDir() {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target plugin %q must be a real non-symlink directory", slug))
	}

	hasManifestOrSkill := false
	for _, marker := range []string{"plugin.yaml", "SKILL.md"} {
		mfInfo, mfErr := os.Lstat(filepath.Join(packDir, marker))
		if mfErr == nil && mfInfo.Mode()&os.ModeSymlink == 0 && mfInfo.Mode().IsRegular() {
			hasManifestOrSkill = true
			break
		}
	}
	if !hasManifestOrSkill {
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target directory %q is not an existing L1 skill pack (missing plugin.yaml or SKILL.md)", slug))
	}

	refsDir := filepath.Join(packDir, "references")
	if rInfo, rErr := os.Lstat(refsDir); rErr == nil {
		if rInfo.Mode()&os.ModeSymlink != 0 || !rInfo.IsDir() {
			return errcode.ErrPluginInvalid.WithMsg("plugin references/ path must be a real non-symlink directory")
		}
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return errcode.ErrInternal.Wrap(rErr)
	}

	destPath := filepath.Join(refsDir, cleanRef)
	if dInfo, dErr := os.Lstat(destPath); dErr == nil {
		if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.Mode().IsRegular() {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("reference file %q must be a regular non-symlink file", cleanRef))
		}
	} else if !errors.Is(dErr, os.ErrNotExist) {
		return errcode.ErrInternal.Wrap(dErr)
	}
	return nil
}

// UpsertConfinedSkillReference atomically creates or incrementally appends a deduplicated section
// into `<pluginsDir>/<packSlug>/references/<refFile>` under strict os.Lstat confinement.
func UpsertConfinedSkillReference(
	pluginsDir, packSlug, refFile, title, vaultID, sourceRelPath, sourceID, sourceSHA256, body string,
) (packDir, refPath string, err error) {
	if err := ValidateExistingSkillReferenceTarget(pluginsDir, packSlug, refFile); err != nil {
		return "", "", err
	}
	absPlugins, _ := filepath.Abs(strings.TrimSpace(pluginsDir))
	packDir = filepath.Clean(filepath.Join(absPlugins, strings.TrimSpace(packSlug)))
	refsDir := filepath.Join(packDir, "references")
	if _, statErr := os.Lstat(refsDir); errors.Is(statErr, os.ErrNotExist) {
		if mkErr := os.Mkdir(refsDir, 0o750); mkErr != nil {
			return "", "", errcode.ErrInternal.Wrap(mkErr)
		}
		chk, chkErr := os.Lstat(refsDir)
		if chkErr != nil || chk.Mode()&os.ModeSymlink != 0 || !chk.IsDir() {
			return "", "", errcode.ErrPluginInvalid.WithMsg("references/ failed post-create lstat confinement check")
		}
	}

	cleanRef := strings.TrimSpace(refFile)
	refPath = filepath.Join(refsDir, cleanRef)

	cleanTitle := nonEmptyStr(strings.TrimSpace(sanitizeDraftText(title)), filenameStem(cleanRef))
	cleanBody := strings.TrimSpace(sanitizeRunbookText(body))
	markerID := nonEmptyStr(strings.TrimSpace(sourceSHA256), nonEmptyStr(strings.TrimSpace(sourceRelPath), strings.TrimSpace(sourceID)))
	if len(markerID) > 16 {
		markerID = markerID[:16]
	}
	marker := fmt.Sprintf("<!-- xtwin-source: %s -->", sanitizeDraftText(markerID))

	var sec strings.Builder
	fmt.Fprintf(&sec, "## %s\n\n", cleanTitle)
	if strings.TrimSpace(sourceRelPath) != "" {
		fmt.Fprintf(&sec, "> Graduated from `%s` (`%s`).\n\n", nonEmptyStr(strings.TrimSpace(vaultID), defaultVaultID), sanitizeDraftText(sourceRelPath))
	}
	sec.WriteString(cleanBody)
	sec.WriteString("\n\n")
	sec.WriteString(marker)
	sec.WriteByte('\n')

	var finalContent []byte
	if existingBytes, readErr := os.ReadFile(refPath); readErr == nil { // #nosec G304 -- Lstat-verified regular file inside confined references/
		existingStr := string(existingBytes)
		if markerID != "" && strings.Contains(existingStr, marker) {
			return packDir, refPath, nil
		}
		trimmed := strings.TrimRight(existingStr, "\r\n")
		if trimmed == "" {
			finalContent = []byte(sec.String())
		} else {
			finalContent = []byte(trimmed + "\n\n---\n\n" + sec.String())
		}
	} else if errors.Is(readErr, os.ErrNotExist) {
		var full strings.Builder
		fmt.Fprintf(&full, "# %s\n\n", cleanTitle)
		full.WriteString(sec.String())
		finalContent = []byte(full.String())
	} else {
		return "", "", errcode.ErrInternal.Wrap(readErr)
	}

	if writeErr := atomicWriteRegularFile(refsDir, refPath, finalContent); writeErr != nil {
		return "", "", writeErr
	}
	return packDir, refPath, nil
}

func validateArchivalVaultTargetRelPath(rawTarget, draftsDir string) (string, error) {
	norm, err := NormalizeRelPath(rawTarget)
	if err != nil {
		return "", err
	}
	if valErr := validateReadableRelPath(norm, true); valErr != nil {
		return "", valErr
	}
	if !strings.EqualFold(path.Ext(norm), markdownExtension) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("archival path %q must use %s extension", norm, markdownExtension))
	}
	if draftsDir != "" && isPathInsideDir(norm, draftsDir) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("archival path %q cannot point inside drafts_dir %q", norm, draftsDir))
	}
	return norm, nil
}

func deriveMarkdownFilename(relPath, title, fallbackID string) string {
	if base := strings.TrimSpace(path.Base(relPath)); base != "" && base != "." && base != "/" {
		stem := slugifyFilename(strings.TrimSuffix(base, path.Ext(base)))
		if stem != "" && stem != defaultDraftSlugStem {
			return stem + markdownExtension
		}
	}
	stem := slugifyFilename(title)
	if stem != "" && stem != defaultDraftSlugStem {
		return stem + markdownExtension
	}
	idSlug := slugifyFilename(fallbackID)
	if idSlug == "" {
		idSlug = "note"
	}
	return idSlug + markdownExtension
}

func normalizeSkillRefTopic(explicitRef, relPath, title, fallbackID string) string {
	trimmed := strings.TrimSpace(explicitRef)
	if trimmed != "" {
		trimmed = strings.ReplaceAll(trimmed, `\`, "/")
		if idx := strings.LastIndex(trimmed, "/references/"); idx >= 0 {
			trimmed = trimmed[idx+len("/references/"):]
		} else {
			trimmed = strings.TrimPrefix(trimmed, "references/")
		}
		trimmed = path.Base(trimmed)
		if !strings.HasSuffix(strings.ToLower(trimmed), markdownExtension) {
			trimmed = slugifyFilename(trimmed) + markdownExtension
		}
		lower := strings.ToLower(trimmed)
		if reSafeRefTopic.MatchString(lower) {
			return lower
		}
	}
	return deriveMarkdownFilename(relPath, title, fallbackID)
}

func resolveSkillTargetFromOverlaps(overlaps []SkillOverlapMatch, fallbackSkill, title, fallbackSeed string) (targetSkill, targetRefFile string) {
	topic := deriveMarkdownFilename(fallbackSeed, title, fallbackSeed)
	if len(overlaps) > 0 {
		top := overlaps[0]
		targetSkill = strings.TrimSpace(top.PackSlug)
		if top.DocKind == skillDocKindReference {
			prefix := top.PackSlug + "/references/"
			if strings.HasPrefix(top.RelPath, prefix) {
				cand := strings.TrimPrefix(top.RelPath, prefix)
				if reSafeRefTopic.MatchString(strings.ToLower(cand)) {
					topic = strings.ToLower(cand)
				}
			}
		}
		return targetSkill, topic
	}
	return strings.TrimSpace(fallbackSkill), topic
}

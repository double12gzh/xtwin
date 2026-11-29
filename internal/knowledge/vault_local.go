package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	markdownAltExtension = ".markdown"
	errMsgHiddenOrNonMD  = "hidden or non-markdown path not allowed"
)

func isMarkdownRelPath(cleanRel string) bool {
	ext := strings.ToLower(path.Ext(cleanRel))
	return ext == markdownExtension || ext == markdownAltExtension
}

func hasHiddenDotSegment(cleanRel string, rejectDoubleDotPrefix bool) bool {
	for _, seg := range strings.Split(cleanRel, "/") {
		if !strings.HasPrefix(seg, ".") {
			continue
		}
		if rejectDoubleDotPrefix || !strings.HasPrefix(seg, "..") {
			return true
		}
	}
	return false
}

func validateReadableRelPath(cleanRel string, rejectDoubleDotPrefix bool) error {
	if hasHiddenDotSegment(cleanRel, rejectDoubleDotPrefix) || !isMarkdownRelPath(cleanRel) {
		return errcode.ErrParamInvalid.WithMsg(errMsgHiddenOrNonMD)
	}
	return nil
}

// LocalVault implements Mode A sandboxed local directory / Obsidian Vault access.
type LocalVault struct {
	mu                sync.Mutex
	id                string
	absRoot           string
	obsidianVaultName string
}

// NewLocalVault constructs a sandboxed Mode A VaultProvider from cfg.
func NewLocalVault(cfg config.VaultConfig) (*LocalVault, error) {
	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		return nil, errcode.ErrParamMissing.WithMsg("vault id is required")
	}
	mode := strings.TrimSpace(cfg.Mode)
	if mode != "" && mode != config.VaultModeLocal {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("local vault cannot use mode %q", mode))
	}
	rawRoot := strings.TrimSpace(cfg.RootPath)
	if rawRoot == "" {
		return nil, errcode.ErrParamMissing.WithMsg("vault root_path is required")
	}
	absRoot, err := filepath.Abs(rawRoot)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed to resolve vault root_path").Wrap(err)
	}
	if info, statErr := os.Stat(absRoot); statErr == nil && !info.IsDir() {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("vault root_path %q is not a directory", absRoot))
	}

	return &LocalVault{
		id:                id,
		absRoot:           absRoot,
		obsidianVaultName: strings.TrimSpace(cfg.ObsidianVaultName),
	}, nil
}

// ID returns the configured vault identifier.
func (v *LocalVault) ID() string {
	return v.id
}

// Mode returns config.VaultModeLocal ("local").
func (v *LocalVault) Mode() string {
	return config.VaultModeLocal
}

// ListFiles walks the vault directory, skipping dot-directories, non-Markdown files,
// broken symlinks, and symlinks resolving outside the vault sandbox.
func (v *LocalVault) ListFiles(ctx context.Context) ([]VaultFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	info, err := os.Stat(v.absRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to stat vault root").Wrap(err)
	}
	if !info.IsDir() {
		return nil, errcode.ErrConfigInvalid.WithMsg("vault root_path is not a directory")
	}

	realRoot, err := filepath.EvalSymlinks(v.absRoot)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to resolve vault root symlinks").Wrap(err)
	}

	var files []VaultFile
	walkErr := filepath.WalkDir(realRoot, func(currPath string, d fs.DirEntry, walkEntryErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkEntryErr != nil {
			logger.Warn(ctx, "skipping unreadable vault entry", zap.String("vault_id", v.id), zap.String("error", logger.RedactSecrets(walkEntryErr.Error())))
			return nil
		}
		if currPath == realRoot {
			return nil
		}

		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				if !strings.HasPrefix(name, "..") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasPrefix(name, "..") {
				return nil
			}
		}

		if vf, ok := v.inspectWalkEntry(ctx, realRoot, currPath, d); ok {
			files = append(files, vf)
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files, nil
}

func (v *LocalVault) inspectWalkEntry(ctx context.Context, realRoot, currPath string, d fs.DirEntry) (VaultFile, bool) {
	name := d.Name()
	relOS, relErr := filepath.Rel(realRoot, currPath)
	if relErr != nil {
		return VaultFile{}, false
	}
	relSlash := filepath.ToSlash(relOS)

	// Handle symlinks strictly via EvalSymlinks containment check.
	if d.Type()&os.ModeSymlink != 0 {
		resolved, symErr := filepath.EvalSymlinks(currPath)
		if symErr != nil || !isConfined(realRoot, resolved) {
			logger.Warn(ctx, "skipping symlink outside vault sandbox", zap.String("vault_id", v.id), zap.String("rel_path", relSlash))
			return VaultFile{}, false
		}
		targetInfo, statErr := os.Stat(resolved)
		if statErr != nil || !targetInfo.Mode().IsRegular() {
			return VaultFile{}, false
		}
		if !strings.EqualFold(filepath.Ext(name), markdownExtension) {
			return VaultFile{}, false
		}
		shaHex, hashErr := hashFileSHA256(resolved)
		if hashErr != nil {
			logger.Warn(ctx, "skipping unhashable vault symlink", zap.String("vault_id", v.id), zap.String("rel_path", relSlash), zap.String("error", logger.RedactSecrets(hashErr.Error())))
			return VaultFile{}, false
		}
		return VaultFile{
			RelPath:       relSlash,
			ContentSHA256: shaHex,
			ModTimeNS:     targetInfo.ModTime().UTC().UnixNano(),
		}, true
	}

	if d.IsDir() || !strings.EqualFold(filepath.Ext(name), markdownExtension) {
		return VaultFile{}, false
	}

	fileInfo, infoErr := d.Info()
	if infoErr != nil || !fileInfo.Mode().IsRegular() {
		return VaultFile{}, false
	}
	shaHex, hashErr := hashFileSHA256(currPath)
	if hashErr != nil {
		logger.Warn(ctx, "skipping unhashable vault file", zap.String("vault_id", v.id), zap.String("rel_path", relSlash), zap.String("error", logger.RedactSecrets(hashErr.Error())))
		return VaultFile{}, false
	}
	return VaultFile{
		RelPath:       relSlash,
		ContentSHA256: shaHex,
		ModTimeNS:     fileInfo.ModTime().UTC().UnixNano(),
	}, true
}

// ReadFile reads one Markdown file inside the vault sandbox, rejecting traversal, hidden dotfiles,
// non-Markdown files, and symlink escapes (including intra-vault symlinks to hidden/non-Markdown targets).
func (v *LocalVault) ReadFile(ctx context.Context, relPath string) (VaultFile, error) {
	if err := ctx.Err(); err != nil {
		return VaultFile{}, err
	}
	normRel, err := NormalizeRelPath(relPath)
	if err != nil {
		return VaultFile{}, err
	}
	if err := validateReadableRelPath(normRel, false); err != nil {
		return VaultFile{}, err
	}
	cleanRel, resolved, err := v.resolveExistingForRead(normRel)
	if err != nil {
		return VaultFile{}, err
	}
	rootReal, err := v.resolveRootReal()
	if err != nil {
		return VaultFile{}, err
	}
	resolvedRel, relErr := filepath.Rel(rootReal, resolved)
	if relErr != nil {
		return VaultFile{}, errcode.ErrInternal.Wrap(relErr)
	}
	if err := validateReadableRelPath(filepath.ToSlash(resolvedRel), false); err != nil {
		return VaultFile{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return VaultFile{}, errcode.ErrTaskNotFound.WithMsg("vault file not found").Wrap(err)
		}
		return VaultFile{}, errcode.ErrInternal.Wrap(err)
	}
	if !info.Mode().IsRegular() {
		return VaultFile{}, errcode.ErrParamInvalid.WithMsg("vault target is not a regular file")
	}

	data, err := os.ReadFile(resolved) // #nosec G304 -- resolved path verified confined inside rootReal
	if err != nil {
		return VaultFile{}, errcode.ErrInternal.Wrap(err)
	}
	return VaultFile{
		RelPath:       cleanRel,
		Content:       data,
		ContentSHA256: ComputeSHA256Hex(data),
		ModTimeNS:     info.ModTime().UTC().UnixNano(),
	}, nil
}

type preparedMutation struct {
	kind       string
	cleanRel   string
	srcAbs     string
	dstAbs     string
	content    []byte
	hasContent bool
}

// ApplyMutations validates all mutations against the sandbox before atomically writing, renaming, or deleting files.
func (v *LocalVault) ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error) {
	if err := ctx.Err(); err != nil {
		return WritebackResult{}, err
	}
	if len(muts) == 0 {
		return WritebackResult{Mode: config.VaultModeLocal}, nil
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	prepared := make([]preparedMutation, 0, len(muts))
	for _, m := range muts {
		switch m.Kind {
		case MutationWrite:
			cleanRel, dstAbs, err := v.resolveTargetForWrite(m.RelPath)
			if err != nil {
				return WritebackResult{}, err
			}
			if m.NoOverwrite {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return WritebackResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists", cleanRel))
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return WritebackResult{}, errcode.ErrInternal.Wrap(statErr)
				}
			}
			prepared = append(prepared, preparedMutation{
				kind:       MutationWrite,
				cleanRel:   cleanRel,
				dstAbs:     dstAbs,
				content:    m.Content,
				hasContent: true,
			})
		case MutationRename:
			cleanSrc, srcAbs, err := v.resolveExistingForRead(m.RelPath)
			if err != nil {
				return WritebackResult{}, err
			}
			rootReal, err := v.resolveRootReal()
			if err != nil {
				return WritebackResult{}, err
			}
			srcLInfo, lerr := os.Lstat(filepath.Join(rootReal, filepath.FromSlash(cleanSrc)))
			if lerr != nil {
				return WritebackResult{}, errcode.ErrInternal.Wrap(lerr)
			}
			if srcLInfo.Mode()&os.ModeSymlink != 0 {
				return WritebackResult{}, errcode.ErrParamInvalid.WithMsg("refusing to rename symlink source")
			}
			if srcLInfo.IsDir() {
				return WritebackResult{}, errcode.ErrParamInvalid.WithMsg("refusing to rename directory")
			}
			cleanDst, dstAbs, err := v.resolveTargetForWrite(m.NewRelPath)
			if err != nil {
				return WritebackResult{}, err
			}
			if m.NoOverwrite && cleanSrc != cleanDst {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return WritebackResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists", cleanDst))
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return WritebackResult{}, errcode.ErrInternal.Wrap(statErr)
				}
			}
			prepared = append(prepared, preparedMutation{
				kind:       MutationRename,
				cleanRel:   cleanDst,
				srcAbs:     srcAbs,
				dstAbs:     dstAbs,
				content:    m.Content,
				hasContent: m.Content != nil,
			})
		case MutationDelete:
			cleanRel, dstAbs, err := v.resolveTargetForWrite(m.RelPath)
			if err != nil {
				return WritebackResult{}, err
			}
			if info, statErr := os.Lstat(dstAbs); statErr == nil {
				if info.IsDir() {
					return WritebackResult{}, errcode.ErrParamInvalid.WithMsg("refusing to delete directory")
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return WritebackResult{}, errcode.ErrInternal.Wrap(statErr)
			}
			prepared = append(prepared, preparedMutation{
				kind:     MutationDelete,
				cleanRel: cleanRel,
				dstAbs:   dstAbs,
			})
		default:
			return WritebackResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported vault mutation kind %q", m.Kind))
		}
	}

	lastRef := ""
	for _, pm := range prepared {
		if err := ctx.Err(); err != nil {
			return WritebackResult{}, err
		}
		switch pm.kind {
		case MutationWrite:
			if err := atomicWriteFile(pm.dstAbs, pm.content); err != nil {
				return WritebackResult{}, err
			}
			lastRef = pm.cleanRel
		case MutationRename:
			if pm.hasContent {
				if err := atomicWriteFile(pm.dstAbs, pm.content); err != nil {
					return WritebackResult{}, err
				}
				if pm.srcAbs != pm.dstAbs {
					if err := os.Remove(pm.srcAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
						return WritebackResult{}, errcode.ErrInternal.Wrap(err)
					}
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(pm.dstAbs), 0o750); err != nil {
					return WritebackResult{}, errcode.ErrInternal.Wrap(err)
				}
				if err := os.Rename(pm.srcAbs, pm.dstAbs); err != nil {
					return WritebackResult{}, errcode.ErrInternal.Wrap(err)
				}
			}
			lastRef = pm.cleanRel
		case MutationDelete:
			if err := os.Remove(pm.dstAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return WritebackResult{}, errcode.ErrInternal.Wrap(err)
			}
			lastRef = pm.cleanRel
		}
	}

	return WritebackResult{
		Ref:  lastRef,
		Mode: config.VaultModeLocal,
	}, nil
}

// DeepLink formats an obsidian://open?vault=...&file=... URI when obsidian_vault_name is configured,
// or returns the normalized relative path otherwise.
func (v *LocalVault) DeepLink(relPath string) string {
	cleanRel, err := NormalizeRelPath(relPath)
	if err != nil {
		cleanRel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath))), "./")
	}
	if v.obsidianVaultName == "" {
		return cleanRel
	}
	stem := cleanRel
	if len(stem) >= len(markdownExtension) && strings.EqualFold(stem[len(stem)-len(markdownExtension):], markdownExtension) {
		stem = stem[:len(stem)-len(markdownExtension)]
	}
	encVault := strings.ReplaceAll(url.QueryEscape(v.obsidianVaultName), "+", "%20")
	encFile := strings.ReplaceAll(url.QueryEscape(stem), "+", "%20")
	return "obsidian://open?vault=" + encVault + "&file=" + encFile
}

// Health reports whether the local vault directory exists and is readable.
func (v *LocalVault) Health(ctx context.Context) sdk.HealthReport {
	reportName := "kb_vault_" + v.id
	if err := ctx.Err(); err != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthUnknown,
			Detail: err.Error(),
		}
	}
	info, err := os.Stat(v.absRoot)
	if errors.Is(err, os.ErrNotExist) {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("local vault directory %q does not exist yet", v.absRoot),
			ActionHint: "create the vault directory or add markdown notes then run 'xtwin kb sync'",
		}
	}
	if err != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthDanger,
			Detail: logger.RedactSecrets(err.Error()),
		}
	}
	if !info.IsDir() {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthDanger,
			Detail: fmt.Sprintf("vault root_path %q is not a directory", v.absRoot),
		}
	}
	if _, err := os.ReadDir(v.absRoot); err != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthDanger,
			Detail: logger.RedactSecrets(err.Error()),
		}
	}
	return sdk.HealthReport{
		Name:   reportName,
		Kind:   "knowledge",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("local vault %q is readable", v.absRoot),
	}
}

func (v *LocalVault) resolveRootReal() (string, error) {
	if resolved, err := filepath.EvalSymlinks(v.absRoot); err == nil {
		return resolved, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errcode.ErrInternal.Wrap(err)
	}
	return evalDeepestAncestor(v.absRoot)
}

func (v *LocalVault) resolveExistingForRead(relPath string) (cleanRel, realTarget string, err error) {
	cleanRel, err = NormalizeRelPath(relPath)
	if err != nil {
		return "", "", err
	}
	rootReal, err := v.resolveRootReal()
	if err != nil {
		return "", "", err
	}
	candidate := filepath.Join(rootReal, filepath.FromSlash(cleanRel))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if linfo, lerr := os.Lstat(candidate); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				return "", "", errcode.ErrParamInvalid.WithMsg("broken symlink inside vault is rejected")
			}
			return "", "", errcode.ErrTaskNotFound.WithMsg("vault file not found").Wrap(err)
		}
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	if !isConfined(rootReal, resolved) {
		return "", "", errcode.ErrParamInvalid.WithMsg("symlink escapes vault sandbox")
	}
	return cleanRel, resolved, nil
}

func (v *LocalVault) resolveTargetForWrite(relPath string) (cleanRel, realTarget string, err error) {
	cleanRel, err = NormalizeRelPath(relPath)
	if err != nil {
		return "", "", err
	}
	rootReal, err := v.resolveRootReal()
	if err != nil {
		return "", "", err
	}

	// Walk segments from rootReal to check every existing component for symlink escapes.
	parts := strings.Split(cleanRel, "/")
	curr := rootReal
	for i, seg := range parts {
		curr = filepath.Join(curr, seg)
		linfo, lerr := os.Lstat(curr)
		if errors.Is(lerr, os.ErrNotExist) {
			// Append remaining missing segments onto curr.
			for _, rem := range parts[i+1:] {
				curr = filepath.Join(curr, rem)
			}
			break
		}
		if lerr != nil {
			return "", "", errcode.ErrInternal.Wrap(lerr)
		}
		isLeaf := i == len(parts)-1
		if linfo.Mode()&os.ModeSymlink != 0 {
			if isLeaf {
				return "", "", errcode.ErrParamInvalid.WithMsg("refusing to mutate through symlink target")
			}
			resolvedDir, symErr := filepath.EvalSymlinks(curr)
			if symErr != nil || !isConfined(rootReal, resolvedDir) {
				return "", "", errcode.ErrParamInvalid.WithMsg("parent symlink escapes vault sandbox")
			}
			curr = resolvedDir
		}
	}

	ancestorReal, err := evalDeepestAncestor(filepath.Dir(curr))
	if err != nil {
		return "", "", err
	}
	if !isConfined(rootReal, ancestorReal) {
		return "", "", errcode.ErrParamInvalid.WithMsg("write target escapes vault sandbox")
	}
	return cleanRel, filepath.Join(ancestorReal, filepath.Base(curr)), nil
}

func evalDeepestAncestor(target string) (string, error) {
	curr := filepath.Clean(target)
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(curr)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", errcode.ErrInternal.Wrap(err)
		}
		parent := filepath.Dir(curr)
		if parent == curr {
			return "", errcode.ErrInternal.Wrap(err)
		}
		tail = append(tail, filepath.Base(curr))
		curr = parent
	}
}

func isConfined(rootReal, targetReal string) bool {
	rel, err := filepath.Rel(rootReal, targetReal)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func hashFileSHA256(absPath string) (string, error) {
	f, err := os.Open(absPath) // #nosec G304 -- path validated inside LocalVault sandbox
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func atomicWriteFile(targetAbs string, content []byte) error {
	dir := filepath.Dir(targetAbs)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmp, err := os.CreateTemp(dir, ".xtwin-kb-*.tmp")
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

	if len(content) > 0 {
		if _, err := tmp.Write(content); err != nil {
			_ = tmp.Close()
			return errcode.ErrInternal.Wrap(err)
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := os.Rename(tmpName, targetAbs); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return nil
}

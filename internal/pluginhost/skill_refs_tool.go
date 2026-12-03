package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ToolNameSkillReadReference is the qualified built-in tool name for progressive L1 skill reference loading.
const (
	ToolNameSkillReadReference = "skill__read_reference"
	toolServerSkill            = "skill"
	toolActionReadReference    = "read_reference"
	maxSkillReferenceBytes     = 32 * 1024
)

var reSafePackSlug = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// SkillReferenceToolProvider exposes `skill__read_reference(pack, file)` strictly confined under `<PluginsDir>/<pack>/references/`.
type SkillReferenceToolProvider struct {
	pluginsDir string
}

// NewSkillReferenceToolProvider constructs a confined read-only SkillReferenceToolProvider.
func NewSkillReferenceToolProvider(pluginsDir string) *SkillReferenceToolProvider {
	trimmed := strings.TrimSpace(pluginsDir)
	if trimmed == "" {
		return nil
	}
	return &SkillReferenceToolProvider{pluginsDir: trimmed}
}

// ListTools returns the `skill__read_reference` tool definition.
func (p *SkillReferenceToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.pluginsDir == "" {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        toolServerSkill,
			Name:          toolActionReadReference,
			QualifiedName: ToolNameSkillReadReference,
			Description:   "List (when file is omitted) or read a reference document (.md, .txt, .json, <= 32 KiB) under plugins/<pack>/references/.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pack": map[string]any{
						"type":        "string",
						"description": "Declarative plugin pack slug under workspace plugins_dir.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional relative .md/.txt/.json filename inside references/ (omit to list available reference files).",
					},
				},
				"required": []string{"pack"},
			},
		},
	}, nil
}

type skillReadRefArgs struct {
	Pack string `json:"pack"`
	File string `json:"file"`
}

// CallTool executes `skill__read_reference` with strict os.Lstat symlink, traversal, extension, and 32 KiB size enforcement.
func (p *SkillReferenceToolProvider) CallTool(_ context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.pluginsDir == "" {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("plugins_dir is not configured for skill__read_reference")
	}
	if qualifiedName != ToolNameSkillReadReference {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown skill tool %q", qualifiedName))
	}

	var args skillReadRefArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for skill__read_reference").Wrap(err)
	}
	pack := strings.TrimSpace(args.Pack)
	if !reSafePackSlug.MatchString(pack) {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid pack name %q (must match ^[a-zA-Z0-9_-]{1,64}$)", pack))
	}

	refsDir, err := p.resolveConfinedRefsDir(pack)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}

	reqFile := strings.TrimSpace(args.File)
	if reqFile == "" {
		files, listErr := listConfinedReferenceFiles(refsDir)
		if listErr != nil {
			return sdk.ToolCallResult{}, listErr
		}
		raw, _ := json.Marshal(map[string]any{
			"pack":  pack,
			"count": len(files),
			"files": files,
		})
		return sdk.ToolCallResult{Content: string(raw)}, nil
	}

	cleanRel, content, err := readConfinedReferenceFile(refsDir, reqFile)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	raw, _ := json.Marshal(map[string]any{
		"pack":       pack,
		"file":       cleanRel,
		"size_bytes": len(content),
		"content":    content,
	})
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

// Health reports healthy status for the in-process skill reference tool provider.
func (p *SkillReferenceToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for the in-process skill reference tool provider.
func (p *SkillReferenceToolProvider) Close() error {
	return nil
}

func (p *SkillReferenceToolProvider) resolveConfinedRefsDir(pack string) (string, error) {
	absPlugins, err := filepath.Abs(p.pluginsDir)
	if err != nil {
		return "", errcode.ErrPluginInvalid.Wrap(err)
	}
	packDir := filepath.Join(absPlugins, pack)
	refsDir := filepath.Join(packDir, "references")
	for _, dir := range []string{absPlugins, packDir, refsDir} {
		fi, lErr := os.Lstat(dir)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("pack %q references directory does not exist", pack))
			}
			return "", errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("path %q must be a real non-symlink directory", dir))
		}
	}
	return refsDir, nil
}

func isAllowedSkillRefExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".txt", ".json":
		return true
	default:
		return false
	}
}

func listConfinedReferenceFiles(refsDir string) ([]string, error) {
	files := make([]string, 0, 8)
	err := filepath.WalkDir(refsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == refsDir {
			return nil
		}
		fi, lErr := os.Lstat(path)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				return nil
			}
			return lErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if fi.IsDir() {
			return nil
		}
		if !fi.Mode().IsRegular() || !isAllowedSkillRefExt(path) {
			return nil
		}
		if rel, rErr := filepath.Rel(refsDir, path); rErr == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	sort.Strings(files)
	return files, nil
}

func readConfinedReferenceFile(refsDir, relFile string) (string, string, error) {
	if filepath.IsAbs(relFile) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("skill reference file path must be relative")
	}
	target := filepath.Clean(filepath.Join(refsDir, relFile))
	rel, err := filepath.Rel(refsDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("skill reference file escapes references/ directory")
	}
	if !isAllowedSkillRefExt(target) {
		return "", "", errcode.ErrParamInvalid.WithMsg("skill reference file must end in .md, .txt, or .json")
	}

	// Verify every intermediate directory segment and the target file itself via os.Lstat.
	cur := refsDir
	segments := strings.Split(rel, string(filepath.Separator))
	for i, seg := range segments {
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				return "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("skill reference file %q not found", rel))
			}
			return "", "", errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlinks are disallowed inside references/")
		}
		isLast := i == len(segments)-1
		if !isLast && !fi.IsDir() {
			return "", "", errcode.ErrParamInvalid.WithMsg("invalid intermediate segment in skill reference path")
		}
		if isLast {
			if !fi.Mode().IsRegular() {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("skill reference target must be a regular file")
			}
			if fi.Size() > maxSkillReferenceBytes {
				return "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("skill reference %q exceeds 32 KiB limit (%d bytes)", rel, fi.Size()))
			}
		}
	}

	f, err := os.Open(target) // #nosec G304 -- Lstat-verified regular file strictly inside refsDir
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxSkillReferenceBytes+1))
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	if len(data) > maxSkillReferenceBytes {
		return "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("skill reference %q exceeds 32 KiB limit", rel))
	}
	return filepath.ToSlash(rel), string(data), nil
}

package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	maxPromptFragmentBytes = 64 * 1024
	maxPromptFragmentDepth = 3
	maxExpandedPromptBytes = 512 * 1024
)

var (
	reFragmentDirective = regexp.MustCompile(`\{\{fragment:([^}]*)\}\}`)
	reValidFragmentName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

// ExpandPromptFragments expands `{{fragment:<name>}}` directives from the ordered fragmentDirs (`<dir>/<name>.md`).
// It validates `<name>` against `^[a-zA-Z0-9_-]{1,64}$`, rejects symlinks via os.Lstat, detects cyclic references,
// and bounds nested `{{fragment:...}}` expansion to depth <= 3 and total output size <= 512 KiB.
func ExpandPromptFragments(raw string, fragmentDirs ...string) (string, error) {
	return expandPromptFragments(raw, fragmentDirs, 0, nil)
}

func expandPromptFragments(raw string, fragmentDirs []string, depth int, activeStack []string) (string, error) {
	if !strings.Contains(raw, "{{fragment:") {
		return raw, nil
	}
	matches := reFragmentDirective.FindAllStringSubmatchIndex(raw, -1)
	if len(matches) == 0 {
		return "", errcode.ErrPluginInvalid.WithMsg("unterminated {{fragment:...}} directive in prompt file")
	}

	var b strings.Builder
	last := 0
	for _, m := range matches {
		lit := raw[last:m[0]]
		if strings.Contains(lit, "{{fragment:") {
			return "", errcode.ErrPluginInvalid.WithMsg("unterminated or malformed {{fragment:...}} directive in prompt file")
		}
		b.WriteString(lit)

		name := raw[m[2]:m[3]]
		if !reValidFragmentName.MatchString(name) {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid prompt fragment name %q (must match ^[a-zA-Z0-9_-]{1,64}$)", name))
		}
		for _, active := range activeStack {
			if active == name {
				chain := make([]string, len(activeStack)+1)
				copy(chain, activeStack)
				chain[len(activeStack)] = name
				return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("cyclic {{fragment:...}} reference detected: %s", strings.Join(chain, " -> ")))
			}
		}
		nextDepth := depth + 1
		if nextDepth > maxPromptFragmentDepth {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("nested {{fragment:...}} depth exceeds maximum (%d) at fragment %q", maxPromptFragmentDepth, name))
		}

		fragText, err := loadSinglePromptFragment(name, fragmentDirs)
		if err != nil {
			return "", err
		}
		nextStack := make([]string, len(activeStack)+1)
		copy(nextStack, activeStack)
		nextStack[len(activeStack)] = name

		expandedFrag, err := expandPromptFragments(fragText, fragmentDirs, nextDepth, nextStack)
		if err != nil {
			return "", err
		}
		if b.Len()+len(expandedFrag) > maxExpandedPromptBytes {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("expanded prompt fragments exceed %d byte limit", maxExpandedPromptBytes))
		}
		b.WriteString(expandedFrag)
		last = m[1]
	}

	tail := raw[last:]
	if strings.Contains(tail, "{{fragment:") {
		return "", errcode.ErrPluginInvalid.WithMsg("unterminated or malformed {{fragment:...}} directive in prompt file")
	}
	if b.Len()+len(tail) > maxExpandedPromptBytes {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("expanded prompt fragments exceed %d byte limit", maxExpandedPromptBytes))
	}
	b.WriteString(tail)
	return b.String(), nil
}

func loadSinglePromptFragment(name string, fragmentDirs []string) (string, error) {
	fileName := name + ".md"
	for _, rawDir := range fragmentDirs {
		dir := strings.TrimSpace(rawDir)
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		dirInfo, err := os.Lstat(absDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed inspecting fragments directory %q", absDir)).Wrap(err)
		}
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("fragments directory %q must be a real directory, not a symlink", absDir))
		}

		cand := filepath.Join(absDir, fileName)
		rel, relErr := filepath.Rel(absDir, cand)
		if relErr != nil || rel != fileName {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("fragment %q escapes fragments directory", name))
		}
		fi, lErr := os.Lstat(cand)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				continue
			}
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed inspecting fragment %q", name)).Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("fragment %q must be a regular non-symlink file", name))
		}
		if fi.Size() > maxPromptFragmentBytes {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("fragment %q exceeds 64 KiB limit", name))
		}

		f, openErr := os.Open(cand) // #nosec G304 -- Lstat-verified regular file strictly inside absDir
		if openErr != nil {
			return "", errcode.ErrPluginInvalid.Wrap(openErr)
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxPromptFragmentBytes+1))
		_ = f.Close()
		if readErr != nil {
			return "", errcode.ErrPluginInvalid.Wrap(readErr)
		}
		if len(data) > maxPromptFragmentBytes {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("fragment %q exceeds 64 KiB limit", name))
		}
		content := strings.TrimSpace(string(data))
		return content, nil
	}
	return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("prompt fragment %q not found in configured fragments directories", name))
}

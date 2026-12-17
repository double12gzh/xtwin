// Package orchsync implements the orchestrator-neutral layer of `xtwin sync`: manifest loading
// and validation, persona rendering, skill-pack discovery, declared-field diffing, unsupported
// field computation, and drift reporting. Orchestrator adapters implement sdk.SyncTarget and only
// collect remote state and execute the ordered write operations produced here.
package orchsync

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func resolveRegularDir(root string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("directory %q does not exist", abs)
	}
	return abs, nil
}

func confinedTarget(wsAbs, rel string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	target := cleaned
	if !filepath.IsAbs(target) {
		target = filepath.Join(wsAbs, cleaned)
	}
	target = filepath.Clean(target)
	relToRoot, err := filepath.Rel(wsAbs, target)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	return target, nil
}

func resolveConfinedRegularPath(wsAbs, rel string) (string, error) {
	target, err := confinedTarget(wsAbs, rel)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(target)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("path %q must be a regular non-symlink file", rel)
	}
	return target, nil
}

func resolveConfinedDir(wsAbs, rel string) (string, error) {
	target, err := confinedTarget(wsAbs, rel)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("directory %q invalid", rel)
	}
	return target, nil
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func readConfinedFile(wsAbs, rel string) (string, error) {
	abs, err := resolveConfinedRegularPath(wsAbs, rel)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(abs) // #nosec G304 -- confined regular file inside workspace root
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// SHA256Hex returns the lowercase hex SHA-256 of text, or "" for empty text.
func SHA256Hex(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if clean := strings.TrimSpace(v); clean != "" {
			return clean
		}
	}
	return ""
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func trimmedSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, it := range items {
		if clean := strings.TrimSpace(it); clean != "" {
			out[clean] = struct{}{}
		}
	}
	return out
}

func mergeUniqueStrings(lists ...[]string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, list := range lists {
		for _, item := range list {
			clean := strings.TrimSpace(item)
			if clean == "" {
				continue
			}
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}
	return out
}

package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Supported VaultMutation kinds.
const (
	MutationWrite  = "write"
	MutationRename = "rename"
	MutationDelete = "delete"
)

// VaultFile describes a single Markdown file stored inside a VaultProvider.
type VaultFile struct {
	RelPath       string `json:"rel_path"`
	Content       []byte `json:"content,omitempty"`
	ContentSHA256 string `json:"content_sha256"`
	ModTimeNS     int64  `json:"mod_time_ns"`
}

// VaultMutation describes an atomic write, rename, or delete operation against a VaultProvider.
type VaultMutation struct {
	Kind        string `json:"kind"`
	RelPath     string `json:"rel_path"`
	NewRelPath  string `json:"new_rel_path,omitempty"`
	Content     []byte `json:"content,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Author      string `json:"author,omitempty"`
	NoOverwrite bool   `json:"no_overwrite,omitempty"`
}

// WritebackResult records the outcome of applying mutations to a VaultProvider.
type WritebackResult struct {
	Ref    string `json:"ref"`
	Mode   string `json:"mode"`
	Branch string `json:"branch,omitempty"`
}

// VaultProvider abstracts local/Obsidian (Mode A) and Git-backed (Mode B) knowledge repositories.
type VaultProvider interface {
	ID() string
	Mode() string
	ListFiles(ctx context.Context) ([]VaultFile, error)
	ReadFile(ctx context.Context, relPath string) (VaultFile, error)
	ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error)
	DeepLink(relPath string) string
	Health(ctx context.Context) sdk.HealthReport
}

// ComputeSHA256Hex returns the lowercase hexadecimal SHA-256 digest of data.
func ComputeSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NormalizeRelPath validates and normalizes a vault-relative path using forward slashes.
// It rejects empty paths, NUL bytes, absolute paths, drive-qualified paths, and any '..' segments.
func NormalizeRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return "", errcode.ErrParamInvalid.WithMsg("vault path must not be empty")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errcode.ErrParamInvalid.WithMsg("vault path contains invalid NUL byte")
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) || filepath.IsAbs(trimmed) {
		return "", errcode.ErrParamInvalid.WithMsg("absolute vault paths are rejected")
	}
	if len(trimmed) >= 2 && trimmed[1] == ':' && ((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) {
		return "", errcode.ErrParamInvalid.WithMsg("drive-qualified vault paths are rejected")
	}

	slash := strings.ReplaceAll(trimmed, `\`, "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", errcode.ErrParamInvalid.WithMsg("path traversal '..' is rejected")
		}
	}

	cleaned := path.Clean(slash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errcode.ErrParamInvalid.WithMsg("path escapes vault root")
	}
	return cleaned, nil
}

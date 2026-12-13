package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	webAuthTokenFilename  = ".web-auth-token" //nolint:gosec // G101: filename constant, not a credential
	webSessionKeyFilename = ".web-session-key"
	defaultSessionKeyEnv  = config.DefaultWebSessionKeyEnv
	minEnvSessionKeyLen   = 16
)

// LoadOrCreateDataSecret loads a persistent secret file from dataDir or atomically creates it
// with strict 0600 permissions (creating dataDir with 0700 if absent).
func LoadOrCreateDataSecret(dataDir, filename string, numBytes int, hexEncode bool) ([]byte, error) {
	dir := strings.TrimSpace(dataDir)
	name := strings.TrimSpace(filename)
	if dir == "" || name == "" || filepath.Base(name) != name || name == "." || name == ".." || numBytes <= 0 {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid data secret directory, filename, or byte length")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed creating data directory %s", dir)).Wrap(err)
	}

	targetPath := filepath.Join(dir, name)
	secret, ok, readErr := readDataSecretFile(targetPath, numBytes, hexEncode, true)
	if readErr != nil {
		return nil, readErr
	}
	if ok {
		return secret, nil
	}

	raw := make([]byte, numBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed generating cryptographic secret").Wrap(err)
	}
	var payload []byte
	if hexEncode {
		payload = []byte(hex.EncodeToString(raw))
	} else {
		payload = raw
	}

	tmpFile, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed creating temporary secret file").Wrap(err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return nil, errcode.ErrInternal.WithMsg("failed setting 0600 permissions on secret file").Wrap(err)
	}
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		return nil, errcode.ErrInternal.WithMsg("failed writing secret file").Wrap(err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed closing temporary secret file").Wrap(err)
	}

	if linkErr := os.Link(tmpPath, targetPath); linkErr == nil {
		return payload, nil
	} else if os.IsExist(linkErr) {
		racedSecret, racedOK, racedErr := readDataSecretFile(targetPath, numBytes, hexEncode, true)
		if racedErr != nil {
			return nil, racedErr
		}
		if racedOK {
			return racedSecret, nil
		}
	}

	if lstatInfo, lstatErr := os.Lstat(targetPath); lstatErr == nil && !lstatInfo.Mode().IsRegular() {
		return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing symlink or non-regular secret file %s", targetPath))
	}
	if renErr := os.Rename(tmpPath, targetPath); renErr != nil {
		racedSecret, racedOK, racedErr := readDataSecretFile(targetPath, numBytes, hexEncode, true)
		if racedErr != nil {
			return nil, racedErr
		}
		if racedOK {
			return racedSecret, nil
		}
		return nil, errcode.ErrInternal.WithMsg("failed persisting secret file").Wrap(renErr)
	}
	return payload, nil
}

func readDataSecretFile(targetPath string, numBytes int, hexEncode, enforcePerm bool) ([]byte, bool, error) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed inspecting secret file %s", targetPath)).Wrap(err)
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, false, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing symlink or non-regular secret file %s", targetPath))
	}

	f, err := os.Open(targetPath) // #nosec G304 -- targetPath is strictly joined from workspace DataDir, validated basename, and regular-file verified
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed opening secret file %s", targetPath)).Wrap(err)
	}
	defer func() { _ = f.Close() }()

	fstatInfo, err := f.Stat()
	if err != nil {
		return nil, false, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed stating open secret file %s", targetPath)).Wrap(err)
	}
	if !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing symlink or swapped secret file %s", targetPath))
	}

	maxRead := int64(numBytes*2 + 64)
	raw, err := io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil {
		return nil, false, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed reading secret file %s", targetPath)).Wrap(err)
	}

	if hexEncode {
		trimmed := strings.TrimSpace(string(raw))
		if len(trimmed) != numBytes*2 {
			return nil, false, nil
		}
		if _, decErr := hex.DecodeString(trimmed); decErr != nil {
			return nil, false, nil
		}
		if enforcePerm && fstatInfo.Mode().Perm() != 0o600 {
			_ = f.Chmod(0o600)
		}
		return []byte(trimmed), true, nil
	}
	if len(raw) != numBytes {
		return nil, false, nil
	}
	if enforcePerm && fstatInfo.Mode().Perm() != 0o600 {
		_ = f.Chmod(0o600)
	}
	return raw, true, nil
}

// ReadWorkspaceAuthToken resolves the active Web Console Bearer token for cfg,
// checking the configured environment variable first and falling back to DataDir/.web-auth-token.
func ReadWorkspaceAuthToken(cfg *config.Config) string {
	if cfg == nil {
		return strings.TrimSpace(os.Getenv(defaultAuthTokenEnv))
	}
	tokenEnv := strings.TrimSpace(cfg.Web.AuthTokenEnv)
	if tokenEnv == "" {
		tokenEnv = defaultAuthTokenEnv
	}
	if tok := strings.TrimSpace(os.Getenv(tokenEnv)); tok != "" {
		return tok
	}
	if cfg.Web.AllowUnauthenticatedLoopback {
		return ""
	}
	dataDir := strings.TrimSpace(cfg.Workspace.DataDir)
	if dataDir == "" {
		return ""
	}
	secret, ok, err := readDataSecretFile(filepath.Join(dataDir, webAuthTokenFilename), 32, true, false)
	if err != nil || !ok {
		return ""
	}
	return string(secret)
}

// resolveSessionKeyFromEnv resolves an optional Web/ActionConfirm HMAC signing key from the configured
// environment variable. A 64-char hex string is decoded directly into 32 raw bytes; other secrets of at
// least 16 characters are SHA-256 derived into 32 bytes so multi-replica pods can share one secret.
func resolveSessionKeyFromEnv(cfg *config.Config, overrideEnv string) ([]byte, bool, error) {
	envName := strings.TrimSpace(overrideEnv)
	if envName == "" && cfg != nil {
		envName = strings.TrimSpace(cfg.Web.SessionKeyEnv)
	}
	if envName == "" {
		envName = defaultSessionKeyEnv
	}
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		return nil, false, nil
	}
	if len(raw) < minEnvSessionKeyLen {
		return nil, false, errcode.ErrConfigInvalid.
			WithMsg(fmt.Sprintf("%s must be at least %d characters", envName, minEnvSessionKeyLen)).
			WithHint("generate a 32-byte hex key with: openssl rand -hex 32")
	}
	if len(raw) == 64 {
		if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == 32 {
			return decoded, true, nil
		}
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:], true, nil
}

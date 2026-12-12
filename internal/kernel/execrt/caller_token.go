package execrt

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	// EnvTaskID carries the bound XTwin task ID into child agent subprocesses.
	EnvTaskID = "XTWIN_TASK_ID"
	// EnvCallerAgent carries the caller agent identity into child agent subprocesses.
	EnvCallerAgent = "XTWIN_CALLER_AGENT"
	// EnvCallerToken carries the signed caller identity token into child agent subprocesses.
	EnvCallerToken = "XTWIN_CALLER_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	// EnvMCPTools carries the allowed MCP tool filter into child agent subprocesses.
	EnvMCPTools = "XTWIN_MCP_TOOLS"
	// EnvWorkspace carries the resolved workspace path into child agent subprocesses.
	EnvWorkspace = "XTWIN_WORKSPACE"

	// DefaultCallerTokenTTL is the lifetime of short-lived HMAC-signed caller identity tokens.
	DefaultCallerTokenTTL = time.Hour

	callerTokenPrefix    = "xtc1."
	callerTokenSigDomain = "caller-v1:"
	callerHMACKeyFile    = ".caller-hmac-key"
)

// CallerTokenClaims represents the signed caller identity payload injected into child agent subprocesses.
type CallerTokenClaims struct {
	AgentName string `json:"agent"`
	TaskID    string `json:"task_id,omitempty"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Nonce     string `json:"nonce"`
}

type callerTokenContextKey struct{}
type callerHMACKeyContextKey struct{}

// WithCallerToken attaches a signed caller identity token to ctx for downstream verification.
func WithCallerToken(ctx context.Context, token string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, callerTokenContextKey{}, trimmed)
}

// CallerTokenFromContext extracts the signed caller identity token attached to ctx, or "".
func CallerTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(callerTokenContextKey{}).(string)
	return strings.TrimSpace(v)
}

// WithCallerHMACKey attaches an explicit HMAC verification key to ctx for review/handoff gates.
func WithCallerHMACKey(ctx context.Context, key []byte) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(key) == 0 {
		return ctx
	}
	cp := append([]byte(nil), key...)
	return context.WithValue(ctx, callerHMACKeyContextKey{}, cp)
}

func callerHMACKeyFromContext(ctx context.Context) []byte {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(callerHMACKeyContextKey{}).([]byte)
	return v
}

var (
	fallbackCallerHMACOnce sync.Once
	fallbackCallerHMACKey  []byte
	callerHMACKeyFileMu    sync.Mutex
)

func processFallbackCallerHMACKey() ([]byte, error) {
	var genErr error
	fallbackCallerHMACOnce.Do(func() {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			genErr = errcode.ErrInternal.WithMsg("failed generating fallback caller HMAC key").Wrap(err)
			return
		}
		fallbackCallerHMACKey = buf
	})
	if genErr != nil {
		return nil, genErr
	}
	if len(fallbackCallerHMACKey) != 32 {
		return nil, errcode.ErrInternal.WithMsg("fallback caller HMAC key unavailable")
	}
	return fallbackCallerHMACKey, nil
}

// ResolveCallerHMACKey returns the 32-byte HMAC signing key for dataDir (persisting
// `<dataDir>/.caller-hmac-key` with 0600 permissions) or a process-wide ephemeral key when dataDir is empty.
func ResolveCallerHMACKey(dataDir string) ([]byte, error) {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return processFallbackCallerHMACKey()
	}

	callerHMACKeyFileMu.Lock()
	defer callerHMACKeyFileMu.Unlock()

	if err := os.MkdirAll(trimmed, 0o750); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed creating workspace data directory for caller HMAC key").Wrap(err)
	}
	keyPath := filepath.Join(trimmed, callerHMACKeyFile)
	if raw, ok := readCallerHMACKeyFile(keyPath); ok {
		return raw, nil
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed generating caller HMAC key").Wrap(err)
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- workspace dataDir path
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if raw, ok := readCallerHMACKeyFile(keyPath); ok {
				return raw, nil
			}
		}
		return nil, errcode.ErrInternal.WithMsg("failed persisting caller HMAC key").Wrap(err)
	}
	_, wErr := f.Write(buf)
	cErr := f.Close()
	if wErr != nil {
		return nil, errcode.ErrInternal.WithMsg("failed writing caller HMAC key").Wrap(wErr)
	}
	if cErr != nil {
		return nil, errcode.ErrInternal.WithMsg("failed closing caller HMAC key").Wrap(cErr)
	}
	return buf, nil
}

func readCallerHMACKeyFile(targetPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(targetPath) // #nosec G304 -- Lstat-verified regular file in workspace dataDir
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	return raw, true
}

// NewCallerTokenMinter returns a signer function bound to dataDir's HMAC key for child executor injection.
func NewCallerTokenMinter(dataDir string) func(agentName, taskID string) (string, error) {
	return func(agentName, taskID string) (string, error) {
		key, err := ResolveCallerHMACKey(dataDir)
		if err != nil {
			return "", err
		}
		return MintCallerToken(key, agentName, taskID, DefaultCallerTokenTTL)
	}
}

// MintCallerToken creates a short-lived HMAC-SHA256 signed caller identity token for (agentName, taskID).
func MintCallerToken(key []byte, agentName, taskID string, ttl time.Duration) (string, error) {
	if len(key) == 0 {
		return "", errcode.ErrConfigInvalid.WithMsg("caller HMAC key must not be empty")
	}
	agent := strings.TrimSpace(agentName)
	if agent == "" {
		return "", errcode.ErrParamMissing.WithMsg("caller agent name is required to mint caller token")
	}
	if ttl <= 0 {
		ttl = DefaultCallerTokenTTL
	}
	var nonceBuf [8]byte
	if _, err := rand.Read(nonceBuf[:]); err != nil {
		return "", errcode.ErrInternal.WithMsg("failed generating caller token nonce").Wrap(err)
	}
	now := time.Now().UTC()
	claims := CallerTokenClaims{
		AgentName: agent,
		TaskID:    strings.TrimSpace(taskID),
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
		Nonce:     hex.EncodeToString(nonceBuf[:]),
	}
	rawJSON, err := json.Marshal(claims)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(callerTokenSigDomain + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return callerTokenPrefix + payloadB64 + "." + sigB64, nil
}

// VerifyCallerToken validates an HMAC-SHA256 signed caller identity token against key and now.
func VerifyCallerToken(key []byte, token string, now time.Time) (CallerTokenClaims, error) {
	if len(key) == 0 {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token verification key is not configured")
	}
	trimmed := strings.TrimSpace(token)
	if !strings.HasPrefix(trimmed, callerTokenPrefix) {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token format")
	}
	rest := strings.TrimPrefix(trimmed, callerTokenPrefix)
	payloadB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.ContainsRune(sigB64, '.') {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("malformed caller token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token signature encoding").Wrap(err)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(callerTokenSigDomain + payloadB64))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, expectedSig) {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token HMAC signature mismatch")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token payload encoding").Wrap(err)
	}
	var claims CallerTokenClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token claims").Wrap(err)
	}
	claims.AgentName = strings.TrimSpace(claims.AgentName)
	claims.TaskID = strings.TrimSpace(claims.TaskID)
	if claims.AgentName == "" {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token missing agent identity")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUnix := now.Unix()
	if claims.ExpiresAt <= 0 || nowUnix > claims.ExpiresAt {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token has expired")
	}
	if claims.IssuedAt > nowUnix+60 {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token issued_at is in the future")
	}
	return claims, nil
}

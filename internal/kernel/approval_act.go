package kernel

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

// ActionConfirmURLMinter mints a signed two-step `/act/{token}` confirmation URL for apr.
type ActionConfirmURLMinter func(apr store.Approval, ttl time.Duration) string

type actConfirmClaims struct {
	ApprovalID  string `json:"aid"`
	Fingerprint string `json:"fp"`
	ExpUnix     int64  `json:"exp"`
}

// MintActionConfirmPathWithKey builds a compact HMAC-SHA256 signed `/act/{token}` path
// binding `(approval_id, target_fingerprint, exp_unix)` using sessionKey.
func MintActionConfirmPathWithKey(sessionKey []byte, apr store.Approval, ttl time.Duration) string {
	if ttl == 0 {
		ttl = DefaultActionConfirmTTL
	}
	claims := actConfirmClaims{
		ApprovalID:  strings.TrimSpace(apr.ID),
		Fingerprint: strings.TrimSpace(apr.TargetFingerprint),
		ExpUnix:     time.Now().UTC().Add(ttl).Unix(),
	}
	rawJSON, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, sessionKey)
	_, _ = mac.Write([]byte(actTokenSigDomain + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return "/act/" + payloadB64 + "." + sigB64
}

// ResolveActionConfirmBaseURL resolves `publicURL` when set or normalizes `listenAddr` into `http://<host>:<port>`.
func ResolveActionConfirmBaseURL(publicURL, listenAddr string) string {
	if pub := strings.TrimSpace(publicURL); pub != "" {
		if u, err := url.Parse(pub); err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.TrimSpace(u.Host) != "" {
			return strings.TrimRight(pub, "/")
		}
	}
	raw := strings.TrimSpace(listenAddr)
	if raw == "" {
		raw = "127.0.0.1:8080"
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil && strings.TrimSpace(u.Host) != "" {
			return strings.TrimRight(raw, "/")
		}
	}
	if host, port, err := net.SplitHostPort(raw); err == nil {
		host = strings.Trim(strings.TrimSpace(host), "[]")
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		port = strings.TrimSpace(port)
		if port == "" || port == "0" {
			port = "8080"
		}
		return "http://" + net.JoinHostPort(host, port)
	}
	h := strings.Trim(strings.TrimSpace(raw), "[]")
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(h, "8080")
}

// SetActionConfirmURLMinter attaches a live `/act/{token}` URL minter (e.g. from the embedded Web Console Server).
func (e *Engine) SetActionConfirmURLMinter(fn ActionConfirmURLMinter) {
	if e == nil {
		return
	}
	e.actions.mu.Lock()
	e.actions.minter = fn
	e.actions.mu.Unlock()
}

// MintActionConfirmURL returns a signed `/act/{token}` confirmation URL (24h TTL) when a Web Console minter
// is wired or when Web Console / PublicURL is configured and `<DataDir>/.web-session-key` exists on disk.
func (e *Engine) MintActionConfirmURL(apr store.Approval) string {
	if e == nil || strings.TrimSpace(apr.ID) == "" {
		return ""
	}
	e.actions.mu.RLock()
	fn := e.actions.minter
	e.actions.mu.RUnlock()
	if fn != nil {
		return strings.TrimSpace(fn(apr, DefaultActionConfirmTTL))
	}
	if e.cfg == nil || (!e.cfg.Web.Enabled && strings.TrimSpace(e.cfg.Web.PublicURL) == "") {
		return ""
	}
	dataDir := strings.TrimSpace(e.cfg.Workspace.DataDir)
	if dataDir == "" {
		return ""
	}
	key, ok := readRegularSessionKey(filepath.Join(dataDir, webSessionKeyFile))
	if !ok {
		return ""
	}
	return ResolveActionConfirmBaseURL(e.cfg.Web.PublicURL, e.cfg.Web.Addr) + MintActionConfirmPathWithKey(key, apr, DefaultActionConfirmTTL)
}

func readRegularSessionKey(targetPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(targetPath) // #nosec G304 -- joined from workspace DataDir and verified regular file via Lstat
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

// WithTrustedControlPlane marks ctx as originating from an authenticated internal control plane
// (such as Bearer/Cookie-authenticated Web API or local operator CLI). External channel payloads
// cannot construct this context capability.
func WithTrustedControlPlane(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, trustedControlPlaneKey{}, true)
}

// IsTrustedControlPlane reports whether ctx carries the internal control-plane capability.
func IsTrustedControlPlane(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	ok, _ := ctx.Value(trustedControlPlaneKey{}).(bool)
	return ok
}

func constantTimeEqualHex(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if len(ta) != len(tb) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ta), []byte(tb)) == 1
}

const actTokenSigDomain = "act-v1:"

const webSessionKeyFile = ".web-session-key"

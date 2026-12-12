package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	// EnvHubToken overrides the persisted ~/.xtwin/.hub-token Bearer secret when set.
	EnvHubToken = "XTWIN_HUB_TOKEN" //nolint:gosec // G101: environment variable name, not a credential

	hubTokenFilename  = ".hub-token" //nolint:gosec // G101: filename constant, not a credential
	sessionCookieName = "xtwin_hub_session"
	csrfCookieName    = "xtwin_hub_csrf"
	csrfHeaderName    = "X-XTwin-CSRF"
	sessionMaxAgeSec  = 8 * 3600
	defaultTicketTTL  = 30 * time.Second
)

type ticketClaims struct {
	Exp   int64  `json:"exp"`
	Nonce string `json:"nonce"`
}

type sessionClaims struct {
	Exp      int64  `json:"exp"`
	CSRFHash string `json:"csrf_hash"`
	Nonce    string `json:"nonce"`
}

// LoadOrCreateHubToken resolves XTWIN_HUB_TOKEN or persists a 0600 32-byte hex secret at ~/.xtwin/.hub-token.
func LoadOrCreateHubToken(homeDir string) (string, error) {
	if tok := strings.TrimSpace(os.Getenv(EnvHubToken)); tok != "" {
		return tok, nil
	}
	home, err := resolveHomeDir(homeDir)
	if err != nil {
		return "", err
	}
	secret, err := web.LoadOrCreateDataSecret(filepath.Join(home, ".xtwin"), hubTokenFilename, 32, true)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(secret)), nil
}

// ReadHubToken reads XTWIN_HUB_TOKEN or ~/.xtwin/.hub-token if present without creating it.
func ReadHubToken(homeDir string) string {
	if tok := strings.TrimSpace(os.Getenv(EnvHubToken)); tok != "" {
		return tok
	}
	home, err := resolveHomeDir(homeDir)
	if err != nil {
		return ""
	}
	tokenPath := filepath.Join(home, ".xtwin", hubTokenFilename)
	fi, err := os.Lstat(tokenPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ""
	}
	raw, err := os.ReadFile(tokenPath) // #nosec G304 -- Lstat-verified regular token file under ~/.xtwin
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// MintLoginTicket creates a short-lived HMAC-SHA256 signed login ticket bound to authToken.
func MintLoginTicket(authToken string, ttl time.Duration) (ticket, expiresAt string, err error) {
	trimmed := strings.TrimSpace(authToken)
	if trimmed == "" {
		return "", "", errcode.ErrParamMissing.WithMsg("hub auth token must not be empty")
	}
	if ttl <= 0 {
		ttl = defaultTicketTTL
	}
	nonce, err := randomURLToken(16)
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	expTime := time.Now().UTC().Add(ttl)
	claims := ticketClaims{
		Exp:   expTime.Unix(),
		Nonce: nonce,
	}
	signed, err := signHMACJSON(deriveSubKey(trimmed, "hub-ticket"), claims)
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	return signed, expTime.Format(time.RFC3339), nil
}

func (s *Server) handleHubLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" || !s.consumeLoginTicket(ticket) {
		writeFail(ctx, w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("invalid, expired, or already used hub login ticket"))
		return
	}

	csrfToken, err := randomURLToken(32)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, errcode.ErrInternal.Wrap(err))
		return
	}
	nonce, err := randomURLToken(12)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, errcode.ErrInternal.Wrap(err))
		return
	}
	claims := sessionClaims{
		Exp:      time.Now().UTC().Add(time.Duration(sessionMaxAgeSec) * time.Second).Unix(),
		CSRFHash: sha256Hex(csrfToken),
		Nonce:    nonce,
	}
	sessVal, err := signHMACJSON(s.sessionKey, claims)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, errcode.ErrInternal.Wrap(err))
		return
	}

	secureCookie := isHTTPSRequest(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessVal,
		Path:     "/",
		MaxAge:   sessionMaxAgeSec,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secureCookie,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    csrfToken,
		Path:     "/",
		MaxAge:   sessionMaxAgeSec,
		HttpOnly: false,
		SameSite: http.SameSiteStrictMode,
		Secure:   secureCookie,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) consumeLoginTicket(ticket string) bool {
	var claims ticketClaims
	if !verifyHMACJSON(deriveSubKey(s.authToken, "hub-ticket"), ticket, &claims) {
		return false
	}
	now := time.Now().UTC().Unix()
	if claims.Exp <= now || strings.TrimSpace(claims.Nonce) == "" {
		return false
	}

	s.ticketMu.Lock()
	defer s.ticketMu.Unlock()
	for k, exp := range s.usedTickets {
		if exp <= now {
			delete(s.usedTickets, k)
		}
	}
	if _, alreadyUsed := s.usedTickets[claims.Nonce]; alreadyUsed {
		return false
	}
	s.usedTickets[claims.Nonce] = claims.Exp
	return true
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			token := strings.TrimSpace(authHeader[7:])
			if s.authToken != "" && len(token) == len(s.authToken) && subtle.ConstantTimeCompare([]byte(token), []byte(s.authToken)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("valid Bearer token required for hub API"))
			return
		}

		claims, cookieValid := s.verifySessionCookie(r)
		if !cookieValid {
			writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("valid Bearer token or session cookie required for hub API"))
			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !checkSameOrigin(r) {
				writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("cross-origin or missing Origin/Referer header rejected"))
				return
			}
			if !verifyCSRF(r, claims) {
				writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("invalid or missing CSRF token"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) verifySessionCookie(r *http.Request) (sessionClaims, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return sessionClaims{}, false
	}
	var claims sessionClaims
	if !verifyHMACJSON(s.sessionKey, cookie.Value, &claims) {
		return sessionClaims{}, false
	}
	if claims.Exp <= time.Now().UTC().Unix() || strings.TrimSpace(claims.CSRFHash) == "" {
		return sessionClaims{}, false
	}
	return claims, true
}

func verifyCSRF(r *http.Request, claims sessionClaims) bool {
	hdr := strings.TrimSpace(r.Header.Get(csrfHeaderName))
	if hdr == "" {
		return false
	}
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(hdr), []byte(cookie.Value)) != 1 {
		return false
	}
	hdrHash := sha256Hex(hdr)
	return subtle.ConstantTimeCompare([]byte(hdrHash), []byte(claims.CSRFHash)) == 1
}

func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if incoming := strings.TrimSpace(r.Header.Get("X-Request-Id")); incoming != "" {
			ctx = logger.WithRequestID(ctx, incoming)
		} else {
			ctx, _ = logger.EnsureRequestID(ctx, "hub")
		}
		w.Header().Set("X-Request-Id", logger.RequestIDFromContext(ctx))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'"

func applySecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", contentSecurityPolicy)
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		applySecurityHeaders(w.Header())
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost, reqHostPort, ok := parseHostHeader(r.Host)
		if !ok || !s.isAllowedHost(reqHost, reqHostPort) {
			writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("host header not allowed"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAllowedHost(reqHost, reqHostPort string) bool {
	if s.isLoopback && isLoopbackHost(reqHost) {
		return true
	}
	for _, rule := range s.expectedHosts {
		if rule.exactPort {
			if reqHostPort == rule.hostPort {
				return true
			}
			continue
		}
		if reqHost == rule.host {
			return true
		}
	}
	return false
}

func checkSameOrigin(r *http.Request) bool {
	_, expectedHostPort, ok := parseHostHeader(r.Host)
	if !ok {
		return false
	}
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		rawOrigin = strings.TrimSpace(r.Header.Get("Referer"))
	}
	if rawOrigin == "" {
		return false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	_, originHostPort, ok := parseHostHeader(u.Host)
	return ok && originHostPort == expectedHostPort
}

func signHMACJSON(key []byte, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func verifyHMACJSON(key []byte, raw string, dst any) bool {
	encoded, sigB64, ok := strings.Cut(strings.TrimSpace(raw), ".")
	if !ok || encoded == "" || sigB64 == "" {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	return json.Unmarshal(payloadBytes, dst) == nil
}

func deriveSubKey(secret, purpose string) []byte {
	sum := sha256.Sum256([]byte(secret + ":" + purpose))
	return sum[:]
}

func randomURLToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func isHTTPSRequest(r *http.Request) bool {
	if r != nil && r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return isLoopbackHost(host)
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func parseHostHeader(raw string) (host, hostPort string, ok bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || strings.ContainsAny(trimmed, "/\\?#@ \t\r\n") {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		h = strings.Trim(strings.TrimSpace(h), "[]")
		p = strings.TrimSpace(p)
		if h == "" || p == "" {
			return "", "", false
		}
		portNum, pErr := strconv.Atoi(p)
		if pErr != nil || portNum <= 0 || portNum > 65535 {
			return "", "", false
		}
		return h, net.JoinHostPort(h, strconv.Itoa(portNum)), true
	}
	h := strings.Trim(trimmed, "[]")
	if strings.Contains(h, ":") {
		if ip := net.ParseIP(h); ip != nil {
			return h, h, true
		}
		return "", "", false
	}
	return h, h, true
}

func resolveHomeDir(homeDir string) (string, error) {
	if trimmed := strings.TrimSpace(homeDir); trimmed != "" {
		return trimmed, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errcode.ErrInternal.WithMsg("failed resolving home directory").Wrap(err)
	}
	return home, nil
}

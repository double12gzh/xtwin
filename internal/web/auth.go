package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

var validConsoleTabs = map[string]bool{
	"inbox":        true,
	"approvals":    true,
	"chat":         true,
	"tasks":        true,
	"capabilities": true,
	"knowledge":    true,
	"route":        true,
	"usage":        true,
	"reliability":  true,
	"why":          true,
	"doctor":       true,
	"security":     true,
	"audit":        true,
}

func sanitizeConsoleTab(raw string) string {
	tab := strings.ToLower(strings.TrimSpace(raw))
	tab = strings.TrimPrefix(tab, "#")
	if validConsoleTabs[tab] {
		return tab
	}
	return ""
}

type sessionClaims struct {
	Exp      int64  `json:"exp"`
	CSRFHash string `json:"csrf_hash"`
	Nonce    string `json:"nonce"`
}

func (s *Server) principalFromRequest(r *http.Request) string {
	if r != nil {
		if p, ok := r.Context().Value(webPrincipalKey{}).(string); ok && strings.TrimSpace(p) != "" {
			return p
		}
	}
	return PrincipalWebLoopback
}

func (s *Server) isTrustedControlPlane(principal string) bool {
	return s.authToken != "" && (principal == PrincipalWebToken || principal == PrincipalWebConsole)
}

func (s *Server) handleConsoleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		writeFail(ctx, w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("login ticket is required"))
		return
	}
	ok, err := s.opts.Store.ConsumeWebLoginTicket(ctx, ticket)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeFail(ctx, w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("invalid, expired, or already used login ticket"))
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
	sessionValue, err := s.signSessionClaims(claims)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, errcode.ErrInternal.Wrap(err))
		return
	}

	secureCookie := isHTTPSRequest(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionValue,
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
	redirectTarget := "/"
	if tab := sanitizeConsoleTab(r.URL.Query().Get("tab")); tab != "" {
		redirectTarget = "/#" + tab
	}
	http.Redirect(w, r, redirectTarget, http.StatusFound)
}

func (s *Server) signSessionClaims(claims sessionClaims) (string, error) {
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

func (s *Server) verifySessionCookie(r *http.Request) (claims sessionClaims, present, valid bool) {
	ck, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(ck.Value) == "" {
		return sessionClaims{}, false, false
	}
	parts := strings.Split(ck.Value, ".")
	if len(parts) != 2 {
		return sessionClaims{}, true, false
	}
	payload, sigB64 := parts[0], parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return sessionClaims{}, true, false
	}
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(payload))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(sig, expectedSig) {
		return sessionClaims{}, true, false
	}
	rawClaims, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return sessionClaims{}, true, false
	}
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		return sessionClaims{}, true, false
	}
	if claims.Exp <= time.Now().UTC().Unix() || claims.CSRFHash == "" {
		return sessionClaims{}, true, false
	}
	return claims, true, true
}

func (s *Server) verifyCSRF(r *http.Request, claims sessionClaims) bool {
	hdr := strings.TrimSpace(r.Header.Get(csrfHeaderName))
	if hdr == "" {
		return false
	}
	ck, err := r.Cookie(csrfCookieName)
	if err != nil || strings.TrimSpace(ck.Value) == "" {
		return false
	}
	cookieVal := strings.TrimSpace(ck.Value)
	if len(hdr) != len(cookieVal) || subtle.ConstantTimeCompare([]byte(hdr), []byte(cookieVal)) != 1 {
		return false
	}
	hdrHash := sha256Hex(hdr)
	return len(hdrHash) == len(claims.CSRFHash) && subtle.ConstantTimeCompare([]byte(hdrHash), []byte(claims.CSRFHash)) == 1
}

func randomURLToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

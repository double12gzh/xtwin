package web

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if incoming := strings.TrimSpace(r.Header.Get("X-Request-Id")); incoming != "" {
			ctx = logger.WithRequestID(ctx, incoming)
		} else {
			ctx, _ = logger.EnsureRequestID(ctx, "web")
		}
		w.Header().Set("X-Request-Id", logger.RequestIDFromContext(ctx))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func applySecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	if cc := strings.TrimSpace(h.Get("Cache-Control")); cc == "" {
		h.Set("Cache-Control", "no-store")
	} else if !strings.Contains(strings.ToLower(cc), "no-store") {
		h.Set("Cache-Control", cc+", no-store")
	}
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", contentSecurityPolicy)
}

type securityHeaderResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		applySecurityHeaders(w.Header())
		sw := &securityHeaderResponseWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) hostGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost, reqHostPort, ok := parseHostHeader(r.Host)
		if !ok || (!s.isAllowedHost(reqHost, reqHostPort) && !s.isAllowedHealthProbeHost(r, reqHost)) {
			writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("host header not allowed"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			token := strings.TrimSpace(authHeader[7:])
			if s.authToken != "" {
				if len(token) != len(s.authToken) || subtle.ConstantTimeCompare([]byte(token), []byte(s.authToken)) != 1 {
					writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("valid Bearer token required for web console API"))
					return
				}
				// Bearer Token clients remain CSRF-exempt.
				ctx := context.WithValue(r.Context(), webPrincipalKey{}, PrincipalWebToken)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}

		claims, cookiePresent, cookieValid := s.verifySessionCookie(r)
		if s.authToken != "" && !cookieValid {
			writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("valid Bearer token or session cookie required for web console API"))
			return
		}
		if s.authToken == "" && cookiePresent && !cookieValid {
			writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("invalid or expired session cookie"))
			return
		}

		if isMutatingMethod(r.Method) {
			if cookieValid {
				if !checkSameOrigin(r, true) {
					writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("cross-origin or missing Origin/Referer header rejected"))
					return
				}
				if !s.verifyCSRF(r, claims) {
					writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("invalid or missing CSRF token"))
					return
				}
			} else if !checkSameOrigin(r, false) {
				writeFail(r.Context(), w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("cross-origin Origin/Referer header rejected"))
				return
			}
		}

		principal := PrincipalWebLoopback
		if cookieValid {
			principal = PrincipalWebConsole
		}
		ctx := context.WithValue(r.Context(), webPrincipalKey{}, principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isWildcardAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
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
		h = strings.TrimSpace(h)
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
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := trimmed[1 : len(trimmed)-1]
		if ip := net.ParseIP(inner); ip != nil {
			return inner, inner, true
		}
		return "", "", false
	}
	if strings.Contains(trimmed, ":") {
		if ip := net.ParseIP(trimmed); ip != nil {
			return trimmed, trimmed, true
		}
		return "", "", false
	}
	return trimmed, trimmed, true
}

func parseAllowedHostRules(entries []string) []allowedHostRule {
	if len(entries) == 0 {
		return nil
	}
	rules := make([]allowedHostRule, 0, len(entries))
	for _, entry := range entries {
		h, hp, ok := parseHostHeader(entry)
		if !ok {
			continue
		}
		rules = append(rules, allowedHostRule{
			host:      h,
			hostPort:  hp,
			exactPort: hp != h,
		})
	}
	return rules
}

func (s *Server) isAllowedHost(reqHost, reqHostPort string) bool {
	for _, rule := range s.expectedHosts {
		if rule.exactPort {
			if reqHostPort == rule.hostPort {
				return true
			}
		} else if reqHost == rule.host {
			return true
		}
	}
	if s.isLoopback {
		return isLoopbackHost(reqHost)
	}
	if len(s.expectedHosts) == 0 {
		return true
	}
	if isWildcardAddr(s.addr) && isLoopbackHost(reqHost) {
		return true
	}
	return false
}

// isAllowedHealthProbeHost permits container/Kubernetes kubelet /healthz probes hitting a
// non-loopback listener with a loopback, RFC1918 private, RFC 6598 CGNAT (100.64.0.0/10),
// or link-local IP Host header even when web.public_url or web.expected_hosts restricts
// browser traffic to public hostnames.
func (s *Server) isAllowedHealthProbeHost(r *http.Request, reqHost string) bool {
	if s.isLoopback || r == nil || r.URL == nil || r.URL.Path != routeHealthz {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	ip := net.ParseIP(strings.Trim(strings.TrimSpace(reqHost), "[]"))
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || isCGNATIP(ip))
}

func isCGNATIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

func isHTTPSRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func isMutatingMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}

func checkSameOrigin(r *http.Request, requireHeader bool) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		return originMatchesHost(origin, r.Host)
	}
	referer := strings.TrimSpace(r.Header.Get("Referer"))
	if referer != "" {
		return originMatchesHost(referer, r.Host)
	}
	return !requireHeader
}

func originMatchesHost(rawURL, reqHost string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	_, uHostPort, uOK := parseHostHeader(u.Host)
	_, rHostPort, rOK := parseHostHeader(reqHost)
	return uOK && rOK && strings.EqualFold(uHostPort, rHostPort)
}

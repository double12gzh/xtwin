// Package web serves XTwin's single-binary embedded Web Console (`xtwin serve --web`)
// and authenticated JSON control-plane API with zero external runtime dependencies.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

//go:embed static/*
var staticFiles embed.FS

// DefaultAddr is the loopback-only default bind address for `xtwin serve --web`.
const (
	DefaultAddr         = "127.0.0.1:8080"
	defaultAuthTokenEnv = config.DefaultWebAuthTokenEnv
	sessionCookieName   = "xtwin_session"
	csrfCookieName      = "xtwin_csrf"
	csrfHeaderName      = "X-XTwin-CSRF"
	sessionMaxAgeSec    = 8 * 3600
	healthzCacheTTL     = 60 * time.Second
	httpLatencyRingSize = 512
	metricOtherValue    = "other"
	routeHealthz        = "/healthz"
	routeConsoleLogin   = "/console/login"
	routeMetrics        = "/metrics"
	routeV1Effects      = "/api/v1/effects"
	routeV1Deferred     = "/api/v1/deferred"
	routeV1KBSearch     = "/api/v1/kb/search"
	routeV1KBSync       = "/api/v1/kb/sync"
	routeV1KBLint       = "/api/v1/kb/lint"
	routeV1KBDrafts     = "/api/v1/kb/drafts"
	jsonKeyVaultID      = "vault_id"
	queryParamVault     = "vault"

	// PrincipalWebToken identifies an API caller authenticated via Bearer token.
	PrincipalWebToken = "web:token"
	// PrincipalWebConsole identifies a browser caller authenticated via session cookie.
	PrincipalWebConsole = "web:console"
	// PrincipalWebLoopback identifies an unauthenticated local loopback caller (only when explicitly enabled).
	PrincipalWebLoopback = "web:loopback"
)

type webPrincipalKey struct{}

type allowedHostRule struct {
	host      string
	hostPort  string
	exactPort bool
}

type httpMetricKey struct {
	Method string
	Route  string
	Status string
}

type sessionClaims struct {
	Exp      int64  `json:"exp"`
	CSRFHash string `json:"csrf_hash"`
	Nonce    string `json:"nonce"`
}

// ServerStore defines the persistence contract required by the embedded Web Console control plane.
// It is composed from store subdomain interfaces and decouples web handlers from SQLite internals.
type ServerStore interface {
	store.BackendDescriber
	store.GateStore
	store.AuditStore
	store.CursorStore
	store.ApprovalStore
	store.UsageStore
	store.EffectStore
	store.DeferredEventStore
	store.WebControlStore
	store.KnowledgeStore
	store.CausalTraceStore
}

// Options bundles runtime dependencies injected into the embedded Web Console server.
type Options struct {
	Addr         string
	AuthTokenEnv string
	Config       *config.Config
	Store        ServerStore
	Host         *pluginhost.Host
	Engine       *kernel.Engine
	Dispatcher   *kernel.IngressDispatcher
	Tools        sdk.ToolProvider
	Scheduler    *scheduler.Runner
}

// Server exposes the embedded Web UI and structured JSON control-plane API.
type Server struct {
	opts             Options
	addr             string
	authToken        string
	isLoopback       bool
	expectedHosts    []allowedHostRule
	sessionKey       []byte
	handler          http.Handler
	eventsHub        *changeHub
	healthMu         sync.Mutex
	healthCheckedAt  time.Time
	healthOK         bool
	metricsMu        sync.Mutex
	httpRequests     map[httpMetricKey]int64
	httpLatencies    [httpLatencyRingSize]float64
	httpLatencyIdx   int
	httpLatencyCount int
}

// New constructs a validated Web Console Server.
// Non-loopback bind addresses strictly require an auth token via auth_token_env to prevent accidental public exposure.
func New(opts Options) (*Server, error) {
	if opts.Config == nil || store.IsNil(opts.Store) || opts.Engine == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("web server requires config, store, and engine")
	}
	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = strings.TrimSpace(opts.Config.Web.Addr)
	}
	if addr == "" {
		addr = DefaultAddr
	}
	tokenEnv := strings.TrimSpace(opts.AuthTokenEnv)
	if tokenEnv == "" {
		tokenEnv = strings.TrimSpace(opts.Config.Web.AuthTokenEnv)
	}
	if tokenEnv == "" {
		tokenEnv = defaultAuthTokenEnv
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	loopback := isLoopbackAddr(addr)

	if !loopback && token == "" {
		return nil, errcode.ErrConfigInvalid.
			WithMsg(fmt.Sprintf("binding web console to non-loopback address %q requires %s to be set", addr, tokenEnv)).
			WithHint(fmt.Sprintf("bind to 127.0.0.1:8080 or export %s in workspace .env", tokenEnv))
	}

	dataDir := strings.TrimSpace(opts.Config.Workspace.DataDir)
	if token == "" && !opts.Config.Web.AllowUnauthenticatedLoopback && dataDir != "" {
		secretBytes, err := LoadOrCreateDataSecret(dataDir, webAuthTokenFilename, 32, true)
		if err != nil {
			return nil, err
		}
		token = string(secretBytes)
	}

	var sessionKey []byte
	if dataDir != "" {
		var err error
		sessionKey, err = LoadOrCreateDataSecret(dataDir, webSessionKeyFilename, 32, false)
		if err != nil {
			return nil, err
		}
	} else {
		sessionKey = make([]byte, 32)
		if _, err := rand.Read(sessionKey); err != nil {
			return nil, errcode.ErrInternal.WithMsg("failed to initialize web session key").Wrap(err)
		}
	}

	var eventsHub *changeHub
	if notifier, ok := opts.Store.(store.ChangeNotifier); ok {
		eventsHub = newChangeHub(notifier)
	}

	hostEntries := append([]string(nil), opts.Config.Web.ExpectedHosts...)
	if pubURL := strings.TrimSpace(opts.Config.Web.PublicURL); pubURL != "" {
		if u, uErr := url.Parse(pubURL); uErr == nil && strings.TrimSpace(u.Host) != "" {
			hostEntries = append(hostEntries, u.Host)
		}
	}

	s := &Server{
		opts:          opts,
		addr:          addr,
		authToken:     token,
		isLoopback:    loopback,
		expectedHosts: parseAllowedHostRules(hostEntries),
		sessionKey:    sessionKey,
		eventsHub:     eventsHub,
		httpRequests:  make(map[httpMetricKey]int64),
	}
	s.handler = s.buildRouter()
	return s, nil
}

// Addr returns the resolved listen address.
func (s *Server) Addr() string { return s.addr }

// Handler returns the root http.Handler (useful for httptest unit tests).
func (s *Server) Handler() http.Handler { return s.handler }

// ListenAndServe runs the HTTP server until ctx is canceled, performing graceful shutdown.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("web console failed listening on %s: %v", s.addr, err)).Wrap(err)
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logFields := []zap.Field{
			zap.String("addr", ln.Addr().String()),
			zap.Bool("auth_required", s.authToken != ""),
		}
		if s.authToken != "" {
			logFields = append(logFields, zap.String("login_hint", "xtwin web login-url"))
		}
		logger.Info(ctx, "xtwin web console listening", logFields...)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case serveErr := <-errCh:
		return serveErr
	}
}

func (s *Server) buildRouter() http.Handler {
	mux := http.NewServeMux()

	// Embedded static SPA assets.
	subFS, err := fs.Sub(staticFiles, "static")
	if err == nil {
		fileServer := http.FileServer(http.FS(subFS))
		mux.Handle("/", fileServer)
	}

	// Unauthenticated health probe (60s cached lightweight store check, minimal metadata only, zero PII).
	mux.HandleFunc("GET "+routeHealthz, func(w http.ResponseWriter, r *http.Request) {
		if !s.checkStoreHealthCached(r.Context()) {
			writeJSON(r.Context(), w, http.StatusServiceUnavailable, map[string]any{
				"status":        "degraded",
				"auth_required": s.authToken != "",
			})
			return
		}
		writeJSON(r.Context(), w, http.StatusOK, map[string]any{
			"status":        "ok",
			"auth_required": s.authToken != "",
		})
	})

	// Single-use 30s ticket exchange -> HttpOnly SameSite=Strict session + readable CSRF cookies.
	mux.HandleFunc("GET "+routeConsoleLogin, s.handleConsoleLogin)

	// Link-preview-safe HMAC-signed two-step approval confirmation routes.
	mux.HandleFunc("GET /act/{token}", s.handleActionConfirmGet)
	mux.HandleFunc("POST /act/{token}", s.handleActionConfirmPost)

	// Multi-source secret-authenticated webhook ingress (outside console cookie/bearer auth).
	mux.HandleFunc("POST /api/v1/webhooks/{source}", s.handleWebhookIngress)

	// Zero-PII Prometheus metrics endpoint (protected by authMiddleware).
	mux.Handle("GET "+routeMetrics, s.authMiddleware(http.HandlerFunc(s.handleMetrics)))

	// Control-plane JSON API routes (protected by authMiddleware + CSRF on cookie writes).
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/overview", s.handleOverview)
	apiMux.HandleFunc("GET /api/doctor", s.handleDoctor)
	apiMux.HandleFunc("POST /api/chat", s.handleChat)
	apiMux.HandleFunc("GET /api/gate", s.handleGateGet)
	apiMux.HandleFunc("POST /api/gate", s.handleGateSet)
	apiMux.HandleFunc("GET /api/approvals", s.handleApprovalsList)
	apiMux.HandleFunc("POST /api/approvals/{id}/decide", s.handleApprovalDecide)
	apiMux.HandleFunc("GET /api/usage", s.handleUsage)
	apiMux.HandleFunc("POST /api/security/scan", s.handleSecurityScan)
	apiMux.HandleFunc("GET /api/audit", s.handleAuditList)
	apiMux.HandleFunc("GET /api/jobs", s.handleJobsList)
	apiMux.HandleFunc("POST /api/jobs/{name}/run", s.handleJobRun)
	apiMux.HandleFunc("GET "+routeV1Effects, s.handleEffectsList)
	apiMux.HandleFunc("POST /api/v1/effects/{id}/reconcile", s.handleEffectReconcile)
	apiMux.HandleFunc("GET "+routeV1Deferred, s.handleDeferredList)
	apiMux.HandleFunc("POST /api/v1/deferred/replay", s.handleDeferredReplay)
	apiMux.HandleFunc("POST "+routeV1KBSearch, s.handleKBSearch)
	apiMux.HandleFunc("POST "+routeV1KBSync, s.handleKBSync)
	apiMux.HandleFunc("GET "+routeV1KBLint, s.handleKBLint)
	apiMux.HandleFunc("GET "+routeV1KBDrafts, s.handleKBDrafts)
	apiMux.HandleFunc("GET /api/v1/why/{ref}", s.handleWhyTrace)
	apiMux.HandleFunc("POST /api/v1/route/dry-run", s.handleRouteDryRun)
	apiMux.HandleFunc("GET /api/v1/events/stream", s.handleEventsStream)

	mux.Handle("/api/", s.authMiddleware(apiMux))

	return s.securityHeadersMiddleware(s.requestIDMiddleware(s.hostGuardMiddleware(s.httpMetricsMiddleware(mux))))
}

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

const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'"

func applySecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", contentSecurityPolicy)
}

type securityHeaderResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *securityHeaderResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *securityHeaderResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		applySecurityHeaders(w.Header())
		if code < 100 || code >= 200 {
			w.wroteHeader = true
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *securityHeaderResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		applySecurityHeaders(w.Header())
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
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
		if !ok || !s.isAllowedHost(reqHost, reqHostPort) {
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

type agentView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	RoutePrefix string `json:"route_prefix"`
	RouteLabel  string `json:"route_label"`
	IsDefault   bool   `json:"is_default"`
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.opts.Config
	gate, _ := s.opts.Store.GetGateState(ctx)
	pending, _ := s.opts.Store.ListApprovals(ctx, store.ApprovalPending, 100)

	agents := make([]agentView, 0, len(cfg.Agents))
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a := cfg.Agents[name]
		agents = append(agents, agentView{
			Name:        name,
			Description: a.Description,
			RoutePrefix: a.RoutePrefix,
			RouteLabel:  a.RouteLabel,
			IsDefault:   name == cfg.Roles.Default,
		})
	}

	channels := make([]string, 0, 3)
	executors := make([]string, 0, 6)
	pluginCount := 0
	if s.opts.Host != nil {
		list := s.opts.Host.List()
		pluginCount = len(list)
		seenExec := make(map[string]struct{}, len(list))
		for _, p := range list {
			if p.Kind == sdk.PluginKindExecutor {
				if _, ok := seenExec[p.Name]; !ok {
					seenExec[p.Name] = struct{}{}
					executors = append(executors, p.Name)
				}
			}
		}
		sort.Strings(executors)
		for _, ch := range s.opts.Host.Channels() {
			channels = append(channels, ch.Name())
		}
	}

	activeExec := cfg.Executor.Type
	if strings.TrimSpace(gate.ExecutorType) != "" {
		activeExec = gate.ExecutorType
	}
	agentsDir := ""
	if cfg.WorkspaceRoot != "" {
		cand := filepath.Join(cfg.WorkspaceRoot, "agents")
		if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
			agentsDir = cand
		}
	}

	p50MS, p95MS := s.snapshotHTTPLatencyQuantiles()
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"workspace":                    cfg.Workspace.Name,
		"preset":                       cfg.Preset,
		"display_name":                 cfg.Identity.DisplayName,
		"executor_type":                activeExec,
		"executor_model":               cfg.Executor.Model,
		"available_executors":          executors,
		"gate":                         gate,
		"agents":                       agents,
		"channels":                     channels,
		"plugin_count":                 pluginCount,
		"mcp_count":                    len(cfg.MCPServers),
		"pending_approvals":            len(pending),
		"plugins_dir":                  cfg.Workspace.PluginsDir,
		"agents_dir":                   agentsDir,
		"workspace_root":               cfg.WorkspaceRoot,
		"budget_limit_usd":             cfg.Budget.MonthlyLimitUSD,
		"store_backend":                s.opts.Store.BackendName(),
		"realtime_events":              s.eventsHub != nil,
		"http_request_duration_p50_ms": p50MS,
		"http_request_duration_p95_ms": p95MS,
		"version":                      version.Get(),
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	summary := doctor.RunWithTools(ctx, s.opts.Config, s.opts.Store, s.opts.Host, s.opts.Tools)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = response.WriteJSON(ctx, w, summary)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("text is required"))
		return
	}
	actor := s.principalFromRequest(r)
	if s.isTrustedControlPlane(actor) {
		ctx = kernel.WithTrustedControlPlane(ctx)
	}

	res, err := s.opts.Engine.HandleEvent(ctx, sdk.Event{
		ID:        logger.NewRequestID("webmsg"),
		RequestID: logger.RequestIDFromContext(ctx),
		Channel:   "web",
		ActorID:   actor,
		Kind:      "message",
		Text:      req.Text,
		Timestamp: time.Now().UTC(),
	})
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleGateGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gs, err := s.opts.Store.GetGateState(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"gate": gs})
}

func (s *Server) handleGateSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Mode         string `json:"mode"`
		Paused       *bool  `json:"paused"`
		ExecutorType string `json:"executor_type"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)
	var (
		gs  store.GateState
		err error
	)
	if mode := strings.ToUpper(strings.TrimSpace(req.Mode)); mode != "" {
		switch mode {
		case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
		default:
			writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported gate mode %q", req.Mode)))
			return
		}
		gs, err = s.opts.Store.SetGateMode(ctx, mode, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  "gate.set_mode",
			Target:  mode,
			Status:  "ok",
			Summary: "updated via web console",
		})
	}
	if execType := strings.ToLower(strings.TrimSpace(req.ExecutorType)); execType != "" {
		if s.opts.Host != nil {
			if _, ok := s.opts.Host.ResolveExecutor(execType); !ok {
				writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("executor %q is not registered", execType)))
				return
			}
		}
		gs, err = s.opts.Store.SetExecutorType(ctx, execType, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  "gate.set_executor",
			Target:  execType,
			Status:  "ok",
			Summary: "switched executor via web console",
		})
	}
	if req.Paused != nil {
		gs, err = s.opts.Store.SetPaused(ctx, *req.Paused, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		act := "gate.resume"
		if *req.Paused {
			act = "gate.pause"
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  act,
			Target:  "workspace",
			Status:  "ok",
			Summary: "toggled via web console",
		})
	}
	if gs.Mode == "" {
		gs, _ = s.opts.Store.GetGateState(ctx)
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"gate": gs})
}

func (s *Server) handleApprovalsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.opts.Store.ListApprovals(ctx, status, limit)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"items": items,
	})
}

func (s *Server) handleApprovalDecide(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	approvalID := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Action              string `json:"action"`
		ExpectedFingerprint string `json:"expected_fingerprint"`
		EditedDraftReply    string `json:"edited_draft_reply"`
		SelectedOption      string `json:"selected_option"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)
	var meta map[string]string
	if fp := strings.TrimSpace(req.ExpectedFingerprint); fp != "" {
		meta = map[string]string{"expected_fingerprint": fp}
	}
	if s.isTrustedControlPlane(actor) {
		if meta == nil {
			meta = make(map[string]string, 1)
		}
		meta[kernel.MetaTrustedControlPlane] = "true"
		ctx = kernel.WithTrustedControlPlane(ctx)
	}
	outcome, err := s.opts.Engine.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       approvalID,
		Action:           strings.TrimSpace(req.Action),
		ActorID:          actor,
		Channel:          "web",
		EditedDraftReply: req.EditedDraftReply,
		SelectedOption:   strings.TrimSpace(req.SelectedOption),
		Metadata:         meta,
	})
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"outcome": outcome})
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	sum, err := s.opts.Store.MonthlyUsageSummary(ctx, month, s.opts.Config.Budget.MonthlyLimitUSD, s.opts.Config.Budget.WarnPercent)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"hard_stop": s.opts.Config.Budget.HardStop,
		"summary":   sum,
	})
}

func (s *Server) handleSecurityScan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Config == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}
	var req struct {
		Path    string `json:"path"`
		WithLLM bool   `json:"with_llm"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		target = s.opts.Config.Workspace.PluginsDir
	}
	confined, err := s.confineScanTarget(target)
	if err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	target = confined
	opts := security.ScanOptions{WithLLM: req.WithLLM}
	if req.WithLLM {
		envName := strings.TrimSpace(s.opts.Config.Executor.APIKeyEnv)
		if envName == "" {
			envName = "OPENAI_API_KEY"
		}
		opts.LLM = security.LLMReviewOptions{
			BaseURL: s.opts.Config.Executor.BaseURL,
			Model:   s.opts.Config.Executor.Model,
			APIKey:  strings.TrimSpace(os.Getenv(envName)),
			Timeout: s.opts.Config.Executor.TimeoutDuration(),
		}
	}
	report, err := security.Scan(ctx, target, opts)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"report": report})
}

// confineScanTarget keeps the audit endpoint from becoming an arbitrary filesystem read
// primitive: the target must resolve inside the workspace (or plugins dir as a fallback).
func (s *Server) confineScanTarget(raw string) (string, error) {
	root := ""
	if s.opts.Config != nil {
		root = strings.TrimSpace(s.opts.Config.WorkspaceRoot)
		if root == "" {
			root = strings.TrimSpace(s.opts.Config.Workspace.PluginsDir)
		}
	}
	if root == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace root is not configured")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	resolvedRoot, evalErr := filepath.EvalSymlinks(absRoot)
	if evalErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("workspace root is not accessible").Wrap(evalErr)
	}
	target := raw
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	if _, statErr := os.Lstat(absTarget); statErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(statErr)
	}
	resolvedTarget, evalErr := filepath.EvalSymlinks(absTarget)
	if evalErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(evalErr)
	}
	rel, relErr := filepath.Rel(resolvedRoot, resolvedTarget)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errcode.ErrParamInvalid.WithMsg("security scan path must stay inside the workspace")
	}
	return resolvedTarget, nil
}

func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit := parseLimit(r.URL.Query().Get("limit"), 40, 200)
	items, err := s.opts.Store.ListAudits(ctx, limit)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"items": items,
	})
}

func (s *Server) handleJobsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Scheduler == nil {
		writeJSON(ctx, w, http.StatusOK, map[string]any{"enabled": false, "jobs": []any{}})
		return
	}
	jobs := s.opts.Scheduler.List()
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"enabled": s.opts.Config.Scheduler.Enabled,
		"jobs":    jobs,
	})
}

func (s *Server) handleJobRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Scheduler == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("scheduler is not initialized"))
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	_ = decodeJSONBody(r, &req)
	res, err := s.opts.Scheduler.RunOnce(ctx, name, req.DryRun)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"result": res})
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

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errcode.ErrParamInvalid.WithMsg("invalid JSON request body").Wrap(err)
	}
	return nil
}

func writeJSON(ctx context.Context, w http.ResponseWriter, status int, fields map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = response.WriteOK(ctx, w, fields)
}

func writeFail(ctx context.Context, w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = response.WriteFail(ctx, w, err)
}

func httpStatusForError(err error) int {
	var ec *errcode.ErrCode
	if errors.As(err, &ec) && ec != nil {
		switch {
		case ec.Code >= 1000 && ec.Code < 2000:
			return http.StatusBadRequest
		case ec.Code == errcode.ErrUnauthorized.Code:
			return http.StatusForbidden
		case ec.Code >= 2000 && ec.Code < 3000:
			return http.StatusConflict
		case ec.Code == errcode.ErrTaskNotFound.Code:
			return http.StatusNotFound
		case ec.Code == errcode.ErrEffectUncertain.Code || ec.Code == errcode.ErrFingerprintMismatch.Code:
			return http.StatusConflict
		case ec.Code == errcode.ErrEffectRejected.Code:
			return http.StatusUnprocessableEntity
		}
	}
	return http.StatusInternalServerError
}

func parseLimit(raw string, defVal, maxVal int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
		if n > maxVal {
			return maxVal
		}
		return n
	}
	return defVal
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
	http.Redirect(w, r, "/", http.StatusFound)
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

func (s *Server) handleEffectsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.opts.Store.ListEffects(ctx, status, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	outStatus := strings.ToLower(status)
	if outStatus == "" {
		outStatus = store.EffectFilterAll
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status": outStatus,
		"count":  len(items),
		"items":  items,
	})
}

func (s *Server) handleEffectReconcile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	effectID := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		To       string `json:"to"`
		Evidence string `json:"evidence"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)

	eff, err := s.opts.Store.ReconcileEffect(ctx, effectID, req.To, req.Evidence, actor)
	if err != nil {
		statusCode := httpStatusForError(err)
		toNorm := strings.ToLower(strings.TrimSpace(req.To))
		if (toNorm == store.EffectStatusSucceeded || toNorm == store.EffectStatusDropped) &&
			strings.TrimSpace(req.Evidence) != "" &&
			errors.Is(err, errcode.ErrParamInvalid) {
			statusCode = http.StatusConflict
		}
		writeFail(ctx, w, statusCode, err)
		return
	}

	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     eff.ReconciledBy,
		Action:    "effect.reconcile",
		Target:    eff.ID,
		Status:    "ok",
		Summary:   fmt.Sprintf("reconciled effect %s to %s: %s", eff.ID, eff.Status, logger.RedactSecrets(eff.ReconcileEvidence)),
	})

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"effect": eff,
	})
}

func (s *Server) handleDeferredList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status == "" {
		status = store.DeferredStatusPending
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	var (
		items []store.DeferredEvent
		err   error
	)
	switch status {
	case store.DeferredStatusPending:
		items, err = s.opts.Store.ListPendingDeferredEvents(ctx, limit)
	case store.DeferredStatusDeadLetter:
		items, err = s.opts.Store.ListDeadLetterDeferredEvents(ctx, limit)
	default:
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported deferred status %q", status)))
		return
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status": status,
		"count":  len(items),
		"items":  items,
	})
}

func (s *Server) handleDeferredReplay(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	var (
		res sdk.JobResult
		err error
	)
	if s.opts.Scheduler != nil {
		res, err = s.opts.Scheduler.RunOnce(ctx, scheduler.JobDeferredReplayer, req.DryRun)
	} else {
		job := scheduler.NewDeferredReplayerJob(s.opts.Config, s.opts.Store, s.opts.Host, func(runCtx context.Context, ev sdk.Event) error {
			_, handleErr := s.opts.Engine.HandleEvent(runCtx, ev)
			return handleErr
		})
		res, err = job.Run(ctx, req.DryRun)
		if res.JobName == "" {
			res.JobName = scheduler.JobDeferredReplayer
		}
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"dry_run":  req.DryRun,
		"checked":  res.Checked,
		"replayed": res.Changed,
		"result":   res,
	})
}

func (s *Server) requireKnowledgeEnabled() error {
	if s.opts.Config == nil || !s.opts.Config.Knowledge.Enabled {
		return errcode.ErrConfigInvalid.
			WithMsg("knowledge engine is disabled in workspace config").
			WithHint("set knowledge.enabled: true and configure knowledge.vaults in config.yaml")
	}
	return nil
}

func (s *Server) buildKnowledgeVaults(rawVaultID string) ([]knowledge.VaultProvider, []knowledge.VaultProvider, string, error) {
	if err := s.requireKnowledgeEnabled(); err != nil {
		return nil, nil, "", err
	}
	allVaults, _, err := knowledge.BuildVaults(
		s.opts.Config.Knowledge,
		knowledge.WithGitStore(s.opts.Store),
		knowledge.WithGitDataDir(s.opts.Config.Workspace.DataDir),
	)
	if err != nil {
		return nil, nil, "", err
	}
	vaultID := strings.TrimSpace(rawVaultID)
	if vaultID == "" {
		return allVaults, allVaults, "", nil
	}
	for _, v := range allVaults {
		if v != nil && v.ID() == vaultID {
			return allVaults, []knowledge.VaultProvider{v}, vaultID, nil
		}
	}
	return nil, nil, "", errcode.ErrParamInvalid.
		WithMsg(fmt.Sprintf("unknown knowledge vault %q", vaultID)).
		WithHint("check knowledge.vaults[].id in config.yaml")
}

func (s *Server) handleKBSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	var req struct {
		Query         string   `json:"query"`
		VaultID       string   `json:"vault_id"`
		TopK          int      `json:"top_k"`
		Tags          []string `json:"tags"`
		IncludeDrafts bool     `json:"include_drafts"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("search query is required"))
		return
	}

	allVaults, _, vaultID, err := s.buildKnowledgeVaults(req.VaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	var cleanTags []string
	if len(req.Tags) > 0 {
		cleanTags = make([]string, 0, len(req.Tags))
		for _, tag := range req.Tags {
			if t := strings.TrimSpace(tag); t != "" {
				cleanTags = append(cleanTags, t)
			}
		}
	}

	searcher := knowledge.NewConfiguredSearcher(s.opts.Store, s.opts.Config.Knowledge, allVaults...)
	searcher.SetCodeRoots(s.opts.Config.CodeRoots()...)
	res, err := searcher.Search(ctx, knowledge.SearchRequest{
		Query:           query,
		VaultID:         vaultID,
		TopK:            req.TopK,
		Tags:            cleanTags,
		IncludeDrafts:   req.IncludeDrafts,
		TelemetrySource: store.KBTelemetrySourceSearch,
	})
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	hits := res.Hits
	if hits == nil {
		hits = []knowledge.SearchHit{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"query":           res.Query,
		jsonKeyVaultID:    res.VaultID,
		"hits":            hits,
		"total":           res.Total,
		"vector_used":     res.VectorUsed,
		"vector_fallback": res.VectorFallback,
	})
}

func (s *Server) handleKBSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	var req struct {
		VaultID string `json:"vault_id"`
		Rebuild bool   `json:"rebuild"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	_, selected, _, err := s.buildKnowledgeVaults(req.VaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	syncer := knowledge.NewConfiguredSyncer(s.opts.Store, s.opts.Config.Knowledge)
	results := make([]knowledge.SyncStats, 0, len(selected))
	var (
		totalScanned  int
		totalIndexed  int
		totalSkipped  int
		totalDeleted  int
		totalErrors   int
		totalDuration int64
	)
	for _, v := range selected {
		stats, syncErr := syncer.SyncVault(ctx, v, req.Rebuild)
		if syncErr != nil {
			writeFail(ctx, w, httpStatusForError(syncErr), syncErr)
			return
		}
		results = append(results, stats)
		totalScanned += stats.Scanned
		totalIndexed += stats.Indexed
		totalSkipped += stats.Skipped
		totalDeleted += stats.Deleted
		totalErrors += stats.Errors
		totalDuration += stats.DurationMS
	}

	payload := map[string]any{
		"rebuild":     req.Rebuild,
		"vault_count": len(results),
		"vaults":      results,
		"scanned":     totalScanned,
		"indexed":     totalIndexed,
		"skipped":     totalSkipped,
		"deleted":     totalDeleted,
		"errors":      totalErrors,
		"duration_ms": totalDuration,
	}
	if len(results) == 1 {
		payload[jsonKeyVaultID] = results[0].VaultID
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}

func (s *Server) handleKBLint(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	q := r.URL.Query()
	rawVaultID := strings.TrimSpace(q.Get(jsonKeyVaultID))
	if rawVaultID == "" {
		rawVaultID = strings.TrimSpace(q.Get(queryParamVault))
	}

	staleDays := knowledge.DefaultLintStaleDays
	if rawStale := strings.TrimSpace(q.Get("stale_days")); rawStale != "" {
		parsed, convErr := strconv.Atoi(rawStale)
		if convErr != nil || parsed <= 0 || parsed > knowledge.MaxLintStaleDays {
			writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("stale_days must be between 1 and %d", knowledge.MaxLintStaleDays)))
			return
		}
		staleDays = parsed
	}

	_, selected, vaultID, err := s.buildKnowledgeVaults(rawVaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	linter := knowledge.NewLinter(
		s.opts.Store,
		knowledge.WithLintVaults(selected...),
		knowledge.WithLintStaleDays(staleDays),
		knowledge.WithLintCodeRoots(s.opts.Config.CodeRoots()...),
	)
	report, err := linter.Run(ctx, vaultID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	issues := report.Issues
	if issues == nil {
		issues = []knowledge.LintIssue{}
	}
	vaultResults := report.Vaults
	if vaultResults == nil {
		vaultResults = []knowledge.VaultLintResult{}
	}

	payload := map[string]any{
		"vault_count": report.VaultCount,
		"vaults":      vaultResults,
		"scanned":     report.Scanned,
		"issue_count": report.IssueCount,
		"issues":      issues,
		"summary":     report.Summary,
		"stale_days":  staleDays,
		"duration_ms": report.DurationMS,
	}
	if report.VaultID != "" {
		payload[jsonKeyVaultID] = report.VaultID
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}

func (s *Server) handleKBDrafts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.requireKnowledgeEnabled(); err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	q := r.URL.Query()
	rawVaultID := strings.TrimSpace(q.Get(jsonKeyVaultID))
	if rawVaultID == "" {
		rawVaultID = strings.TrimSpace(q.Get(queryParamVault))
	}
	status := strings.TrimSpace(q.Get("status"))
	limit := parseLimit(q.Get("limit"), 50, 200)

	var vaultID string
	if rawVaultID != "" {
		var err error
		_, _, vaultID, err = s.buildKnowledgeVaults(rawVaultID)
		if err != nil {
			writeFail(ctx, w, httpStatusForError(err), err)
			return
		}
	}

	items, err := s.opts.Store.ListKBDrafts(ctx, vaultID, status, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.KBDraft{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"items": items,
	})
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (s *Server) checkStoreHealthCached(ctx context.Context) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	now := time.Now()
	if !s.healthCheckedAt.IsZero() && now.Sub(s.healthCheckedAt) < healthzCacheTTL {
		return s.healthOK
	}

	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := s.opts.Store.GetGateState(probeCtx)
	healthy := err == nil

	s.healthCheckedAt = time.Now()
	s.healthOK = healthy
	return healthy
}

func (s *Server) expireHealthCacheForTest() {
	s.healthMu.Lock()
	s.healthCheckedAt = time.Time{}
	s.healthMu.Unlock()
}

func (s *Server) httpMetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		durMS := float64(time.Since(start).Microseconds()) / 1000.0
		key := httpMetricKey{
			Method: sanitizeHTTPMethod(r.Method),
			Route:  classifyMetricRoute(r.URL.Path),
			Status: strconv.Itoa(sw.status),
		}
		s.metricsMu.Lock()
		s.httpRequests[key]++
		s.httpLatencies[s.httpLatencyIdx] = durMS
		s.httpLatencyIdx = (s.httpLatencyIdx + 1) % httpLatencyRingSize
		if s.httpLatencyCount < httpLatencyRingSize {
			s.httpLatencyCount++
		}
		s.metricsMu.Unlock()
	})
}

func (s *Server) snapshotHTTPMetrics() map[httpMetricKey]int64 {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	out := make(map[httpMetricKey]int64, len(s.httpRequests))
	for k, v := range s.httpRequests {
		out[k] = v
	}
	return out
}

func (s *Server) snapshotHTTPLatencyQuantiles() (p50MS, p95MS float64) {
	s.metricsMu.Lock()
	n := s.httpLatencyCount
	if n == 0 {
		s.metricsMu.Unlock()
		return 0, 0
	}
	samples := make([]float64, n)
	copy(samples, s.httpLatencies[:n])
	s.metricsMu.Unlock()

	sort.Float64s(samples)
	idx50 := (50*n + 99) / 100
	if idx50 < 1 {
		idx50 = 1
	}
	idx95 := (95*n + 99) / 100
	if idx95 < 1 {
		idx95 = 1
	}
	return samples[idx50-1], samples[idx95-1]
}

func sanitizeHTTPMethod(m string) string {
	switch strings.ToUpper(strings.TrimSpace(m)) {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions:
		return strings.ToUpper(strings.TrimSpace(m))
	default:
		return metricOtherValue
	}
}

func classifyMetricRoute(rawPath string) string {
	switch rawPath {
	case "/", routeHealthz, routeConsoleLogin, routeMetrics,
		"/api/overview", "/api/doctor", "/api/chat", "/api/gate",
		"/api/approvals", "/api/usage", "/api/security/scan", "/api/audit", "/api/jobs",
		routeV1Effects, routeV1Deferred, "/api/v1/deferred/replay",
		routeV1KBSearch, routeV1KBSync, routeV1KBLint, routeV1KBDrafts:
		return rawPath
	}
	switch {
	case strings.HasPrefix(rawPath, "/act/"):
		return "/act/{token}"
	case strings.HasPrefix(rawPath, "/api/v1/webhooks/"):
		return "/api/v1/webhooks/{source}"
	case strings.HasPrefix(rawPath, "/api/approvals/") && strings.HasSuffix(rawPath, "/decide"):
		return "/api/approvals/decide"
	case strings.HasPrefix(rawPath, "/api/jobs/") && strings.HasSuffix(rawPath, "/run"):
		return "/api/jobs/run"
	case strings.HasPrefix(rawPath, "/api/v1/effects/") && strings.HasSuffix(rawPath, "/reconcile"):
		return "/api/v1/effects/reconcile"
	case strings.HasPrefix(rawPath, "/api/v1/why/"):
		return "/api/v1/why/{ref}"
	case rawPath == "/api/v1/route/dry-run":
		return "/api/v1/route/dry-run"
	case strings.HasPrefix(rawPath, "/api/"):
		return "/api/other"
	default:
		return "/static"
	}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.opts.Store.ReadWebMetrics(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	engSnap := s.opts.Engine.MetricsSnapshot()
	httpSnap := s.snapshotHTTPMetrics()

	var b strings.Builder
	b.WriteString("# HELP xtwin_web_requests_total Total HTTP requests handled by the embedded Web Console.\n")
	b.WriteString("# TYPE xtwin_web_requests_total counter\n")
	httpKeys := make([]httpMetricKey, 0, len(httpSnap))
	for k := range httpSnap {
		httpKeys = append(httpKeys, k)
	}
	sort.Slice(httpKeys, func(i, j int) bool {
		if httpKeys[i].Method != httpKeys[j].Method {
			return httpKeys[i].Method < httpKeys[j].Method
		}
		if httpKeys[i].Route != httpKeys[j].Route {
			return httpKeys[i].Route < httpKeys[j].Route
		}
		return httpKeys[i].Status < httpKeys[j].Status
	})
	for _, k := range httpKeys {
		fmt.Fprintf(&b, "xtwin_web_requests_total{method=%q,route=%q,status=%q} %d\n", k.Method, k.Route, k.Status, httpSnap[k])
	}

	b.WriteString("# HELP xtwin_events_total Total inbound events processed by the kernel.\n")
	b.WriteString("# TYPE xtwin_events_total counter\n")
	if len(engSnap.EventsByChannelStatus) == 0 {
		b.WriteString("xtwin_events_total{channel=\"default\",status=\"ok\"} 0\n")
	} else {
		evKeys := make([]kernel.EventMetricKey, 0, len(engSnap.EventsByChannelStatus))
		for k := range engSnap.EventsByChannelStatus {
			evKeys = append(evKeys, k)
		}
		sort.Slice(evKeys, func(i, j int) bool {
			if evKeys[i].Channel != evKeys[j].Channel {
				return evKeys[i].Channel < evKeys[j].Channel
			}
			return evKeys[i].Status < evKeys[j].Status
		})
		for _, k := range evKeys {
			fmt.Fprintf(&b, "xtwin_events_total{channel=%q,status=%q} %d\n", sanitizePromLabel(k.Channel), sanitizePromLabel(k.Status), engSnap.EventsByChannelStatus[k])
		}
	}

	b.WriteString("# HELP xtwin_admission_drops_total Total inbound events dropped by Stage-1 admission filter.\n")
	b.WriteString("# TYPE xtwin_admission_drops_total counter\n")
	var auditAdmissionIgnored int64
	var auditObserveShadow int64
	for _, ac := range snap.AuditCounts {
		switch ac.Action {
		case "event.admission_ignored":
			auditAdmissionIgnored += ac.Count
		case "event.observe_shadow":
			auditObserveShadow += ac.Count
		}
	}
	reasons := []string{"empty_message", "ignore_pattern", "min_length", "pure_ack"}
	for _, reason := range reasons {
		fmt.Fprintf(&b, "xtwin_admission_drops_total{reason=%q} %d\n", reason, engSnap.AdmissionDropsByReason[reason])
	}
	if extra := engSnap.AdmissionDropsByReason[metricOtherValue]; extra > 0 {
		fmt.Fprintf(&b, "xtwin_admission_drops_total{reason=%q} %d\n", metricOtherValue, extra)
	}

	b.WriteString("# HELP xtwin_admission_ignored_total Total Stage-1 admission ignored events recorded in audit_logs.\n")
	b.WriteString("# TYPE xtwin_admission_ignored_total counter\n")
	fmt.Fprintf(&b, "xtwin_admission_ignored_total %d\n", auditAdmissionIgnored)

	observeTotal := engSnap.ObserveShadowTotal
	if auditObserveShadow > observeTotal {
		observeTotal = auditObserveShadow
	}
	b.WriteString("# HELP xtwin_admission_observe_shadow_total Total events intercepted in observe shadow mode.\n")
	b.WriteString("# TYPE xtwin_admission_observe_shadow_total counter\n")
	fmt.Fprintf(&b, "xtwin_admission_observe_shadow_total %d\n", observeTotal)

	b.WriteString("# HELP xtwin_audit_events_total Persisted audit event counts grouped strictly by action and status.\n")
	b.WriteString("# TYPE xtwin_audit_events_total counter\n")
	for _, ac := range snap.AuditCounts {
		fmt.Fprintf(&b, "xtwin_audit_events_total{action=%q,status=%q} %d\n", sanitizePromLabel(ac.Action), sanitizePromLabel(ac.Status), ac.Count)
	}

	b.WriteString("# HELP xtwin_outbox_effects Current Outbox ledger effect counts by status.\n")
	b.WriteString("# TYPE xtwin_outbox_effects gauge\n")
	statuses := []string{
		store.EffectStatusPending,
		store.EffectStatusRunning,
		store.EffectStatusSucceeded,
		store.EffectStatusUnknown,
		store.EffectStatusDropped,
	}
	for _, st := range statuses {
		fmt.Fprintf(&b, "xtwin_outbox_effects{status=%q} %d\n", st, snap.EffectsByStatus[st])
	}

	b.WriteString("# HELP xtwin_outbox_unknown_effects Current number of Outbox effects in unknown state.\n")
	b.WriteString("# TYPE xtwin_outbox_unknown_effects gauge\n")
	fmt.Fprintf(&b, "xtwin_outbox_unknown_effects %d\n", snap.OutboxUnknownCount)

	b.WriteString("# HELP xtwin_outbox_unknown_oldest_age_seconds Age in seconds of the oldest unknown Outbox effect.\n")
	b.WriteString("# TYPE xtwin_outbox_unknown_oldest_age_seconds gauge\n")
	fmt.Fprintf(&b, "xtwin_outbox_unknown_oldest_age_seconds %.3f\n", snap.OutboxUnknownOldestAgeSec)

	b.WriteString("# HELP xtwin_deferred_events_pending Current number of pending unexpired deferred events.\n")
	b.WriteString("# TYPE xtwin_deferred_events_pending gauge\n")
	fmt.Fprintf(&b, "xtwin_deferred_events_pending %d\n", snap.DeferredPending)

	b.WriteString("# HELP xtwin_deferred_events_oldest_age_seconds Age in seconds of the oldest pending deferred event.\n")
	b.WriteString("# TYPE xtwin_deferred_events_oldest_age_seconds gauge\n")
	fmt.Fprintf(&b, "xtwin_deferred_events_oldest_age_seconds %.3f\n", snap.DeferredOldestAgeSec)

	b.WriteString("# HELP xtwin_kb_notes_total Total indexed knowledge base notes.\n")
	b.WriteString("# TYPE xtwin_kb_notes_total gauge\n")
	fmt.Fprintf(&b, "xtwin_kb_notes_total %d\n", snap.KBNotesTotal)

	b.WriteString("# HELP xtwin_kb_search_queries_total Total knowledge base search queries recorded in telemetry.\n")
	b.WriteString("# TYPE xtwin_kb_search_queries_total counter\n")
	fmt.Fprintf(&b, "xtwin_kb_search_queries_total %d\n", snap.KBSearchQueriesTotal)

	b.WriteString("# HELP xtwin_kb_search_hits_total Total knowledge base note hits recorded in telemetry.\n")
	b.WriteString("# TYPE xtwin_kb_search_hits_total counter\n")
	fmt.Fprintf(&b, "xtwin_kb_search_hits_total %d\n", snap.KBSearchHitsTotal)

	p50MS, p95MS := s.snapshotHTTPLatencyQuantiles()
	b.WriteString("# HELP http_request_duration_p50_ms Median (p50) HTTP request duration in milliseconds over the recent ring buffer.\n")
	b.WriteString("# TYPE http_request_duration_p50_ms gauge\n")
	fmt.Fprintf(&b, "http_request_duration_p50_ms %.3f\n", p50MS)

	b.WriteString("# HELP http_request_duration_p95_ms 95th percentile (p95) HTTP request duration in milliseconds over the recent ring buffer.\n")
	b.WriteString("# TYPE http_request_duration_p95_ms gauge\n")
	fmt.Fprintf(&b, "http_request_duration_p95_ms %.3f\n", p95MS)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	if s.eventsHub == nil {
		writeFail(r.Context(), w, http.StatusNotImplemented, errcode.ErrConfigInvalid.WithMsg("realtime event stream requires a store backend supporting LISTEN/NOTIFY (such as postgres)"))
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	_ = rc.Flush()

	ch, unsubscribe := s.eventsHub.subscribe(r.Context())
	defer unsubscribe()

	for {
		select {
		case <-r.Context().Done():
			return
		case n, ok := <-ch:
			if !ok {
				return
			}
			raw, err := json.Marshal(n)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: xtwin_change\ndata: %s\n\n", raw)
			_ = rc.Flush()
		}
	}
}

func sanitizePromLabel(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || len(trimmed) > 48 {
		return metricOtherValue
	}
	for _, r := range trimmed {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
			return metricOtherValue
		}
	}
	return trimmed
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

func (s *Server) handleWhyTrace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ref := strings.TrimSpace(r.PathValue("ref"))
	if ref == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("causal ref is required"))
		return
	}
	trace, err := s.opts.Store.TraceWhy(ctx, ref)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"ref":             trace.Ref,
		"request_ids":     trace.RequestIDs,
		"tasks":           trace.Tasks,
		"approvals":       trace.Approvals,
		"effects":         trace.Effects,
		"kb_hits":         trace.KBHits,
		"usage":           trace.Usage,
		"inbound_dedup":   trace.InboundDedup,
		"deferred_events": trace.DeferredEvents,
		"audits":          trace.Audits,
		"timeline":        trace.Timeline,
		"summary":         trace.Summary,
	})
}

func (s *Server) handleRouteDryRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Channel        string `json:"channel"`
		ThreadID       string `json:"thread_id"`
		ThreadName     string `json:"thread_name"`
		ChatType       string `json:"chat_type"`
		ActorID        string `json:"actor_id"`
		Text           string `json:"text"`
		QuotedText     string `json:"quoted_text"`
		LiveClassifier bool   `json:"live_classifier"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	meta := map[string]string{}
	if strings.TrimSpace(req.ChatType) != "" {
		meta[sdk.MetaKeyChatType] = strings.TrimSpace(req.ChatType)
	}
	if strings.TrimSpace(req.ThreadName) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(req.ThreadName)
	}
	if strings.TrimSpace(req.QuotedText) != "" {
		meta[sdk.MetaKeyQuotedText] = req.QuotedText
	}
	ev := sdk.Event{
		Channel:  strings.TrimSpace(req.Channel),
		ThreadID: strings.TrimSpace(req.ThreadID),
		ActorID:  strings.TrimSpace(req.ActorID),
		Text:     req.Text,
		Metadata: meta,
	}

	cfgCopy := *s.opts.Config
	var classifier kernel.IntentClassifier
	if req.LiveClassifier && cfgCopy.Admission.Classifier.Enabled {
		classifier = kernel.NewHTTPIntentClassifier(cfgCopy.Admission.Classifier)
	}
	res, err := kernel.EvaluateRouteDryRun(ctx, cfgCopy, s.opts.Engine.Router(), s.opts.Host, classifier, ev)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	payload := map[string]any{
		"allowed":            res.Allowed,
		"decision":           res.Decision,
		"matched_layer":      res.MatchedLayer,
		"matched_rule":       res.MatchedRule,
		"reason":             res.Reason,
		"target_agent":       res.TargetAgent,
		"mode":               res.Mode,
		"admission_mode":     res.AdmissionMode,
		"observe_shadow":     res.ObserveShadow,
		"owner_allowed":      res.OwnerAllowed,
		"explicit_addressed": res.ExplicitAddressed,
		"route":              res.Route,
		"latency_us":         res.LatencyUS,
	}
	if res.Stage2Intent != nil {
		payload["stage2_intent"] = res.Stage2Intent
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}

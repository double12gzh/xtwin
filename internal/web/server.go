// Package web serves XTwin's single-binary embedded Web Console (`xtwin serve --web`)
// and authenticated JSON control-plane API with zero external runtime dependencies.
package web

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

//go:embed static
var staticFiles embed.FS

// DefaultAddr is the loopback-only default bind address for `xtwin serve --web`.
const (
	DefaultAddr             = "127.0.0.1:8080"
	defaultAuthTokenEnv     = config.DefaultWebAuthTokenEnv
	sessionCookieName       = "xtwin_session"
	csrfCookieName          = "xtwin_csrf"
	csrfHeaderName          = "X-XTwin-CSRF"
	sessionMaxAgeSec        = 8 * 3600
	healthzCacheTTL         = 60 * time.Second
	httpLatencyRingSize     = 512
	metricOtherValue        = "other"
	routeHealthz            = "/healthz"
	routeConsoleLogin       = "/console/login"
	routeMetrics            = "/metrics"
	routeV1Effects          = "/api/v1/effects"
	routeV1Deferred         = "/api/v1/deferred"
	routeV1ScheduledActions = "/api/v1/scheduled-actions"
	routeV1Tasks            = "/api/v1/tasks"
	routeV1Attention        = "/api/v1/attention"
	routeV1KBSearch         = "/api/v1/kb/search"
	routeV1KBSync           = "/api/v1/kb/sync"
	routeV1KBLint           = "/api/v1/kb/lint"
	routeV1KBDrafts         = "/api/v1/kb/drafts"
	routeV1KBNotes          = "/api/v1/kb/notes"
	routeV1RuntimeDrain     = "/api/v1/runtime/drain"
	routeV1RuntimeReload    = "/api/v1/runtime/reload"
	routeV1HostWorkspaces   = "/api/v1/host/workspaces"
	routeV1Capabilities     = "/api/v1/capabilities"
	routeV1Incidents        = "/api/v1/incidents"
	routeV1IncidentActions  = "/api/v1/incidents/actions"
	routeV1ApprovalRules    = "/api/v1/approval-rules"
	jsonKeyVaultID          = "vault_id"
	queryParamVault         = "vault"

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

// ServerStore defines the persistence contract required by the embedded Web Console control plane.
// It is composed from store subdomain interfaces and decouples web handlers from SQLite internals.
type ServerStore interface {
	store.BackendDescriber
	store.GateStore
	store.TaskStore
	store.AuditStore
	store.CursorStore
	store.ApprovalStore
	store.UsageStore
	store.EffectStore
	store.DeferredEventStore
	store.ScheduledActionStore
	store.WebControlStore
	store.KnowledgeStore
	store.CausalTraceStore
}

// DrainTriggerRequest carries parsed parameters from POST /api/v1/runtime/drain.
type DrainTriggerRequest struct {
	Reason         string
	DrainTimeout   time.Duration
	ExitOnComplete bool
	Actor          string
}

// RuntimeReloadResult summarizes the outcome of POST /api/v1/runtime/reload.
type RuntimeReloadResult struct {
	Workspace             string `json:"workspace"`
	ReloadedAt            string `json:"reloaded_at"`
	PluginCount           int    `json:"plugin_count"`
	PackCount             int    `json:"pack_count"`
	AgentCount            int    `json:"agent_count"`
	PolicyChanged         bool   `json:"policy_changed"`
	PreviousPolicyVersion string `json:"previous_policy_version,omitempty"`
	PolicyVersion         string `json:"policy_version,omitempty"`
	AffectedTasks         int    `json:"affected_tasks,omitempty"`
	PreservedChannels     int    `json:"preserved_channels"`
}

// Options bundles runtime dependencies injected into the embedded Web Console server.
type Options struct {
	Addr              string
	AuthTokenEnv      string
	SessionKeyEnv     string
	Config            *config.Config
	Store             ServerStore
	Host              *pluginhost.Host
	Engine            kernel.ControlPlaneEngine
	Dispatcher        *execrt.IngressDispatcher
	Tools             sdk.ToolProvider
	Scheduler         *scheduler.Runner
	OnDrainTrigger    func(req DrainTriggerRequest)
	OnReload          func(ctx context.Context) (RuntimeReloadResult, error)
	DiscoverPeersFunc func(ctx context.Context) (*discovery.Report, error)
}

type webRuntimeSnapshot struct {
	cfg  *config.Config
	host *pluginhost.Host
}

// Server exposes the embedded Web UI and structured JSON control-plane API.
type Server struct {
	opts             Options
	snapshot         atomic.Pointer[webRuntimeSnapshot]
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
	capWriteMu       sync.Mutex
	capProbeOpts     capabilities.ProbeOptions
	capHTTPClient    *http.Client
}

// New constructs a validated Web Console Server.
// Non-loopback bind addresses strictly require an auth token via auth_token_env to prevent accidental public exposure.
func New(opts Options) (*Server, error) {
	if opts.Config == nil || store.IsNil(opts.Store) || isNilInterface(opts.Engine) {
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
	envSessionKey, hasEnvSessionKey, envKeyErr := resolveSessionKeyFromEnv(opts.Config, opts.SessionKeyEnv)
	if envKeyErr != nil {
		return nil, envKeyErr
	}
	switch {
	case hasEnvSessionKey:
		sessionKey = envSessionKey
	case dataDir != "":
		var err error
		sessionKey, err = LoadOrCreateDataSecret(dataDir, webSessionKeyFilename, 32, false)
		if err != nil {
			return nil, err
		}
	default:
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
	s.snapshot.Store(&webRuntimeSnapshot{
		cfg:  opts.Config,
		host: opts.Host,
	})
	s.handler = s.buildRouter()
	return s, nil
}

// UpdateRuntimeSnapshot atomically swaps the Server's active config and plugin host snapshot
// across a runtime hot reload without dropping active HTTP or SSE connections.
func (s *Server) UpdateRuntimeSnapshot(cfg *config.Config, host *pluginhost.Host) {
	if s == nil {
		return
	}
	s.snapshot.Store(&webRuntimeSnapshot{
		cfg:  cfg,
		host: host,
	})
}

func (s *Server) currentConfig() *config.Config {
	if s == nil {
		return nil
	}
	if snap := s.snapshot.Load(); snap != nil && snap.cfg != nil {
		return snap.cfg
	}
	return s.opts.Config
}

func (s *Server) currentHost() *pluginhost.Host {
	if s == nil {
		return nil
	}
	if snap := s.snapshot.Load(); snap != nil && snap.host != nil {
		return snap.host
	}
	return s.opts.Host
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
		mux.Handle("/", wrapStaticPWAHeaders(fileServer))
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
	apiMux.HandleFunc("GET "+routeV1ApprovalRules, s.handleApprovalRulesList)
	apiMux.HandleFunc("DELETE /api/v1/approval-rules/{id}", s.handleApprovalRuleRevoke)
	apiMux.HandleFunc("GET /api/usage", s.handleUsage)
	apiMux.HandleFunc("POST /api/security/scan", s.handleSecurityScan)
	apiMux.HandleFunc("GET /api/audit", s.handleAuditList)
	apiMux.HandleFunc("GET /api/jobs", s.handleJobsList)
	apiMux.HandleFunc("POST /api/jobs/{name}/run", s.handleJobRun)
	apiMux.HandleFunc("GET "+routeV1Effects, s.handleEffectsList)
	apiMux.HandleFunc("POST /api/v1/effects/{id}/reconcile", s.handleEffectReconcile)
	apiMux.HandleFunc("GET "+routeV1Deferred, s.handleDeferredList)
	apiMux.HandleFunc("POST /api/v1/deferred/replay", s.handleDeferredReplay)
	apiMux.HandleFunc("GET "+routeV1ScheduledActions, s.handleScheduledActionsList)
	apiMux.HandleFunc("POST /api/v1/scheduled-actions/{id}/cancel", s.handleScheduledActionCancel)
	apiMux.HandleFunc("GET "+routeV1Tasks, s.handleTasksList)
	apiMux.HandleFunc("GET "+routeV1Attention, s.handleAttentionList)
	apiMux.HandleFunc("POST "+routeV1KBSearch, s.handleKBSearch)
	apiMux.HandleFunc("POST "+routeV1KBSync, s.handleKBSync)
	apiMux.HandleFunc("GET "+routeV1KBLint, s.handleKBLint)
	apiMux.HandleFunc("GET "+routeV1KBDrafts, s.handleKBDrafts)
	apiMux.HandleFunc("GET "+routeV1KBNotes, s.handleKBNotes)
	apiMux.HandleFunc("GET /api/v1/why/{ref}", s.handleWhyTrace)
	apiMux.HandleFunc("POST /api/v1/route/dry-run", s.handleRouteDryRun)
	apiMux.HandleFunc("GET /api/v1/events/stream", s.handleEventsStream)
	apiMux.HandleFunc("GET "+routeV1RuntimeDrain, s.handleRuntimeDrainGet)
	apiMux.HandleFunc("POST "+routeV1RuntimeDrain, s.handleRuntimeDrainPost)
	apiMux.HandleFunc("POST "+routeV1RuntimeReload, s.handleRuntimeReloadPost)
	apiMux.HandleFunc("GET "+routeV1HostWorkspaces, s.handleHostWorkspaces)
	apiMux.HandleFunc("GET "+routeV1Capabilities, s.handleCapabilitiesList)
	apiMux.HandleFunc("POST /api/v1/capabilities/{id}/test", s.handleCapabilityTest)
	apiMux.HandleFunc("POST /api/v1/capabilities/{id}/apply", s.handleCapabilityApply)
	apiMux.HandleFunc("GET "+routeV1Incidents, s.handleIncidentsList)
	apiMux.HandleFunc("POST "+routeV1IncidentActions, s.handleIncidentAction)

	mux.Handle("/api/", s.authMiddleware(apiMux))

	return s.securityHeadersMiddleware(s.requestIDMiddleware(s.hostGuardMiddleware(s.httpMetricsMiddleware(mux))))
}

const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'"

func wrapStaticPWAHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.webmanifest":
			w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		case "/sw.js":
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache, no-store")
		}
		next.ServeHTTP(w, r)
	})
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
		case ec.Code == errcode.ErrEffectRejected.Code || ec.Code == errcode.ErrPluginInvalid.Code:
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

func parseOffset(raw string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
		return n
	}
	return 0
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

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Chan, reflect.Func, reflect.Map, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

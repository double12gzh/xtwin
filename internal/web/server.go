// Package web serves XTwin's single-binary embedded Web Console (`xtwin serve --web`)
// and authenticated JSON control-plane API with zero external runtime dependencies.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/kernel"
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
	defaultAuthTokenEnv = "XTWIN_WEB_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
)

// Options bundles runtime dependencies injected into the embedded Web Console server.
type Options struct {
	Addr         string
	AuthTokenEnv string
	Config       *config.Config
	Store        *store.Store
	Host         *pluginhost.Host
	Engine       *kernel.Engine
	Tools        sdk.ToolProvider
	Scheduler    *scheduler.Runner
}

// Server exposes the embedded Web UI and structured JSON control-plane API.
type Server struct {
	opts      Options
	addr      string
	authToken string
	handler   http.Handler
}

// New constructs a validated Web Console Server.
// Non-loopback bind addresses strictly require an auth token via auth_token_env to prevent accidental public exposure.
func New(opts Options) (*Server, error) {
	if opts.Config == nil || opts.Store == nil || opts.Engine == nil {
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

	if !isLoopbackAddr(addr) && token == "" {
		return nil, errcode.ErrConfigInvalid.
			WithMsg(fmt.Sprintf("binding web console to non-loopback address %q requires %s to be set", addr, tokenEnv)).
			WithHint(fmt.Sprintf("bind to 127.0.0.1:8080 or export %s in workspace .env", tokenEnv))
	}

	s := &Server{
		opts:      opts,
		addr:      addr,
		authToken: token,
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
		logger.Info(ctx, "xtwin web console listening",
			zap.String("addr", ln.Addr().String()),
			zap.Bool("auth_required", s.authToken != ""),
		)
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

	// Unauthenticated health probe (minimal metadata only).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(r.Context(), w, http.StatusOK, map[string]any{
			"status":        "ok",
			"auth_required": s.authToken != "",
		})
	})

	// Control-plane JSON API routes (protected by authMiddleware when token configured).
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

	mux.Handle("/api/", s.authMiddleware(apiMux))

	return s.securityHeadersMiddleware(s.requestIDMiddleware(mux))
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

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authToken == "" {
			next.ServeHTTP(w, r)
			return
		}
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		token := ""
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			token = strings.TrimSpace(authHeader[7:])
		}
		if len(token) != len(s.authToken) || subtle.ConstantTimeCompare([]byte(token), []byte(s.authToken)) != 1 {
			writeFail(r.Context(), w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("valid Bearer token required for web console API"))
			return
		}
		next.ServeHTTP(w, r)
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

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"workspace":           cfg.Workspace.Name,
		"preset":              cfg.Preset,
		"display_name":        cfg.Identity.DisplayName,
		"executor_type":       activeExec,
		"executor_model":      cfg.Executor.Model,
		"available_executors": executors,
		"gate":                gate,
		"agents":              agents,
		"channels":            channels,
		"plugin_count":        pluginCount,
		"mcp_count":           len(cfg.MCPServers),
		"pending_approvals":   len(pending),
		"plugins_dir":         cfg.Workspace.PluginsDir,
		"agents_dir":          agentsDir,
		"workspace_root":      cfg.WorkspaceRoot,
		"budget_limit_usd":    cfg.Budget.MonthlyLimitUSD,
		"version":             version.Get(),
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
		Text    string `json:"text"`
		ActorID string `json:"actor_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("text is required"))
		return
	}
	actor := strings.TrimSpace(req.ActorID)
	if actor == "" {
		actor = s.defaultOperatorID()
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
	actor := s.defaultOperatorID()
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
		ActorID             string `json:"actor_id"`
		ExpectedFingerprint string `json:"expected_fingerprint"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := strings.TrimSpace(req.ActorID)
	if actor == "" {
		actor = s.defaultOperatorID()
	}
	var meta map[string]string
	if fp := strings.TrimSpace(req.ExpectedFingerprint); fp != "" {
		meta = map[string]string{"expected_fingerprint": fp}
	}
	outcome, err := s.opts.Engine.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: approvalID,
		Action:     strings.TrimSpace(req.Action),
		ActorID:    actor,
		Channel:    "web",
		Metadata:   meta,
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

func (s *Server) defaultOperatorID() string {
	if len(s.opts.Config.Gate.OwnerIDs) > 0 && strings.TrimSpace(s.opts.Config.Gate.OwnerIDs[0]) != "" {
		return strings.TrimSpace(s.opts.Config.Gate.OwnerIDs[0])
	}
	return "web-operator"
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

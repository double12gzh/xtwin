// Package hub serves an isolated, read-only multi-workspace overview console (`xtwin hub serve`)
// that aggregates host-local XTwin workspace health and mints short-lived 30s single-use login URLs
// into each workspace's native control plane without sharing credentials across workspaces.
package hub

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

var validConsoleTabs = map[string]bool{
	"inbox":       true,
	"approvals":   true,
	"chat":        true,
	"tasks":       true,
	"knowledge":   true,
	"route":       true,
	"usage":       true,
	"reliability": true,
	"why":         true,
	"doctor":      true,
	"security":    true,
	"audit":       true,
}

func sanitizeConsoleTab(raw string) string {
	tab := strings.ToLower(strings.TrimSpace(raw))
	tab = strings.TrimPrefix(tab, "#")
	if validConsoleTabs[tab] {
		return tab
	}
	return ""
}

//go:embed static/*
var staticFiles embed.FS

// DefaultAddr is the default loopback bind address for `xtwin hub serve`.
const (
	DefaultAddr    = "127.0.0.1:8070"
	routeHealthz   = "/healthz"
	routeHubLogin  = "/hub/login"
	routeHubList   = "/api/v1/hub/workspaces"
	routeHubTicket = "/api/v1/hub/workspaces/{alias}/login-ticket"
)

type allowedHostRule struct {
	host      string
	hostPort  string
	exactPort bool
}

// Options configures the read-only multi-workspace Hub server.
type Options struct {
	Addr             string
	HomeDir          string
	AllowNonLoopback bool
	ExpectedHosts    []string
	DiscoverFunc     func(ctx context.Context) (*discovery.Report, error)
	OnListen         func(boundAddr string)
}

// Server exposes the embedded multi-workspace Hub UI and read-only JSON aggregation API.
type Server struct {
	opts          Options
	addr          string
	homeDir       string
	authToken     string
	sessionKey    []byte
	isLoopback    bool
	expectedHosts []allowedHostRule
	handler       http.Handler
	ticketMu      sync.Mutex
	usedTickets   map[string]int64
}

// New constructs and validates a read-only multi-workspace Hub server.
func New(opts Options) (*Server, error) {
	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = DefaultAddr
	}
	isLoopback := isLoopbackAddr(addr)
	if !isLoopback && !opts.AllowNonLoopback {
		return nil, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("refusing non-loopback hub listen address %s without --allow-non-loopback", addr)).
			WithHint("bind to 127.0.0.1:8070 or pass --allow-non-loopback explicitly")
	}

	home, err := resolveHomeDir(opts.HomeDir)
	if err != nil {
		return nil, err
	}
	authToken, err := LoadOrCreateHubToken(home)
	if err != nil {
		return nil, err
	}
	if authToken == "" {
		return nil, errcode.ErrInternal.WithMsg("hub auth token must not be empty")
	}

	s := &Server{
		opts:          opts,
		addr:          addr,
		homeDir:       home,
		authToken:     authToken,
		sessionKey:    deriveSubKey(authToken, "hub-session"),
		isLoopback:    isLoopback,
		expectedHosts: compileExpectedHosts(addr, opts.ExpectedHosts),
		usedTickets:   make(map[string]int64),
	}
	s.handler = s.buildRouter()
	return s, nil
}

// AuthToken returns the active Bearer token for local CLI bootstrapping.
func (s *Server) AuthToken() string {
	return s.authToken
}

// Handler exposes the underlying HTTP handler for testing.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Serve binds s.addr and serves until ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed binding hub console listener on %s: %v", s.addr, err)).Wrap(err)
	}

	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logger.Info(ctx, "xtwin hub console listening",
		zap.String("addr", s.addr),
		zap.String("login_hint", "xtwin hub login-url"),
	)
	if s.opts.OnListen != nil {
		s.opts.OnListen(ln.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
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

	subFS, err := fs.Sub(staticFiles, "static")
	if err == nil {
		mux.Handle("/", http.FileServer(http.FS(subFS)))
	}

	mux.HandleFunc("GET "+routeHealthz, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(r.Context(), w, http.StatusOK, map[string]any{
			"status":        "ok",
			"auth_required": s.authToken != "",
		})
	})

	mux.HandleFunc("GET "+routeHubLogin, s.handleHubLogin)

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET "+routeHubList, s.handleHubWorkspaces)
	apiMux.HandleFunc("POST "+routeHubTicket, s.handleHubLoginTicket)
	mux.Handle("/api/", s.authMiddleware(apiMux))

	return s.securityHeadersMiddleware(s.requestIDMiddleware(s.hostGuardMiddleware(mux)))
}

func (s *Server) discover(ctx context.Context) (*discovery.Report, error) {
	if s.opts.DiscoverFunc != nil {
		return s.opts.DiscoverFunc(ctx)
	}
	return discovery.Discover(ctx, discovery.Options{
		HomeDir:    s.homeDir,
		ProbeWeb:   true,
		Deep:       true,
		WebTimeout: 450 * time.Millisecond,
	})
}

func (s *Server) handleHubWorkspaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep, err := s.discover(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"home_dir":        rep.HomeDir,
		"current_binary":  rep.CurrentBinary,
		"count":           rep.Count,
		"running_count":   rep.RunningCount,
		"healthy_count":   rep.HealthyCount,
		"attention_total": rep.AttentionTotal,
		"workspaces":      rep.Workspaces,
		"conflicts":       rep.Conflicts,
	})
}

func (s *Server) handleHubLoginTicket(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	alias := strings.TrimSpace(r.PathValue("alias"))
	if alias == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("workspace alias is required"))
		return
	}

	rep, err := s.discover(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}

	var target *discovery.WorkspaceInfo
	for i := range rep.Workspaces {
		ws := &rep.Workspaces[i]
		if strings.EqualFold(ws.Alias, alias) || strings.EqualFold(ws.Name, alias) {
			target = ws
			break
		}
	}
	if target == nil {
		writeFail(ctx, w, http.StatusNotFound, errcode.ErrConfigNotFound.WithMsg(fmt.Sprintf("workspace %q not found", alias)))
		return
	}
	if !target.Web.Enabled || strings.TrimSpace(target.Web.URL) == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("workspace %q does not have a loopback Web Console enabled", alias)))
		return
	}

	wsCfg, err := config.LoadIsolated(target.RuntimeDir, "")
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	st, err := store.Open(ctx, wsCfg.Workspace.DataDir, wsCfg.Workspace.TaskIDPrefix, wsCfg.Gate.Mode, wsCfg.Executor.Type)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	defer func() { _ = st.Close() }()

	var reqBody struct {
		Tab string `json:"tab"`
	}
	if r.Body != nil {
		rawBody, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		if strings.TrimSpace(string(rawBody)) != "" {
			_ = json.Unmarshal(rawBody, &reqBody)
		}
	}
	reqTab := reqBody.Tab
	if strings.TrimSpace(reqTab) == "" {
		reqTab = r.URL.Query().Get("tab")
	}
	targetTab := sanitizeConsoleTab(reqTab)

	rawTicket, expiresAt, err := st.CreateWebLoginTicket(ctx, defaultTicketTTL)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}

	loginURL := strings.TrimRight(target.Web.URL, "/") + "/console/login?ticket=" + url.QueryEscape(rawTicket)
	if targetTab != "" {
		loginURL += "&tab=" + url.QueryEscape(targetTab)
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"alias":       target.Alias,
		"login_url":   loginURL,
		"expires_at":  expiresAt,
		"ttl_seconds": int(defaultTicketTTL.Seconds()),
	})
}

func compileExpectedHosts(addr string, extra []string) []allowedHostRule {
	var rules []allowedHostRule
	add := func(raw string) {
		h, hp, ok := parseHostHeader(raw)
		if !ok {
			return
		}
		exactPort := strings.Contains(raw, ":") && hp != h
		rules = append(rules, allowedHostRule{
			host:      h,
			hostPort:  hp,
			exactPort: exactPort,
		})
	}
	add(addr)
	for _, e := range extra {
		add(e)
	}
	return rules
}

func writeJSON(ctx context.Context, w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = response.WriteOK(ctx, w, payload)
}

func writeFail(ctx context.Context, w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = response.WriteFail(ctx, w, err)
}

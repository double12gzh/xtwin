package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func setupTestServer(t *testing.T, addr, tokenEnv string) (*Server, *store.Store, *kernel.Engine, string) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginsDir, "README.md"), []byte("# Safe pack\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-web",
			TaskIDPrefix: "W",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   pluginsDir,
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {Description: "Helper", RoutePrefix: "/ask", RouteLabel: "Ask"},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Budget:   config.BudgetConfig{MonthlyLimitUSD: 25, WarnPercent: 80, HardStop: true},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	srv, err := New(Options{
		Addr:         addr,
		AuthTokenEnv: tokenEnv,
		Config:       cfg,
		Store:        st,
		Host:         host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatalf("web.New failed: %v", err)
	}
	return srv, st, eng, pluginsDir
}

func TestNonLoopbackRequiresAuthToken(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "x", DataDir: ws},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {}},
	}
	st, err := store.Open(context.Background(), ws, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := kernel.NewEngine(cfg, st, nil)

	_, err = New(Options{
		Addr:         "0.0.0.0:8080",
		AuthTokenEnv: "UNSET_TEST_WEB_TOKEN_XYZ",
		Config:       cfg,
		Store:        st,
		Engine:       eng,
	})
	if err == nil {
		t.Fatalf("expected non-loopback binding without auth token to fail")
	}
}

func TestWebConsoleStaticAuthAndAPIEndpoints(t *testing.T) {
	t.Setenv("TEST_XTWIN_WEB_TOKEN", "super-secret-web-token")
	srv, _, eng, pluginsDir := setupTestServer(t, "127.0.0.1:0", "TEST_XTWIN_WEB_TOKEN")
	h := srv.Handler()

	// 1. Static SPA HTML served cleanly with security headers.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "XTwin Console") {
		t.Fatalf("expected embedded index.html, got status=%d", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("missing expected security or request-id headers: %#v", rec.Header())
	}

	// 2. API requires Bearer token when configured.
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/overview", http.NoBody))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", recUnauth.Code)
	}

	authReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer super-secret-web-token")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// 3. Overview & Doctor.
	if rr := authReq(http.MethodGet, "/api/overview", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"test-web"`) {
		t.Fatalf("unexpected overview response: %d %s", rr.Code, rr.Body.String())
	}
	if rr := authReq(http.MethodGet, "/api/doctor", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"healthy"`) {
		t.Fatalf("unexpected doctor response: %d %s", rr.Code, rr.Body.String())
	}

	// 4. Chat endpoint executes full microkernel pipeline.
	rrChat := authReq(http.MethodPost, "/api/chat", map[string]any{"text": "hello console"})
	if rrChat.Code != http.StatusOK || !strings.Contains(rrChat.Body.String(), "hello console") {
		t.Fatalf("unexpected chat response: %d %s", rrChat.Code, rrChat.Body.String())
	}

	// 5. Gate toggle, executor switch & pause.
	rrGate := authReq(http.MethodPost, "/api/gate", map[string]any{"mode": "ALL_MANUAL", "paused": true, "executor_type": "echo"})
	if rrGate.Code != http.StatusOK || !strings.Contains(rrGate.Body.String(), `"ALL_MANUAL"`) {
		t.Fatalf("unexpected gate update response: %d %s", rrGate.Code, rrGate.Body.String())
	}
	if rrBadExec := authReq(http.MethodPost, "/api/gate", map[string]any{"executor_type": "nonexistent"}); rrBadExec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unregistered executor, got %d", rrBadExec.Code)
	}
	_ = authReq(http.MethodPost, "/api/gate", map[string]any{"paused": false})

	// 6. Approvals list & atomic decide.
	apr, err := eng.RequestApproval(context.Background(), "task_dispatch", "assistant", "Ship Web UI", kernel.ApprovalPayload{Prompt: "echo ok"}, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	if rr := authReq(http.MethodGet, "/api/approvals?status=pending", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), apr.ID) {
		t.Fatalf("expected approval in list: %d %s", rr.Code, rr.Body.String())
	}
	if rr := authReq(http.MethodPost, "/api/approvals/"+apr.ID+"/decide", map[string]any{"action": "approve"}); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"approved"`) {
		t.Fatalf("expected approval decision ok: %d %s", rr.Code, rr.Body.String())
	}

	// 7. Usage summary, Security scan & Audit list.
	if rr := authReq(http.MethodGet, "/api/usage", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"risk_level"`) {
		t.Fatalf("unexpected usage response: %d %s", rr.Code, rr.Body.String())
	}
	if rr := authReq(http.MethodPost, "/api/security/scan", map[string]any{"path": pluginsDir}); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"passed"`) {
		t.Fatalf("unexpected security scan response: %d %s", rr.Code, rr.Body.String())
	}
	if rr := authReq(http.MethodGet, "/api/audit?limit=10", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"items"`) {
		t.Fatalf("unexpected audit response: %d %s", rr.Code, rr.Body.String())
	}
}

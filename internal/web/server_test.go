package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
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
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "XTwin Console") {
		t.Fatalf("expected embedded index.html, got status=%d", rec.Code)
	}
	for _, needle := range []string{`data-kpi-action="agents"`, `data-kpi-action="approvals"`, `data-kpi-action="plugins"`, `data-kpi-action="usage"`, `id="inbox-kpi-detail"`} {
		if !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("expected embedded index.html to contain %q", needle)
		}
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("missing expected security or request-id headers: %#v", rec.Header())
	}

	// 2. API requires Bearer token when configured.
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/overview", http.NoBody))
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
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, rdr)
		req.Header.Set("Authorization", "Bearer super-secret-web-token")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// 3. Overview & Doctor.
	if rr := authReq(http.MethodGet, "/api/overview", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"test-web"`) || !strings.Contains(rr.Body.String(), `"plugins"`) || !strings.Contains(rr.Body.String(), `"mcp_servers"`) {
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
	if rr := authReq(http.MethodPost, "/api/security/scan", map[string]any{"path": "/etc"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for scan path outside the workspace, got %d %s", rr.Code, rr.Body.String())
	}
	escapeLink := filepath.Join(pluginsDir, "escape-etc")
	if symErr := os.Symlink("/etc", escapeLink); symErr != nil {
		t.Fatal(symErr)
	}
	if rr := authReq(http.MethodPost, "/api/security/scan", map[string]any{"path": escapeLink}); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for workspace symlink escaping to /etc, got %d %s", rr.Code, rr.Body.String())
	}
	_ = os.Remove(escapeLink)
	actRec := httptest.NewRecorder()
	srv.renderActConfirmHTML(actRec, http.StatusOK, "tok", store.Approval{
		ID:          "APR-CORRUPT",
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "assistant",
		Status:      store.ApprovalPending,
		PayloadJSON: "{corrupt",
	}, nil, "")
	if actRec.Code != http.StatusInternalServerError || strings.Contains(actRec.Body.String(), "<form") {
		t.Fatalf("expected 500 without confirmation form for corrupt payload, got %d body=%s", actRec.Code, actRec.Body.String())
	}
	if rr := authReq(http.MethodGet, "/api/audit?limit=10", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"items"`) {
		t.Fatalf("unexpected audit response: %d %s", rr.Code, rr.Body.String())
	}
}

func assertSecurityHeaders(t *testing.T, hdr http.Header, label string) {
	t.Helper()
	csp := hdr.Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("%s: unexpected CSP %q", label, csp)
	}
	if got := hdr.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("%s: expected X-Frame-Options=DENY, got %q", label, got)
	}
	if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("%s: expected X-Content-Type-Options=nosniff, got %q", label, got)
	}
	if got := hdr.Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("%s: expected Cache-Control containing no-store, got %q", label, got)
	}
	if got := hdr.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("%s: expected Referrer-Policy=no-referrer, got %q", label, got)
	}
}

func TestSecurityHeadersOnAllResponses(t *testing.T) {
	t.Setenv("TEST_SEC_HDR_TOKEN", "sec-hdr-secret")
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_SEC_HDR_TOKEN")
	h := srv.Handler()

	cases := []struct {
		name         string
		method       string
		host         string
		path         string
		bearer       bool
		allowedCodes []int
	}{
		{name: "static_root", method: http.MethodGet, host: "127.0.0.1:8080", path: "/", allowedCodes: []int{http.StatusOK}},
		{name: "static_index_redirect_301", method: http.MethodGet, host: "127.0.0.1:8080", path: "/index.html", allowedCodes: []int{http.StatusMovedPermanently}},
		{name: "static_nonexistent_js_404", method: http.MethodGet, host: "127.0.0.1:8080", path: "/nonexistent.js", allowedCodes: []int{http.StatusNotFound}},
		{name: "static_nonexistent_dir_404", method: http.MethodGet, host: "127.0.0.1:8080", path: "/nonexistent_dir/", allowedCodes: []int{http.StatusNotFound}},
		{name: "healthz", method: http.MethodGet, host: "localhost:8080", path: "/healthz", allowedCodes: []int{http.StatusOK}},
		{name: "login_unauth_401", method: http.MethodGet, host: "127.0.0.1:8080", path: "/console/login", allowedCodes: []int{http.StatusUnauthorized}},
		{name: "metrics_200", method: http.MethodGet, host: "127.0.0.1:8080", path: "/metrics", bearer: true, allowedCodes: []int{http.StatusOK}},
		{name: "metrics_post_404_or_405", method: http.MethodPost, host: "127.0.0.1:8080", path: "/metrics", bearer: true, allowedCodes: []int{http.StatusNotFound, http.StatusMethodNotAllowed}},
		{name: "v1_effects_401", method: http.MethodGet, host: "127.0.0.1:8080", path: "/api/v1/effects", allowedCodes: []int{http.StatusUnauthorized}},
		{name: "api_nonexistent_404", method: http.MethodGet, host: "127.0.0.1:8080", path: "/api/nonexistent", bearer: true, allowedCodes: []int{http.StatusNotFound}},
		{name: "host_blocked_403", method: http.MethodGet, host: "evil.example.com", path: "/healthz", allowedCodes: []int{http.StatusForbidden}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, http.NoBody)
			req.Host = tc.host
			if tc.bearer {
				req.Header.Set("Authorization", "Bearer sec-hdr-secret")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codeOK := false
			for _, c := range tc.allowedCodes {
				if rec.Code == c {
					codeOK = true
					break
				}
			}
			if !codeOK {
				t.Fatalf("expected status in %v, got %d (%s)", tc.allowedCodes, rec.Code, rec.Body.String())
			}
			assertSecurityHeaders(t, rec.Result().Header, tc.name)
		})
	}

	// Verify Write() without prior WriteHeader() restores deleted security headers.
	writeRec := httptest.NewRecorder()
	writeHandler := srv.securityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Del("Cache-Control")
		w.Header().Del("X-Frame-Options")
		_, _ = w.Write([]byte("ok"))
	}))
	writeHandler.ServeHTTP(writeRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", http.NoBody))
	assertSecurityHeaders(t, writeRec.Result().Header, "write_without_writeheader")

	// Verify ResponseController compatibility via Unwrap() through securityHeadersMiddleware.
	rec := httptest.NewRecorder()
	rcHandler := srv.securityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("expected ResponseController.Flush to succeed via Unwrap, got %v", err)
		}
	}))
	rcHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", http.NoBody))
	assertSecurityHeaders(t, rec.Result().Header, "response_controller_flush")
}

func TestHostGuardDNSRebindingAndExpectedHosts(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "UNSET_TOKEN")
	h := srv.Handler()

	for _, allowed := range []string{"127.0.0.1:8080", "localhost:8080", "localhost", "[::1]:8080", "[::1]"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", http.NoBody)
		req.Host = allowed
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected loopback Host %q allowed, got %d", allowed, rec.Code)
		}
	}
	for _, blocked := range []string{"evil.example.com", "evil.example.com:8080", "", "127.0.0.1:999999", "127.0.0.1/path"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", http.NoBody)
		req.Host = blocked
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected Host %q blocked with 403, got %d", blocked, rec.Code)
		}
	}

	// Now configure ExpectedHosts alongside loopback.
	srv.opts.Config.Web.ExpectedHosts = []string{"console.internal.test", "custom.internal:8443"}
	srv.expectedHosts = parseAllowedHostRules(srv.opts.Config.Web.ExpectedHosts)

	for _, allowed := range []string{"console.internal.test", "console.internal.test:9000", "custom.internal:8443", "127.0.0.1:8080"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", http.NoBody)
		req.Host = allowed
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected Host %q allowed with expected_hosts, got %d", allowed, rec.Code)
		}
	}
	for _, blocked := range []string{"custom.internal:9999", "custom.internal", "evil.example.com"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", http.NoBody)
		req.Host = blocked
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected Host %q blocked with 403, got %d", blocked, rec.Code)
		}
	}
}

func TestConsoleLoginTicketCookieCSRFAndBearerExempt(t *testing.T) {
	t.Setenv("TEST_COOKIE_TOKEN", "cookie-secret-token")
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_COOKIE_TOKEN")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx := context.Background()
	rawTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	loginURL := ts.URL + "/console/login?ticket=" + url.QueryEscape(rawTicket)
	loginResp, err := client.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound || loginResp.Header.Get("Location") != "/" {
		t.Fatalf("expected 302 Location='/', got status=%d loc=%q", loginResp.StatusCode, loginResp.Header.Get("Location"))
	}

	var sessionCk, csrfCk *http.Cookie
	for _, ck := range loginResp.Cookies() {
		switch ck.Name {
		case sessionCookieName:
			sessionCk = ck
		case csrfCookieName:
			csrfCk = ck
		}
	}
	if sessionCk == nil || !sessionCk.HttpOnly || sessionCk.SameSite != http.SameSiteStrictMode || sessionCk.Secure {
		t.Fatalf("unexpected session cookie attributes: %#v", sessionCk)
	}
	if csrfCk == nil || csrfCk.HttpOnly || csrfCk.SameSite != http.SameSiteStrictMode || csrfCk.Value == "" {
		t.Fatalf("unexpected csrf cookie attributes: %#v", csrfCk)
	}

	// Replaying the single-use ticket must be rejected (401).
	replayResp, err := client.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed ticket, got %d", replayResp.StatusCode)
	}

	// Expired ticket must be rejected (401).
	expTicket, _, err := st.CreateWebLoginTicket(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Wait just past 1s RFC3339 boundary so expires_at <= now.
	time.Sleep(1100 * time.Millisecond)
	expResp, err := client.Get(ts.URL + "/console/login?ticket=" + url.QueryEscape(expTicket))
	if err != nil {
		t.Fatal(err)
	}
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on expired ticket, got %d", expResp.StatusCode)
	}

	// Cookie-authenticated GET /api/overview succeeds.
	ovResp, err := client.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	_ = ovResp.Body.Close()
	if ovResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on cookie GET /api/overview, got %d", ovResp.StatusCode)
	}

	// Cookie POST with matching Origin + X-XTwin-CSRF succeeds.
	doPost := func(hdrs map[string]string) int {
		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+"/api/gate", strings.NewReader(`{"mode":"AUTO"}`))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := doPost(map[string]string{"Origin": ts.URL, csrfHeaderName: csrfCk.Value}); code != http.StatusOK {
		t.Fatalf("expected 200 for cookie POST with Origin + CSRF, got %d", code)
	}
	if code := doPost(map[string]string{"Referer": ts.URL + "/index.html", csrfHeaderName: csrfCk.Value}); code != http.StatusOK {
		t.Fatalf("expected 200 for cookie POST with Referer + CSRF, got %d", code)
	}
	if code := doPost(map[string]string{"Origin": ts.URL}); code != http.StatusForbidden {
		t.Fatalf("expected 403 when X-XTwin-CSRF missing, got %d", code)
	}
	if code := doPost(map[string]string{"Origin": ts.URL, csrfHeaderName: "wrong-csrf"}); code != http.StatusForbidden {
		t.Fatalf("expected 403 when X-XTwin-CSRF mismatches, got %d", code)
	}
	if code := doPost(map[string]string{"Origin": "https://evil.example.com", csrfHeaderName: csrfCk.Value}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Origin, got %d", code)
	}
	if code := doPost(map[string]string{csrfHeaderName: csrfCk.Value}); code != http.StatusForbidden {
		t.Fatalf("expected 403 when both Origin and Referer missing under cookie auth, got %d", code)
	}

	// Bearer POST without CSRF or cookies remains exempt.
	bearerReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/gate", strings.NewReader(`{"mode":"AUTO"}`))
	bearerReq.Header.Set("Content-Type", "application/json")
	bearerReq.Header.Set("Authorization", "Bearer cookie-secret-token")
	bearerResp, err := (&http.Client{}).Do(bearerReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = bearerResp.Body.Close()
	if bearerResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for Bearer POST without CSRF, got %d", bearerResp.StatusCode)
	}

	// Verify X-Forwarded-Proto: https sets Secure=true on issued cookies.
	httpsTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	httpsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/console/login?ticket="+url.QueryEscape(httpsTicket), http.NoBody)
	httpsReq.Header.Set("X-Forwarded-Proto", "https")
	httpsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(httpsRec, httpsReq)
	if httpsRec.Code != http.StatusFound {
		t.Fatalf("expected 302 on HTTPS forwarded login, got %d", httpsRec.Code)
	}
	var httpsSessionCk, httpsCSRFCk *http.Cookie
	for _, ck := range httpsRec.Result().Cookies() {
		switch ck.Name {
		case sessionCookieName:
			httpsSessionCk = ck
		case csrfCookieName:
			httpsCSRFCk = ck
		}
	}
	if httpsSessionCk == nil || !httpsSessionCk.Secure || !httpsSessionCk.HttpOnly || httpsSessionCk.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected Secure=true HttpOnly SameSite=Strict on %s cookie when X-Forwarded-Proto=https, got %#v", sessionCookieName, httpsSessionCk)
	}
	if httpsCSRFCk == nil || !httpsCSRFCk.Secure || httpsCSRFCk.HttpOnly || httpsCSRFCk.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected Secure=true !HttpOnly SameSite=Strict on %s cookie when X-Forwarded-Proto=https, got %#v", csrfCookieName, httpsCSRFCk)
	}
}

func TestUnauthenticatedLoopbackCrossOriginAndCookieCSRF(t *testing.T) {
	srv0, st, eng, _ := setupTestServer(t, "127.0.0.1:0", "UNSET_LOOPBACK_TOKEN")
	cfgUnauth := *srv0.opts.Config
	cfgUnauth.Web.AllowUnauthenticatedLoopback = true
	srv, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "UNSET_LOOPBACK_TOKEN",
		Config:       &cfgUnauth,
		Store:        st,
		Host:         srv0.opts.Host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatalf("web.New AllowUnauthenticatedLoopback failed: %v", err)
	}
	h := srv.Handler()

	// Cross-origin Origin on POST must be blocked even when authToken == "".
	crossReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/gate", strings.NewReader(`{"mode":"AUTO"}`))
	crossReq.Header.Set("Content-Type", "application/json")
	crossReq.Header.Set("Origin", "https://evil.example.com")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST without token, got %d", crossRec.Code)
	}

	// If a session cookie is present when authToken == "", CSRF is still enforced.
	rawTicket, _, err := st.CreateWebLoginTicket(context.Background(), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	loginReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/console/login?ticket="+url.QueryEscape(rawTicket), http.NoBody)
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("expected 302 login, got %d", loginRec.Code)
	}
	var sessionVal string
	for _, ck := range loginRec.Result().Cookies() {
		if ck.Name == sessionCookieName {
			sessionVal = ck.Value
		}
	}
	noCSRFReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/gate", strings.NewReader(`{"mode":"AUTO"}`))
	noCSRFReq.Header.Set("Origin", "http://127.0.0.1:8080")
	noCSRFReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionVal})
	noCSRFRec := httptest.NewRecorder()
	h.ServeHTTP(noCSRFRec, noCSRFReq)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when xtwin_session cookie present without CSRF header, got %d", noCSRFRec.Code)
	}
}

func TestMetricsZeroPIIAndOutboxLifecycle(t *testing.T) {
	t.Setenv("TEST_METRICS_TOKEN", "metrics-secret-token")
	srv, st, eng, _ := setupTestServer(t, "127.0.0.1:0", "TEST_METRICS_TOKEN")
	h := srv.Handler()
	ctx := context.Background()

	const secretMsg = "SUPER_SECRET_PII_MESSAGE_999"
	const secretActor = "secret-user-pii-888"
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		Channel: "cli",
		ActorID: secretActor,
		Kind:    "message",
		Text:    secretMsg,
	}); err != nil {
		t.Fatal(err)
	}

	eff, _, err := st.ReserveEffect(ctx, "channel.send", "metrics-k1", `{"text":"`+secretMsg+`"}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, `timeout`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueDeferredEvent(ctx, "cli", "metrics-def-1", `{"text":"`+secretMsg+`"}`, "outage", time.Hour, 50); err != nil {
		t.Fatal(err)
	}

	// Also exercise admission_drops and observe_shadow counters via Engine.
	cfgAdm := *srv.opts.Config
	cfgAdm.Admission.Enabled = true
	cfgAdm.Agents = map[string]config.AgentConfig{
		"assistant": {Description: "Helper", RoutePrefix: "/ask", AdmissionMode: config.AdmissionModeObserve},
	}
	engAdm := kernel.NewEngine(&cfgAdm, st, srv.opts.Host)
	if _, err := engAdm.HandleEvent(ctx, sdk.Event{Channel: "feishu", ActorID: "u-ack", Kind: "message", Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engAdm.HandleEvent(ctx, sdk.Event{Channel: "feishu", ActorID: "u-obs", Kind: "message", Text: "normal question"}); err != nil {
		t.Fatal(err)
	}
	snapAdm := engAdm.MetricsSnapshot()
	if snapAdm.AdmissionDropsByReason["pure_ack"] != 1 || snapAdm.ObserveShadowTotal != 1 {
		t.Fatalf("unexpected kernel admission/observe metrics: %+v", snapAdm)
	}

	// Unauthenticated /metrics rejected.
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/metrics", http.NoBody))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /metrics, got %d", unauthRec.Code)
	}

	fetchMetrics := func() string {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/metrics", http.NoBody)
		req.Header.Set("Authorization", "Bearer metrics-secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from /metrics, got %d (%s)", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
			t.Fatalf("expected text/plain Content-Type, got %q", ct)
		}
		return rec.Body.String()
	}

	bodyPre := fetchMetrics()
	for _, needle := range []string{
		"xtwin_web_requests_total",
		`xtwin_events_total{channel="cli",status="ok"} 1`,
		"xtwin_admission_drops_total",
		"xtwin_admission_observe_shadow_total",
		"xtwin_outbox_unknown_effects 1",
		"xtwin_outbox_unknown_oldest_age_seconds",
		"xtwin_deferred_events_pending 1",
		"xtwin_kb_notes_total 0",
	} {
		if !strings.Contains(bodyPre, needle) {
			t.Fatalf("expected %q in /metrics output:\n%s", needle, bodyPre)
		}
	}
	for _, forbidden := range []string{secretMsg, secretActor, "metrics-secret-token", eff.ID} {
		if strings.Contains(bodyPre, forbidden) {
			t.Fatalf("forbidden PII/secret %q leaked into /metrics:\n%s", forbidden, bodyPre)
		}
	}

	// Reconciling the unknown effect drops all outbox+unknown gauges to 0.
	if _, err := st.ReconcileEffect(ctx, eff.ID, store.EffectStatusSucceeded, "verified", "op-1"); err != nil {
		t.Fatal(err)
	}
	bodyPost := fetchMetrics()
	for _, zeroLine := range []string{
		`xtwin_outbox_effects{status="unknown"} 0`,
		"xtwin_outbox_unknown_effects 0",
		"xtwin_outbox_unknown_oldest_age_seconds 0.000",
	} {
		if !strings.Contains(bodyPost, zeroLine) {
			t.Fatalf("expected %q after reconcile in /metrics:\n%s", zeroLine, bodyPost)
		}
	}
}

func TestV1EffectsAndDeferredEndpoints(t *testing.T) {
	t.Setenv("TEST_V1_TOKEN", "v1-secret-token")
	srv, st, eng, _ := setupTestServer(t, "127.0.0.1:0", "TEST_V1_TOKEN")
	h := srv.Handler()
	ctx := context.Background()

	eff, _, err := st.ReserveEffect(ctx, "channel.send", "v1-eff-1", `{"msg":"hello"}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, `timeout`); err != nil {
		t.Fatal(err)
	}
	evJSON, _ := json.Marshal(sdk.Event{ID: "v1-def-ev", Channel: "cli", ActorID: "u1", Kind: "message", Text: "replay me"})
	def, _, err := st.EnqueueDeferredEvent(ctx, "cli", "v1-def-1", string(evJSON), "503", time.Hour, 50)
	if err != nil {
		t.Fatal(err)
	}

	doAuth := func(method, path string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer v1-secret-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// GET /api/v1/effects
	if rec := doAuth(http.MethodGet, "/api/v1/effects?status=uncertain", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), eff.ID) {
		t.Fatalf("GET /api/v1/effects failed: %d %s", rec.Code, rec.Body.String())
	}

	// POST /api/v1/effects/{id}/reconcile validation + 404 + 200 + 409
	if rec := doAuth(http.MethodPost, "/api/v1/effects/"+eff.ID+"/reconcile", `{"to":"succeeded","evidence":""}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty evidence, got %d", rec.Code)
	}
	if rec := doAuth(http.MethodPost, "/api/v1/effects/"+eff.ID+"/reconcile", `{"to":"bogus","evidence":"ok"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid 'to', got %d", rec.Code)
	}
	if rec := doAuth(http.MethodPost, "/api/v1/effects/EFF-missing/reconcile", `{"to":"succeeded","evidence":"ok"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing effect, got %d", rec.Code)
	}
	if rec := doAuth(http.MethodPost, "/api/v1/effects/"+eff.ID+"/reconcile", `{"to":"succeeded","evidence":"confirmed delivered"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"`+PrincipalWebToken+`"`) {
		t.Fatalf("expected 200 reconcile with principal %s, got %d %s", PrincipalWebToken, rec.Code, rec.Body.String())
	}
	if rec := doAuth(http.MethodPost, "/api/v1/effects/"+eff.ID+"/reconcile", `{"to":"dropped","evidence":"duplicate"}`); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on terminal effect reconcile, got %d (%s)", rec.Code, rec.Body.String())
	}
	audits, err := st.ListAudits(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundAudit := false
	for _, a := range audits {
		if a.Action == "effect.reconcile" && a.Target == eff.ID {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected effect.reconcile audit entry for %s, got %+v", eff.ID, audits)
	}

	// GET /api/v1/deferred & POST /api/v1/deferred/replay (fallback when Scheduler == nil)
	if rec := doAuth(http.MethodGet, "/api/v1/deferred", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), def.ID) {
		t.Fatalf("GET /api/v1/deferred failed: %d %s", rec.Code, rec.Body.String())
	}
	recReplay := doAuth(http.MethodPost, "/api/v1/deferred/replay", `{}`)
	var replayResp struct {
		OK       bool `json:"ok"`
		DryRun   bool `json:"dry_run"`
		Checked  int  `json:"checked"`
		Replayed int  `json:"replayed"`
	}
	if recReplay.Code != http.StatusOK || json.Unmarshal(recReplay.Body.Bytes(), &replayResp) != nil || !replayResp.OK || replayResp.Replayed != 1 {
		t.Fatalf("POST /api/v1/deferred/replay fallback failed: %d %s", recReplay.Code, recReplay.Body.String())
	}

	// Also verify Scheduler != nil path works identically.
	runner := scheduler.NewRunner(st, nil, nil, time.Minute)
	runner.Register(scheduler.NewDeferredReplayerJob(srv.opts.Config, st, srv.opts.Host, func(runCtx context.Context, ev sdk.Event) error {
		_, hErr := eng.HandleEvent(runCtx, ev)
		return hErr
	}))
	srv.opts.Scheduler = runner
	recDry := doAuth(http.MethodPost, "/api/v1/deferred/replay", `{"dry_run":true}`)
	var dryResp struct {
		OK     bool `json:"ok"`
		DryRun bool `json:"dry_run"`
	}
	if recDry.Code != http.StatusOK || json.Unmarshal(recDry.Body.Bytes(), &dryResp) != nil || !dryResp.OK || !dryResp.DryRun {
		t.Fatalf("POST /api/v1/deferred/replay with Scheduler failed: %d %s", recDry.Code, recDry.Body.String())
	}
}

func TestV1KBEndpointsDisabledReturnsConfigInvalid(t *testing.T) {
	t.Setenv("TEST_KB_DISABLED_TOKEN", "kb-disabled-token")
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_KB_DISABLED_TOKEN")
	h := srv.Handler()

	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/api/v1/kb/search", body: `{"query":"hello"}`},
		{method: http.MethodPost, path: "/api/v1/kb/sync", body: `{}`},
		{method: http.MethodGet, path: "/api/v1/kb/lint", body: ""},
		{method: http.MethodGet, path: "/api/v1/kb/drafts", body: ""},
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(ep.method, "http://127.0.0.1"+ep.path, strings.NewReader(ep.body))
		req.Header.Set("Authorization", "Bearer kb-disabled-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s when KB disabled: expected 400, got %d (%s)", ep.method, ep.path, rec.Code, rec.Body.String())
		}
		var errResp struct {
			OK       bool   `json:"ok"`
			Code     int    `json:"code"`
			Category string `json:"category"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("%s %s invalid JSON: %v", ep.method, ep.path, err)
		}
		if errResp.OK || errResp.Code != errcode.ErrConfigInvalid.Code || errResp.Category != "config_invalid" {
			t.Fatalf("%s %s unexpected disabled error payload: %+v", ep.method, ep.path, errResp)
		}
	}
}

func TestV1KBEndpointsAuthCSRFAndWorkflow(t *testing.T) {
	t.Setenv("TEST_KB_WEB_TOKEN", "kb-secret-token")
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_KB_WEB_TOKEN")
	ctx := context.Background()

	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	pubNote := "---\ntitle: Web KB Runbook\nstatus: published\ncuration_tier: published\ntags: [ops, web]\n---\n\nContains WebKBMarker and [[broken-web-link]].\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "web-kb.md"), []byte(pubNote), 0o600); err != nil {
		t.Fatal(err)
	}
	draftNote := "---\ntitle: Draft Note\nstatus: draft\ncuration_tier: raw_candidate\ntags: [draft]\n---\n\nContains ZebraStagingPhrase.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "00-Drafts", "draft-kb.md"), []byte(draftNote), 0o600); err != nil {
		t.Fatal(err)
	}

	srv.opts.Config.Knowledge = config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{
			{
				ID:       "default",
				Mode:     config.VaultModeLocal,
				RootPath: vaultDir,
			},
		},
	}

	draft, err := st.InsertKBDraft(ctx, store.KBDraft{
		VaultID:       "default",
		DraftRelPath:  "00-Drafts/draft-kb.md",
		TargetRelPath: "01-Notes/draft-kb.md",
		Status:        store.KBDraftStatusPendingReview,
		CreatedBy:     "assistant",
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated requests must fail with 401.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/kb/search", `{"query":"WebKBMarker"}`},
		{http.MethodPost, "/api/v1/kb/sync", `{}`},
		{http.MethodGet, "/api/v1/kb/lint", ""},
		{http.MethodGet, "/api/v1/kb/drafts", ""},
	} {
		req, reqErr := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, doErr := (&http.Client{}).Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s: expected 401, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. Cookie session login and CSRF enforcement on POST /api/v1/kb/{sync,search}.
	rawTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	cookieClient := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	loginResp, err := cookieClient.Get(ts.URL + "/console/login?ticket=" + url.QueryEscape(rawTicket))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from /console/login, got %d", loginResp.StatusCode)
	}
	var csrfToken string
	for _, ck := range loginResp.Cookies() {
		if ck.Name == csrfCookieName {
			csrfToken = ck.Value
		}
	}
	if csrfToken == "" {
		t.Fatalf("missing %s cookie after login", csrfCookieName)
	}

	postCookie := func(path, body string, withCSRF bool) (int, []byte) {
		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		if withCSRF {
			req.Header.Set(csrfHeaderName, csrfToken)
		}
		resp, doErr := cookieClient.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes()
	}

	if code, _ := postCookie("/api/v1/kb/sync", "", false); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cookie POST /api/v1/kb/sync without CSRF, got %d", code)
	}
	if code, _ := postCookie("/api/v1/kb/search", `{"query":"WebKBMarker"}`, false); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cookie POST /api/v1/kb/search without CSRF, got %d", code)
	}

	// Cookie POST /api/v1/kb/sync with empty body + valid CSRF succeeds.
	syncCode, syncRaw := postCookie("/api/v1/kb/sync", "", true)
	if syncCode != http.StatusOK {
		t.Fatalf("cookie POST /api/v1/kb/sync failed: %d %s", syncCode, string(syncRaw))
	}
	var syncResp struct {
		OK         bool                  `json:"ok"`
		VaultID    string                `json:"vault_id"`
		VaultCount int                   `json:"vault_count"`
		Scanned    int                   `json:"scanned"`
		Indexed    int                   `json:"indexed"`
		Vaults     []knowledge.SyncStats `json:"vaults"`
	}
	if err := json.Unmarshal(syncRaw, &syncResp); err != nil || !syncResp.OK || syncResp.VaultCount != 1 || syncResp.VaultID != "default" || syncResp.Indexed != 2 {
		t.Fatalf("unexpected sync response: %s (err=%v)", string(syncRaw), err)
	}

	// Cookie POST /api/v1/kb/search with valid CSRF finds published note.
	searchCode, searchRaw := postCookie("/api/v1/kb/search", `{"query":"WebKBMarker","top_k":5}`, true)
	if searchCode != http.StatusOK {
		t.Fatalf("cookie POST /api/v1/kb/search failed: %d %s", searchCode, string(searchRaw))
	}
	var searchResp struct {
		OK      bool                  `json:"ok"`
		Query   string                `json:"query"`
		VaultID string                `json:"vault_id"`
		Total   int                   `json:"total"`
		Hits    []knowledge.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal(searchRaw, &searchResp); err != nil || !searchResp.OK || searchResp.Total != 1 || searchResp.Hits[0].RelPath != "01-Notes/web-kb.md" {
		t.Fatalf("unexpected search response: %s (err=%v)", string(searchRaw), err)
	}

	// 3. Bearer endpoints validation, lint, drafts, and zero-PII metrics.
	doBearer := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer kb-secret-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	if rec := doBearer(http.MethodPost, "/api/v1/kb/search", `{"query":"   "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on blank query, got %d", rec.Code)
	}
	if rec := doBearer(http.MethodPost, "/api/v1/kb/search", `{"query":"WebKBMarker","vault_id":"missing"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown vault_id, got %d", rec.Code)
	}

	// Zero-hit query still returns non-nil empty hits slice.
	recZero := doBearer(http.MethodPost, "/api/v1/kb/search", `{"query":"ZeroHitMissingToken"}`)
	if recZero.Code != http.StatusOK || !strings.Contains(recZero.Body.String(), `"hits": []`) {
		t.Fatalf("expected non-nil empty hits array for zero-hit query: %d %s", recZero.Code, recZero.Body.String())
	}

	// Draft exclusion vs inclusion.
	recNoDraft := doBearer(http.MethodPost, "/api/v1/kb/search", `{"query":"ZebraStagingPhrase","include_drafts":false}`)
	var noDraftResp struct {
		OK    bool                  `json:"ok"`
		Total int                   `json:"total"`
		Hits  []knowledge.SearchHit `json:"hits"`
	}
	if recNoDraft.Code != http.StatusOK || json.Unmarshal(recNoDraft.Body.Bytes(), &noDraftResp) != nil || noDraftResp.Total != 0 || noDraftResp.Hits == nil {
		t.Fatalf("expected 0 hits with non-nil empty slice when include_drafts=false: %d %s", recNoDraft.Code, recNoDraft.Body.String())
	}

	recWithDraft := doBearer(http.MethodPost, "/api/v1/kb/search", `{"query":"ZebraStagingPhrase","include_drafts":true}`)
	var withDraftResp struct {
		OK    bool                  `json:"ok"`
		Total int                   `json:"total"`
		Hits  []knowledge.SearchHit `json:"hits"`
	}
	if recWithDraft.Code != http.StatusOK || json.Unmarshal(recWithDraft.Body.Bytes(), &withDraftResp) != nil || withDraftResp.Total != 1 || withDraftResp.Hits[0].DraftBanner == "" {
		t.Fatalf("expected draft hit with banner when include_drafts=true: %d %s", recWithDraft.Code, recWithDraft.Body.String())
	}

	// Rebuild sync via Bearer.
	recRebuild := doBearer(http.MethodPost, "/api/v1/kb/sync", `{"vault_id":"default","rebuild":true}`)
	if recRebuild.Code != http.StatusOK || !strings.Contains(recRebuild.Body.String(), `"rebuild": true`) || !strings.Contains(recRebuild.Body.String(), `"indexed": 2`) {
		t.Fatalf("unexpected rebuild sync response: %d %s", recRebuild.Code, recRebuild.Body.String())
	}

	// GET /api/v1/kb/lint + stale_days validation.
	if rec := doBearer(http.MethodGet, "/api/v1/kb/lint?stale_days=0", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for stale_days=0, got %d", rec.Code)
	}
	recLint := doBearer(http.MethodGet, "/api/v1/kb/lint?vault=default&stale_days=30", "")
	var lintResp struct {
		OK         bool                  `json:"ok"`
		VaultID    string                `json:"vault_id"`
		VaultCount int                   `json:"vault_count"`
		Scanned    int                   `json:"scanned"`
		IssueCount int                   `json:"issue_count"`
		StaleDays  int                   `json:"stale_days"`
		Issues     []knowledge.LintIssue `json:"issues"`
	}
	if recLint.Code != http.StatusOK || json.Unmarshal(recLint.Body.Bytes(), &lintResp) != nil || !lintResp.OK || lintResp.IssueCount != 1 || lintResp.StaleDays != 30 {
		t.Fatalf("unexpected lint response: %d %s", recLint.Code, recLint.Body.String())
	}
	if !strings.Contains(recLint.Body.String(), "broken-web-link") {
		t.Fatalf("expected broken-web-link in lint response: %s", recLint.Body.String())
	}

	// GET /api/v1/kb/drafts + vault filter validation.
	if rec := doBearer(http.MethodGet, "/api/v1/kb/drafts?vault=missing", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown vault on drafts, got %d", rec.Code)
	}
	recDrafts := doBearer(http.MethodGet, "/api/v1/kb/drafts?vault_id=default&status=pending_review&limit=10", "")
	var draftsResp struct {
		OK    bool            `json:"ok"`
		Count int             `json:"count"`
		Items []store.KBDraft `json:"items"`
	}
	if recDrafts.Code != http.StatusOK || json.Unmarshal(recDrafts.Body.Bytes(), &draftsResp) != nil || !draftsResp.OK || draftsResp.Count != 1 || draftsResp.Items[0].ID != draft.ID {
		t.Fatalf("unexpected drafts response: %d %s", recDrafts.Code, recDrafts.Body.String())
	}

	// GET /api/v1/kb/notes validation, filtering, and pagination.
	if rec := doBearer(http.MethodGet, "/api/v1/kb/notes?vault=missing", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown vault on notes, got %d", rec.Code)
	}
	recNotesAll := doBearer(http.MethodGet, "/api/v1/kb/notes?vault_id=default&limit=10", "")
	var notesResp struct {
		OK      bool         `json:"ok"`
		Count   int          `json:"count"`
		Total   int          `json:"total"`
		HasMore bool         `json:"has_more"`
		Items   []kbNoteView `json:"items"`
	}
	if recNotesAll.Code != http.StatusOK || json.Unmarshal(recNotesAll.Body.Bytes(), &notesResp) != nil || !notesResp.OK || notesResp.Total < 2 || notesResp.Count < 2 {
		t.Fatalf("unexpected notes response: %d %s", recNotesAll.Code, recNotesAll.Body.String())
	}
	recNotesPage := doBearer(http.MethodGet, "/api/v1/kb/notes?vault_id=default&limit=1&offset=1", "")
	var notesPageResp struct {
		OK      bool         `json:"ok"`
		Count   int          `json:"count"`
		Total   int          `json:"total"`
		HasMore bool         `json:"has_more"`
		Items   []kbNoteView `json:"items"`
	}
	if recNotesPage.Code != http.StatusOK || json.Unmarshal(recNotesPage.Body.Bytes(), &notesPageResp) != nil || notesPageResp.Count != 1 || notesPageResp.Items[0].ID != notesResp.Items[1].ID {
		t.Fatalf("unexpected paginated notes response: %d %s", recNotesPage.Code, recNotesPage.Body.String())
	}
	recNotesSearch := doBearer(http.MethodGet, "/api/v1/kb/notes?q=WebKBMarker", "")
	var notesSearchResp struct {
		OK    bool         `json:"ok"`
		Total int          `json:"total"`
		Items []kbNoteView `json:"items"`
	}
	if recNotesSearch.Code != http.StatusOK || json.Unmarshal(recNotesSearch.Body.Bytes(), &notesSearchResp) != nil || notesSearchResp.Total == 0 {
		t.Fatalf("expected q=WebKBMarker notes hit, got %d %s", recNotesSearch.Code, recNotesSearch.Body.String())
	}

	// Metrics classify new KB routes with zero PII.
	recMetrics := doBearer(http.MethodGet, "/metrics", "")
	if recMetrics.Code != http.StatusOK {
		t.Fatalf("GET /metrics failed: %d", recMetrics.Code)
	}
	metricsBody := recMetrics.Body.String()
	for _, want := range []string{
		`route="/api/v1/kb/sync"`,
		`route="/api/v1/kb/search"`,
		`route="/api/v1/kb/lint"`,
		`route="/api/v1/kb/drafts"`,
		"xtwin_kb_notes_total 2",
		"xtwin_kb_search_queries_total",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("expected %q in /metrics output:\n%s", want, metricsBody)
		}
	}
	for _, forbidden := range []string{"WebKBMarker", "ZebraStagingPhrase", "web-kb.md", "kb-secret-token"} {
		if strings.Contains(metricsBody, forbidden) {
			t.Fatalf("forbidden PII/secret %q leaked into /metrics:\n%s", forbidden, metricsBody)
		}
	}
}

func TestWebKBModeBGitConcurrentSyncLintAndJobRun(t *testing.T) {
	t.Setenv("TEST_WEB_KB_GIT_TOKEN", "kb-git-secret")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Stdin = nil
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	gitRoot := t.TempDir()
	bareDir := filepath.Join(gitRoot, "origin.git")
	seedDir := filepath.Join(gitRoot, "seed")
	runGit("", "init", "--bare", "--initial-branch=main", bareDir)
	runGit("", "clone", bareDir, seedDir)

	writeSeedNote := func(rel, content, msg string) {
		t.Helper()
		dst := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(seedDir, "add", "-A")
		runGit(seedDir, "-c", "commit.gpgsign=false", "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "commit", "-m", msg)
		runGit(seedDir, "push", "origin", "HEAD:refs/heads/main")
	}
	writeSeedNote("01-Notes/handbook.md", "---\ntitle: Team Handbook\nstatus: published\n---\nInitialModeBMarker.\n", "seed handbook")

	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_WEB_KB_GIT_TOKEN")
	srv.opts.Config.Knowledge = config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{{
			ID:               "team",
			Mode:             config.VaultModeGit,
			GitRemoteURL:     "file://" + bareDir,
			GitDefaultBranch: "main",
			GitWriteStrategy: config.GitWritePRBranch,
		}},
	}
	runner := scheduler.NewRunner(st, nil, nil, time.Hour)
	runner.Register(scheduler.NewKBVaultSyncJob(srv.opts.Config, st))
	srv.opts.Scheduler = runner

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	callEndpoint := func(method, path, body string) (int, []byte, error) {
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer kb-git-secret")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes(), nil
	}

	type workerResult struct {
		op   string
		code int
		body []byte
		err  error
	}

	runConcurrent := func(specs []struct {
		op     string
		method string
		path   string
		body   string
	}) []workerResult {
		results := make([]workerResult, len(specs))
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i, sp := range specs {
			wg.Add(1)
			go func(idx int, method, path, body, op string) {
				defer wg.Done()
				<-gate
				code, raw, err := callEndpoint(method, path, body)
				results[idx] = workerResult{op: op, code: code, body: raw, err: err}
			}(i, sp.method, sp.path, sp.body, sp.op)
		}
		close(gate)
		wg.Wait()
		return results
	}

	// 1. Cold start burst: concurrent sync, lint, job run, and doctor must all succeed without git lock 500s.
	coldSpecs := []struct {
		op     string
		method string
		path   string
		body   string
	}{
		{"sync-1", http.MethodPost, "/api/v1/kb/sync", `{}`},
		{"sync-2", http.MethodPost, "/api/v1/kb/sync", `{}`},
		{"lint-1", http.MethodGet, "/api/v1/kb/lint", ""},
		{"job-1", http.MethodPost, "/api/jobs/kb_vault_sync/run", `{}`},
		{"doctor-1", http.MethodGet, "/api/doctor", ""},
		{"sync-3", http.MethodPost, "/api/v1/kb/sync", `{}`},
	}
	for _, r := range runConcurrent(coldSpecs) {
		if r.err != nil || r.code != http.StatusOK {
			t.Fatalf("cold %s failed: code=%d err=%v body=%s", r.op, r.code, r.err, string(r.body))
		}
	}

	// 2. Warm clone + new remote commit: concurrent sync + lint + job run must produce zero 500s and consistent lint scans.
	writeSeedNote("01-Notes/update.md", "---\ntitle: Update Note\nstatus: published\n---\nWarmModeBUpdateMarker.\n", "upstream update")

	warmSpecs := []struct {
		op     string
		method string
		path   string
		body   string
	}{
		{"sync-1", http.MethodPost, "/api/v1/kb/sync", `{}`},
		{"sync-2", http.MethodPost, "/api/v1/kb/sync", `{}`},
		{"lint-1", http.MethodGet, "/api/v1/kb/lint", ""},
		{"lint-2", http.MethodGet, "/api/v1/kb/lint", ""},
		{"job-1", http.MethodPost, "/api/jobs/kb_vault_sync/run", `{}`},
		{"sync-3", http.MethodPost, "/api/v1/kb/sync", `{}`},
		{"lint-3", http.MethodGet, "/api/v1/kb/lint", ""},
		{"sync-4", http.MethodPost, "/api/v1/kb/sync", `{}`},
	}
	for _, r := range runConcurrent(warmSpecs) {
		if r.err != nil || r.code != http.StatusOK {
			t.Fatalf("warm %s failed: code=%d err=%v body=%s", r.op, r.code, r.err, string(r.body))
		}
		if strings.HasPrefix(r.op, "lint-") {
			var lintBody struct {
				OK      bool `json:"ok"`
				Scanned int  `json:"scanned"`
				Summary struct {
					ReadErrors int `json:"read_errors"`
				} `json:"summary"`
			}
			if uErr := json.Unmarshal(r.body, &lintBody); uErr != nil || !lintBody.OK || lintBody.Summary.ReadErrors != 0 || (lintBody.Scanned != 1 && lintBody.Scanned != 2) {
				t.Fatalf("inconsistent %s response: %s (err=%v)", r.op, string(r.body), uErr)
			}
		}
	}

	// Final search must find the newly pushed upstream note.
	searchCode, searchRaw, searchErr := callEndpoint(http.MethodPost, "/api/v1/kb/search", `{"query":"WarmModeBUpdateMarker"}`)
	if searchErr != nil || searchCode != http.StatusOK || !strings.Contains(string(searchRaw), "01-Notes/update.md") {
		t.Fatalf("expected WarmModeBUpdateMarker searchable after concurrent syncs, code=%d err=%v body=%s", searchCode, searchErr, string(searchRaw))
	}
}

func readEmbeddedStaticGraph(t *testing.T, h http.Handler, entryPath string) string {
	t.Helper()
	jsImportRe := regexp.MustCompile(`(?m)\bfrom\s+["'](\.[^"']+)["']`)
	cssImportRe := regexp.MustCompile(`@import\s+url\(["']?(\.[^"')]+)["']?\)`)

	seen := make(map[string]struct{})
	var out strings.Builder
	var visit func(p string)
	visit = func(p string) {
		norm := path.Clean("/" + strings.TrimPrefix(p, "/"))
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+norm, http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: status=%d", norm, rec.Code)
		}
		body := rec.Body.String()
		out.WriteString("\n/* " + norm + " */\n")
		out.WriteString(body)

		dir := path.Dir(norm)
		if strings.HasSuffix(norm, ".js") {
			for _, m := range jsImportRe.FindAllStringSubmatch(body, -1) {
				visit(path.Join(dir, m[1]))
			}
		} else if strings.HasSuffix(norm, ".css") {
			for _, m := range cssImportRe.FindAllStringSubmatch(body, -1) {
				visit(path.Join(dir, m[1]))
			}
		}
	}
	visit(entryPath)
	return out.String()
}

func TestEmbeddedConsoleIncludesReliabilityAndKnowledgeTabs(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "")
	h := srv.Handler()

	reqHTML := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET / failed: status=%d", recHTML.Code)
	}
	html := recHTML.Body.String()
	for _, want := range []string{`data-tab="reliability"`, `id="tab-reliability"`, `data-tab="knowledge"`, `id="tab-knowledge"`, `id="reconcile-modal"`, `class="main-body"`, `id="chat-editor-host"`, `type="module"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(html), "onclick=") {
		t.Fatalf("index.html must not contain inline onclick handlers under strict CSP")
	}

	css := readEmbeddedStaticGraph(t, h, "/style.css")
	for _, want := range []string{".shell", ".split-layout", ".md-preview", ".xce-editor"} {
		if !strings.Contains(css, want) {
			t.Fatalf("modular style.css graph missing %q", want)
		}
	}

	js := readEmbeddedStaticGraph(t, h, "/app.js")
	for _, want := range []string{"/api/v1/effects", "/api/v1/deferred/replay", "/api/v1/kb/search", "/api/v1/kb/sync", "/api/v1/kb/lint", "/api/v1/kb/drafts", "/api/v1/kb/notes", "XTwinUI", "EditorPool", "mountCodeEditor", "mountMarkdownPreview", "buildApprovalActionSpecs"} {
		if !strings.Contains(js, want) {
			t.Fatalf("modular app.js graph missing endpoint/component wiring %q", want)
		}
	}
}

type stubControlPlaneEngine struct {
	shadowRecorded bool
	lastEvent      sdk.Event
}

func (s *stubControlPlaneEngine) HandleEvent(_ context.Context, ev sdk.Event) (kernel.HandleResult, error) {
	s.lastEvent = ev
	return kernel.HandleResult{RequestID: ev.RequestID, Status: "ok", Reply: "stub-ok"}, nil
}

func (s *stubControlPlaneEngine) HandleAction(_ context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error) {
	return sdk.ActionOutcome{ApprovalID: act.ApprovalID, Status: store.ApprovalApproved}, nil
}

func (s *stubControlPlaneEngine) RequestApproval(_ context.Context, _, _, _ string, _ kernel.ApprovalPayload, _, _ string) (store.Approval, error) {
	return store.Approval{}, nil
}

func (s *stubControlPlaneEngine) MintActionConfirmURL(apr store.Approval) string {
	return "https://example.invalid/act/" + apr.ID
}

func (s *stubControlPlaneEngine) Router() *intake.Router {
	return nil
}

func (s *stubControlPlaneEngine) MetricsSnapshot() kernel.EngineMetricsSnapshot {
	return kernel.EngineMetricsSnapshot{ObserveShadowTotal: 3}
}

func (s *stubControlPlaneEngine) RecordObserveShadow() {
	s.shadowRecorded = true
}

func TestNewAcceptsStubControlPlaneEngineAndRejectsTypedNil(t *testing.T) {
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "stub-engine-test", DataDir: ws},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {}},
	}
	st, err := store.Open(context.Background(), ws, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var typedNilEngine *kernel.Engine
	for _, tc := range []struct {
		name   string
		engine kernel.ControlPlaneEngine
	}{
		{name: "untyped_nil", engine: nil},
		{name: "typed_nil_engine_ptr", engine: typedNilEngine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, newErr := New(Options{
				Addr:   "127.0.0.1:0",
				Config: cfg,
				Store:  st,
				Engine: tc.engine,
			})
			if !errors.Is(newErr, errcode.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid for %s, got %v", tc.name, newErr)
			}
		})
	}

	stub := &stubControlPlaneEngine{}
	srv, err := New(Options{
		Addr:   "127.0.0.1:0",
		Config: cfg,
		Store:  st,
		Engine: stub,
	})
	if err != nil {
		t.Fatalf("expected New to accept stubControlPlaneEngine, got %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/metrics", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+srv.authToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "xtwin_admission_observe_shadow_total 3") {
		t.Fatalf("expected metrics endpoint to read from stubControlPlaneEngine, status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAuditPaginationAndFiltering(t *testing.T) {
	t.Setenv("XTWIN_TEST_AUDIT_TOKEN", "audit-page-secret")
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_AUDIT_TOKEN")
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		stStatus := "ok"
		if i%2 == 0 {
			stStatus = "error"
		}
		if err := st.RecordAudit(ctx, store.AuditEntry{
			RequestID: fmt.Sprintf("req-page-%d", i),
			Actor:     "alice",
			Action:    "audit.test",
			Target:    fmt.Sprintf("item-%d", i),
			Status:    stStatus,
			Summary:   fmt.Sprintf("summary keyword-%d", i),
		}); err != nil {
			t.Fatalf("RecordAudit failed: %v", err)
		}
	}

	doAuth := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, http.NoBody)
		req.Header.Set("Authorization", "Bearer audit-page-secret")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	recPage1 := doAuth("/api/audit?actor=alice&action=audit.test&limit=2&offset=0")
	var page1 struct {
		OK      bool               `json:"ok"`
		Count   int                `json:"count"`
		Total   int                `json:"total"`
		Offset  int                `json:"offset"`
		HasMore bool               `json:"has_more"`
		Items   []store.AuditEntry `json:"items"`
	}
	if recPage1.Code != http.StatusOK || json.Unmarshal(recPage1.Body.Bytes(), &page1) != nil || !page1.OK {
		t.Fatalf("page1 failed: %d %s", recPage1.Code, recPage1.Body.String())
	}
	if page1.Count != 2 || page1.Total != 5 || !page1.HasMore || page1.Offset != 0 {
		t.Fatalf("unexpected page1 metadata: %+v", page1)
	}

	recPage2 := doAuth("/api/audit?actor=alice&action=audit.test&limit=2&offset=4")
	var page2 struct {
		OK      bool               `json:"ok"`
		Count   int                `json:"count"`
		Total   int                `json:"total"`
		Offset  int                `json:"offset"`
		HasMore bool               `json:"has_more"`
		Items   []store.AuditEntry `json:"items"`
	}
	if recPage2.Code != http.StatusOK || json.Unmarshal(recPage2.Body.Bytes(), &page2) != nil || page2.Count != 1 || page2.HasMore || page2.Total != 5 {
		t.Fatalf("unexpected page2 metadata: %+v", page2)
	}

	recErr := doAuth("/api/audit?actor=alice&status=error&q=keyword-4")
	var errResp struct {
		OK    bool               `json:"ok"`
		Total int                `json:"total"`
		Items []store.AuditEntry `json:"items"`
	}
	if recErr.Code != http.StatusOK || json.Unmarshal(recErr.Body.Bytes(), &errResp) != nil || errResp.Total != 1 || len(errResp.Items) != 1 || errResp.Items[0].Target != "item-4" {
		t.Fatalf("unexpected status+q filtered audit response: %d %s", recErr.Code, recErr.Body.String())
	}
}

func TestWebStaticAuthModalGuidesLoginCommands(t *testing.T) {
	t.Setenv("TEST_STATIC_AUTH_TOKEN", "static-auth-secret")
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_STATIC_AUTH_TOKEN")
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", http.NoBody)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, needle := range []string{
		`id="token-cmd-login"`,
		`id="token-cmd-reveal"`,
		`id="token-copy-login"`,
		`id="token-copy-reveal"`,
		`id="chat-resize-handle"`,
		`autocomplete="off"`,
		`xtwin web login-url`,
		`xtwin web token --reveal`,
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("expected static index.html to contain %q", needle)
		}
	}

	reqState := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/js/state.js", http.NoBody)
	reqState.Host = "127.0.0.1:8080"
	recState := httptest.NewRecorder()
	h.ServeHTTP(recState, reqState)
	if recState.Code != http.StatusOK || !strings.Contains(recState.Body.String(), "export const DEFAULT_PAGE_SIZE = 10;") {
		t.Fatalf("expected /js/state.js to default pagination to 10, status=%d body=%s", recState.Code, recState.Body.String())
	}

	reqComp := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/css/components.css", http.NoBody)
	reqComp.Host = "127.0.0.1:8080"
	recComp := httptest.NewRecorder()
	h.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusOK || !strings.Contains(recComp.Body.String(), "white-space: nowrap;") {
		t.Fatalf("expected /css/components.css to keep pills single-line, status=%d", recComp.Code)
	}

	reqI18n := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/js/i18n.js", http.NoBody)
	reqI18n.Host = "127.0.0.1:8080"
	recI18n := httptest.NewRecorder()
	h.ServeHTTP(recI18n, reqI18n)
	if recI18n.Code != http.StatusOK || !strings.Contains(recI18n.Body.String(), "err_network") {
		t.Fatalf("expected /js/i18n.js to define friendly err_network message, status=%d", recI18n.Code)
	}
}

func TestConsoleLoginTabRedirectAllowlist(t *testing.T) {
	t.Setenv("TEST_TAB_REDIRECT_TOKEN", "tab-redirect-secret")
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_TAB_REDIRECT_TOKEN")
	ctx := context.Background()

	validTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatalf("CreateWebLoginTicket valid: %v", err)
	}
	reqValid := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/console/login?ticket="+url.QueryEscape(validTicket)+"&tab=approvals", http.NoBody)
	reqValid.Host = "127.0.0.1:8080"
	recValid := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recValid, reqValid)
	if recValid.Code != http.StatusFound || recValid.Header().Get("Location") != "/#approvals" {
		t.Fatalf("expected 302 Location=/#approvals, got status=%d location=%q", recValid.Code, recValid.Header().Get("Location"))
	}

	evilTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatalf("CreateWebLoginTicket evil: %v", err)
	}
	reqEvil := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/console/login?ticket="+url.QueryEscape(evilTicket)+"&tab=//evil.example", http.NoBody)
	reqEvil.Host = "127.0.0.1:8080"
	recEvil := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recEvil, reqEvil)
	if recEvil.Code != http.StatusFound || recEvil.Header().Get("Location") != "/" {
		t.Fatalf("expected unsafe tab to fall back to Location=/, got status=%d location=%q", recEvil.Code, recEvil.Header().Get("Location"))
	}
}

func TestHostGuardNonLoopbackHealthzPrivateIPProbes(t *testing.T) {
	t.Setenv("TEST_NONLOOPBACK_PROBE_TOKEN", "probe-secret-token")
	srv, _, _, _ := setupTestServer(t, "0.0.0.0:0", "TEST_NONLOOPBACK_PROBE_TOKEN")
	srv.expectedHosts = parseAllowedHostRules([]string{"xtwin.example.com"})
	h := srv.Handler()

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, probeHost := range []string{"10.244.1.5:8080", "172.17.0.2:8080", "192.168.1.20:8080", "100.64.0.10:8080", "100.127.255.254:8080", "[fd00::1]:8080", "127.0.0.1:8080"} {
			req := httptest.NewRequest(method, "http://127.0.0.1/healthz", http.NoBody)
			req.Host = probeHost
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected %s /healthz Host %q allowed, got %d (%s)", method, probeHost, rec.Code, rec.Body.String())
			}
		}
	}

	for _, blockedHealthHost := range []string{"evil.example.com", "8.8.8.8:8080", "100.63.255.255:8080", "100.128.0.1:8080", ""} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", http.NoBody)
		req.Host = blockedHealthHost
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected /healthz Host %q blocked with 403, got %d", blockedHealthHost, rec.Code)
		}
	}

	for _, restrictedPath := range []string{"/", "/api/overview"} {
		for _, privateHost := range []string{"10.244.1.5:8080", "100.64.0.10:8080"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+restrictedPath, http.NoBody)
			req.Host = privateHost
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected private/CGNAT IP Host %q on %s blocked with 403, got %d", privateHost, restrictedPath, rec.Code)
			}
		}
	}

	reqPublic := httptest.NewRequest(http.MethodGet, "http://xtwin.example.com/", http.NoBody)
	reqPublic.Host = "xtwin.example.com"
	recPublic := httptest.NewRecorder()
	h.ServeHTTP(recPublic, reqPublic)
	if recPublic.Code != http.StatusOK {
		t.Fatalf("expected configured public Host allowed on /, got %d", recPublic.Code)
	}
}

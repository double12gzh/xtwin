package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/scheduler"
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
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", http.NoBody))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "XTwin Console") {
		t.Fatalf("expected embedded index.html, got status=%d", rec.Code)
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
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "UNSET_LOOPBACK_TOKEN")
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
	if rec := doAuth(http.MethodPost, "/api/v1/effects/"+eff.ID+"/reconcile", `{"to":"succeeded","evidence":"confirmed delivered"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"owner-1"`) {
		t.Fatalf("expected 200 reconcile with default actor owner-1, got %d %s", rec.Code, rec.Body.String())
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

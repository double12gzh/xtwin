package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/store"
)

func TestHubRejectsNonLoopbackUnlessExplicit(t *testing.T) {
	home := t.TempDir()
	if _, err := New(Options{Addr: "0.0.0.0:8070", HomeDir: home}); err == nil {
		t.Fatal("expected error binding non-loopback hub addr without AllowNonLoopback")
	}
	srv, err := New(Options{Addr: "0.0.0.0:8070", HomeDir: home, AllowNonLoopback: true})
	if err != nil {
		t.Fatalf("expected explicit AllowNonLoopback to succeed, got %v", err)
	}
	if srv.AuthToken() == "" {
		t.Fatal("expected persisted hub token")
	}
}

func TestHubAuthTicketCSRFHostGuardAndWorkspaceLoginMinting(t *testing.T) {
	home := t.TempDir()
	wsDir := filepath.Join(home, ".xtwin", "xtwin-workspace-alpha")
	dataDir := filepath.Join(wsDir, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: \"1\"\npreset: solo\nworkspace:\n  name: alpha\n  service_label: io.xtwin.alpha\n  data_dir: ./data\n  log_dir: ./logs\nexecutor:\n  type: echo\nroles:\n  default: assistant\nagents:\n  assistant:\n    route_prefix: /ask\nweb:\n  enabled: true\n  addr: 127.0.0.1:8090\n"
	if err := os.WriteFile(filepath.Join(wsDir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), dataDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	t.Setenv(EnvHubToken, "hub-test-bearer-secret")
	srv, err := New(Options{
		Addr:    "127.0.0.1:8070",
		HomeDir: home,
		DiscoverFunc: func(_ context.Context) (*discovery.Report, error) {
			return &discovery.Report{
				Count:        1,
				RunningCount: 1,
				HealthyCount: 1,
				Workspaces: []discovery.WorkspaceInfo{
					{
						Alias:        "alpha",
						Name:         "alpha",
						ServiceLabel: "io.xtwin.alpha",
						Preset:       "solo",
						RuntimeDir:   wsDir,
						Executor:     "echo",
						GateMode:     "AUTO",
						OverallState: "healthy",
						Service:      discovery.ServiceInfo{Installed: true, Running: true, PID: 1234},
						Web:          discovery.WebInfo{Enabled: true, Addr: "127.0.0.1:8090", URL: "http://127.0.0.1:8090", HealthzOK: true},
					},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. /healthz unauthenticated OK.
	respHZ, err := http.Get(ts.URL + "/healthz")
	if err != nil || respHZ.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got resp=%v err=%v", respHZ, err)
	}
	_ = respHZ.Body.Close()

	// 2. Host guard blocks untrusted Host headers.
	reqBadHost, _ := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	reqBadHost.Host = "evil.example.com"
	respBadHost, err := ts.Client().Do(reqBadHost)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadHost.Body.Close()
	if respBadHost.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted Host header, got %d", respBadHost.StatusCode)
	}

	// 3. Unauthenticated API request returns 401.
	respUnauth, err := http.Get(ts.URL + routeHubList)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth /api/v1/hub/workspaces, got %d", respUnauth.StatusCode)
	}

	// 4. Single-use HMAC login ticket -> session + CSRF cookies; replay fails.
	ticket, _, err := MintLoginTicket(srv.AuthToken(), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	respLogin, err := client.Get(ts.URL + "/hub/login?ticket=" + ticket)
	if err != nil {
		t.Fatal(err)
	}
	_ = respLogin.Body.Close()
	if respLogin.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 redirect after hub login, got %d", respLogin.StatusCode)
	}

	respReplay, err := http.Get(ts.URL + "/hub/login?ticket=" + ticket)
	if err != nil {
		t.Fatal(err)
	}
	_ = respReplay.Body.Close()
	if respReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed ticket, got %d", respReplay.StatusCode)
	}

	// 5. Cookie session reads /api/v1/hub/workspaces cleanly.
	respList, err := client.Get(ts.URL + routeHubList)
	if err != nil {
		t.Fatal(err)
	}
	var listObj struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
	}
	_ = json.NewDecoder(respList.Body).Decode(&listObj)
	_ = respList.Body.Close()
	if respList.StatusCode != http.StatusOK || !listObj.OK || listObj.Count != 1 {
		t.Fatalf("expected 200 ok count=1, got status=%d body=%+v", respList.StatusCode, listObj)
	}

	// 6. POST without CSRF header fails with 403; POST with Origin + CSRF mints a peer login_url.
	reqNoCSRF, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/hub/workspaces/alpha/login-ticket", strings.NewReader("{}"))
	reqNoCSRF.Header.Set("Origin", ts.URL)
	respNoCSRF, err := client.Do(reqNoCSRF)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoCSRF.Body.Close()
	if respNoCSRF.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on POST without CSRF, got %d", respNoCSRF.StatusCode)
	}

	var csrfVal string
	for _, c := range jar.Cookies(reqNoCSRF.URL) {
		if c.Name == csrfCookieName {
			csrfVal = c.Value
			break
		}
	}
	if csrfVal == "" {
		t.Fatal("missing CSRF cookie after login")
	}

	reqMint, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/hub/workspaces/alpha/login-ticket", strings.NewReader(`{"tab":"knowledge"}`))
	reqMint.Header.Set("Origin", ts.URL)
	reqMint.Header.Set(csrfHeaderName, csrfVal)
	respMint, err := client.Do(reqMint)
	if err != nil {
		t.Fatal(err)
	}
	var mintObj struct {
		OK       bool   `json:"ok"`
		Alias    string `json:"alias"`
		LoginURL string `json:"login_url"`
	}
	_ = json.NewDecoder(respMint.Body).Decode(&mintObj)
	_ = respMint.Body.Close()
	if respMint.StatusCode != http.StatusOK || !mintObj.OK || !strings.HasPrefix(mintObj.LoginURL, "http://127.0.0.1:8090/console/login?ticket=") || !strings.HasSuffix(mintObj.LoginURL, "&tab=knowledge") {
		t.Fatalf("unexpected mint response: status=%d body=%+v", respMint.StatusCode, mintObj)
	}

	reqBadTab, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/hub/workspaces/alpha/login-ticket", strings.NewReader(`{"tab":"../evil"}`))
	reqBadTab.Header.Set("Origin", ts.URL)
	reqBadTab.Header.Set(csrfHeaderName, csrfVal)
	respBadTab, err := client.Do(reqBadTab)
	if err != nil {
		t.Fatal(err)
	}
	var badTabObj struct {
		OK       bool   `json:"ok"`
		LoginURL string `json:"login_url"`
	}
	_ = json.NewDecoder(respBadTab.Body).Decode(&badTabObj)
	_ = respBadTab.Body.Close()
	if respBadTab.StatusCode != http.StatusOK || !badTabObj.OK || strings.Contains(badTabObj.LoginURL, "tab=") {
		t.Fatalf("expected invalid tab to be omitted from login_url, got status=%d body=%+v", respBadTab.StatusCode, badTabObj)
	}
}

func TestHubStaticAuthModalGuidesLoginCommands(t *testing.T) {
	home := t.TempDir()
	srv, err := New(Options{Addr: "127.0.0.1:8070", HomeDir: home})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8070/", http.NoBody)
	req.Host = "127.0.0.1:8070"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, needle := range []string{
		`id="token-cmd-login"`,
		`id="token-cmd-reveal"`,
		`id="token-copy-login"`,
		`id="token-copy-reveal"`,
		`data-filter="attention"`,
		`autocomplete="off"`,
		`xtwin hub login-url`,
		`xtwin hub token --reveal`,
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("expected hub index.html to contain %q", needle)
		}
	}

	reqJS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8070/hub.js", http.NoBody)
	reqJS.Host = "127.0.0.1:8070"
	recJS := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recJS, reqJS)
	if recJS.Code != http.StatusOK || !strings.Contains(recJS.Body.String(), "err_network") {
		t.Fatalf("expected hub.js to define friendly err_network message, status=%d", recJS.Code)
	}
}

func TestHubServeInvokesOnListenWithBoundAddress(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listenCh := make(chan string, 1)
	srv, err := New(Options{
		Addr:    "127.0.0.1:0",
		HomeDir: home,
		OnListen: func(boundAddr string) {
			listenCh <- boundAddr
		},
	})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	select {
	case bound := <-listenCh:
		if !strings.HasPrefix(bound, "127.0.0.1:") || strings.HasSuffix(bound, ":0") {
			t.Fatalf("expected concrete ephemeral loopback addr, got %q", bound)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnListen callback")
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("Serve returned unexpected error: %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Serve shutdown")
	}
}

package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestRuntimeReloadEndpointAuthCSRFAndSnapshotConcurrency(t *testing.T) {
	t.Setenv("TEST_WEB_RELOAD_TOKEN", "reload-secret-token")

	ctx := context.Background()
	ws := t.TempDir()
	cfgV1 := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "web-reload-test",
			TaskIDPrefix: "WR",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {Description: "Helper v1", RoutePrefix: "/ask"},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Web: config.WebConfig{
			Enabled:      true,
			AuthTokenEnv: "TEST_WEB_RELOAD_TOKEN",
		},
	}

	st, err := store.Open(ctx, cfgV1.Workspace.DataDir, cfgV1.Workspace.TaskIDPrefix, cfgV1.Gate.Mode, cfgV1.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	hostV1, err := pluginhost.Load(cfgV1, sdk.NewRegistry(), builtin.DefaultExecutors(cfgV1)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfgV1, st, hostV1)

	var (
		srv         *Server
		reloadMode  atomic.Int32
		reloadCalls atomic.Int32
	)
	cfgV2 := *cfgV1
	cfgV2.Agents = map[string]config.AgentConfig{
		"assistant": {Description: "Helper v1", RoutePrefix: "/ask"},
		"ops":       {Description: "Ops v2", RoutePrefix: "/ops"},
	}

	srv, err = New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "TEST_WEB_RELOAD_TOKEN",
		Config:       cfgV1,
		Store:        st,
		Host:         hostV1,
		Engine:       eng,
		OnReload: func(rCtx context.Context) (RuntimeReloadResult, error) {
			reloadCalls.Add(1)
			switch reloadMode.Load() {
			case 1:
				return RuntimeReloadResult{}, errcode.ErrSecurityHighRisk.WithMsg("tampered plugin rejected")
			case 2:
				return RuntimeReloadResult{}, errcode.ErrConfigInvalid.WithMsg("invalid config.yaml")
			case 3:
				return RuntimeReloadResult{}, errcode.ErrPluginInvalid.WithMsg("invalid plugin manifest")
			default:
				actor := ReloadActorFromContext(rCtx)
				if actor == "" {
					t.Errorf("expected reload actor in context")
				}
				if _, rErr := eng.ReloadRuntime(rCtx, &cfgV2, hostV1, nil, nil, "web_reload"); rErr != nil {
					return RuntimeReloadResult{}, rErr
				}
				srv.UpdateRuntimeSnapshot(&cfgV2, hostV1)
				return RuntimeReloadResult{
					Workspace:   cfgV2.Workspace.Name,
					ReloadedAt:  time.Now().UTC().Format(time.RFC3339),
					PluginCount: len(hostV1.List()),
					AgentCount:  len(cfgV2.Agents),
				}, nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated POST /api/v1/runtime/reload -> 401.
	unauthResp, err := http.Post(ts.URL+routeV1RuntimeReload, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated POST %s, got %d", routeV1RuntimeReload, unauthResp.StatusCode)
	}

	// 2. Cookie session enforces Origin + X-XTwin-CSRF.
	ticket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	loginResp, err := client.Get(ts.URL + "/console/login?ticket=" + ticket)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()

	var csrfVal string
	for _, ck := range loginResp.Cookies() {
		if ck.Name == csrfCookieName {
			csrfVal = ck.Value
		}
	}
	if csrfVal == "" {
		t.Fatal("missing CSRF cookie")
	}

	noCSRFReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeReload, strings.NewReader(`{}`))
	noCSRFReq.Header.Set("Origin", ts.URL)
	noCSRFResp, err := client.Do(noCSRFReq)
	if err != nil {
		t.Fatal(err)
	}
	noCSRFResp.Body.Close()
	if noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF header, got %d", noCSRFResp.StatusCode)
	}

	badOriginReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeReload, strings.NewReader(`{}`))
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginReq.Header.Set(csrfHeaderName, csrfVal)
	badOriginResp, err := client.Do(badOriginReq)
	if err != nil {
		t.Fatal(err)
	}
	badOriginResp.Body.Close()
	if badOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", badOriginResp.StatusCode)
	}

	// 3. Error mapping verification: ErrSecurityHighRisk -> 409, ErrConfigInvalid -> 400, ErrPluginInvalid -> 422.
	for _, tc := range []struct {
		mode int32
		want int
	}{
		{1, http.StatusConflict},
		{2, http.StatusBadRequest},
		{3, http.StatusUnprocessableEntity},
	} {
		reloadMode.Store(tc.mode)
		errReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeReload, strings.NewReader(`{}`))
		errReq.Header.Set("Origin", ts.URL)
		errReq.Header.Set(csrfHeaderName, csrfVal)
		errResp, reqErr := client.Do(errReq)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		errResp.Body.Close()
		if errResp.StatusCode != tc.want {
			t.Fatalf("mode %d: expected HTTP %d, got %d", tc.mode, tc.want, errResp.StatusCode)
		}
	}

	// 4. Valid cookie + CSRF POST -> 200 OK & overview reflects reloaded agents.
	reloadMode.Store(0)
	okReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeReload, strings.NewReader(`{}`))
	okReq.Header.Set("Origin", ts.URL)
	okReq.Header.Set(csrfHeaderName, csrfVal)
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	defer okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on valid reload POST, got %d", okResp.StatusCode)
	}
	var payload struct {
		Status string              `json:"status"`
		Reload RuntimeReloadResult `json:"reload"`
	}
	if err := json.NewDecoder(okResp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != "reloaded" || payload.Reload.AgentCount != 2 {
		t.Fatalf("unexpected reload response: %+v", payload)
	}

	// 5. Concurrent Bearer reload + overview + dry-run under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				ovReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/overview", nil)
				ovReq.Header.Set("Authorization", "Bearer reload-secret-token")
				ovResp, oErr := http.DefaultClient.Do(ovReq)
				if oErr != nil {
					t.Errorf("overview failed: %v", oErr)
					return
				}
				ovResp.Body.Close()

				relReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeReload, strings.NewReader(`{}`))
				relReq.Header.Set("Authorization", "Bearer reload-secret-token")
				relResp, rErr := http.DefaultClient.Do(relReq)
				if rErr != nil {
					t.Errorf("bearer reload failed: %v", rErr)
					return
				}
				relResp.Body.Close()
				if relResp.StatusCode != http.StatusOK {
					t.Errorf("expected 200 on bearer reload, got %d", relResp.StatusCode)
					return
				}
			}
		}()
	}
	wg.Wait()
	if reloadCalls.Load() < 40 {
		t.Fatalf("expected >= 40 reload calls, got %d", reloadCalls.Load())
	}
}

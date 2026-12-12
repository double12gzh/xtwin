package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestRuntimeDrainEndpointsAuthCSRFOverviewAndWebhookDefer(t *testing.T) {
	t.Setenv("TEST_WEB_DRAIN_TOKEN", "drain-secret-token")
	t.Setenv("TEST_WH_DRAIN_SECRET", "wh-secret-drain")

	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "web-drain-test",
			TaskIDPrefix: "WD",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   filepath.Join(ws, "plugins"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {Description: "Helper", RoutePrefix: "/ask"},
		},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Serve:    config.ServeConfig{DrainTimeout: "15s"},
		Web: config.WebConfig{
			Enabled:      true,
			AuthTokenEnv: "TEST_WEB_DRAIN_TOKEN",
			Webhooks: map[string]config.WebhookSourceConfig{
				"github": {SecretEnv: "TEST_WH_DRAIN_SECRET", TargetAgent: "assistant", AdmissionMode: config.AdmissionModeAuto},
			},
		},
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	workStarted := make(chan struct{})
	releaseWork := make(chan struct{})
	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:        eng.Router(),
		DeferredStore: st,
		WorkWorkers:   1,
		WorkQueueSize: 4,
		EventTimeout:  5 * time.Second,
		Handler: func(_ context.Context, _ sdk.ServeableChannel, _ sdk.Event) error {
			close(workStarted)
			<-releaseWork
			return nil
		},
	})
	defer func() {
		select {
		case <-releaseWork:
		default:
			close(releaseWork)
		}
		_ = disp.Drain(context.Background())
	}()

	if err := disp.Submit(ctx, nil, sdk.Event{
		ID:       "inflight-web-1",
		Channel:  "telegram",
		ThreadID: "chat-1",
		Kind:     "message",
		Text:     "working task",
	}); err != nil {
		t.Fatal(err)
	}
	<-workStarted

	var (
		mu       sync.Mutex
		triggers []DrainTriggerRequest
	)
	srv, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "TEST_WEB_DRAIN_TOKEN",
		Config:       cfg,
		Store:        st,
		Host:         host,
		Engine:       eng,
		Dispatcher:   disp,
		OnDrainTrigger: func(req DrainTriggerRequest) {
			mu.Lock()
			triggers = append(triggers, req)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthenticated requests must be rejected with 401.
	unauthGet, err := http.Get(ts.URL + routeV1RuntimeDrain)
	if err != nil {
		t.Fatal(err)
	}
	unauthGet.Body.Close()
	if unauthGet.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth GET %s, got %d", routeV1RuntimeDrain, unauthGet.StatusCode)
	}
	unauthPost, err := http.Post(ts.URL+routeV1RuntimeDrain, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthPost.Body.Close()
	if unauthPost.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth POST %s, got %d", routeV1RuntimeDrain, unauthPost.StatusCode)
	}

	// 2. Cookie session login enforces CSRF and Same-Origin on POST /api/v1/runtime/drain.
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
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 login redirect, got %d", loginResp.StatusCode)
	}

	var csrfVal string
	for _, ck := range loginResp.Cookies() {
		if ck.Name == csrfCookieName {
			csrfVal = ck.Value
		}
	}
	if csrfVal == "" {
		t.Fatal("missing CSRF cookie")
	}

	// Missing CSRF header -> 403.
	noCSRFReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeDrain, strings.NewReader(`{}`))
	noCSRFReq.Header.Set("Origin", ts.URL)
	noCSRFResp, err := client.Do(noCSRFReq)
	if err != nil {
		t.Fatal(err)
	}
	noCSRFResp.Body.Close()
	if noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cookie POST without CSRF, got %d", noCSRFResp.StatusCode)
	}

	// Invalid drain_timeout -> 400.
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeDrain, strings.NewReader(`{"drain_timeout":"0s"}`))
	badReq.Header.Set("Origin", ts.URL)
	badReq.Header.Set(csrfHeaderName, csrfVal)
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-positive drain_timeout, got %d", badResp.StatusCode)
	}

	// Valid cookie POST with Origin + X-XTwin-CSRF -> 200 OK & enters maintenance drain.
	drainReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeDrain, strings.NewReader(`{"reason":"upgrade v2","drain_timeout":"12s"}`))
	drainReq.Header.Set("Origin", ts.URL)
	drainReq.Header.Set(csrfHeaderName, csrfVal)
	drainResp, err := client.Do(drainReq)
	if err != nil {
		t.Fatal(err)
	}
	defer drainResp.Body.Close()
	if drainResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid cookie POST %s, got %d", routeV1RuntimeDrain, drainResp.StatusCode)
	}
	var postPayload struct {
		Status string             `json:"status"`
		Drain  execrt.DrainStatus `json:"drain"`
	}
	if err := json.NewDecoder(drainResp.Body).Decode(&postPayload); err != nil {
		t.Fatal(err)
	}
	if postPayload.Status != "draining" || !postPayload.Drain.Draining || postPayload.Drain.InFlight != 1 || postPayload.Drain.Reason != "upgrade v2" {
		t.Fatalf("unexpected drain trigger response: %+v", postPayload)
	}

	mu.Lock()
	if len(triggers) != 1 || triggers[0].DrainTimeout != 12*time.Second || !triggers[0].ExitOnComplete {
		mu.Unlock()
		t.Fatalf("unexpected OnDrainTrigger calls: %+v", triggers)
	}
	mu.Unlock()

	// 3. GET /api/v1/runtime/drain and GET /api/overview expose drain status.
	getDrainResp, err := client.Get(ts.URL + routeV1RuntimeDrain)
	if err != nil {
		t.Fatal(err)
	}
	defer getDrainResp.Body.Close()
	if getDrainResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET %s, got %d", routeV1RuntimeDrain, getDrainResp.StatusCode)
	}
	var getPayload struct {
		DispatcherAttached     bool               `json:"dispatcher_attached"`
		Drain                  execrt.DrainStatus `json:"drain"`
		ConfiguredDrainTimeout string             `json:"configured_drain_timeout"`
	}
	if err := json.NewDecoder(getDrainResp.Body).Decode(&getPayload); err != nil {
		t.Fatal(err)
	}
	if !getPayload.DispatcherAttached || !getPayload.Drain.Draining || getPayload.Drain.InFlight != 1 || getPayload.ConfiguredDrainTimeout != "15s" {
		t.Fatalf("unexpected GET runtime drain payload: %+v", getPayload)
	}

	ovResp, err := client.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	defer ovResp.Body.Close()
	var ovPayload struct {
		Drain execrt.DrainStatus `json:"drain"`
	}
	if err := json.NewDecoder(ovResp.Body).Decode(&ovPayload); err != nil {
		t.Fatal(err)
	}
	if !ovPayload.Drain.Draining || ovPayload.Drain.InFlight != 1 {
		t.Fatalf("expected overview.drain to reflect draining=true in_flight=1, got %+v", ovPayload.Drain)
	}

	// 4. POST /api/chat rejects new work with maintenance message while /status remains allowed.
	chatWorkReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/chat", strings.NewReader(`{"text":"hello"}`))
	chatWorkReq.Header.Set("Authorization", "Bearer drain-secret-token")
	chatWorkResp, err := http.DefaultClient.Do(chatWorkReq)
	if err != nil {
		t.Fatal(err)
	}
	chatWorkResp.Body.Close()
	if chatWorkResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for POST /api/chat work during drain, got %d", chatWorkResp.StatusCode)
	}

	chatStatusReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/chat", strings.NewReader(`{"text":"/status"}`))
	chatStatusReq.Header.Set("Authorization", "Bearer drain-secret-token")
	chatStatusResp, err := http.DefaultClient.Do(chatStatusReq)
	if err != nil {
		t.Fatal(err)
	}
	chatStatusResp.Body.Close()
	if chatStatusResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for POST /api/chat /status during drain, got %d", chatStatusResp.StatusCode)
	}

	// 5. Webhook ingress during maintenance defers cleanly to DeferredStore (no silent drop).
	whBody := []byte(`{"action":"opened","repository":{"full_name":"acme/app"},"issue":{"number":42,"title":"bug","body":"details"}}`)
	whReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/github", bytes.NewReader(whBody))
	whReq.Header.Set("X-GitHub-Event", "issues")
	whReq.Header.Set("X-GitHub-Delivery", "deliv-drain-1")
	mac := hmac.New(sha256.New, []byte("wh-secret-drain"))
	_, _ = mac.Write(whBody)
	whReq.Header.Set(headerHubSig256, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	whResp, err := http.DefaultClient.Do(whReq)
	if err != nil {
		t.Fatal(err)
	}
	whResp.Body.Close()
	if whResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for webhook defer during drain, got %d", whResp.StatusCode)
	}
	pending, err := st.ListPendingDeferredEvents(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].DeferReason != "maintenance_drain" {
		t.Fatalf("expected webhook deferred with reason=maintenance_drain, got %+v err=%v", pending, err)
	}

	// 6. Bearer POST can cancel maintenance mode before terminal Drain().
	cancelReq, _ := http.NewRequest(http.MethodPost, ts.URL+routeV1RuntimeDrain, strings.NewReader(`{"draining":false}`))
	cancelReq.Header.Set("Authorization", "Bearer drain-secret-token")
	cancelResp, err := http.DefaultClient.Do(cancelReq)
	if err != nil {
		t.Fatal(err)
	}
	cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on Bearer drain cancel, got %d", cancelResp.StatusCode)
	}
	if disp.IsDraining() {
		t.Fatal("expected dispatcher draining=false after cancel")
	}

	close(releaseWork)
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
}

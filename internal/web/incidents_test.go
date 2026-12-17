package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubHealthChannel struct {
	name   string
	report sdk.HealthReport
}

func (c *stubHealthChannel) Name() string { return c.name }
func (c *stubHealthChannel) Send(_ context.Context, _, _ string, _ map[string]string) error {
	return nil
}
func (c *stubHealthChannel) Health(_ context.Context) sdk.HealthReport { return c.report }

func setupIncidentsTestServer(t *testing.T, withFallbacks bool, extraChannels ...sdk.Channel) (*Server, *store.Store, string, string, string) {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}

	fallbackBlock := ""
	if withFallbacks {
		fallbackBlock = "  fallbacks:\n    - name: economy\n      model: gpt-4o-mini\n      base_url: https://api.example.com/v1\n"
	}

	configYAML := "version: \"1\"\npreset: solo\nworkspace:\n  name: incident-test\n  task_id_prefix: INC\n  data_dir: ./data\n  log_dir: ./logs\n  plugins_dir: ./plugins\nidentity:\n  display_name: XTwin\n  reply_prefix: \"[XTwin]\"\ngate:\n  mode: AUTO_LOW_RISK\n  owner_ids:\n    - owner-1\nroles:\n  default: assistant\nagents:\n  assistant:\n    description: Helper\n    route_prefix: /ask\n    route_label: Ask\nexecutor:\n  type: echo\n  model: gpt-4.1\n  render_mode: markdown\n" + fallbackBlock + "budget:\n  monthly_limit_usd: 100\n  warn_percent: 80\n  hard_stop: true\n"
	cfgPath := filepath.Join(ws, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadIsolated(ws, cfgPath)
	if err != nil {
		t.Fatalf("config.LoadIsolated failed: %v", err)
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg := sdk.NewRegistry()
	for _, ch := range extraChannels {
		reg.RegisterChannel(ch)
	}
	host, err := pluginhost.Load(cfg, reg, builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	t.Setenv("TEST_INC_WEB_TOKEN", "test-inc-bearer-token-123456")
	srv, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "TEST_INC_WEB_TOKEN",
		Config:       cfg,
		Store:        st,
		Host:         host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatalf("web.New failed: %v", err)
	}
	return srv, st, ws, cfgPath, configYAML
}

func doIncReq(h http.Handler, method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
	var bodyStr string
	if body != nil {
		b, _ := json.Marshal(body)
		bodyStr = string(b)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(bodyStr))
	if withAuth {
		req.Header.Set("Authorization", "Bearer test-inc-bearer-token-123456")
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestIncidentsAuthAndCSRFProtection(t *testing.T) {
	srv, st, _, _, _ := setupIncidentsTestServer(t, true)
	h := srv.Handler()

	// Unauthenticated GET and POST rejected.
	if rec := doIncReq(h, http.MethodGet, "/api/v1/incidents", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated GET /api/v1/incidents, got %d", rec.Code)
	}
	if rec := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{"action": IncidentActionReplayOutbox}, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated POST /api/v1/incidents/actions, got %d", rec.Code)
	}

	// Cookie-authenticated POST without CSRF header rejected with 403.
	rawTicket, _, err := st.CreateWebLoginTicket(context.Background(), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/console/login?ticket="+rawTicket, nil)
	h.ServeHTTP(loginRec, loginReq)
	cookies := loginRec.Result().Cookies()
	if len(cookies) < 2 {
		t.Fatalf("expected session + csrf cookies, got %d", len(cookies))
	}

	postReqNoCSRF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/incidents/actions", strings.NewReader(`{"action":"replay_outbox"}`))
	postReqNoCSRF.Header.Set("Content-Type", "application/json")
	postReqNoCSRF.Header.Set("Origin", "http://127.0.0.1")
	for _, ck := range cookies {
		postReqNoCSRF.AddCookie(ck)
	}
	recNoCSRF := httptest.NewRecorder()
	h.ServeHTTP(recNoCSRF, postReqNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cookie POST without CSRF header, got %d (%s)", recNoCSRF.Code, recNoCSRF.Body.String())
	}

	// Same request with matching X-XTwin-CSRF header + same-origin Origin succeeds.
	var csrfVal string
	for _, ck := range cookies {
		if ck.Name == csrfCookieName {
			csrfVal = ck.Value
		}
	}
	postReqCSRF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/incidents/actions", strings.NewReader(`{"action":"replay_outbox"}`))
	postReqCSRF.Header.Set("Content-Type", "application/json")
	postReqCSRF.Header.Set("Origin", "http://127.0.0.1")
	postReqCSRF.Header.Set(csrfHeaderName, csrfVal)
	for _, ck := range cookies {
		postReqCSRF.AddCookie(ck)
	}
	recCSRF := httptest.NewRecorder()
	h.ServeHTTP(recCSRF, postReqCSRF)
	if recCSRF.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid CSRF header, got %d (%s)", recCSRF.Code, recCSRF.Body.String())
	}
}

func TestIncidentsBudgetBumpConfirmationAndFallbackSwitch(t *testing.T) {
	ctx := context.Background()
	srv, st, ws, cfgPath, origYAML := setupIncidentsTestServer(t, true)
	h := srv.Handler()

	// Seed monthly spend above $100 limit ($105 -> budget_exceeded).
	if err := st.RecordUsage(ctx, store.UsageEntry{
		Actor:       "owner-1",
		AgentName:   "assistant",
		Executor:    "openai",
		Model:       "gpt-4.1",
		TotalTokens: 50000,
		CostUSD:     105.0,
	}); err != nil {
		t.Fatal(err)
	}

	rec := doIncReq(h, http.MethodGet, "/api/v1/incidents", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/incidents failed: %d %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Count     int        `json:"count"`
		Incidents []Incident `json:"incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Count != 1 || listResp.Incidents[0].Code != IncidentCodeBudgetExceeded {
		t.Fatalf("expected 1 budget_exceeded incident, got %#v", listResp)
	}
	if len(listResp.Incidents[0].Actions) != 2 {
		t.Fatalf("expected bump_budget_20pct + switch_fallback_model actions, got %#v", listResp.Incidents[0].Actions)
	}

	// 1. bump_budget_20pct without confirmation returns 409 + confirm_token.
	recNeedConfirm := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action": IncidentActionBumpBudget20Pct,
	}, true)
	if recNeedConfirm.Code != http.StatusConflict {
		t.Fatalf("expected 409 confirmation_required, got %d %s", recNeedConfirm.Code, recNeedConfirm.Body.String())
	}
	var confirmResp struct {
		ConfirmationRequired bool   `json:"confirmation_required"`
		ConfirmToken         string `json:"confirm_token"`
	}
	if err := json.Unmarshal(recNeedConfirm.Body.Bytes(), &confirmResp); err != nil {
		t.Fatal(err)
	}
	if !confirmResp.ConfirmationRequired || confirmResp.ConfirmToken == "" {
		t.Fatalf("expected confirmation_required + confirm_token, got %#v", confirmResp)
	}

	// Tampered token rejected even if confirmed=true.
	recBadTok := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action":        IncidentActionBumpBudget20Pct,
		"confirm_token": confirmResp.ConfirmToken + "tampered",
		"confirmed":     true,
	}, true)
	if recBadTok.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for tampered confirm_token, got %d %s", recBadTok.Code, recBadTok.Body.String())
	}

	// Valid confirm_token bumps budget $100 -> $120 in config.local.yaml (0600) while preserving config.yaml.
	recBump := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action":        IncidentActionBumpBudget20Pct,
		"confirm_token": confirmResp.ConfirmToken,
	}, true)
	if recBump.Code != http.StatusOK {
		t.Fatalf("expected 200 on confirmed bump_budget_20pct, got %d %s", recBump.Code, recBump.Body.String())
	}
	var bumpResp struct {
		PreviousLimitUSD float64 `json:"previous_limit_usd"`
		NewLimitUSD      float64 `json:"new_limit_usd"`
	}
	if err := json.Unmarshal(recBump.Body.Bytes(), &bumpResp); err != nil {
		t.Fatal(err)
	}
	if bumpResp.PreviousLimitUSD != 100 || bumpResp.NewLimitUSD != 120 {
		t.Fatalf("expected 100 -> 120 budget bump, got %#v", bumpResp)
	}

	// Verify config.yaml untouched and config.local.yaml has mode 0600.
	gotBaseYAML, err := os.ReadFile(cfgPath)
	if err != nil || string(gotBaseYAML) != origYAML {
		t.Fatalf("config.yaml must remain untouched; err=%v", err)
	}
	overlayPath := filepath.Join(ws, localOverlayFilename)
	fi, err := os.Stat(overlayPath)
	if err != nil {
		t.Fatalf("expected config.local.yaml to exist: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected config.local.yaml mode 0600, got %o", fi.Mode().Perm())
	}

	// After bumping to $120, $105 spend is now 87.5% -> budget_warning instead of budget_exceeded!
	recAfterBump := doIncReq(h, http.MethodGet, "/api/v1/incidents", nil, true)
	var afterResp struct {
		Incidents []Incident `json:"incidents"`
	}
	_ = json.Unmarshal(recAfterBump.Body.Bytes(), &afterResp)
	if len(afterResp.Incidents) != 1 || afterResp.Incidents[0].Code != IncidentCodeBudgetWarning {
		t.Fatalf("expected incident downgraded to budget_warning after bump, got %#v", afterResp.Incidents)
	}

	// 2. switch_fallback_model rejects unvalidated model and accepts configured fallback model.
	recBadModel := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action":       IncidentActionSwitchFallbackModel,
		"target_model": "unconfigured-model-xyz",
	}, true)
	if recBadModel.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unconfigured target_model, got %d %s", recBadModel.Code, recBadModel.Body.String())
	}

	recSwitch := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action":       IncidentActionSwitchFallbackModel,
		"target_model": "gpt-4o-mini",
	}, true)
	if recSwitch.Code != http.StatusOK {
		t.Fatalf("expected 200 on switch_fallback_model, got %d %s", recSwitch.Code, recSwitch.Body.String())
	}
	overlayBytes, err := os.ReadFile(overlayPath)
	if err != nil || !strings.Contains(string(overlayBytes), "gpt-4o-mini") || !strings.Contains(string(overlayBytes), "120") {
		t.Fatalf("expected config.local.yaml to retain both budget=120 and model=gpt-4o-mini, got:\n%s", string(overlayBytes))
	}

	// Verify both actions wrote audit_logs entries.
	audits, err := st.ListAudits(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundBump, foundSwitch := false, false
	for _, a := range audits {
		if a.Action == "incident.bump_budget_20pct" {
			foundBump = true
		}
		if a.Action == "incident.switch_fallback_model" {
			foundSwitch = true
		}
	}
	if !foundBump || !foundSwitch {
		t.Fatalf("expected audit_logs for bump_budget_20pct and switch_fallback_model, got %#v", audits)
	}
}

func TestIncidentsOutboxDetectionRedactionAndReplay(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, _ := setupIncidentsTestServer(t, false)
	h := srv.Handler()

	// Create an uncertain (unknown) outbox effect with a secret token in its error JSON.
	eff, _, err := st.ReserveEffect(ctx, "channel.send", "idem-inc-1", `{"thread":"oc_1"}`, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	secret := "sk-outbox-secret-token-987654321"
	if _, err := st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, `{"error":"upstream timeout using Bearer `+secret+`"}`); err != nil {
		t.Fatal(err)
	}

	rec := doIncReq(h, http.MethodGet, "/api/v1/incidents", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/incidents failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("GET /api/v1/incidents leaked secret token in response body: %s", rec.Body.String())
	}
	var listResp struct {
		Incidents []Incident `json:"incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Incidents) != 1 || listResp.Incidents[0].Code != IncidentCodeOutboxFailures {
		t.Fatalf("expected 1 outbox_failures incident, got %#v", listResp.Incidents)
	}
	if listResp.Incidents[0].Count != 1 {
		t.Fatalf("expected outbox failure count 1, got %d", listResp.Incidents[0].Count)
	}

	// Execute replay_outbox action.
	recReplay := doIncReq(h, http.MethodPost, "/api/v1/incidents/actions", map[string]any{
		"action": IncidentActionReplayOutbox,
	}, true)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("POST replay_outbox failed: %d %s", recReplay.Code, recReplay.Body.String())
	}
	var replayResp struct {
		ReconciledEffects int `json:"reconciled_effects"`
	}
	if err := json.Unmarshal(recReplay.Body.Bytes(), &replayResp); err != nil {
		t.Fatal(err)
	}
	if replayResp.ReconciledEffects != 1 {
		t.Fatalf("expected reconciled_effects=1, got %#v", replayResp)
	}

	// Verify effect is now dropped and incident clears.
	afterEff, err := st.GetEffect(ctx, eff.ID)
	if err != nil || afterEff.Status != store.EffectStatusDropped {
		t.Fatalf("expected effect status dropped after replay_outbox, got %#v err=%v", afterEff, err)
	}
	recAfter := doIncReq(h, http.MethodGet, "/api/v1/incidents", nil, true)
	var afterList struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(recAfter.Body.Bytes(), &afterList)
	if afterList.Count != 0 {
		t.Fatalf("expected 0 active incidents after replay_outbox, got %d (%s)", afterList.Count, recAfter.Body.String())
	}

	// Audit log recorded.
	audits, err := st.ListAudits(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range audits {
		if a.Action == "incident.replay_outbox" && a.Status == "ok" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected audit log entry incident.replay_outbox, got %#v", audits)
	}
}

func TestIncidentsChannelAuthExpiredAndUnhealthy(t *testing.T) {
	ctx := context.Background()

	// 1. Feishu channel with auth-expired HealthSnapshot (triggered via fake auth-expired script).
	dir := t.TempDir()
	fakeLark := filepath.Join(dir, "lark-expired.sh")
	secret := "sk-feishu-leak-check-123456"
	script := "#!/bin/sh\necho 'error 99991669 refresh_token expired Bearer " + secret + "' >&2\nexit 1\n"
	if err := os.WriteFile(fakeLark, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fsCh := feishu.NewChannel(config.FeishuChannelConfig{
		Enabled: true,
		CLIBin:  fakeLark,
		Events:  []string{"im.message.receive_v1"},
	})
	// Trigger one failed health probe / stream error so HealthSnapshot records auth_expired.
	_ = fsCh.Health(ctx)

	// 2. Stub channel reporting unhealthy stream.
	dtStub := &stubHealthChannel{
		name: "dingtalk",
		report: sdk.HealthReport{
			Name:       "dingtalk",
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     "foreign_consumer_on_bus detected",
			ActionHint: "stop external dws event consumer",
		},
	}

	srv, _, _, _, _ := setupIncidentsTestServer(t, false, fsCh, dtStub)
	rec := doIncReq(srv.Handler(), http.MethodGet, "/api/v1/incidents", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/incidents failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("channel incident leaked secret: %s", rec.Body.String())
	}
	var resp struct {
		Incidents []Incident `json:"incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byCode := make(map[string]Incident)
	for _, inc := range resp.Incidents {
		byCode[inc.Code] = inc
	}
	if _, ok := byCode[IncidentCodeChannelAuthExpired]; !ok {
		t.Fatalf("expected channel_auth_expired incident for feishu, got %#v", resp.Incidents)
	}
	if _, ok := byCode[IncidentCodeChannelUnhealthy]; !ok {
		t.Fatalf("expected channel_unhealthy incident for dingtalk, got %#v", resp.Incidents)
	}
}

func TestDispatchIncidentOwnerDMsWithCooldownDedup(t *testing.T) {
	ctx := context.Background()
	_, st, _, _, _ := setupIncidentsTestServer(t, false)

	secret := "sk-owner-dm-secret-99999"
	incidents := []Incident{
		{
			ID:          "channel:feishu",
			Code:        IncidentCodeChannelAuthExpired,
			Severity:    IncidentSeverityDanger,
			Title:       "Feishu authorization expired",
			Summary:     "token_expired for Bearer " + secret,
			Guidance:    "Run 'lark-cli auth login --recommend'",
			CooldownKey: "incident:channel_auth_expired:feishu",
		},
	}

	var delivered []string
	sendFn := func(_ context.Context, text string) error {
		delivered = append(delivered, text)
		return nil
	}

	// First dispatch sends and marks cooldown.
	sent1, msg1, err := DispatchIncidentOwnerDMs(ctx, "acme-ops", incidents, st, time.Hour, sendFn)
	if err != nil {
		t.Fatalf("first DispatchIncidentOwnerDMs failed: %v", err)
	}
	if len(sent1) != 1 || len(delivered) != 1 {
		t.Fatalf("expected 1 sent incident, got sent=%d delivered=%d", len(sent1), len(delivered))
	}
	if strings.Contains(msg1, secret) {
		t.Fatalf("Owner DM digest leaked secret: %q", msg1)
	}
	if !strings.Contains(msg1, "Feishu authorization expired") {
		t.Fatalf("expected incident title in Owner DM digest, got: %q", msg1)
	}

	// Second dispatch within cooldown window deduplicates completely (0 delivered).
	sent2, msg2, err := DispatchIncidentOwnerDMs(ctx, "acme-ops", incidents, st, time.Hour, sendFn)
	if err != nil {
		t.Fatalf("second DispatchIncidentOwnerDMs failed: %v", err)
	}
	if len(sent2) != 0 || msg2 != "" || len(delivered) != 1 {
		t.Fatalf("expected cooldown deduplication on second dispatch, got sent=%d msg=%q delivered=%d", len(sent2), msg2, len(delivered))
	}

	// Send failure must NOT mark cooldown so next retry can still deliver.
	inc2 := []Incident{{
		ID:          "outbox:failures",
		Code:        IncidentCodeOutboxFailures,
		Severity:    IncidentSeverityDanger,
		Title:       "Outbox failures",
		Summary:     "2 failed effects",
		CooldownKey: "incident:outbox_failures",
	}}
	_, _, sendErr := DispatchIncidentOwnerDMs(ctx, "acme-ops", inc2, st, time.Hour, func(_ context.Context, _ string) error {
		return errors.New("temporary network error")
	})
	if sendErr == nil {
		t.Fatal("expected send error to propagate")
	}
	should, err := st.ShouldSendAlert(ctx, "incident:outbox_failures", time.Hour)
	if err != nil || !should {
		t.Fatalf("expected cooldown NOT marked after failed send, should=%v err=%v", should, err)
	}
}

func TestIncidentsStaticAssetsAndCSPCompliance(t *testing.T) {
	srv, _, _, _, _ := setupIncidentsTestServer(t, false)
	h := srv.Handler()

	checks := []struct {
		path     string
		contains []string
		forbids  []string
	}{
		{
			path:     "/",
			contains: []string{`id="incident-banners"`},
		},
		{
			path:     "/style.css",
			contains: []string{`./css/incidents.css`},
		},
		{
			path:     "/css/incidents.css",
			contains: []string{`.incident-banner-stack`, `.incident-banner-danger`, `.incident-banner-warning`},
		},
		{
			path:     "/js/incidents.js",
			contains: []string{`createIncidentsBanner`, `/api/v1/incidents`, `/api/v1/incidents/actions`, `openConfirmModal`},
			forbids:  []string{`innerHTML`, `.style.`},
		},
		{
			path:     "/app.js",
			contains: []string{`./js/incidents.js`, `createIncidentsBanner`, `loadIncidents`},
		},
		{
			path:     "/js/i18n.js",
			contains: []string{`inc_act_replay_outbox`, `inc_act_bump_budget_20pct`, `inc_confirm_budget_title`, `Replay Failed Outbox`, `重放失败队列`},
		},
	}

	for _, tc := range checks {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d, want 200", tc.path, rec.Code)
		}
		body := rec.Body.String()
		for _, want := range tc.contains {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s missing expected snippet %q", tc.path, want)
			}
		}
		for _, bad := range tc.forbids {
			if strings.Contains(body, bad) {
				t.Fatalf("GET %s must not contain CSP/XSS-unsafe pattern %q", tc.path, bad)
			}
		}
	}
}

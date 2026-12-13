package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestPersistentLoopbackAuthTokenAndPermissions(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	dataDir := filepath.Join(ws, "data")
	pluginsDir := filepath.Join(ws, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-loopback-auth",
			TaskIDPrefix: "L",
			DataDir:      dataDir,
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   pluginsDir,
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-primary"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, dataDir, "L", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	srv, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "UNSET_TEST_LOOPBACK_AUTH_ENV",
		Config:       cfg,
		Store:        st,
		Host:         host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatalf("web.New failed: %v", err)
	}

	// Verify .web-auth-token (64 hex chars, 0600) and .web-session-key (32 bytes, 0600) exist.
	tokenPath := filepath.Join(dataDir, ".web-auth-token")
	tokInfo, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("expected .web-auth-token created: %v", err)
	}
	if perm := tokInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected .web-auth-token perm 0600, got %04o", perm)
	}
	rawTok, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	tokStr := strings.TrimSpace(string(rawTok))
	if len(tokStr) != 64 {
		t.Fatalf("expected 64-char hex token, got len=%d (%q)", len(tokStr), tokStr)
	}
	if _, decErr := hex.DecodeString(tokStr); decErr != nil {
		t.Fatalf("expected valid hex token, got err=%v", decErr)
	}
	if gotHelper := ReadWorkspaceAuthToken(cfg); gotHelper != tokStr {
		t.Fatalf("ReadWorkspaceAuthToken = %q, want %q", gotHelper, tokStr)
	}

	keyPath := filepath.Join(dataDir, ".web-session-key")
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected .web-session-key created: %v", err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected .web-session-key perm 0600, got %04o", perm)
	}
	rawKey, err := os.ReadFile(keyPath)
	if err != nil || len(rawKey) != 32 {
		t.Fatalf("expected 32-byte .web-session-key, got len=%d err=%v", len(rawKey), err)
	}

	// Bare POST /api/gate without credentials must be rejected with 401.
	bareReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/gate", strings.NewReader(`{"mode":"ALL_MANUAL"}`))
	bareReq.Header.Set("Content-Type", "application/json")
	bareRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bareRec, bareReq)
	if bareRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bare POST /api/gate, got %d (%s)", bareRec.Code, bareRec.Body.String())
	}

	// Authenticated POST /api/gate with generated .web-auth-token succeeds.
	authReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/gate", strings.NewReader(`{"mode":"ALL_MANUAL"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer "+tokStr)
	authRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with generated .web-auth-token, got %d (%s)", authRec.Code, authRec.Body.String())
	}

	// Non-loopback MUST still fail with ErrConfigInvalid even when AllowUnauthenticatedLoopback is true.
	cfgNonLoop := *cfg
	cfgNonLoop.Web.AllowUnauthenticatedLoopback = true
	_, err = New(Options{
		Addr:         "0.0.0.0:8080",
		AuthTokenEnv: "UNSET_TEST_LOOPBACK_AUTH_ENV",
		Config:       &cfgNonLoop,
		Store:        st,
		Host:         host,
		Engine:       eng,
	})
	if !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for non-loopback with AllowUnauthenticatedLoopback=true, got %v", err)
	}
}

func TestLoadOrCreateDataSecretConcurrencyAndCorruptRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")

	// Corrupt 0-byte file must be replaced cleanly rather than returning empty secret.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".web-auth-token"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recovered, err := LoadOrCreateDataSecret(dir, ".web-auth-token", 32, true)
	if err != nil || len(recovered) != 64 {
		t.Fatalf("expected 64-char hex token recovered over empty file, got len=%d err=%v", len(recovered), err)
	}

	// Concurrent callers on a fresh directory must all observe the exact same secret.
	raceDir := filepath.Join(t.TempDir(), "race-secrets")
	const workers = 8
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			b, lErr := LoadOrCreateDataSecret(raceDir, ".web-session-key", 32, false)
			errs[idx] = lErr
			results[idx] = hex.EncodeToString(b)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if len(results[i]) != 64 || results[i] != results[0] {
			t.Fatalf("worker %d got %q, want %q", i, results[i], results[0])
		}
	}
}

func TestSessionCookieSurvivesServerRestartAndAntiSpoofing(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	dataDir := filepath.Join(ws, "data")
	pluginsDir := filepath.Join(ws, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-restart-spoof",
			TaskIDPrefix: "R",
			DataDir:      dataDir,
			LogDir:       filepath.Join(ws, "logs"),
			PluginsDir:   pluginsDir,
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}

	st, err := store.Open(ctx, dataDir, "R", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	newSrv := func() *Server {
		t.Helper()
		s, sErr := New(Options{
			Addr:         "127.0.0.1:0",
			AuthTokenEnv: "UNSET_RESTART_TOKEN_ENV",
			Config:       cfg,
			Store:        st,
			Host:         host,
			Engine:       eng,
		})
		if sErr != nil {
			t.Fatalf("web.New failed: %v", sErr)
		}
		return s
	}

	// Server instance 1: mint login ticket and establish browser session cookies.
	srv1 := newSrv()
	rawTicket, _, err := st.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	loginReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/console/login?ticket="+url.QueryEscape(rawTicket), http.NoBody)
	loginRec := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("expected 302 login on srv1, got %d", loginRec.Code)
	}
	var sessionCk, csrfCk *http.Cookie
	for _, ck := range loginRec.Result().Cookies() {
		switch ck.Name {
		case sessionCookieName:
			sessionCk = ck
		case csrfCookieName:
			csrfCk = ck
		}
	}
	if sessionCk == nil || csrfCk == nil {
		t.Fatalf("missing session or csrf cookie from srv1")
	}

	// Simulate daemon restart: construct brand-new Server instance 2 over the same DataDir.
	srv2 := newSrv()
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	tsURL, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(tsURL, []*http.Cookie{
		{Name: sessionCookieName, Value: sessionCk.Value, Path: "/"},
		{Name: csrfCookieName, Value: csrfCk.Value, Path: "/"},
	})
	cookieClient := &http.Client{Jar: jar}

	// 1. Cookie issued by srv1 must authenticate GET /api/overview on srv2 after restart!
	ovResp, err := cookieClient.Get(ts2.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	_ = ovResp.Body.Close()
	if ovResp.StatusCode != http.StatusOK {
		t.Fatalf("expected session cookie to survive server restart (200), got %d", ovResp.StatusCode)
	}

	// 2. Cookie approval decision on srv2 succeeds despite gate.owner_ids=["owner-1"],
	// records decided_by="web:console" (NOT "owner-1"), and ignores forged actor_id in JSON body!
	aprConsole, err := eng.RequestApproval(ctx, "task_dispatch", "assistant", "Cookie decide", kernel.ApprovalPayload{Prompt: "echo cookie"}, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	decideBody := bytes.NewBufferString(`{"action":"approve","actor_id":"forged-user-1"}`)
	decideReq, err := http.NewRequest(http.MethodPost, ts2.URL+"/api/approvals/"+aprConsole.ID+"/decide", decideBody)
	if err != nil {
		t.Fatal(err)
	}
	decideReq.Header.Set("Content-Type", "application/json")
	decideReq.Header.Set("Origin", ts2.URL)
	decideReq.Header.Set(csrfHeaderName, csrfCk.Value)
	decideResp, err := cookieClient.Do(decideReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = decideResp.Body.Close()
	if decideResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for cookie approval decide with owner_ids configured, got %d", decideResp.StatusCode)
	}
	gotAprConsole, err := st.GetApproval(ctx, aprConsole.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAprConsole.Status != store.ApprovalApproved || gotAprConsole.DecidedBy != PrincipalWebConsole {
		t.Fatalf("expected status=approved decided_by=%q, got status=%q decided_by=%q", PrincipalWebConsole, gotAprConsole.Status, gotAprConsole.DecidedBy)
	}

	// 3. Bearer token approval decision records decided_by="web:token" and ignores forged actor_id.
	aprToken, err := eng.RequestApproval(ctx, "task_dispatch", "assistant", "Token decide", kernel.ApprovalPayload{Prompt: "echo token"}, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	tokStr := ReadWorkspaceAuthToken(cfg)
	tokReq, err := http.NewRequest(http.MethodPost, ts2.URL+"/api/approvals/"+aprToken.ID+"/decide", bytes.NewBufferString(`{"action":"approve","actor_id":"owner-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.Header.Set("Authorization", "Bearer "+tokStr)
	tokResp, err := (&http.Client{}).Do(tokReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for bearer approval decide, got %d", tokResp.StatusCode)
	}
	gotAprToken, err := st.GetApproval(ctx, aprToken.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAprToken.Status != store.ApprovalApproved || gotAprToken.DecidedBy != PrincipalWebToken {
		t.Fatalf("expected status=approved decided_by=%q, got status=%q decided_by=%q", PrincipalWebToken, gotAprToken.Status, gotAprToken.DecidedBy)
	}

	// 4. Reconcile & Chat endpoints also ignore forged actor_id and record web principal instead of owner-1.
	eff, _, err := st.ReserveEffect(ctx, "channel.send", "spoof-eff-1", `{}`, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, "timeout"); err != nil {
		t.Fatal(err)
	}
	recReq, _ := http.NewRequest(http.MethodPost, ts2.URL+"/api/v1/effects/"+eff.ID+"/reconcile",
		bytes.NewBufferString(`{"to":"succeeded","evidence":"manual check","actor_id":"forged-admin"}`))
	recReq.Header.Set("Content-Type", "application/json")
	recReq.Header.Set("Authorization", "Bearer "+tokStr)
	recResp, err := (&http.Client{}).Do(recReq)
	if err != nil {
		t.Fatal(err)
	}
	var recPayload struct {
		Effect store.Effect `json:"effect"`
	}
	_ = json.NewDecoder(recResp.Body).Decode(&recPayload)
	_ = recResp.Body.Close()
	if recResp.StatusCode != http.StatusOK || recPayload.Effect.ReconciledBy != PrincipalWebToken {
		t.Fatalf("expected ReconciledBy=%q, got status=%d by=%q", PrincipalWebToken, recResp.StatusCode, recPayload.Effect.ReconciledBy)
	}

	// 5. Unauthenticated loopback (AllowUnauthenticatedLoopback=true) gets principal "web:loopback" and CANNOT bypass gate.owner_ids!
	cfgUnauth := *cfg
	cfgUnauth.Web.AllowUnauthenticatedLoopback = true
	srvUnauth, err := New(Options{
		Addr:         "127.0.0.1:0",
		AuthTokenEnv: "UNSET_RESTART_TOKEN_ENV",
		Config:       &cfgUnauth,
		Store:        st,
		Host:         host,
		Engine:       eng,
	})
	if err != nil {
		t.Fatal(err)
	}
	aprLoop, err := eng.RequestApproval(ctx, "task_dispatch", "assistant", "Loopback decide", kernel.ApprovalPayload{Prompt: "echo loop"}, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	unauthDecide := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/approvals/"+aprLoop.ID+"/decide", strings.NewReader(`{"action":"approve","actor_id":"owner-1"}`))
	unauthDecide.Header.Set("Content-Type", "application/json")
	unauthRec := httptest.NewRecorder()
	srvUnauth.Handler().ServeHTTP(unauthRec, unauthDecide)
	if unauthRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when unauthenticated loopback attempts approval against owner_ids, got %d (%s)", unauthRec.Code, unauthRec.Body.String())
	}

	// 6. Direct ActionEvent attempting to spoof trusted_control_plane without kernel capability context MUST fail!
	_, spoofErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID: aprLoop.ID,
		Action:     "approve",
		ActorID:    "intruder-1",
		Channel:    "feishu",
		Metadata:   map[string]string{"trusted_control_plane": "true"},
	})
	if !errors.Is(spoofErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on forged trusted_control_plane metadata, got %v", spoofErr)
	}
}

func TestLoadOrCreateDataSecretRejectsSymlinksAndReadWorkspaceAuthTokenConsistency(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Symlinked .web-session-key pointing to an external 32-byte file must be rejected without reading or chmodding target.
	outsideKey := filepath.Join(base, "outside-32b.bin")
	if err := os.WriteFile(outsideKey, bytes.Repeat([]byte("k"), 32), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideKey, filepath.Join(dataDir, ".web-session-key")); err != nil {
		t.Skipf("symlinks unsupported on platform: %v", err)
	}
	if _, err := LoadOrCreateDataSecret(dataDir, ".web-session-key", 32, false); err == nil {
		t.Fatal("expected error when .web-session-key is a symlink, got nil")
	}
	outInfo, err := os.Stat(outsideKey)
	if err != nil {
		t.Fatal(err)
	}
	if perm := outInfo.Mode().Perm(); perm != 0o644 {
		t.Fatalf("symlink target permissions were mutated: got %04o, want 0644", perm)
	}

	// 2. Symlinked .web-auth-token must be rejected by both LoadOrCreateDataSecret and ReadWorkspaceAuthToken.
	outsideTok := filepath.Join(base, "outside-token.txt")
	const validHex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(outsideTok, []byte(validHex64), 0o644); err != nil {
		t.Fatal(err)
	}
	tokLink := filepath.Join(dataDir, ".web-auth-token")
	if err := os.Symlink(outsideTok, tokLink); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateDataSecret(dataDir, ".web-auth-token", 32, true); err == nil {
		t.Fatal("expected error when .web-auth-token is a symlink, got nil")
	}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Web:       config.WebConfig{AuthTokenEnv: "UNSET_SYMLINK_TEST_TOKEN"},
	}
	if got := ReadWorkspaceAuthToken(cfg); got != "" {
		t.Fatalf("expected empty token from ReadWorkspaceAuthToken on symlink, got %q", got)
	}

	// 3. Corrupt non-hex .web-auth-token returns "" from ReadWorkspaceAuthToken.
	_ = os.Remove(tokLink)
	if err := os.WriteFile(tokLink, []byte("corrupted-non-hex-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadWorkspaceAuthToken(cfg); got != "" {
		t.Fatalf("expected empty token from ReadWorkspaceAuthToken on corrupt non-hex file, got %q", got)
	}

	// 4. Valid generated .web-auth-token is ignored by ReadWorkspaceAuthToken when AllowUnauthenticatedLoopback=true (and env unset).
	genBytes, err := LoadOrCreateDataSecret(dataDir, ".web-auth-token", 32, true)
	if err != nil {
		t.Fatalf("LoadOrCreateDataSecret failed healing corrupt file: %v", err)
	}
	if got := ReadWorkspaceAuthToken(cfg); got != string(genBytes) {
		t.Fatalf("ReadWorkspaceAuthToken = %q, want %q", got, string(genBytes))
	}
	cfg.Web.AllowUnauthenticatedLoopback = true
	if got := ReadWorkspaceAuthToken(cfg); got != "" {
		t.Fatalf("expected empty token when AllowUnauthenticatedLoopback=true and env unset, got %q", got)
	}
}

func TestListenAndServeLogsLoginHintOnlyWhenAuthRequired(t *testing.T) {
	mode := os.Getenv("XTWIN_LOGIN_HINT_SUBPROC")
	if mode != "" {
		ctx := context.Background()
		ws := t.TempDir()
		dataDir := filepath.Join(ws, "data")
		logDir := os.Getenv("XTWIN_LOGIN_HINT_LOG_DIR")
		pluginsDir := filepath.Join(ws, "plugins")
		_ = os.MkdirAll(pluginsDir, 0o750)

		if err := logger.InitForRuntime(logDir, false, logger.LogLevelInfo); err != nil {
			t.Fatal(err)
		}

		cfg := &config.Config{
			Version: "1",
			Preset:  config.PresetSolo,
			Workspace: config.WorkspaceConfig{
				Name:         "test-login-hint",
				TaskIDPrefix: "H",
				DataDir:      dataDir,
				LogDir:       logDir,
				PluginsDir:   pluginsDir,
			},
			Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
			Gate:     config.GateConfig{Mode: config.GateAuto},
			Roles:    config.RolesConfig{Default: "assistant"},
			Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
			Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
			Web:      config.WebConfig{AllowUnauthenticatedLoopback: mode == "unauth"},
		}
		st, err := store.Open(ctx, dataDir, "H", config.GateAuto, "echo")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
		if err != nil {
			t.Fatal(err)
		}
		eng := kernel.NewEngine(cfg, st, host)

		srv, err := New(Options{
			Addr:         "127.0.0.1:0",
			AuthTokenEnv: "UNSET_LOGIN_HINT_ENV",
			Config:       cfg,
			Store:        st,
			Host:         host,
			Engine:       eng,
		})
		if err != nil {
			t.Fatal(err)
		}

		runCtx, cancel := context.WithCancel(ctx)
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- srv.ListenAndServe(runCtx)
		}()

		logPath := filepath.Join(logDir, "xtwin.log")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if raw, rErr := os.ReadFile(logPath); rErr == nil && strings.Contains(string(raw), `"xtwin web console listening"`) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		if serveErr := <-doneCh; serveErr != nil {
			t.Fatalf("ListenAndServe returned error: %v", serveErr)
		}
		return
	}

	runSubproc := func(subMode string) string {
		t.Helper()
		logDir := filepath.Join(t.TempDir(), "logs-"+subMode)
		cmd := exec.Command(os.Args[0], "-test.run=^TestListenAndServeLogsLoginHintOnlyWhenAuthRequired$") // #nosec G204 -- re-invoking current test binary
		cmd.Env = append(os.Environ(),
			"XTWIN_LOGIN_HINT_SUBPROC="+subMode,
			"XTWIN_LOGIN_HINT_LOG_DIR="+logDir,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("subproc %s failed: %v\nout=%s", subMode, err, string(out))
		}
		raw, err := os.ReadFile(filepath.Join(logDir, "xtwin.log"))
		if err != nil {
			t.Fatalf("failed reading subproc %s xtwin.log: %v", subMode, err)
		}
		return string(raw)
	}

	authLog := runSubproc("auth")
	if !strings.Contains(authLog, `"auth_required":true`) || !strings.Contains(authLog, `"login_hint":"xtwin web login-url"`) {
		t.Fatalf("expected auth startup log with login_hint, got:\n%s", authLog)
	}

	unauthLog := runSubproc("unauth")
	if !strings.Contains(unauthLog, `"auth_required":false`) || strings.Contains(unauthLog, `"login_hint"`) {
		t.Fatalf("expected unauthenticated loopback startup log without login_hint, got:\n%s", unauthLog)
	}
}

func TestEnvSessionKeySharedAcrossReplicasAndActionConfirm(t *testing.T) {
	ctx := context.Background()

	// 1. Short session key (<16 chars) is rejected explicitly.
	t.Setenv("XTWIN_WEB_SESSION_KEY", "too-short")
	if _, _, err := resolveSessionKeyFromEnv(nil, ""); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for short session key, got %v", err)
	}

	// 2. 64-char hex decodes directly to exact 32 bytes.
	hexKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("XTWIN_WEB_SESSION_KEY", hexKey)
	decoded, ok, err := resolveSessionKeyFromEnv(nil, "")
	if err != nil || !ok || hex.EncodeToString(decoded) != hexKey {
		t.Fatalf("expected exact 32-byte hex decode, ok=%v err=%v got=%x", ok, err, decoded)
	}

	// 3. Passphrase (>=16 chars) derives deterministic 32-byte key shared across two separate replicas.
	t.Setenv("XTWIN_WEB_SESSION_KEY", "shared-k8s-replica-session-passphrase")
	t.Setenv("TEST_REPLICA_WEB_TOKEN", "shared-replica-bearer-token")

	srvA, stA, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_REPLICA_WEB_TOKEN")
	srvB, _, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_REPLICA_WEB_TOKEN")
	if !bytes.Equal(srvA.sessionKey, srvB.sessionKey) {
		t.Fatal("expected two servers with separate DataDirs to share the same env-derived sessionKey")
	}

	ticket, _, err := stA.CreateWebLoginTicket(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tsA := httptest.NewServer(srvA.Handler())
	defer tsA.Close()
	tsB := httptest.NewServer(srvB.Handler())
	defer tsB.Close()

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
	loginResp, err := client.Get(tsA.URL + "/console/login?ticket=" + url.QueryEscape(ticket))
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 login on replica A, got %d", loginResp.StatusCode)
	}

	// Present replica A's session cookie to replica B (which has a separate DataDir).
	uA, _ := url.Parse(tsA.URL)
	checkedSessionCookie := false
	for _, ck := range jar.Cookies(uA) {
		if ck.Name == sessionCookieName {
			checkedSessionCookie = true
			reqB, _ := http.NewRequest(http.MethodGet, tsB.URL+"/api/overview", http.NoBody)
			reqB.AddCookie(ck)
			respB, reqErr := (&http.Client{}).Do(reqB)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			_ = respB.Body.Close()
			if respB.StatusCode != http.StatusOK {
				t.Fatalf("expected replica B to accept replica A session cookie, got %d", respB.StatusCode)
			}
		}
	}
	if !checkedSessionCookie {
		t.Fatal("expected replica A login to issue session cookie")
	}

	// 4. MintWorkspaceActionConfirmURL works with empty DataDir via env key and verifies on replica B.
	mintCfg := &config.Config{
		Web: config.WebConfig{
			Enabled:   true,
			PublicURL: "https://xtwin.example.com",
		},
	}
	actURL := MintWorkspaceActionConfirmURL(mintCfg, store.Approval{
		ID:                "APR-101",
		TargetFingerprint: "fp-replica-1",
	}, time.Hour)
	if !strings.HasPrefix(actURL, "https://xtwin.example.com/act/") {
		t.Fatalf("unexpected minted action confirm URL: %q", actURL)
	}
	parsedAct, err := url.Parse(actURL)
	if err != nil {
		t.Fatal(err)
	}
	rawToken := strings.TrimPrefix(parsedAct.Path, "/act/")
	claims, err := srvB.verifyActToken(rawToken)
	if err != nil {
		t.Fatalf("expected replica B to verify env-minted action token, got %v", err)
	}
	if claims.ApprovalID != "APR-101" || claims.Fingerprint != "fp-replica-1" {
		t.Fatalf("unexpected verified claims: %+v", claims)
	}

	// 5. Invalid short XTWIN_WEB_SESSION_KEY fails closed on MintWorkspaceActionConfirmURL
	// rather than silently falling back to an existing <DataDir>/.web-session-key file.
	fallbackDataDir := t.TempDir()
	if _, keyErr := LoadOrCreateDataSecret(fallbackDataDir, webSessionKeyFilename, 32, false); keyErr != nil {
		t.Fatal(keyErr)
	}
	t.Setenv("XTWIN_WEB_SESSION_KEY", "too-short")
	failClosedCfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: fallbackDataDir},
		Web: config.WebConfig{
			Enabled:   true,
			PublicURL: "https://xtwin.example.com",
		},
	}
	if got := MintWorkspaceActionConfirmURL(failClosedCfg, store.Approval{
		ID:                "APR-102",
		TargetFingerprint: "fp-short-key",
	}, time.Hour); got != "" {
		t.Fatalf("expected MintWorkspaceActionConfirmURL to fail closed when XTWIN_WEB_SESSION_KEY is invalid, got %q", got)
	}
}

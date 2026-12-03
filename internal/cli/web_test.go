package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestWebLoginURLCLICommand(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "web-cli-twin")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	const secretToken = "super-secret-web-token-never-print"
	t.Setenv("XTWIN_WEB_TOKEN", secretToken)

	// 1. Default flags emit JSON with 30s TTL, /console/login?ticket=..., and zero token leakage.
	out, err := runCLIForTest(t, "web", "login-url", "--workspace", ws)
	if err != nil {
		t.Fatalf("web login-url failed: %v\nout=%s", err, out)
	}
	if strings.Contains(out, secretToken) {
		t.Fatalf("XTWIN_WEB_TOKEN leaked into web login-url output: %s", out)
	}

	var resp struct {
		OK         bool   `json:"ok"`
		LoginURL   string `json:"login_url"`
		Path       string `json:"path"`
		ExpiresAt  string `json:"expires_at"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid JSON output: %v\nout=%s", err, out)
	}
	if !resp.OK || resp.TTLSeconds != 30 || resp.ExpiresAt == "" {
		t.Fatalf("unexpected web login-url payload: %#v", resp)
	}
	u, err := url.Parse(resp.LoginURL)
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:8080" || u.Path != "/console/login" {
		t.Fatalf("unexpected login_url %q (err=%v)", resp.LoginURL, err)
	}
	ticket := u.Query().Get("ticket")
	if ticket == "" || !strings.HasPrefix(resp.Path, "/console/login?ticket=") {
		t.Fatalf("missing ticket in login_url/path: %#v", resp)
	}

	// Verify DB stored only SHA-256 hash, never raw ticket.
	db, err := sql.Open("sqlite", filepath.Join(ws, "data", "xtwin.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var storedHash string
	if err := db.QueryRow(`SELECT ticket_hash FROM web_login_tickets LIMIT 1`).Scan(&storedHash); err != nil {
		t.Fatalf("failed querying web_login_tickets: %v", err)
	}
	if storedHash == ticket || len(storedHash) != 64 {
		t.Fatalf("expected 64-char SHA-256 ticket_hash != raw ticket, got %q", storedHash)
	}

	// 2. Wildcard --addr normalizes 0.0.0.0 to 127.0.0.1, and --ttl overrides TTL.
	outAddr, err := runCLIForTest(t, "web", "login-url", "--workspace", ws, "--addr", "0.0.0.0:9090", "--ttl", "45s")
	if err != nil {
		t.Fatalf("web login-url --addr failed: %v\nout=%s", err, outAddr)
	}
	if !strings.Contains(outAddr, "http://127.0.0.1:9090/console/login?ticket=") || !strings.Contains(outAddr, `"ttl_seconds": 45`) && !strings.Contains(outAddr, `"ttl_seconds":45`) {
		t.Fatalf("unexpected normalized addr output:\n%s", outAddr)
	}

	// 3. Explicit --base-url override works.
	outBase, err := runCLIForTest(t, "web", "login-url", "--workspace", ws, "--base-url", "https://console.internal.test:8443/")
	if err != nil {
		t.Fatalf("web login-url --base-url failed: %v\nout=%s", err, outBase)
	}
	if !strings.Contains(outBase, "https://console.internal.test:8443/console/login?ticket=") {
		t.Fatalf("unexpected --base-url output:\n%s", outBase)
	}

	// 4. Invalid --ttl or --base-url fails cleanly with ErrParamInvalid.
	if _, err := runCLIForTest(t, "web", "login-url", "--workspace", ws, "--ttl", "0s"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for --ttl 0s, got %v", err)
	}
	if _, err := runCLIForTest(t, "web", "login-url", "--workspace", ws, "--base-url", "ftp://bad"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for bad --base-url, got %v", err)
	}
	// Ensure config.yaml web.addr is used if set.
	cfgPath := filepath.Join(ws, "config.yaml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte("\nweb:\n  enabled: true\n  addr: 127.0.0.1:7777\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	outCfg, err := runCLIForTest(t, "web", "login-url", "--workspace", ws)
	if err != nil {
		t.Fatalf("web login-url with config addr failed: %v\nout=%s", err, outCfg)
	}
	if !strings.Contains(outCfg, "http://127.0.0.1:7777/console/login?ticket=") {
		t.Fatalf("expected config web.addr 127.0.0.1:7777 in output:\n%s", outCfg)
	}
}

func TestWebTokenCLISubcommand(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "web-token-twin")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	const envTok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("XTWIN_WEB_TOKEN", envTok)

	outMasked, err := runCLIForTest(t, "web", "token", "--workspace", ws)
	if err != nil {
		t.Fatalf("web token failed: %v\nout=%s", err, outMasked)
	}
	if strings.Contains(outMasked, envTok) {
		t.Fatalf("expected default web token output to mask raw token, got:\n%s", outMasked)
	}

	outRevealed, err := runCLIForTest(t, "web", "token", "--workspace", ws, "--reveal")
	if err != nil {
		t.Fatalf("web token --reveal failed: %v\nout=%s", err, outRevealed)
	}
	var resp struct {
		OK         bool   `json:"ok"`
		Configured bool   `json:"configured"`
		Token      string `json:"token"`
	}
	if err := json.Unmarshal([]byte(outRevealed), &resp); err != nil {
		t.Fatalf("invalid JSON from web token --reveal: %v\nout=%s", err, outRevealed)
	}
	if !resp.OK || !resp.Configured || resp.Token != envTok {
		t.Fatalf("unexpected web token --reveal payload: %+v", resp)
	}
}

type noopServeableChannel struct {
	name string
}

func (n *noopServeableChannel) Name() string { return n.name }
func (n *noopServeableChannel) Send(_ context.Context, _ string, _ string, _ map[string]string) error {
	return nil
}
func (n *noopServeableChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: n.name, Kind: "channel", State: sdk.HealthHealthy}
}
func (n *noopServeableChannel) Listen(_ context.Context, _ func(context.Context, sdk.Event)) error {
	return nil
}

func TestHandleInboundActionSelectedOptionAndEngineFallbackMinter(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	dataDir := filepath.Join(ws, "data")
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "ws-serve-opt", DataDir: dataDir, TaskIDPrefix: "S"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Web:       config.WebConfig{Enabled: true, PublicURL: "https://console.internal.test"},
	}
	if _, err := web.LoadOrCreateDataSecret(dataDir, ".web-session-key", 32, false); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dataDir, "S", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	// Construct Engine without explicit SetActionConfirmURLMinter to verify built-in .web-session-key fallback!
	eng := kernel.NewEngine(cfg, st, host)

	apr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Select region", kernel.ApprovalPayload{
		Prompt:   "deploy service",
		Question: "Target region?",
		Options:  []string{"us-east", "ap-south"},
	}, "telegram", "1001")
	if err != nil {
		t.Fatal(err)
	}
	fallbackConfirmURL := eng.MintActionConfirmURL(apr)
	if !strings.HasPrefix(fallbackConfirmURL, "https://console.internal.test/act/") {
		t.Fatalf("expected Engine fallback MintActionConfirmURL to use persisted .web-session-key, got %q", fallbackConfirmURL)
	}

	// Verify serve.go handleInboundAction forwards selected_option_index to Engine.HandleAction!
	handleInboundAction(ctx, eng, &noopServeableChannel{name: "telegram"}, sdk.Event{
		ID:       "tg:cb:1",
		Channel:  "telegram",
		ActorID:  "u_owner",
		ThreadID: "1001",
		Kind:     "action",
		Metadata: map[string]string{
			"approval_id":           apr.ID,
			"action":                "approve",
			"callback_token":        "1001:42",
			"selected_option_index": "1",
		},
	})
	updated, err := st.GetApproval(ctx, apr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != store.ApprovalApproved {
		t.Fatalf("expected handleInboundAction with selected_option_index=1 to approve %s, got %s", apr.ID, updated.Status)
	}
}

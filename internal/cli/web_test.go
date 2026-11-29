package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/pkg/errcode"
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

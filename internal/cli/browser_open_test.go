package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func stubBrowserOpener(t *testing.T, fn func(ctx context.Context, rawURL string) error) {
	t.Helper()
	prev := openBrowserFunc
	openBrowserFunc = fn
	t.Cleanup(func() {
		openBrowserFunc = prev
	})
}

func stubBrowserEnv(t *testing.T, goos string, env map[string]string, startFn func(ctx context.Context, bin string, args ...string) error) {
	t.Helper()
	prevGOOS := browserGOOS
	prevGetenv := browserGetenv
	prevStart := browserStartCmd

	browserGOOS = goos
	browserGetenv = func(k string) string {
		if env == nil {
			return ""
		}
		return env[k]
	}
	browserStartCmd = startFn

	t.Cleanup(func() {
		browserGOOS = prevGOOS
		browserGetenv = prevGetenv
		browserStartCmd = prevStart
	})
}

func TestDefaultOpenBrowserCrossPlatformCommands(t *testing.T) {
	const testURL = "http://127.0.0.1:8080/console/login?ticket=sample"

	cases := []struct {
		name     string
		goos     string
		env      map[string]string
		wantBin  string
		wantArgs []string
	}{
		{
			name:     "darwin uses open",
			goos:     "darwin",
			wantBin:  "open",
			wantArgs: []string{testURL},
		},
		{
			name:     "linux with DISPLAY uses xdg-open",
			goos:     "linux",
			env:      map[string]string{"DISPLAY": ":0"},
			wantBin:  "xdg-open",
			wantArgs: []string{testURL},
		},
		{
			name:     "linux with WAYLAND_DISPLAY uses xdg-open",
			goos:     "linux",
			env:      map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
			wantBin:  "xdg-open",
			wantArgs: []string{testURL},
		},
		{
			name:     "windows uses rundll32 FileProtocolHandler",
			goos:     "windows",
			wantBin:  "rundll32",
			wantArgs: []string{"url.dll,FileProtocolHandler", testURL},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBin string
			var gotArgs []string
			stubBrowserEnv(t, tc.goos, tc.env, func(_ context.Context, bin string, args ...string) error {
				gotBin = bin
				gotArgs = append([]string(nil), args...)
				return nil
			})

			if err := defaultOpenBrowser(context.Background(), testURL); err != nil {
				t.Fatalf("defaultOpenBrowser failed: %v", err)
			}
			if gotBin != tc.wantBin {
				t.Fatalf("expected bin %q, got %q", tc.wantBin, gotBin)
			}
			if len(gotArgs) != len(tc.wantArgs) {
				t.Fatalf("expected args %v, got %v", tc.wantArgs, gotArgs)
			}
			for i := range tc.wantArgs {
				if gotArgs[i] != tc.wantArgs[i] {
					t.Fatalf("arg[%d]: expected %q, got %q", i, tc.wantArgs[i], gotArgs[i])
				}
			}
		})
	}
}

func TestDefaultOpenBrowserHeadlessAndFallback(t *testing.T) {
	const testURL = "http://127.0.0.1:8080/console/login?ticket=sample"

	t.Run("linux without DISPLAY or WAYLAND_DISPLAY returns non-fatal headless notice", func(t *testing.T) {
		called := false
		stubBrowserEnv(t, "linux", map[string]string{}, func(_ context.Context, _ string, _ ...string) error {
			called = true
			return nil
		})
		res := openBrowserWithFallback(context.Background(), testURL)
		if called {
			t.Fatal("expected launcher not to be invoked on headless linux")
		}
		if res.Opened {
			t.Fatal("expected Opened=false on headless linux")
		}
		if !strings.Contains(res.Notice, "headless Linux") || !strings.Contains(res.Notice, "manually") {
			t.Fatalf("unexpected fallback notice: %q", res.Notice)
		}
	})

	t.Run("CI=true skips browser launch cleanly", func(t *testing.T) {
		called := false
		stubBrowserEnv(t, "darwin", map[string]string{"CI": "true"}, func(_ context.Context, _ string, _ ...string) error {
			called = true
			return nil
		})
		res := openBrowserWithFallback(context.Background(), testURL)
		if called {
			t.Fatal("expected launcher not to be invoked in CI")
		}
		if res.Opened || !strings.Contains(res.Notice, "CI environment") {
			t.Fatalf("unexpected CI fallback result: %+v", res)
		}
	})

	t.Run("unsupported OS returns non-fatal fallback notice", func(t *testing.T) {
		stubBrowserEnv(t, "plan9", map[string]string{}, func(_ context.Context, _ string, _ ...string) error {
			return nil
		})
		res := openBrowserWithFallback(context.Background(), testURL)
		if res.Opened || !strings.Contains(res.Notice, "unsupported on plan9") {
			t.Fatalf("unexpected unsupported OS fallback result: %+v", res)
		}
	})

	t.Run("invalid URL rejected by validateBrowserURL", func(t *testing.T) {
		for _, bad := range []string{"", "ftp://127.0.0.1:8080", "http://127.0.0.1:8080\nfoo"} {
			if _, err := validateBrowserURL(bad); !errors.Is(err, errcode.ErrParamInvalid) {
				t.Fatalf("expected ErrParamInvalid for %q, got %v", bad, err)
			}
		}
	})
}

func TestWebOpenCLICommand(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "web-open-twin")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	const secretToken = "super-secret-web-open-token-never-print"
	t.Setenv("XTWIN_WEB_TOKEN", secretToken)

	var openedURL string
	stubBrowserOpener(t, func(_ context.Context, rawURL string) error {
		openedURL = rawURL
		return nil
	})

	out, err := runCLIForTest(t, "web", "open", "--workspace", ws, "--base-url", "https://console.example.test:8443/", "--tab", "#approvals")
	if err != nil {
		t.Fatalf("web open failed: %v\nout=%s", err, out)
	}
	if strings.Contains(out, secretToken) {
		t.Fatalf("XTWIN_WEB_TOKEN leaked into web open output: %s", out)
	}

	var resp struct {
		OK               bool   `json:"ok"`
		Opened           bool   `json:"opened"`
		URL              string `json:"url"`
		Path             string `json:"path"`
		Tab              string `json:"tab"`
		ExpiresAt        string `json:"expires_at"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
		Notice           string `json:"notice"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid JSON from web open: %v\nout=%s", err, out)
	}
	if !resp.OK || !resp.Opened || resp.ExpiresInSeconds != 30 || resp.ExpiresAt == "" || resp.Tab != "approvals" {
		t.Fatalf("unexpected web open payload: %+v", resp)
	}
	if resp.URL != openedURL {
		t.Fatalf("expected opened URL %q to match JSON url %q", openedURL, resp.URL)
	}
	parsed, err := url.Parse(resp.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "console.example.test:8443" || parsed.Path != "/console/login" {
		t.Fatalf("unexpected web open URL: %q (err=%v)", resp.URL, err)
	}
	if parsed.Query().Get("ticket") == "" || parsed.Query().Get("tab") != "approvals" {
		t.Fatalf("expected ticket and tab=approvals query params in %q", resp.URL)
	}

	// Headless fallback returns structured JSON with opened=false and a clean notice.
	stubBrowserOpener(t, func(_ context.Context, _ string) error {
		return &browserHeadlessError{reason: "CI environment detected"}
	})
	fallbackOut, err := runCLIForTest(t, "web", "open", "--workspace", ws)
	if err != nil {
		t.Fatalf("web open headless fallback failed: %v\nout=%s", err, fallbackOut)
	}
	var fallbackResp struct {
		OK               bool   `json:"ok"`
		Opened           bool   `json:"opened"`
		URL              string `json:"url"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
		Notice           string `json:"notice"`
	}
	if err := json.Unmarshal([]byte(fallbackOut), &fallbackResp); err != nil {
		t.Fatalf("invalid fallback JSON: %v\nout=%s", err, fallbackOut)
	}
	if !fallbackResp.OK || fallbackResp.Opened || fallbackResp.URL == "" || fallbackResp.ExpiresInSeconds != 30 || !strings.Contains(fallbackResp.Notice, "CI environment") {
		t.Fatalf("unexpected headless web open payload: %+v", fallbackResp)
	}

	// Invalid --tab fails cleanly with ErrParamInvalid.
	if _, err := runCLIForTest(t, "web", "open", "--workspace", ws, "--tab", "bad/tab"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid --tab, got %v", err)
	}
}

func TestHubOpenCLICommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const secretHubToken = "super-secret-hub-open-token-never-print"
	t.Setenv("XTWIN_HUB_TOKEN", secretHubToken)

	var openedURL string
	stubBrowserOpener(t, func(_ context.Context, rawURL string) error {
		openedURL = rawURL
		return nil
	})

	out, err := runCLIForTest(t, "hub", "open", "--base-url", "http://127.0.0.1:8070/")
	if err != nil {
		t.Fatalf("hub open failed: %v\nout=%s", err, out)
	}
	if strings.Contains(out, secretHubToken) {
		t.Fatalf("XTWIN_HUB_TOKEN leaked into hub open output: %s", out)
	}

	var resp struct {
		OK               bool   `json:"ok"`
		Opened           bool   `json:"opened"`
		URL              string `json:"url"`
		Path             string `json:"path"`
		ExpiresAt        string `json:"expires_at"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid JSON from hub open: %v\nout=%s", err, out)
	}
	if !resp.OK || !resp.Opened || resp.ExpiresInSeconds != 30 || resp.ExpiresAt == "" {
		t.Fatalf("unexpected hub open payload: %+v", resp)
	}
	if resp.URL != openedURL {
		t.Fatalf("expected opened URL %q to match JSON url %q", openedURL, resp.URL)
	}
	parsed, err := url.Parse(resp.URL)
	if err != nil || parsed.Path != "/hub/login" || parsed.Query().Get("ticket") == "" {
		t.Fatalf("unexpected hub open URL: %q (err=%v)", resp.URL, err)
	}

	// Headless fallback emits opened=false with notice and valid ticket URL.
	stubBrowserOpener(t, func(_ context.Context, _ string) error {
		return errors.New("browser launcher \"xdg-open\" not found")
	})
	fallbackOut, err := runCLIForTest(t, "hub", "open")
	if err != nil {
		t.Fatalf("hub open fallback failed: %v\nout=%s", err, fallbackOut)
	}
	var fallbackResp struct {
		OK               bool   `json:"ok"`
		Opened           bool   `json:"opened"`
		URL              string `json:"url"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
		Notice           string `json:"notice"`
	}
	if err := json.Unmarshal([]byte(fallbackOut), &fallbackResp); err != nil {
		t.Fatalf("invalid hub open fallback JSON: %v\nout=%s", err, fallbackOut)
	}
	if !fallbackResp.OK || fallbackResp.Opened || fallbackResp.URL == "" || fallbackResp.ExpiresInSeconds != 30 || fallbackResp.Notice == "" {
		t.Fatalf("unexpected hub open fallback payload: %+v", fallbackResp)
	}
}

func reserveFreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed reserving loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestServeOpenImpliesWebAndAutoMintsLoginTicket(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "serve-open-twin")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	const secretToken = "super-secret-serve-open-token"
	t.Setenv("XTWIN_WEB_TOKEN", secretToken)
	t.Setenv("XTWIN_LOG_CONSOLE", "0")

	addr := reserveFreeLoopbackAddr(t)
	// Write web.enabled: false with explicit web.addr to prove --open itself implies --web.
	cfgPath := filepath.Join(ws, "config.yaml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte("\nweb:\n  enabled: false\n  addr: "+addr+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu        sync.Mutex
		openedURL string
	)
	stubBrowserOpener(t, func(_ context.Context, rawURL string) error {
		mu.Lock()
		openedURL = rawURL
		mu.Unlock()
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		return nil
	})

	cmd := NewRootCmd()
	var stderrBuf bytes.Buffer
	cmd.SetErr(&stderrBuf)
	cmd.SetArgs([]string{"serve", "--workspace", ws, "--open"})

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("serve --open returned error: %v\nstderr=%s", err, stderrBuf.String())
	}

	mu.Lock()
	gotURL := openedURL
	mu.Unlock()
	if gotURL == "" {
		t.Fatalf("expected serve --open to invoke browser opener; stderr=%s", stderrBuf.String())
	}
	parsed, err := url.Parse(gotURL)
	if err != nil || parsed.Host != addr || parsed.Path != "/console/login" || parsed.Query().Get("ticket") == "" {
		t.Fatalf("unexpected serve --open login URL %q (want host %s, err=%v)", gotURL, addr, err)
	}
	if strings.Contains(stderrBuf.String(), secretToken) {
		t.Fatalf("XTWIN_WEB_TOKEN leaked into serve --open stderr: %s", stderrBuf.String())
	}
	if !strings.Contains(stderrBuf.String(), "Opened Web Console in default browser") {
		t.Fatalf("expected helpful open message in stderr, got: %s", stderrBuf.String())
	}

	// Verify ticket was persisted in SQLite web_login_tickets table.
	db, err := sql.Open("sqlite", filepath.Join(ws, "data", "xtwin.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM web_login_tickets`).Scan(&count); err != nil {
		t.Fatalf("failed querying web_login_tickets: %v", err)
	}
	if count < 1 {
		t.Fatalf("expected at least 1 persisted web login ticket, got %d", count)
	}
}

func TestHubServeOpenAutoMintsLoginTicketAndHandlesFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const secretHubToken = "super-secret-hub-serve-token"
	t.Setenv("XTWIN_HUB_TOKEN", secretHubToken)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu        sync.Mutex
		openedURL string
	)
	stubBrowserOpener(t, func(_ context.Context, rawURL string) error {
		mu.Lock()
		openedURL = rawURL
		mu.Unlock()
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		return &browserHeadlessError{reason: "CI environment detected"}
	})

	cmd := NewRootCmd()
	var stderrBuf bytes.Buffer
	cmd.SetErr(&stderrBuf)
	cmd.SetArgs([]string{"hub", "serve", "--addr", "127.0.0.1:0", "--open"})

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("hub serve --open returned error: %v\nstderr=%s", err, stderrBuf.String())
	}

	mu.Lock()
	gotURL := openedURL
	mu.Unlock()
	if gotURL == "" {
		t.Fatalf("expected hub serve --open to invoke browser opener; stderr=%s", stderrBuf.String())
	}
	parsed, err := url.Parse(gotURL)
	if err != nil || parsed.Path != "/hub/login" || parsed.Query().Get("ticket") == "" {
		t.Fatalf("unexpected hub serve --open URL %q (err=%v)", gotURL, err)
	}
	stderrStr := stderrBuf.String()
	if strings.Contains(stderrStr, secretHubToken) {
		t.Fatalf("XTWIN_HUB_TOKEN leaked into hub serve --open stderr: %s", stderrStr)
	}
	if !strings.Contains(stderrStr, "browser auto-open skipped") {
		t.Fatalf("expected non-fatal fallback notice in hub serve stderr, got:\n%s", stderrStr)
	}
}

package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestPWAManifestAndHeaders(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/manifest.webmanifest", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertSecurityHeaders(t, rec.Result().Header, "manifest.webmanifest")

	ct := strings.ToLower(rec.Header().Get("Content-Type"))
	if !strings.Contains(ct, "application/manifest+json") {
		t.Fatalf("expected Content-Type containing application/manifest+json, got %q", ct)
	}

	var manifest struct {
		Name            string `json:"name"`
		ShortName       string `json:"short_name"`
		Display         string `json:"display"`
		StartURL        string `json:"start_url"`
		ThemeColor      string `json:"theme_color"`
		BackgroundColor string `json:"background_color"`
		Icons           []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
			Type  string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("manifest.webmanifest must be valid JSON: %v body=%s", err, rec.Body.String())
	}
	if manifest.Name != "XTwin Console" || manifest.ShortName != "XTwin" {
		t.Fatalf("unexpected manifest identity: %+v", manifest)
	}
	if manifest.Display != "standalone" || manifest.StartURL != "/" {
		t.Fatalf("unexpected manifest display/start_url: %+v", manifest)
	}
	if strings.TrimSpace(manifest.ThemeColor) == "" || strings.TrimSpace(manifest.BackgroundColor) == "" {
		t.Fatalf("expected non-empty theme_color and background_color, got %+v", manifest)
	}
	foundFavicon := false
	for _, ic := range manifest.Icons {
		if ic.Src == "/favicon.svg" && ic.Type == "image/svg+xml" {
			foundFavicon = true
			break
		}
	}
	if !foundFavicon {
		t.Fatalf("expected manifest icon referencing /favicon.svg (image/svg+xml), got %+v", manifest.Icons)
	}

	iconRec := httptest.NewRecorder()
	h.ServeHTTP(iconRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/favicon.svg", http.NoBody))
	if iconRec.Code != http.StatusOK || !strings.Contains(iconRec.Body.String(), "<svg") {
		t.Fatalf("expected 200 SVG for /favicon.svg, got %d", iconRec.Code)
	}
}

func TestPWAServiceWorkerHeadersAndNoAPICacheInvariant(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/sw.js", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sw.js failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertSecurityHeaders(t, rec.Result().Header, "sw.js")

	ct := strings.ToLower(rec.Header().Get("Content-Type"))
	if !strings.Contains(ct, "application/javascript") {
		t.Fatalf("expected Content-Type containing application/javascript, got %q", ct)
	}
	cc := strings.ToLower(rec.Header().Get("Cache-Control"))
	if !strings.Contains(cc, "no-cache") {
		t.Fatalf("expected /sw.js Cache-Control to include no-cache, got %q", cc)
	}

	body := rec.Body.String()
	for _, required := range []string{
		`"/api/"`,
		`"/auth/"`,
		`"/console/login"`,
		`"ticket"`,
		`addEventListener("install"`,
		`skipWaiting()`,
		`addEventListener("activate"`,
		`clients.claim()`,
		`addEventListener("notificationclick"`,
		`"approvals"`,
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("sw.js missing required security/lifecycle directive %q", required)
		}
	}

	// Security invariant: sw.js must NEVER cache or intercept authenticated/API traffic.
	lowerBody := strings.ToLower(body)
	for _, forbidden := range []string{
		"caches.open",
		"cache.put",
		"cache.add(",
		"cache.addall",
		"respondwith(",
	} {
		if strings.Contains(lowerBody, forbidden) {
			t.Fatalf("sw.js must remain strictly network-only without %q", forbidden)
		}
	}
}

func TestPWAIndexLinksModuleGraphAndStrictCSP(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	h := srv.Handler()

	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", http.NoBody))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: status=%d", htmlRec.Code)
	}
	assertSecurityHeaders(t, htmlRec.Result().Header, "index.html")

	html := htmlRec.Body.String()
	for _, want := range []string{
		`<link rel="manifest" href="/manifest.webmanifest"`,
		`<meta name="theme-color"`,
		`id="btn-notify"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing PWA element %q", want)
		}
	}

	lowerHTML := strings.ToLower(html)
	if regexp.MustCompile(`\son[a-z]+\s*=`).MatchString(lowerHTML) {
		t.Fatalf("index.html must not contain inline on* handlers under strict CSP")
	}
	if strings.Contains(lowerHTML, "<style") || regexp.MustCompile(`\sstyle\s*=`).MatchString(lowerHTML) {
		t.Fatalf("index.html must not contain inline styles under strict CSP")
	}
	scriptTags := regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`).FindAllString(html, -1)
	if len(scriptTags) != 1 || !strings.Contains(scriptTags[0], `src="/app.js"`) {
		t.Fatalf("index.html must keep single external /app.js script tag, got %v", scriptTags)
	}

	jsGraph := readEmbeddedStaticGraph(t, h, "/app.js")
	for _, want := range []string{
		"/* /js/pwa.js */",
		"createPWAController",
		`"/sw.js"`,
		"Notification.requestPermission",
		"localStorage",
		"approval.created",
		"btn_alerts_enable",
		"notify_approval_title",
	} {
		if !strings.Contains(jsGraph, want) {
			t.Fatalf("app.js ES module graph missing PWA wiring %q", want)
		}
	}
}

func TestPWAStaticEndpointsConcurrentAccess(t *testing.T) {
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	h := srv.Handler()

	paths := []string{"/", "/manifest.webmanifest", "/sw.js", "/js/pwa.js", "/favicon.svg"}
	var wg sync.WaitGroup
	errCh := make(chan string, len(paths)*4)
	for i := 0; i < 4; i++ {
		for _, p := range paths {
			wg.Add(1)
			go func(target string) {
				defer wg.Done()
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+target, http.NoBody))
				if rec.Code != http.StatusOK {
					errCh <- target + " returned non-200"
				}
			}(p)
		}
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

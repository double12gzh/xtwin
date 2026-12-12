package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/discovery"
)

func TestHandleHostWorkspacesAuthAndPeerProjection(t *testing.T) {
	t.Setenv("XTWIN_TEST_PEERS_TOKEN", "peer-test-secret-token")
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:8080", "XTWIN_TEST_PEERS_TOKEN")

	srv.opts.DiscoverPeersFunc = func(_ context.Context) (*discovery.Report, error) {
		return &discovery.Report{
			Count: 2,
			Workspaces: []discovery.WorkspaceInfo{
				{
					Alias:        "test",
					Name:         "test-web",
					ServiceLabel: "io.xtwin.test-web",
					Preset:       "solo",
					RuntimeDir:   "/tmp/other-path",
					Web: discovery.WebInfo{
						Enabled:   true,
						Addr:      "127.0.0.1:8080",
						URL:       "http://127.0.0.1:8080",
						HealthzOK: true,
					},
					Service: discovery.ServiceInfo{Running: true},
				},
				{
					Alias:        "peer2",
					Name:         "peer2-ws",
					ServiceLabel: "io.xtwin.peer2",
					Preset:       "team",
					RuntimeDir:   "/secret/runtime/should-not-leak",
					SourceDir:    "/secret/source/should-not-leak",
					Web: discovery.WebInfo{
						Enabled:   true,
						Addr:      "127.0.0.1:8790",
						URL:       "http://127.0.0.1:8790",
						HealthzOK: true,
					},
					Service: discovery.ServiceInfo{Running: true},
				},
			},
		}, nil
	}

	// Unauthenticated request must fail with 401.
	reqUnauth := httptest.NewRequest(http.MethodGet, routeV1HostWorkspaces, nil)
	reqUnauth.Host = "127.0.0.1:8080"
	recUnauth := httptest.NewRecorder()
	srv.handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", recUnauth.Code)
	}

	// Authenticated request returns non-secret peer list only.
	req := httptest.NewRequest(http.MethodGet, routeV1HostWorkspaces, nil)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Authorization", "Bearer peer-test-secret-token")
	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "should-not-leak") {
		t.Fatalf("peer filesystem paths leaked in single-workspace endpoint: %s", body)
	}

	var parsed struct {
		Enabled    bool                `json:"enabled"`
		Count      int                 `json:"count"`
		Workspaces []peerWorkspaceView `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !parsed.Enabled || parsed.Count != 2 {
		t.Fatalf("unexpected peer response: %+v", parsed)
	}

	// Explicit discover_peers=false disables discovery cleanly.
	disabled := false
	srv.currentConfig().Web.DiscoverPeers = &disabled
	recDisabled := httptest.NewRecorder()
	srv.handler.ServeHTTP(recDisabled, req)
	var parsedDisabled struct {
		Enabled bool `json:"enabled"`
		Count   int  `json:"count"`
	}
	if err := json.Unmarshal(recDisabled.Body.Bytes(), &parsedDisabled); err != nil {
		t.Fatalf("invalid disabled JSON: %v", err)
	}
	if recDisabled.Code != http.StatusOK || parsedDisabled.Enabled || parsedDisabled.Count != 0 {
		t.Fatalf("expected disabled peer discovery response, got %d body=%s", recDisabled.Code, recDisabled.Body.String())
	}
}

package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/store"
)

func TestDiscoverPlistRegistryManifestDeepAndConflicts(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "bin", "xtwin")
	oldBinPath := filepath.Join(home, "bin", "xtwin-old")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBinPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Spin up loopback healthz test server for wsAlpha.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	webAddr := strings.TrimPrefix(srv.URL, "http://")

	wsAlpha := filepath.Join(home, ".xtwin", "xtwin-workspace-alpha")
	srcAlpha := filepath.Join(home, "src", "alpha")
	wsBeta := filepath.Join(home, "custom", "beta-ws")

	writeMinimalWorkspace := func(dir, name, label, addr string) {
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o750); err != nil {
			t.Fatal(err)
		}
		cfg := "version: \"1\"\npreset: solo\nworkspace:\n  name: " + name + "\n  service_label: " + label + "\n  data_dir: ./data\n  log_dir: ./logs\nexecutor:\n  type: echo\nroles:\n  default: assistant\nagents:\n  assistant:\n    route_prefix: /ask\nweb:\n  enabled: true\n  addr: " + addr + "\n"
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeMinimalWorkspace(wsAlpha, "alpha-ws", "io.xtwin.alpha", webAddr)
	writeMinimalWorkspace(wsBeta, "beta-ws", "io.xtwin.beta", webAddr) // intentional port_collision!

	// Write release manifest for alpha with source_root.
	manifestBytes, _ := json.Marshal(map[string]any{
		"workspace_name": "alpha-ws",
		"source_root":    srcAlpha,
		"files":          map[string]string{},
	})
	if err := os.WriteFile(filepath.Join(wsAlpha, releaseManifestName), manifestBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Populate SQLite DB for alpha so Deep stats verify pending approvals.
	st, err := store.Open(context.Background(), filepath.Join(wsAlpha, "data"), "T", "AUTO_LOW_RISK", "echo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateApproval(context.Background(), store.Approval{
		Kind:        "task_dispatch",
		TargetAgent: "assistant",
		Subject:     "git_push",
		PayloadJSON: `{"task_id":"T-1"}`,
		Status:      store.ApprovalPending,
		RequestID:   "req-1",
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Write macOS plist for alpha pointing to oldBinPath (BinaryStale = true).
	laDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(laDir, 0o750); err != nil {
		t.Fatal(err)
	}
	specAlpha, err := service.BuildSpecWithHome("darwin", "io.xtwin.alpha", oldBinPath, wsAlpha, filepath.Join(wsAlpha, "logs"), home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specAlpha.ServiceFile, []byte(specAlpha.Content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Register beta in ~/.xtwin/workspaces.yaml.
	regYAML := "workspaces:\n  - alias: beta\n    runtime_dir: ~/custom/beta-ws\n    source_dir: ~/src/beta\n"
	if err := os.WriteFile(filepath.Join(home, ".xtwin", registryFilename), []byte(regYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := Discover(context.Background(), Options{
		HomeDir:       home,
		GOOS:          "darwin",
		CurrentBinary: binPath,
		ProbeWeb:      true,
		Deep:          true,
		HTTPClient:    srv.Client(),
		StatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			if spec.Label == "io.xtwin.alpha" {
				return map[string]any{
					"installed":    true,
					"running":      true,
					"pid":          9001,
					"service_file": spec.ServiceFile,
					"detail":       "launchd agent running",
				}
			}
			return map[string]any{
				"installed": false,
				"running":   false,
				"detail":    "not installed",
			}
		},
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if rep.Count != 2 || rep.RunningCount != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
	if len(rep.Conflicts) != 1 || rep.Conflicts[0].Kind != "port_collision" {
		t.Fatalf("expected 1 port_collision conflict, got %+v", rep.Conflicts)
	}

	var foundAlpha, foundBeta WorkspaceInfo
	for _, ws := range rep.Workspaces {
		switch ws.Alias {
		case "alpha":
			foundAlpha = ws
		case "beta":
			foundBeta = ws
		}
	}
	if foundAlpha.SourceDir == "" || !strings.HasSuffix(foundAlpha.SourceDir, filepath.Join("src", "alpha")) {
		t.Fatalf("expected alpha SourceDir from manifest, got %q", foundAlpha.SourceDir)
	}
	if !foundAlpha.Service.BinaryStale || foundAlpha.Service.PID != 9001 {
		t.Fatalf("expected stale binary + PID 9001 on alpha, got %+v", foundAlpha.Service)
	}
	if !foundAlpha.Web.HealthzOK {
		t.Fatalf("expected alpha healthz_ok=true, got %+v", foundAlpha.Web)
	}
	if foundAlpha.Deep == nil || foundAlpha.Deep.PendingApprovals != 1 || foundAlpha.Deep.AttentionTotal != 1 {
		t.Fatalf("expected 1 pending approval in deep summary, got %+v", foundAlpha.Deep)
	}
	if foundBeta.SourceDir == "" || !strings.HasSuffix(foundBeta.SourceDir, filepath.Join("src", "beta")) {
		t.Fatalf("expected beta SourceDir from registry, got %q", foundBeta.SourceDir)
	}

	resolved, err := ResolveAlias(context.Background(), "@alpha", Options{
		HomeDir: home,
		GOOS:    "darwin",
		StatusFunc: func(_ context.Context, _ service.Spec) map[string]any {
			return map[string]any{}
		},
	})
	if err != nil || resolved.Alias != "alpha" {
		t.Fatalf("ResolveAlias(@alpha) failed: %+v err=%v", resolved, err)
	}
	if _, err := ResolveAlias(context.Background(), "@missing", Options{HomeDir: home, GOOS: "darwin"}); err == nil {
		t.Fatal("expected error resolving unknown alias")
	}
}

func TestParseSystemdUnitSeed(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "io.xtwin.demo.service")
	content := "[Unit]\nDescription=XTwin Demo\n[Service]\nExecStart=/usr/local/bin/xtwin serve --workspace \"/opt/xtwin/demo ws\"\n"
	if err := os.WriteFile(unitPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	seed, ok := parseSystemdUnitSeed(unitPath)
	if !ok {
		t.Fatal("expected parseSystemdUnitSeed to match ExecStart")
	}
	if seed.LabelHint != "io.xtwin.demo" || seed.BinaryPath != "/usr/local/bin/xtwin" || seed.RuntimeDir != "/opt/xtwin/demo ws" {
		t.Fatalf("unexpected parsed systemd seed: %+v", seed)
	}

	home := t.TempDir()
	spacedBin := filepath.Join(home, "my app", "xtwin")
	spacedWS := filepath.Join(home, "demo ws")
	spacedSpec, err := service.BuildSpecWithHome("linux", "io.xtwin.spaced", spacedBin, spacedWS, filepath.Join(spacedWS, "logs"), home)
	if err != nil {
		t.Fatalf("BuildSpecWithHome linux failed: %v", err)
	}
	if _, err := service.InstallWithHome(context.Background(), spacedSpec, false, false, home); err != nil {
		t.Fatalf("InstallWithHome linux failed: %v", err)
	}
	spacedSeed, ok := parseSystemdUnitSeed(spacedSpec.ServiceFile)
	if !ok {
		t.Fatalf("expected parseSystemdUnitSeed to parse generated spaced systemd unit:\n%s", spacedSpec.Content)
	}
	if spacedSeed.LabelHint != "io.xtwin.spaced" || spacedSeed.BinaryPath != spacedBin || spacedSeed.RuntimeDir != spacedWS {
		t.Fatalf("unexpected round-tripped systemd seed: %+v", spacedSeed)
	}
}

func TestDiscoverIgnoresHubServiceDaemon(t *testing.T) {
	home := t.TempDir()
	hubSpec, err := service.BuildHubSpecWithHome("darwin", "/usr/local/bin/xtwin", "127.0.0.1:8070", false, home)
	if err != nil {
		t.Fatalf("BuildHubSpecWithHome failed: %v", err)
	}
	if _, err := service.InstallWithHome(context.Background(), hubSpec, false, false, home); err != nil {
		t.Fatalf("InstallWithHome hub failed: %v", err)
	}

	rep, err := Discover(context.Background(), Options{
		HomeDir: home,
		GOOS:    "darwin",
		StatusFunc: func(_ context.Context, _ service.Spec) map[string]any {
			return map[string]any{}
		},
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if rep.Count != 0 || len(rep.Workspaces) != 0 {
		t.Fatalf("expected Hub daemon to be ignored by workspace discovery, got count=%d workspaces=%+v", rep.Count, rep.Workspaces)
	}
}

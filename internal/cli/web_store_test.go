package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
)

func TestWebLoginURLUsesWorkspaceStoreFactory(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
workspace:
  name: pg-ws
store:
  driver: postgres
  dsn_env: XTWIN_TEST_MISSING_PG_DSN
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    description: test
executor:
  type: echo
`
	cfgPath := filepath.Join(ws, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XTWIN_TEST_MISSING_PG_DSN", "")

	a := &app{workspaceDir: ws, configPath: cfgPath}
	cmd := a.newWebCmd()
	cmd.SetArgs([]string{"login-url"})
	err := cmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("expected web login-url to fail when store.driver=postgres has empty DSN")
	}
	if !strings.Contains(err.Error(), "XTWIN_TEST_MISSING_PG_DSN") {
		t.Fatalf("expected missing postgres DSN error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "data", "xtwin.db")); !os.IsNotExist(statErr) {
		t.Fatalf("web login-url must NOT create SQLite file when store.driver=postgres")
	}

	// Verify openWorkspaceStore defaults cleanly to SQLite.
	soloCfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "solo-data"), TaskIDPrefix: "T"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Executor:  config.ExecutorConfig{Type: "echo"},
		Store:     config.StoreConfig{Driver: config.StoreDriverSQLite},
	}
	st, err := openWorkspaceStore(context.Background(), soloCfg)
	if err != nil {
		t.Fatalf("openWorkspaceStore sqlite failed: %v", err)
	}
	defer func() { _ = st.Close() }()
	if st.BackendName() != "sqlite" {
		t.Fatalf("expected sqlite backend, got %q", st.BackendName())
	}
}

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreConfigDefaultsEnvAndValidation(t *testing.T) {
	ws := t.TempDir()
	baseYAML := `version: "1"
preset: solo
workspace:
  name: test-ws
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
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, cfgPath)
	if err != nil {
		t.Fatalf("Load default solo config failed: %v", err)
	}
	if cfg.Store.Driver != StoreDriverSQLite {
		t.Fatalf("expected default store.driver=%q, got %q", StoreDriverSQLite, cfg.Store.Driver)
	}
	if cfg.Store.DSNEnv != DefaultPostgresDSNEnv || cfg.Store.NotifyChannel != DefaultPostgresNotifyChannel {
		t.Fatalf("unexpected store defaults: %+v", cfg.Store)
	}

	t.Setenv("XTWIN_STORE_DRIVER", "postgres")
	cfgPG, err := Load(ws, cfgPath)
	if err != nil {
		t.Fatalf("Load with XTWIN_STORE_DRIVER=postgres failed: %v", err)
	}
	if cfgPG.Store.Driver != StoreDriverPostgres {
		t.Fatalf("expected env-overridden driver=postgres, got %q", cfgPG.Store.Driver)
	}

	badDriverYAML := baseYAML + "\nstore:\n  driver: mysql\n"
	if err := os.WriteFile(cfgPath, []byte(badDriverYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XTWIN_STORE_DRIVER", "")
	if _, err := Load(ws, cfgPath); err == nil {
		t.Fatal("expected unsupported store.driver to fail validation")
	}

	badChannelYAML := baseYAML + "\nstore:\n  driver: postgres\n  notify_channel: 'bad;drop table'\n"
	if err := os.WriteFile(cfgPath, []byte(badChannelYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ws, cfgPath); err == nil {
		t.Fatal("expected invalid store.notify_channel to fail validation")
	}
}

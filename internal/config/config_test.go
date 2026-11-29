package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadSoloWorkspaceConfig(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: personal-twin
  task_id_prefix: me
roles:
  default: buddy
agents:
  buddy:
    description: My buddy
    soul_file: ./agents/buddy/SOUL.md
    route_prefix: /buddy
executor:
  type: echo
  timeout: 15s
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "agents", "buddy"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "agents", "buddy", "SOUL.md"), []byte("Be helpful."), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Workspace.TaskIDPrefix != "ME" {
		t.Fatalf("expected upper-cased prefix ME, got %q", cfg.Workspace.TaskIDPrefix)
	}
	if cfg.Gate.Mode != GateAuto {
		t.Fatalf("expected solo default gate AUTO, got %q", cfg.Gate.Mode)
	}
	if cfg.Executor.TimeoutDuration().Seconds() != 15 {
		t.Fatalf("expected 15s timeout, got %v", cfg.Executor.TimeoutDuration())
	}
	if soul := cfg.ReadAgentSoul("buddy"); soul != "Be helpful." {
		t.Fatalf("unexpected soul: %q", soul)
	}
}

func TestLoadRejectsInvalidGateMode(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
gate:
  mode: INVALID_MODE
roles:
  default: assistant
agents:
  assistant:
    description: test
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ws, ""); err == nil {
		t.Fatal("expected invalid gate.mode to fail validation")
	}
}

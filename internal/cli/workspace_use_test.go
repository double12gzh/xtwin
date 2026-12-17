package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestWorkspaceDefaultMemoryUseCurrentAndResolutionPriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	// 1. Before any init, workspace current reports source=none (or cwd if cwd had config).
	curOut, err := runCLIForTest(t, "workspace", "current")
	if err != nil {
		t.Fatalf("workspace current failed: %v\nout=%s", err, curOut)
	}
	var curObj map[string]any
	if err := json.Unmarshal([]byte(curOut), &curObj); err != nil {
		t.Fatalf("invalid JSON: %v\nout=%s", err, curOut)
	}
	if curObj["source"] != "none" || curObj["default_workspace"] != "" {
		t.Fatalf("expected source=none before init, got %#v", curObj)
	}

	// 2. First init sets default_workspace to ~/.xtwin/solo.
	initSoloOut, err := runCLIForTest(t, "init", "--preset", "solo")
	if err != nil {
		t.Fatalf("init solo failed: %v\nout=%s", err, initSoloOut)
	}
	var initSoloObj map[string]any
	if err := json.Unmarshal([]byte(initSoloOut), &initSoloObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	soloDir := filepath.Join(home, ".xtwin", "solo")
	if initSoloObj["workspace"] != soloDir || initSoloObj["default_workspace_set"] != true {
		t.Fatalf("expected first init to set default_workspace, got %#v", initSoloObj)
	}

	// 3. Second init (without --dir) still targets ~/.xtwin/team (does NOT inherit default_workspace)
	// and does NOT overwrite default_workspace.
	initTeamOut, err := runCLIForTest(t, "init", "--preset", "team", "--name", "acme-team")
	if err != nil {
		t.Fatalf("init acme-team failed: %v\nout=%s", err, initTeamOut)
	}
	var initTeamObj map[string]any
	if err := json.Unmarshal([]byte(initTeamOut), &initTeamObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	teamDir := filepath.Join(home, ".xtwin", "acme-team")
	if initTeamObj["workspace"] != teamDir || initTeamObj["default_workspace_set"] != false {
		t.Fatalf("expected second init to create %q without overwriting default, got %#v", teamDir, initTeamObj)
	}

	// 4. Running doctor WITHOUT -w or XTWIN_WORKSPACE automatically resolves default_workspace (solo).
	docOut, err := runCLIForTest(t, "doctor")
	if err != nil {
		t.Fatalf("doctor with default_workspace failed: %v\nout=%s", err, docOut)
	}
	var docObj map[string]any
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["ok"] != true || docObj["workspace"] != "solo" {
		t.Fatalf("expected doctor to run on default workspace 'solo', got %#v", docObj)
	}

	// 5. workspace current reports default_workspace and alias.
	curOut, err = runCLIForTest(t, "workspace", "current")
	if err != nil {
		t.Fatalf("workspace current failed: %v\nout=%s", err, curOut)
	}
	if err := json.Unmarshal([]byte(curOut), &curObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if curObj["source"] != "default_workspace" || curObj["alias"] != "solo" || curObj["exists"] != true {
		t.Fatalf("unexpected workspace current output: %#v", curObj)
	}

	// 6. workspace use switches default_workspace via @alias, bare alias, or path.
	useOut, err := runCLIForTest(t, "workspace", "use", "@acme-team")
	if err != nil {
		t.Fatalf("workspace use @acme-team failed: %v\nout=%s", err, useOut)
	}
	var useObj map[string]any
	if err := json.Unmarshal([]byte(useOut), &useObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if useObj["ok"] != true || useObj["alias"] != "acme-team" {
		t.Fatalf("unexpected workspace use output: %#v", useObj)
	}

	// doctor without -w now targets acme-team.
	docOut, err = runCLIForTest(t, "doctor")
	if err != nil {
		t.Fatalf("doctor after workspace use failed: %v\nout=%s", err, docOut)
	}
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["workspace"] != "acme-team" {
		t.Fatalf("expected doctor to target 'acme-team', got %#v", docObj)
	}

	// 7. Priority check: XTWIN_WORKSPACE overrides default_workspace.
	t.Setenv("XTWIN_WORKSPACE", soloDir)
	docOut, err = runCLIForTest(t, "doctor")
	if err != nil {
		t.Fatalf("doctor with XTWIN_WORKSPACE failed: %v\nout=%s", err, docOut)
	}
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["workspace"] != "solo" {
		t.Fatalf("expected XTWIN_WORKSPACE to override default_workspace, got %#v", docObj)
	}

	curOut, err = runCLIForTest(t, "workspace", "current")
	if err != nil {
		t.Fatalf("workspace current with env failed: %v", err)
	}
	if err := json.Unmarshal([]byte(curOut), &curObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if curObj["source"] != "env" {
		t.Fatalf("expected source=env when XTWIN_WORKSPACE set, got %#v", curObj)
	}

	// 8. Priority check: explicit -c overrides XTWIN_WORKSPACE and default_workspace.
	docOut, err = runCLIForTest(t, "doctor", "-c", filepath.Join(teamDir, "config.yaml"))
	if err != nil {
		t.Fatalf("doctor with -c failed: %v\nout=%s", err, docOut)
	}
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["workspace"] != "acme-team" {
		t.Fatalf("expected -c to override XTWIN_WORKSPACE, got %#v", docObj)
	}

	curOut, err = runCLIForTest(t, "workspace", "current", "-c", filepath.Join(teamDir, "config.yaml"))
	if err != nil {
		t.Fatalf("workspace current -c failed: %v", err)
	}
	if err := json.Unmarshal([]byte(curOut), &curObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if curObj["source"] != "config" {
		t.Fatalf("expected source=config with -c, got %#v", curObj)
	}

	// 9. Priority check: explicit -w overrides XTWIN_WORKSPACE and default_workspace.
	docOut, err = runCLIForTest(t, "doctor", "-w", teamDir)
	if err != nil {
		t.Fatalf("doctor with -w failed: %v\nout=%s", err, docOut)
	}
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["workspace"] != "acme-team" {
		t.Fatalf("expected -w to override XTWIN_WORKSPACE, got %#v", docObj)
	}

	curOut, err = runCLIForTest(t, "workspace", "current", "-w", teamDir)
	if err != nil {
		t.Fatalf("workspace current -w failed: %v", err)
	}
	if err := json.Unmarshal([]byte(curOut), &curObj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if curObj["source"] != "flag" {
		t.Fatalf("expected source=flag with -w, got %#v", curObj)
	}

	// 10. workspace use rejects a directory without config.yaml.
	emptyDir := t.TempDir()
	if _, err := runCLIForTest(t, "workspace", "use", emptyDir); !errors.Is(err, errcode.ErrConfigNotFound) {
		t.Fatalf("expected ErrConfigNotFound for non-workspace dir, got %v", err)
	}

	// 11. workspace use accepts an explicit path and persists it cleanly.
	usePathOut, err := runCLIForTest(t, "workspace", "use", soloDir)
	if err != nil {
		t.Fatalf("workspace use <path> failed: %v\nout=%s", err, usePathOut)
	}
	saved, err := discovery.ReadDefaultWorkspace(home)
	if err != nil {
		t.Fatalf("ReadDefaultWorkspace failed: %v", err)
	}
	realSolo, _ := filepath.EvalSymlinks(soloDir)
	if saved != realSolo && saved != soloDir {
		t.Fatalf("expected saved default_workspace %q (or %q), got %q", soloDir, realSolo, saved)
	}
}

func TestShouldPersistDefaultWorkspaceProtectsRealHomeFromTempInit(t *testing.T) {
	realLookingHome := filepath.Join(string(filepath.Separator), "Users", "example-user")
	tempTarget := filepath.Join(os.TempDir(), "throwaway-xtwin-ws")
	normalTarget := filepath.Join(realLookingHome, ".xtwin", "solo")

	if shouldPersistDefaultWorkspace(tempTarget, realLookingHome) {
		t.Fatalf("expected temp dir target %q not to pollute non-temp home %q", tempTarget, realLookingHome)
	}
	if !shouldPersistDefaultWorkspace(normalTarget, realLookingHome) {
		t.Fatalf("expected normal target %q to persist under home %q", normalTarget, realLookingHome)
	}

	isolatedHome := t.TempDir()
	isolatedTarget := filepath.Join(isolatedHome, ".xtwin", "solo")
	if !shouldPersistDefaultWorkspace(isolatedTarget, isolatedHome) {
		t.Fatalf("expected isolated temp home %q to allow persisting default workspace", isolatedHome)
	}
}

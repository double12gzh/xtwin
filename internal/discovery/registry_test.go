package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestRegistryDefaultWorkspaceReadWritePreserveAndPerms(t *testing.T) {
	home := t.TempDir()

	// Missing registry file returns empty string and nil error.
	got, err := ReadDefaultWorkspace(home)
	if err != nil || got != "" {
		t.Fatalf("expected empty default_workspace for missing registry, got %q err=%v", got, err)
	}

	// Write legacy workspaces.yaml without default_workspace (backward compatibility).
	dotDir := filepath.Join(home, xtwinDotDirName)
	if err := os.MkdirAll(dotDir, 0o750); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(dotDir, registryFilename)
	legacyYAML := "workspaces:\n  - alias: beta\n    runtime_dir: ~/custom/beta\n    source_dir: ~/src/beta\n"
	if err := os.WriteFile(regPath, []byte(legacyYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err = ReadDefaultWorkspace(home)
	if err != nil || got != "" {
		t.Fatalf("expected empty default_workspace on legacy registry, got %q err=%v", got, err)
	}

	// SetDefaultWorkspaceIfUnset writes default_workspace and preserves existing entries.
	firstWS := filepath.Join(home, ".xtwin", "solo")
	written, err := SetDefaultWorkspaceIfUnset(home, firstWS)
	if err != nil || !written {
		t.Fatalf("expected SetDefaultWorkspaceIfUnset to write, written=%v err=%v", written, err)
	}

	// Second call must NOT overwrite existing default_workspace.
	secondWS := filepath.Join(home, ".xtwin", "team")
	written2, err := SetDefaultWorkspaceIfUnset(home, secondWS)
	if err != nil || written2 {
		t.Fatalf("expected second SetDefaultWorkspaceIfUnset to be a no-op, written=%v err=%v", written2, err)
	}

	got, err = ReadDefaultWorkspace(home)
	if err != nil || got != firstWS {
		t.Fatalf("expected default_workspace=%q, got %q err=%v", firstWS, got, err)
	}

	// Verify 0600 permissions and preserved workspaces entries.
	fi, err := os.Stat(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on workspaces.yaml, got %04o", fi.Mode().Perm())
	}
	entries := readRegistryEntries(regPath)
	if len(entries) != 1 || entries[0].Alias != "beta" || entries[0].RuntimeDir != "~/custom/beta" {
		t.Fatalf("expected existing workspaces entry preserved, got %+v", entries)
	}

	// Explicit WriteDefaultWorkspace overwrites default_workspace and creates ~/.xtwin if missing.
	freshHome := t.TempDir()
	if err := WriteDefaultWorkspace(freshHome, secondWS); err != nil {
		t.Fatalf("WriteDefaultWorkspace in fresh home failed: %v", err)
	}
	freshReg, err := RegistryPath(freshHome)
	if err != nil {
		t.Fatal(err)
	}
	freshInfo, err := os.Stat(freshReg)
	if err != nil {
		t.Fatalf("expected workspaces.yaml created in fresh home: %v", err)
	}
	if freshInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on fresh workspaces.yaml, got %04o", freshInfo.Mode().Perm())
	}
}

func TestRegistryRefusesSymlink(t *testing.T) {
	home := t.TempDir()
	dotDir := filepath.Join(home, xtwinDotDirName)
	if err := os.MkdirAll(dotDir, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "outside.yaml")
	if err := os.WriteFile(target, []byte("default_workspace: /tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(dotDir, registryFilename)
	if err := os.Symlink(target, regPath); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadDefaultWorkspace(home); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk reading symlinked registry, got %v", err)
	}
	if err := WriteDefaultWorkspace(home, "/tmp/new"); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk writing symlinked registry, got %v", err)
	}
}

func TestResolveDefaultWorkspaceAndSelector(t *testing.T) {
	home := t.TempDir()
	wsSolo := filepath.Join(home, ".xtwin", "solo")
	wsTeam := filepath.Join(home, ".xtwin", "team")
	for _, tc := range []struct {
		dir  string
		name string
	}{
		{wsSolo, "solo"},
		{wsTeam, "team"},
	} {
		if err := os.MkdirAll(tc.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		cfg := "version: \"1\"\npreset: solo\nworkspace:\n  name: " + tc.name + "\n  data_dir: ./data\n  log_dir: ./logs\nexecutor:\n  type: echo\nroles:\n  default: assistant\nagents:\n  assistant:\n    route_prefix: /ask\n"
		if err := os.WriteFile(filepath.Join(tc.dir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	opts := Options{
		HomeDir: home,
		GOOS:    "darwin",
		StatusFunc: func(_ context.Context, _ service.Spec) map[string]any {
			return map[string]any{}
		},
	}

	// 1. Resolve ~/... path in default_workspace.
	if err := WriteDefaultWorkspace(home, "~/.xtwin/solo"); err != nil {
		t.Fatal(err)
	}
	raw, dir, _, err := ResolveDefaultWorkspace(context.Background(), opts)
	if err != nil || raw != "~/.xtwin/solo" || dir != canonicalPath(wsSolo) {
		t.Fatalf("ResolveDefaultWorkspace(~/...) got raw=%q dir=%q err=%v", raw, dir, err)
	}

	// 2. Resolve @alias in default_workspace.
	if err := WriteDefaultWorkspace(home, "@team"); err != nil {
		t.Fatal(err)
	}
	raw, dir, alias, err := ResolveDefaultWorkspace(context.Background(), opts)
	if err != nil || raw != "@team" || dir != canonicalPath(wsTeam) || alias != "team" {
		t.Fatalf("ResolveDefaultWorkspace(@team) got raw=%q dir=%q alias=%q err=%v", raw, dir, alias, err)
	}

	// 3. Resolve bare alias in default_workspace.
	if err := WriteDefaultWorkspace(home, "solo"); err != nil {
		t.Fatal(err)
	}
	raw, dir, alias, err = ResolveDefaultWorkspace(context.Background(), opts)
	if err != nil || raw != "solo" || dir != canonicalPath(wsSolo) || alias != "solo" {
		t.Fatalf("ResolveDefaultWorkspace(solo) got raw=%q dir=%q alias=%q err=%v", raw, dir, alias, err)
	}

	// 4. ResolveWorkspaceSelector accepts @alias, bare alias, and path, and rejects invalid dir.
	selDir, selAlias, err := ResolveWorkspaceSelector(context.Background(), "@team", opts)
	if err != nil || selDir != canonicalPath(wsTeam) || selAlias != "team" {
		t.Fatalf("ResolveWorkspaceSelector(@team) got dir=%q alias=%q err=%v", selDir, selAlias, err)
	}
	selDir, selAlias, err = ResolveWorkspaceSelector(context.Background(), wsSolo, opts)
	if err != nil || selDir != canonicalPath(wsSolo) || selAlias != "solo" {
		t.Fatalf("ResolveWorkspaceSelector(path) got dir=%q alias=%q err=%v", selDir, selAlias, err)
	}
	emptyDir := t.TempDir()
	if _, _, err := ResolveWorkspaceSelector(context.Background(), emptyDir, opts); !errors.Is(err, errcode.ErrConfigNotFound) {
		t.Fatalf("expected ErrConfigNotFound for empty directory selector, got %v", err)
	}
}

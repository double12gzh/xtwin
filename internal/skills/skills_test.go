package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestListIncludesSetupAndOps(t *testing.T) {
	list, err := List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	var names []string
	for _, item := range list {
		names = append(names, item.Name)
		if item.Description == "" {
			t.Errorf("skill %q missing description", item.Name)
		}
		if item.Files < 2 {
			t.Errorf("skill %q expected >= 2 files, got %d", item.Name, item.Files)
		}
		if len(item.Digest) != 64 {
			t.Errorf("skill %q invalid digest %q", item.Name, item.Digest)
		}
	}
	if !slices.Contains(names, "xtwin-setup") {
		t.Errorf("expected xtwin-setup in bundled list, got %v", names)
	}
	if !slices.Contains(names, "xtwin-ops") {
		t.Errorf("expected xtwin-ops in bundled list, got %v", names)
	}
}

func TestResolveTargetDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		target string
		custom string
		want   string
	}{
		{"", "", filepath.Join(home, ".agents", "skills")},
		{"agents", "", filepath.Join(home, ".agents", "skills")},
		{"claude", "", filepath.Join(home, ".claude", "skills")},
		{"codex", "", filepath.Join(home, ".codex", "skills")},
		{"cursor", "", filepath.Join(home, ".cursor", "skills")},
		{"agents", "~/custom-skills", filepath.Join(home, "custom-skills")},
	}
	for _, tc := range cases {
		got, err := ResolveTargetDir(tc.target, tc.custom)
		if err != nil {
			t.Fatalf("ResolveTargetDir(%q, %q) failed: %v", tc.target, tc.custom, err)
		}
		if got != tc.want {
			t.Errorf("ResolveTargetDir(%q, %q) = %q, want %q", tc.target, tc.custom, got, tc.want)
		}
	}
	if _, err := ResolveTargetDir("unknown-client", ""); err == nil {
		t.Fatal("expected error for unknown skill target")
	}
}

func TestInstallStatusUpdateAndUninstall(t *testing.T) {
	target := filepath.Join(t.TempDir(), "skills")

	// 1. Dry-run should not write files.
	dryRep, err := Install(InstallOptions{TargetDir: target, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run Install failed: %v", err)
	}
	if len(dryRep.Items) != 2 {
		t.Fatalf("expected 2 items in dry-run, got %d", len(dryRep.Items))
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("expected target dir not created during dry-run, got err=%v", statErr)
	}

	// 2. Real install installs both skills.
	rep, err := Install(InstallOptions{TargetDir: target})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	for _, item := range rep.Items {
		if item.Status != statusInstalled {
			t.Errorf("expected status %q on fresh install of %s, got %q", statusInstalled, item.Name, item.Status)
		}
		if _, statErr := os.Stat(filepath.Join(target, item.Name, "SKILL.md")); statErr != nil {
			t.Errorf("missing installed SKILL.md for %s: %v", item.Name, statErr)
		}
	}

	// 3. Re-install is idempotent (up_to_date).
	repAgain, err := Install(InstallOptions{TargetDir: target})
	if err != nil {
		t.Fatalf("re-Install failed: %v", err)
	}
	for _, item := range repAgain.Items {
		if item.Status != statusUpToDate {
			t.Errorf("expected %q on second install of %s, got %q", statusUpToDate, item.Name, item.Status)
		}
	}

	// 4. Modify an installed file -> Status reports outdated -> Install updates it.
	opsDoc := filepath.Join(target, "xtwin-ops", "SKILL.md")
	if err := os.WriteFile(opsDoc, []byte("# stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Status(target, nil)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	statusByName := make(map[string]string, len(st.Items))
	for _, item := range st.Items {
		statusByName[item.Name] = item.Status
	}
	if statusByName["xtwin-ops"] != statusOutdated {
		t.Errorf("expected xtwin-ops outdated, got %q", statusByName["xtwin-ops"])
	}
	if statusByName["xtwin-setup"] != statusUpToDate {
		t.Errorf("expected xtwin-setup up_to_date, got %q", statusByName["xtwin-setup"])
	}

	repUpd, err := Install(InstallOptions{TargetDir: target})
	if err != nil {
		t.Fatalf("update Install failed: %v", err)
	}
	for _, item := range repUpd.Items {
		if item.Name == "xtwin-ops" && item.Status != statusUpdated {
			t.Errorf("expected xtwin-ops %q, got %q", statusUpdated, item.Status)
		}
		if item.Name == "xtwin-setup" && item.Status != statusUpToDate {
			t.Errorf("expected xtwin-setup %q, got %q", statusUpToDate, item.Status)
		}
	}

	// 5. Uninstall removes targeted skill only.
	unRep, err := Uninstall(target, []string{"xtwin-ops"}, false)
	if err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if len(unRep.Items) != 1 || unRep.Items[0].Status != statusRemoved {
		t.Fatalf("unexpected uninstall report: %#v", unRep)
	}
	if _, statErr := os.Stat(filepath.Join(target, "xtwin-ops")); !os.IsNotExist(statErr) {
		t.Fatalf("expected xtwin-ops removed, got err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(target, "xtwin-setup", "SKILL.md")); statErr != nil {
		t.Fatalf("expected xtwin-setup preserved, got err=%v", statErr)
	}
}

func TestInstallSymlinkGuard(t *testing.T) {
	target := filepath.Join(t.TempDir(), "skills")
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	dummySrc := filepath.Join(t.TempDir(), "real-dir")
	if err := os.MkdirAll(dummySrc, 0o750); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(target, "xtwin-ops")
	if err := os.Symlink(dummySrc, symPath); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(InstallOptions{TargetDir: target, Names: []string{"xtwin-ops"}}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal without --force, got %v", err)
	}
	rep, err := Install(InstallOptions{TargetDir: target, Names: []string{"xtwin-ops"}, Force: true})
	if err != nil {
		t.Fatalf("expected Force install over symlink to succeed, got %v", err)
	}
	if rep.Items[0].Status != statusUpdated {
		t.Errorf("expected %q, got %q", statusUpdated, rep.Items[0].Status)
	}
	fi, lErr := os.Lstat(symPath)
	if lErr != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected regular directory after Force install, got mode=%v err=%v", fi.Mode(), lErr)
	}
}

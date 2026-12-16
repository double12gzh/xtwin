package skills

import (
	"bytes"
	"io/fs"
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
	if !slices.Contains(names, "xtwin-workflow") {
		t.Errorf("expected xtwin-workflow in bundled list, got %v", names)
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
		{"pi", "", filepath.Join(home, ".pi", "agent", "skills")},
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

func TestResolveTargetDirs(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	gotDefault, err := ResolveTargetDirs(nil, "")
	if err != nil {
		t.Fatalf("ResolveTargetDirs(nil) failed: %v", err)
	}
	wantDefault := []string{filepath.Join(home, ".agents", "skills")}
	if !slices.Equal(gotDefault, wantDefault) {
		t.Fatalf("ResolveTargetDirs(nil) = %v, want %v", gotDefault, wantDefault)
	}

	gotMulti, err := ResolveTargetDirs([]string{"agents,claude", "agents", "pi"}, "")
	if err != nil {
		t.Fatalf("ResolveTargetDirs(multi) failed: %v", err)
	}
	wantMulti := []string{
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".pi", "agent", "skills"),
	}
	if !slices.Equal(gotMulti, wantMulti) {
		t.Fatalf("ResolveTargetDirs(multi) = %v, want %v", gotMulti, wantMulti)
	}

	gotAll, err := ResolveTargetDirs([]string{"all"}, "")
	if err != nil {
		t.Fatalf("ResolveTargetDirs(all) failed: %v", err)
	}
	if len(gotAll) != len(AllTargetNames) {
		t.Fatalf("ResolveTargetDirs(all) len = %d, want %d (%v)", len(gotAll), len(AllTargetNames), gotAll)
	}

	gotCustom, err := ResolveTargetDirs([]string{"all"}, "~/custom-override")
	if err != nil {
		t.Fatalf("ResolveTargetDirs(custom) failed: %v", err)
	}
	wantCustom := []string{filepath.Join(home, "custom-override")}
	if !slices.Equal(gotCustom, wantCustom) {
		t.Fatalf("ResolveTargetDirs(custom) = %v, want %v", gotCustom, wantCustom)
	}

	if _, err := ResolveTargetDirs([]string{"agents,bad-target"}, ""); err == nil {
		t.Fatal("expected error when any target in list is unknown")
	}
}

func TestInstallStatusUpdateAndUninstall(t *testing.T) {
	target := filepath.Join(t.TempDir(), "skills")

	// 1. Dry-run should not write files.
	dryRep, err := Install(InstallOptions{TargetDir: target, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run Install failed: %v", err)
	}
	if len(dryRep.Items) != 3 {
		t.Fatalf("expected 3 items in dry-run, got %d", len(dryRep.Items))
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

func TestValidateSkillFrontmatterAndSyncWorkspacePacks(t *testing.T) {
	if _, err := ValidateSkillFrontmatter([]byte("# No frontmatter\n")); err == nil {
		t.Fatal("expected error for missing frontmatter")
	}
	if _, err := ValidateSkillFrontmatter([]byte("---\nname: only-name\n---\nBody")); err == nil {
		t.Fatal("expected error for missing description")
	}
	if fm, err := ValidateSkillFrontmatter([]byte("---\nname: demo-pack\ndescription: Generic triage pack\n---\n# Body\n")); err != nil || fm.Name != "demo-pack" {
		t.Fatalf("unexpected valid frontmatter result: fm=%+v err=%v", fm, err)
	}

	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	packDir := filepath.Join(pluginsDir, "demo-pack")
	mustWrite := func(p, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(packDir, "plugin.yaml"), "api_version: xtwin.io/v1alpha1\nname: demo-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\n", 0o600)
	mustWrite(filepath.Join(packDir, "SKILL.md"), "---\nname: demo-pack\ndescription: Demo skill pack\n---\nSee references/guide.md.\n", 0o600)
	mustWrite(filepath.Join(packDir, "references", "guide.md"), "# Guide\n", 0o600)
	mustWrite(filepath.Join(packDir, "scripts", "check.sh"), "#!/bin/sh\necho ok\n", 0o755)
	mustWrite(filepath.Join(packDir, "scripts", "__pycache__", "ignored.pyc"), "bin", 0o600)

	// Invalid pack must fail closed without touching target.
	badPack := filepath.Join(pluginsDir, "bad-pack")
	mustWrite(filepath.Join(badPack, "plugin.yaml"), "api_version: xtwin.io/v1alpha1\nname: bad-pack\nkind: pack\n", 0o600)
	mustWrite(filepath.Join(badPack, "SKILL.md"), "# Missing frontmatter\n", 0o600)
	targetDir := filepath.Join(t.TempDir(), "out-skills")
	if rep, err := SyncWorkspacePacks(PackSyncOptions{PluginsDir: pluginsDir, CustomDir: targetDir}); err == nil || rep == nil || len(rep.FrontmatterErrors) != 1 {
		t.Fatalf("expected fail-closed frontmatter error, got rep=%+v err=%v", rep, err)
	}
	if _, err := os.Stat(targetDir); !os.IsNotExist(err) {
		t.Fatalf("expected targetDir not created on fail-closed error, err=%v", err)
	}

	// Fix bad-pack and verify sync writes regular non-symlink files, preserves script exec bit, and prunes stale files.
	mustWrite(filepath.Join(badPack, "SKILL.md"), "---\nname: bad-pack\ndescription: Fixed pack\n---\nOK\n", 0o600)
	stalePath := filepath.Join(targetDir, "demo-pack", "references", "stale.md")
	mustWrite(stalePath, "stale", 0o600)

	rep, err := SyncWorkspacePacks(PackSyncOptions{PluginsDir: pluginsDir, CustomDir: targetDir})
	if err != nil {
		t.Fatalf("SyncWorkspacePacks failed: %v", err)
	}
	if !rep.OK || rep.PackCount != 2 || rep.RemovedCount != 1 || rep.UpdatedCount < 4 {
		t.Fatalf("unexpected pack sync report: %+v", rep)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale file removed, err=%v", err)
	}
	scriptFI, err := os.Lstat(filepath.Join(targetDir, "demo-pack", "scripts", "check.sh"))
	if err != nil || scriptFI.Mode()&os.ModeSymlink != 0 || scriptFI.Mode()&0o100 == 0 {
		t.Fatalf("expected executable regular file for script, mode=%v err=%v", scriptFI.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "demo-pack", "plugin.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected plugin.yaml excluded from skill sync, err=%v", err)
	}

	// Verify mode reports zero drift when in sync, and detects drift when tampered.
	verOK, err := SyncWorkspacePacks(PackSyncOptions{PluginsDir: pluginsDir, CustomDir: targetDir, VerifyOnly: true})
	if err != nil || !verOK.OK || verOK.DriftCount != 0 {
		t.Fatalf("expected clean verify, got %+v err=%v", verOK, err)
	}
	mustWrite(filepath.Join(targetDir, "demo-pack", "SKILL.md"), "tampered", 0o600)
	verDrift, err := SyncWorkspacePacks(PackSyncOptions{PluginsDir: pluginsDir, CustomDir: targetDir, VerifyOnly: true})
	if err != nil || verDrift.OK || verDrift.DriftCount == 0 {
		t.Fatalf("expected drift detected in verify mode, got %+v err=%v", verDrift, err)
	}
}

func TestBundledSkillsMatchRepoDotAgentsSkills(t *testing.T) {
	dotAgentsRoot := filepath.Join("..", "..", ".agents", "skills")
	entries, err := os.ReadDir(dotAgentsRoot)
	if err != nil {
		t.Fatalf("failed reading %s: %v", dotAgentsRoot, err)
	}

	diskFiles := make(map[string][]byte)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		skillEntry := filepath.Join(dotAgentsRoot, ent.Name())
		resolved, resErr := filepath.EvalSymlinks(skillEntry)
		if resErr != nil {
			t.Fatalf("failed resolving %s: %v", skillEntry, resErr)
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil || !info.IsDir() {
			continue
		}
		walkErr := filepath.WalkDir(resolved, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(resolved, p)
			if relErr != nil {
				return relErr
			}
			data, readErr := os.ReadFile(p) // #nosec G304 -- test reads repo skill files
			if readErr != nil {
				return readErr
			}
			diskFiles[ent.Name()+"/"+filepath.ToSlash(rel)] = data
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walking %s failed: %v", resolved, walkErr)
		}
	}

	embeddedFiles := make(map[string][]byte)
	if walkErr := fs.WalkDir(bundledFS, bundledRootDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(p, bundledRootDir+"/")
		data, readErr := fs.ReadFile(bundledFS, p)
		if readErr != nil {
			return readErr
		}
		embeddedFiles[rel] = data
		return nil
	}); walkErr != nil {
		t.Fatalf("walking bundledFS failed: %v", walkErr)
	}

	for rel, want := range embeddedFiles {
		got, ok := diskFiles[rel]
		if !ok {
			t.Errorf("bundled skill file %q missing from %s", rel, dotAgentsRoot)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("bundled skill file %q differs from %s", rel, dotAgentsRoot)
		}
	}
	for rel := range diskFiles {
		if _, ok := embeddedFiles[rel]; !ok {
			t.Errorf("repo skill file %q in %s missing from internal/skills/bundled", rel, dotAgentsRoot)
		}
	}
}

func TestAllRepoSkillMDHaveStandardFrontmatter(t *testing.T) {
	checked := 0
	if err := fs.WalkDir(bundledFS, bundledRootDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() || d.Name() != skillEntryFile {
			return wErr
		}
		data, readErr := fs.ReadFile(bundledFS, p)
		if readErr != nil {
			return readErr
		}
		assertStandardSkillFrontmatter(t, p, filepath.Base(filepath.Dir(p)), data)
		checked++
		return nil
	}); err != nil {
		t.Fatalf("walking bundledFS failed: %v", err)
	}

	examplesRoot := filepath.Join("..", "..", "examples", "plugins")
	if err := filepath.WalkDir(examplesRoot, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() || d.Name() != skillEntryFile {
			return wErr
		}
		data, readErr := os.ReadFile(p) // #nosec G304 -- test reads repo example skill files
		if readErr != nil {
			return readErr
		}
		assertStandardSkillFrontmatter(t, p, filepath.Base(filepath.Dir(p)), data)
		checked++
		return nil
	}); err != nil {
		t.Fatalf("walking %s failed: %v", examplesRoot, err)
	}

	if checked < 4 {
		t.Fatalf("expected at least 4 SKILL.md files checked, got %d", checked)
	}
}

func assertStandardSkillFrontmatter(t *testing.T, label, expectedName string, data []byte) {
	t.Helper()
	fm, err := ValidateSkillFrontmatter(data)
	if err != nil {
		t.Fatalf("%s failed ValidateSkillFrontmatter: %v", label, err)
	}
	if fm.Name != expectedName {
		t.Errorf("%s frontmatter name = %q, want %q", label, fm.Name, expectedName)
	}
	if len(fm.Description) > 1024 {
		t.Errorf("%s description length = %d, want <= 1024", label, len(fm.Description))
	}

	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	rest := strings.TrimPrefix(normalized, "---\n")
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		t.Fatalf("%s missing closing frontmatter delimiter", label)
	}
	headerLines := strings.Split(rest[:endIdx], "\n")
	var hasNameLine, hasSingleDescLine bool
	for _, line := range headerLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "name: "+expectedName {
			hasNameLine = true
		}
		if strings.HasPrefix(trimmed, "description:") {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, "description:"))
			if val == "" || val == ">" || val == ">-" || val == "|" || val == "|-" {
				t.Errorf("%s description must be single-line YAML string, got %q", label, trimmed)
			} else {
				hasSingleDescLine = true
			}
		}
	}
	if !hasNameLine {
		t.Errorf("%s missing single-line 'name: %s' in frontmatter", label, expectedName)
	}
	if !hasSingleDescLine {
		t.Errorf("%s missing single-line 'description:' in frontmatter", label)
	}
}

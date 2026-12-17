package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestTransferFullExportAndImportSecretSafeAndDoctorPass(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	srcWS := filepath.Join(t.TempDir(), "acme-src")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", srcWS, "--name", "acme-twin"); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	// Create a real task so SQLite DB has live rows.
	if out, err := runCLIForTest(t, "task", "create", "--workspace", srcWS, "--title", "Migrated critical task", "--agent", "assistant"); err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, out)
	}

	// Write .env and .env.local with high-entropy secrets that must NEVER leak into any archive.
	const (
		secretOpenAI = "sk-acme-super-secret-token-99887766"
		secretCustom = "whsec-acme-do-not-leak-44556677"
		secretLocal  = "tok-acme-local-override-11223344"
	)
	dotEnvContent := "# Workspace secrets\nOPENAI_API_KEY=" + secretOpenAI + "\nexport CUSTOM_WEBHOOK_SECRET=\"" + secretCustom + "\"\n"
	if err := os.WriteFile(filepath.Join(srcWS, ".env"), []byte(dotEnvContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, ".env.local"), []byte("LOCAL_TOKEN="+secretLocal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Add config.local.yaml, a runtime log file (must be excluded), and an L1 plugin.
	if err := os.WriteFile(filepath.Join(srcWS, "config.local.yaml"), []byte("identity:\n  display_name: Local Acme Twin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "logs", "xtwin.log"), []byte("{\"msg\":\"runtime log must not export\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plugDir := filepath.Join(srcWS, "plugins", "brief-pack")
	if err := os.MkdirAll(plugDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.yaml"), []byte("api_version: xtwin.io/v1alpha1\nname: brief-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\nattach_to:\n  - \"*\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "SKILL.md"), []byte("# Brief Skill\nSummarize daily tasks.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Export in full mode.
	archivePath := filepath.Join(t.TempDir(), "acme-full.tar.gz")
	expOut, err := runCLIForTest(t, "export", "--workspace", srcWS, "--mode", "full", "--output", archivePath)
	if err != nil {
		t.Fatalf("export full failed: %v\nout=%s", err, expOut)
	}
	var expObj map[string]any
	if err := json.Unmarshal([]byte(expOut), &expObj); err != nil {
		t.Fatalf("invalid export JSON: %v\nout=%s", err, expOut)
	}
	if expObj["ok"] != true || expObj["mode"] != "full" || expObj["sqlite_snapshot_included"] != true {
		t.Fatalf("unexpected export response: %#v", expObj)
	}

	// Assert ZERO secret values appear anywhere in compressed archive bytes OR decompressed tar bytes!
	rawArchive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	tarEntries, rawTarStream := inspectTarGzForTest(t, archivePath)
	for _, secret := range []string{secretOpenAI, secretCustom, secretLocal} {
		if bytes.Contains(rawArchive, []byte(secret)) {
			t.Fatalf("SECURITY FAILURE: secret %q leaked in compressed .tar.gz bytes!", secret)
		}
		if bytes.Contains(rawTarStream, []byte(secret)) {
			t.Fatalf("SECURITY FAILURE: secret %q leaked in decompressed tar stream!", secret)
		}
	}

	// Verify expected entries present and forbidden entries absent.
	for _, want := range []string{
		"manifest.json",
		".env.keys",
		"config.yaml",
		"config.local.yaml",
		"data/xtwin.db",
		"agents/assistant/SOUL.md",
		"agents/assistant/MEMORY.md",
		"plugins/brief-pack/plugin.yaml",
		"plugins/brief-pack/SKILL.md",
	} {
		if _, ok := tarEntries[want]; !ok {
			t.Fatalf("expected %q in full archive, got keys: %v", want, mapKeysForTest(tarEntries))
		}
	}
	for _, forbid := range []string{".env", ".env.local", "logs/xtwin.log"} {
		if _, ok := tarEntries[forbid]; ok {
			t.Fatalf("forbidden file %q must not appear in full archive", forbid)
		}
	}

	// 2. Import onto a clean machine HOME into default ~/.xtwin/<name> target directory.
	importHome := t.TempDir()
	t.Setenv("HOME", importHome)
	impOut, err := runCLIForTest(t, "import", archivePath, "--name", "migrated-twin")
	if err != nil {
		t.Fatalf("import failed: %v\nout=%s", err, impOut)
	}
	var impObj map[string]any
	if err := json.Unmarshal([]byte(impOut), &impObj); err != nil {
		t.Fatalf("invalid import JSON: %v\nout=%s", err, impOut)
	}
	wantTarget := filepath.Join(importHome, ".xtwin", "migrated-twin")
	if impObj["ok"] != true || impObj["workspace"] != wantTarget || impObj["sqlite_restored"] != true {
		t.Fatalf("unexpected import response: %#v", impObj)
	}
	if impObj["default_workspace_set"] != true {
		t.Fatalf("expected default_workspace_set=true for ~/.xtwin target, got %#v", impObj["default_workspace_set"])
	}

	// Verify missing_env_keys reports all 3 stripped keys.
	missingAny, _ := impObj["missing_env_keys"].([]any)
	gotMissing := make([]string, 0, len(missingAny))
	for _, item := range missingAny {
		if s, ok := item.(string); ok {
			gotMissing = append(gotMissing, s)
		}
	}
	wantMissing := []string{"CUSTOM_WEBHOOK_SECRET", "LOCAL_TOKEN", "OPENAI_API_KEY"}
	if strings.Join(gotMissing, ",") != strings.Join(wantMissing, ",") {
		t.Fatalf("expected missing_env_keys=%v, got %v", wantMissing, gotMissing)
	}

	// Verify .env created with 0600 permissions and empty placeholders (zero secrets).
	importedEnvPath := filepath.Join(wantTarget, ".env")
	envInfo, err := os.Stat(importedEnvPath)
	if err != nil {
		t.Fatalf("expected imported .env at %s: %v", importedEnvPath, err)
	}
	if envInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected imported .env mode 0600, got %o", envInfo.Mode().Perm())
	}
	envRaw, err := os.ReadFile(importedEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range wantMissing {
		if !strings.Contains(string(envRaw), k+"=\n") {
			t.Fatalf("expected placeholder %s= in imported .env, got:\n%s", k, string(envRaw))
		}
	}

	// Verify workspace.name updated to --name in config.yaml.
	importedCfg, err := config.LoadIsolated(wantTarget, "")
	if err != nil {
		t.Fatalf("LoadIsolated on imported workspace failed: %v", err)
	}
	if importedCfg.Workspace.Name != "migrated-twin" {
		t.Fatalf("expected imported workspace.name=migrated-twin, got %q", importedCfg.Workspace.Name)
	}

	// Verify SQLite task migrated intact.
	taskListOut, err := runCLIForTest(t, "task", "list", "--workspace", wantTarget)
	if err != nil {
		t.Fatalf("task list on imported workspace failed: %v\nout=%s", err, taskListOut)
	}
	if !strings.Contains(taskListOut, "Migrated critical task") {
		t.Fatalf("expected migrated task in imported SQLite store, got:\n%s", taskListOut)
	}

	// Verify xtwin doctor passes on imported workspace.
	docOut, err := runCLIForTest(t, "doctor", "--workspace", wantTarget)
	if err != nil {
		t.Fatalf("doctor failed on imported workspace: %v\nout=%s", err, docOut)
	}
	if !strings.Contains(docOut, `"healthy"`) {
		t.Fatalf("expected healthy doctor output on imported workspace, got:\n%s", docOut)
	}

	// 3. Re-importing into existing target without --force fails; with --force preserves existing .env secrets!
	if _, err := runCLIForTest(t, "import", archivePath, "--dir", wantTarget); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid when importing over existing workspace without --force, got %v", err)
	}
	if err := os.WriteFile(importedEnvPath, []byte("OPENAI_API_KEY=sk-user-filled\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	forceOut, err := runCLIForTest(t, "import", archivePath, "--dir", wantTarget, "--force")
	if err != nil {
		t.Fatalf("import --force failed: %v\nout=%s", err, forceOut)
	}
	var forceObj map[string]any
	if err := json.Unmarshal([]byte(forceOut), &forceObj); err != nil {
		t.Fatal(err)
	}
	if forceObj["env_preserved"] != true {
		t.Fatalf("expected existing .env to be preserved, got %#v", forceObj)
	}
	preservedRaw, err := os.ReadFile(importedEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(preservedRaw), "OPENAI_API_KEY=sk-user-filled") {
		t.Fatalf("expected existing .env value preserved, got:\n%s", string(preservedRaw))
	}
	// OPENAI_API_KEY is now populated, so only the other 2 keys remain missing.
	if strings.Contains(forceOut, `"OPENAI_API_KEY"`) {
		t.Fatalf("expected populated OPENAI_API_KEY omitted from missing_env_keys, got:\n%s", forceOut)
	}
}

func TestTransferTemplateExportExcludesRuntimeAndSanitizesConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XTWIN_WORKSPACE", "")

	srcWS := filepath.Join(t.TempDir(), "team-src")
	if out, err := runCLIForTest(t, "init", "--preset", "team", "--dir", srcWS, "--name", "acme-team"); err != nil {
		t.Fatalf("init team failed: %v\nout=%s", err, out)
	}
	if out, err := runCLIForTest(t, "task", "create", "--workspace", srcWS, "--title", "Private runtime task", "--agent", "triage"); err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, out)
	}

	// Put owner_ids in config.yaml to verify template sanitization clears them.
	cfgPath := filepath.Join(srcWS, "config.yaml")
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	patchedCfg := strings.Replace(string(cfgRaw), "owner_ids: []", "owner_ids:\n    - operator-private-42", 1)
	if err := os.WriteFile(cfgPath, []byte(patchedCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write runtime/local artifacts that template mode must strictly exclude.
	const tplSecret = "sk-template-never-leak-778899"
	if err := os.WriteFile(filepath.Join(srcWS, ".env"), []byte("OPENAI_API_KEY="+tplSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "config.local.yaml"), []byte("gate:\n  paused: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "logs", "xtwin.log"), []byte("runtime log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "agents", "triage", "scratch.txt"), []byte("ephemeral notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcWS, "agents", "triage", "MEMORY.md"), []byte("# Triage Memory Template\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Add one L1 declarative plugin (included) and one L2 webhook plugin (excluded).
	l1Dir := filepath.Join(srcWS, "plugins", "l1-pack")
	if err := os.MkdirAll(l1Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l1Dir, "plugin.yaml"), []byte("api_version: xtwin.io/v1alpha1\nname: l1-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l1Dir, "SOUL.md"), []byte("# L1 Soul\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l1Dir, "SKILL.md"), []byte("# L1 Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l2Dir := filepath.Join(srcWS, "plugins", "l2-hook")
	if err := os.MkdirAll(l2Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l2Dir, "plugin.yaml"), []byte("api_version: xtwin.io/v1alpha1\nname: l2-hook\nversion: 0.1.0\nkind: hook\ntransport: webhook\nendpoint: http://127.0.0.1:9999/hook\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l2Dir, "server.py"), []byte("print('l2')\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	tplArchive := filepath.Join(t.TempDir(), "acme-template.tar.gz")
	expOut, err := runCLIForTest(t, "export", "--workspace", srcWS, "--mode", "template", "--output", tplArchive)
	if err != nil {
		t.Fatalf("export template failed: %v\nout=%s", err, expOut)
	}

	entries, rawTar := inspectTarGzForTest(t, tplArchive)
	if bytes.Contains(rawTar, []byte(tplSecret)) {
		t.Fatalf("SECURITY FAILURE: secret leaked in template archive")
	}

	for _, want := range []string{
		"manifest.json",
		".env.keys",
		"config.yaml",
		"agents/triage/SOUL.md",
		"agents/triage/MEMORY.md",
		"agents/worker/SOUL.md",
		"plugins/l1-pack/plugin.yaml",
		"plugins/l1-pack/SOUL.md",
		"plugins/l1-pack/SKILL.md",
	} {
		if _, ok := entries[want]; !ok {
			t.Fatalf("expected %q in template archive, got keys: %v", want, mapKeysForTest(entries))
		}
	}

	for _, forbid := range []string{
		"data/xtwin.db",
		"logs/xtwin.log",
		"config.local.yaml",
		".env",
		"agents/triage/scratch.txt",
		"plugins/l2-hook/plugin.yaml",
		"plugins/l2-hook/server.py",
	} {
		if _, ok := entries[forbid]; ok {
			t.Fatalf("forbidden runtime/local file %q must be excluded in template mode", forbid)
		}
	}
	for k := range entries {
		if strings.HasPrefix(k, "data/") || strings.HasPrefix(k, "logs/") {
			t.Fatalf("runtime path %q must be excluded in template mode", k)
		}
	}

	if strings.Contains(string(entries["config.yaml"]), "operator-private-42") {
		t.Fatalf("expected template config.yaml to sanitize gate.owner_ids, got:\n%s", string(entries["config.yaml"]))
	}

	// Import template into a fresh workspace and verify doctor passes.
	tplTarget := filepath.Join(t.TempDir(), "from-template")
	if out, err := runCLIForTest(t, "import", tplArchive, "--dir", tplTarget); err != nil {
		t.Fatalf("import template failed: %v\nout=%s", err, out)
	}
	if out, err := runCLIForTest(t, "doctor", "--workspace", tplTarget); err != nil {
		t.Fatalf("doctor on imported template failed: %v\nout=%s", err, out)
	}
}

func TestTransferExportRejectsEscapingSymlink(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "sym-ws")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	outsideFile := filepath.Join(t.TempDir(), "outside-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret-outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(ws, "agents", "assistant", "escape.md")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	archiveOut := filepath.Join(t.TempDir(), "should-fail.tar.gz")
	_, err := runCLIForTest(t, "export", "--workspace", ws, "--mode", "full", "--output", archiveOut)
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for escaping symlink, got %v", err)
	}
	if _, statErr := os.Stat(archiveOut); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no archive file created on security rejection, statErr=%v", statErr)
	}
}

func TestTransferImportSecurityGuardsAndMacOSTCC(t *testing.T) {
	// 1. Zip-slip ../evil traversal rejected.
	slipArchive := filepath.Join(t.TempDir(), "zip-slip.tar.gz")
	writeCustomTarGzForTest(t, slipArchive, []tar.Header{
		{Name: "../evil.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len("pwned"))},
	}, [][]byte{[]byte("pwned")})

	slipTarget := filepath.Join(t.TempDir(), "safe-target")
	if _, err := runCLIForTest(t, "import", slipArchive, "--dir", slipTarget); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for ../evil zip-slip entry, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(slipTarget), "evil.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("zip-slip wrote outside target directory!")
	}

	// 2. Absolute path entry rejected.
	absArchive := filepath.Join(t.TempDir(), "abs-path.tar.gz")
	writeCustomTarGzForTest(t, absArchive, []tar.Header{
		{Name: "/tmp/abs-evil.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4},
	}, [][]byte{[]byte("evil")})
	if _, err := runCLIForTest(t, "import", absArchive, "--dir", filepath.Join(t.TempDir(), "abs-target")); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for absolute path entry, got %v", err)
	}

	// 3. Symlink entry rejected.
	symArchive := filepath.Join(t.TempDir(), "symlink.tar.gz")
	writeCustomTarGzForTest(t, symArchive, []tar.Header{
		{Name: "agents/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777},
	}, [][]byte{nil})
	if _, err := runCLIForTest(t, "import", symArchive, "--dir", filepath.Join(t.TempDir(), "sym-target")); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for symlink archive entry, got %v", err)
	}

	// 4. Hardlink entry rejected.
	hardArchive := filepath.Join(t.TempDir(), "hardlink.tar.gz")
	writeCustomTarGzForTest(t, hardArchive, []tar.Header{
		{Name: "agents/hard", Typeflag: tar.TypeLink, Linkname: "config.yaml", Mode: 0o644},
	}, [][]byte{nil})
	if _, err := runCLIForTest(t, "import", hardArchive, "--dir", filepath.Join(t.TempDir(), "hard-target")); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for hardlink archive entry, got %v", err)
	}

	// 5. Raw .env entry smuggled in archive rejected.
	envArchive := filepath.Join(t.TempDir(), "raw-env.tar.gz")
	writeCustomTarGzForTest(t, envArchive, []tar.Header{
		{Name: ".env", Typeflag: tar.TypeReg, Mode: 0o600, Size: 7},
	}, [][]byte{[]byte("A=12345")})
	if _, err := runCLIForTest(t, "import", envArchive, "--dir", filepath.Join(t.TempDir(), "env-target")); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for raw .env archive entry, got %v", err)
	}

	// 6. Manifest checksum mismatch rejected.
	badManifest := `{"schema_version":"1","mode":"template","workspace_name":"bad","files":{"config.yaml":"0000000000000000000000000000000000000000000000000000000000000000"}}`
	badHashArchive := filepath.Join(t.TempDir(), "bad-hash.tar.gz")
	writeCustomTarGzForTest(t, badHashArchive, []tar.Header{
		{Name: "manifest.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(badManifest))},
		{Name: "config.yaml", Typeflag: tar.TypeReg, Mode: 0o600, Size: 11},
	}, [][]byte{[]byte(badManifest), []byte("version: 1\n")})
	if _, err := runCLIForTest(t, "import", badHashArchive, "--dir", filepath.Join(t.TempDir(), "hash-target")); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for manifest checksum mismatch, got %v", err)
	}

	// 6b. Decompression bomb / size cap rejected cleanly.
	bombArchive := filepath.Join(t.TempDir(), "bomb.tar.gz")
	bigZeros := bytes.Repeat([]byte("A"), 4096)
	writeCustomTarGzForTest(t, bombArchive, []tar.Header{
		{Name: "agents/assistant/SOUL.md", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(bigZeros))},
	}, [][]byte{bigZeros})
	if _, err := readAndVerifyTransferArchiveWithLimits(bombArchive, 10, 1024, 2048); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for oversized archive entry, got %v", err)
	}
	if _, err := readAndVerifyTransferArchiveWithLimits(bombArchive, 10, 8192, 2048); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for total size cap exceeded, got %v", err)
	}

	// 7. macOS TCC Fail-Closed guard on import (rejected unless --allow-tcc-source).
	srcWS := filepath.Join(t.TempDir(), "tcc-src")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", srcWS); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}
	validArchive := filepath.Join(t.TempDir(), "valid.tar.gz")
	if out, err := runCLIForTest(t, "export", "--workspace", srcWS, "--mode", "template", "--output", validArchive); err != nil {
		t.Fatalf("export failed: %v\nout=%s", err, out)
	}

	origGOOS := transferGOOS
	origHome := transferUserHomeDir
	t.Cleanup(func() {
		transferGOOS = origGOOS
		transferUserHomeDir = origHome
	})

	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	transferUserHomeDir = func() (string, error) { return fakeHome, nil }
	docsTarget := filepath.Join(fakeHome, "Documents", "acme-imported")

	transferGOOS = "darwin"
	_, tccErr := runCLIForTest(t, "import", validArchive, "--dir", docsTarget)
	if !errors.Is(tccErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for darwin TCC import, got %v", tccErr)
	}
	var ec *errcode.ErrCode
	if !errors.As(tccErr, &ec) || !strings.Contains(ec.ActionHint, "~/.xtwin/") || !strings.Contains(ec.ActionHint, "--allow-tcc-source") {
		t.Fatalf("expected ~/.xtwin/ and --allow-tcc-source in TCC ActionHint, got %v", tccErr)
	}
	if _, statErr := os.Stat(filepath.Join(docsTarget, "config.yaml")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no files written when TCC guard blocks import")
	}

	// Explicit --allow-tcc-source succeeds with warning.
	allowOut, err := runCLIForTest(t, "import", validArchive, "--dir", docsTarget, "--allow-tcc-source")
	if err != nil {
		t.Fatalf("expected import --allow-tcc-source to succeed, got %v\nout=%s", err, allowOut)
	}
	if !strings.Contains(allowOut, "tcc_warning") {
		t.Fatalf("expected tcc_warning in --allow-tcc-source response, got:\n%s", allowOut)
	}

	// On Linux, ~/Documents is unaffected without --allow-tcc-source.
	transferGOOS = "linux"
	linuxDocsTarget := filepath.Join(fakeHome, "Documents", "linux-imported")
	if out, err := runCLIForTest(t, "import", validArchive, "--dir", linuxDocsTarget); err != nil {
		t.Fatalf("expected linux import under ~/Documents to succeed, got %v\nout=%s", err, out)
	}
}

func inspectTarGzForTest(t *testing.T, archivePath string) (map[string][]byte, []byte) {
	t.Helper()
	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gzr.Close()

	rawTar, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatal(err)
	}

	entries := make(map[string][]byte)
	tr := tar.NewReader(bytes.NewReader(rawTar))
	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		body, rErr := io.ReadAll(tr)
		if rErr != nil {
			t.Fatal(rErr)
		}
		entries[hdr.Name] = body
	}
	return entries, rawTar
}

func writeCustomTarGzForTest(t *testing.T, dstPath string, headers []tar.Header, bodies [][]byte) {
	t.Helper()
	f, err := os.Create(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	for i := range headers {
		hdr := headers[i]
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if len(bodies[i]) > 0 {
			if _, err := tw.Write(bodies[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func mapKeysForTest(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

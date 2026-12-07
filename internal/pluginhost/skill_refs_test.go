package pluginhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestPromptFragmentsExpansionAndSecurityConfinement(t *testing.T) {
	ws := t.TempDir()
	wsFrags := filepath.Join(ws, "agents", "fragments")
	if err := os.MkdirAll(wsFrags, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsFrags, "safety-core.md"), []byte("Never expose API tokens."), 0o600); err != nil {
		t.Fatal(err)
	}

	soulPath := filepath.Join(ws, "agents", "ops-bot", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soulPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(soulPath, []byte("You are ops-bot.\n\n{{fragment:safety-core}}"), 0o600); err != nil {
		t.Fatal(err)
	}

	pluginsDir := filepath.Join(ws, "plugins")
	packDir := filepath.Join(pluginsDir, "runbook-pack")
	packFrags := filepath.Join(packDir, "fragments")
	if err := os.MkdirAll(packFrags, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "triage-checklist.md"), []byte("1. Check error rate\n2. Check deploy diff"), 0o600); err != nil {
		t.Fatal(err)
	}
	packYAML := "api_version: xtwin.io/v1alpha1\nname: runbook-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\nattach_to:\n  - ops-bot\n"
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(packYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("Runbook steps:\n{{fragment:triage-checklist}}\nShared policy:\n{{fragment:safety-core}}"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		WorkspaceRoot: ws,
		Workspace:     config.WorkspaceConfig{PluginsDir: pluginsDir},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {SoulFile: soulPath},
		},
	}

	soul := cfg.ReadAgentSoul("ops-bot")
	if !strings.Contains(soul, "Never expose API tokens.") || strings.Contains(soul, "{{fragment:") {
		t.Fatalf("expected ReadAgentSoul to expand workspace fragment, got %q", soul)
	}

	host, err := Load(cfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("Load valid fragment pack failed: %v", err)
	}
	addendum := host.SystemPromptAddendum("ops-bot")
	if !strings.Contains(addendum, "1. Check error rate") || !strings.Contains(addendum, "Never expose API tokens.") {
		t.Fatalf("expected L1 SKILL.md to expand both pack and workspace fragments, got %q", addendum)
	}

	// Security 1: Bounded cycle-safe nested {{fragment:...}} expansion (depth <= 3 allowed; cycle and depth > 3 rejected).
	if err := os.WriteFile(filepath.Join(packFrags, "nested-ok.md"), []byte("level1: {{fragment:safety-core}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("{{fragment:nested-ok}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err != nil {
		t.Fatalf("expected bounded depth-2 nested fragment to succeed, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "cycle-a.md"), []byte("A -> {{fragment:cycle-b}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "cycle-b.md"), []byte("B -> {{fragment:cycle-a}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("{{fragment:cycle-a}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err == nil {
		t.Fatal("expected cyclic {{fragment:...}} recursion to be rejected")
	}
	if err := os.WriteFile(filepath.Join(packFrags, "d4.md"), []byte("leaf"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "d3.md"), []byte("3:{{fragment:d4}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "d2.md"), []byte("2:{{fragment:d3}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packFrags, "d1.md"), []byte("1:{{fragment:d2}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("{{fragment:d1}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err == nil {
		t.Fatal("expected nested {{fragment:...}} depth > 3 to be rejected")
	}

	// Security 2: Disallow path traversal in fragment name.
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("{{fragment:../secret}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err == nil {
		t.Fatal("expected traversal fragment name '../secret' to be rejected")
	}

	// Security 3: Disallow symlink fragment file via os.Lstat.
	secretOutside := filepath.Join(ws, "outside-secret.md")
	if err := os.WriteFile(secretOutside, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretOutside, filepath.Join(packFrags, "sym-frag.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("{{fragment:sym-frag}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err == nil {
		t.Fatal("expected symlink fragment file to be rejected")
	}

	// Security 4: Trailing unterminated {{fragment: after a valid {{fragment:...}} in the same file MUST be rejected!
	if _, err := config.ExpandPromptFragments("{{fragment:safety-core}}\n{{fragment:unterminated", wsFrags); err == nil {
		t.Fatal("expected trailing unterminated {{fragment: directive to be rejected")
	}

	// Security 5: Symlinked SKILL.md inside pack directory MUST be rejected via os.Lstat!
	_ = os.Remove(filepath.Join(packDir, "SKILL.md"))
	if err := os.Symlink(secretOutside, filepath.Join(packDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg, sdk.NewRegistry()); err == nil {
		t.Fatal("expected symlinked SKILL.md inside declarative pack to be rejected")
	}
}

func TestSkillReadReferenceToolConfinementAnd32KiBCap(t *testing.T) {
	ctx := context.Background()
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	refsDir := filepath.Join(pluginsDir, "incident-pack", "references")
	if err := os.MkdirAll(refsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refsDir, "error-codes.md"), []byte("# Error Codes\nE502: upstream timeout"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refsDir, "quotas.json"), []byte(`{"rpm":1200}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refsDir, "ignored.sh"), []byte("echo nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigBytes := strings.Repeat("x", 33*1024)
	if err := os.WriteFile(filepath.Join(refsDir, "too-large.txt"), []byte(bigBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(pluginsDir, "outside.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(refsDir, "sym.md")); err != nil {
		t.Fatal(err)
	}

	tp := NewSkillReferenceToolProvider(pluginsDir)
	tools, err := tp.ListTools(ctx)
	if err != nil || len(tools) != 1 || tools[0].QualifiedName != ToolNameSkillReadReference {
		t.Fatalf("unexpected tools from SkillReferenceToolProvider: %+v err=%v", tools, err)
	}

	// 1. Listing files in pack references/ omits non-allowed extensions and symlinks.
	listRes, err := tp.CallTool(ctx, ToolNameSkillReadReference, `{"pack":"incident-pack"}`)
	if err != nil || !strings.Contains(listRes.Content, "error-codes.md") || !strings.Contains(listRes.Content, "quotas.json") || strings.Contains(listRes.Content, "ignored.sh") || strings.Contains(listRes.Content, "sym.md") {
		t.Fatalf("unexpected reference list output: %+v err=%v", listRes, err)
	}

	// 2. Reading valid .md file succeeds.
	readRes, err := tp.CallTool(ctx, ToolNameSkillReadReference, `{"pack":"incident-pack","file":"error-codes.md"}`)
	if err != nil || !strings.Contains(readRes.Content, "E502: upstream timeout") {
		t.Fatalf("expected error-codes.md content, got %+v err=%v", readRes, err)
	}

	// 3. Path traversal, symlink, disallowed extension, and >32 KiB file are all rejected!
	for _, badArgs := range []string{
		`{"pack":"../plugins","file":"error-codes.md"}`,
		`{"pack":"incident-pack","file":"../plugin.yaml"}`,
		`{"pack":"incident-pack","file":"sym.md"}`,
		`{"pack":"incident-pack","file":"ignored.sh"}`,
		`{"pack":"incident-pack","file":"too-large.txt"}`,
	} {
		if _, err := tp.CallTool(ctx, ToolNameSkillReadReference, badArgs); err == nil {
			t.Fatalf("expected CallTool(%s) to fail security/size validation", badArgs)
		}
	}
}

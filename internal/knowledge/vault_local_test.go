package knowledge

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestLocalVaultSandboxAndOperations(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultRoot := filepath.Join(wsDir, "vault")
	outsideDir := t.TempDir()

	outsideSecret := filepath.Join(outsideDir, "secret.md")
	if err := os.WriteFile(outsideSecret, []byte("# Secret\nTOP_SECRET_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	v, err := NewLocalVault(config.VaultConfig{
		ID:                "default",
		Mode:              config.VaultModeLocal,
		RootPath:          vaultRoot,
		ObsidianVaultName: "My Obsidian Vault",
	})
	if err != nil {
		t.Fatalf("NewLocalVault failed: %v", err)
	}

	// Non-existent root_path lists 0 files and reports HealthWarning.
	if files, err := v.ListFiles(ctx); err != nil || len(files) != 0 {
		t.Fatalf("expected empty ListFiles on missing dir, got files=%v err=%v", files, err)
	}
	if rep := v.Health(ctx); rep.State != sdk.HealthWarning {
		t.Fatalf("expected HealthWarning for missing dir, got %+v", rep)
	}

	// Create valid files, dot-dirs, non-md files, escaping symlink, and broken symlink.
	if err := os.MkdirAll(filepath.Join(vaultRoot, ".obsidian"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, ".obsidian", "app.md"), []byte("hidden"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultRoot, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, "01-Notes", "image.png"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, "01-Notes", "guide.md"), []byte("# Guide\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(vaultRoot, "01-Notes", "escape.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(vaultRoot, "01-Notes", "missing-target.md"), filepath.Join(vaultRoot, "01-Notes", "broken.md")); err != nil {
		t.Fatal(err)
	}
	// Filename starting with ".." (not a traversal segment) should remain valid.
	if err := os.WriteFile(filepath.Join(vaultRoot, "01-Notes", "..dots.md"), []byte("# Dots\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if rep := v.Health(ctx); rep.State != sdk.HealthHealthy {
		t.Fatalf("expected HealthHealthy, got %+v", rep)
	}

	files, err := v.ListFiles(ctx)
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	if len(files) != 2 || files[0].RelPath != "01-Notes/..dots.md" || files[1].RelPath != "01-Notes/guide.md" {
		t.Fatalf("unexpected ListFiles result: %+v", files)
	}
	if files[1].ContentSHA256 == "" || files[1].ModTimeNS == 0 {
		t.Fatalf("expected sha256 and modtime populated on VaultFile: %+v", files[1])
	}

	// Read valid file.
	got, err := v.ReadFile(ctx, "01-Notes/guide.md")
	if err != nil || string(got.Content) != "# Guide\nHello\n" {
		t.Fatalf("ReadFile failed: err=%v got=%+v", err, got)
	}

	// Sandbox rejection checks on ReadFile.
	for _, bad := range []string{
		"",
		"../secret.md",
		`..\secret.md`,
		"/etc/passwd",
		"C:\\Windows\\win.ini",
		"01-Notes/bad\x00.md",
		"01-Notes/escape.md",
		"01-Notes/broken.md",
	} {
		if _, err := v.ReadFile(ctx, bad); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("ReadFile(%q): expected ErrParamInvalid, got %v", bad, err)
		}
	}

	// DeepLink formatting (%20 encoded, no raw spaces).
	dl := v.DeepLink("01-Notes/obsidian-guide.md")
	if strings.Contains(dl, " ") || !strings.HasPrefix(dl, "obsidian://open?vault=My%20Obsidian%20Vault") {
		t.Fatalf("unexpected DeepLink: %q", dl)
	}
	parsed, err := url.Parse(dl)
	if err != nil || parsed.Query().Get("vault") != "My Obsidian Vault" || parsed.Query().Get("file") != "01-Notes/obsidian-guide" {
		t.Fatalf("DeepLink failed url.Parse check: %q err=%v", dl, err)
	}

	// Without obsidian_vault_name, DeepLink returns normalized relative path.
	vPlain, err := NewLocalVault(config.VaultConfig{ID: "plain", Mode: config.VaultModeLocal, RootPath: vaultRoot})
	if err != nil {
		t.Fatal(err)
	}
	if plainDL := vPlain.DeepLink("./01-Notes/guide.md"); plainDL != "01-Notes/guide.md" {
		t.Fatalf("expected plain relative link, got %q", plainDL)
	}
}

func TestLocalVaultApplyMutationsAtomicAndConfined(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultRoot := filepath.Join(wsDir, "vault")
	outsideDir := t.TempDir()

	v, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Atomic write into nested non-existent directory.
	res, err := v.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: "00-Drafts/sub/draft-1.md",
			Content: []byte("---\ntitle: Draft 1\nstatus: draft\n---\nHello\n"),
		},
	})
	if err != nil {
		t.Fatalf("ApplyMutations write failed: %v", err)
	}
	if res.Mode != config.VaultModeLocal || res.Ref != "00-Drafts/sub/draft-1.md" {
		t.Fatalf("unexpected WritebackResult: %+v", res)
	}

	// Rename with updated content (simulates kb_promote).
	_, err = v.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:       MutationRename,
			RelPath:    "00-Drafts/sub/draft-1.md",
			NewRelPath: "01-Notes/promoted-1.md",
			Content:    []byte("---\ntitle: Draft 1\nstatus: published\n---\nPromoted\n"),
		},
	})
	if err != nil {
		t.Fatalf("ApplyMutations rename with content failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(vaultRoot, "00-Drafts", "sub", "draft-1.md")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old draft removed after rename, statErr=%v", statErr)
	}
	promoted, err := v.ReadFile(ctx, "01-Notes/promoted-1.md")
	if err != nil || !strings.Contains(string(promoted.Content), "status: published") {
		t.Fatalf("expected promoted file updated, err=%v got=%+v", err, promoted)
	}

	// Refuse writing through symlink target or escaping parent symlink.
	outsideFile := filepath.Join(outsideDir, "outside.md")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(vaultRoot, "01-Notes", "sym-target.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(vaultRoot, "01-Notes", "sym-dir")); err != nil {
		t.Fatal(err)
	}

	for _, badMut := range []VaultMutation{
		{Kind: MutationWrite, RelPath: "01-Notes/sym-target.md", Content: []byte("overwrite")},
		{Kind: MutationWrite, RelPath: "01-Notes/sym-dir/nested.md", Content: []byte("overwrite")},
		{Kind: MutationWrite, RelPath: "../outside-new.md", Content: []byte("escape")},
	} {
		if _, err := v.ApplyMutations(ctx, []VaultMutation{badMut}); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for %+v, got %v", badMut, err)
		}
	}

	// Pre-validation prevents partial batch execution when second mutation is invalid.
	_, err = v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationWrite, RelPath: "01-Notes/should-not-exist.md", Content: []byte("nope")},
		{Kind: MutationWrite, RelPath: "../escape.md", Content: []byte("bad")},
	})
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on batch pre-validation, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(vaultRoot, "01-Notes", "should-not-exist.md")); !os.IsNotExist(statErr) {
		t.Fatalf("expected pre-validation to prevent first mutation write")
	}

	// Delete is idempotent.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationDelete, RelPath: "01-Notes/promoted-1.md"},
		{Kind: MutationDelete, RelPath: "01-Notes/promoted-1.md"},
	}); err != nil {
		t.Fatalf("idempotent delete failed: %v", err)
	}
}

func TestLocalVaultDoubleDotDirSymmetry(t *testing.T) {
	ctx := context.Background()
	vaultRoot := filepath.Join(t.TempDir(), "vault")

	v, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(vaultRoot, ".obsidian"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultRoot, ".obsidian", "config.md"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationWrite, RelPath: "..valid-dir/note.md", Content: []byte("# Double Dot Dir Note\n")},
	}); err != nil {
		t.Fatalf("ApplyMutations write to ..valid-dir failed: %v", err)
	}

	got, err := v.ReadFile(ctx, "..valid-dir/note.md")
	if err != nil || string(got.Content) != "# Double Dot Dir Note\n" {
		t.Fatalf("ReadFile(..valid-dir/note.md) failed: err=%v got=%+v", err, got)
	}

	files, err := v.ListFiles(ctx)
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	if len(files) != 1 || files[0].RelPath != "..valid-dir/note.md" {
		t.Fatalf("expected ..valid-dir/note.md in ListFiles, got %+v", files)
	}
}

func TestLocalVaultListFilesSupportsAltMarkdownExtension(t *testing.T) {
	ctx := context.Background()
	vaultRoot := filepath.Join(t.TempDir(), "vault")

	v, err := NewLocalVault(config.VaultConfig{
		ID:                "default",
		Mode:              config.VaultModeLocal,
		RootPath:          vaultRoot,
		ObsidianVaultName: "Team Vault",
	})
	if err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(vaultRoot, "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "std.md"), []byte("# Std\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "alt.markdown"), []byte("# Alt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "upper.MARKDOWN"), []byte("# Upper\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(notesDir, "alt.markdown"), filepath.Join(notesDir, "sym.markdown")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "ignore.txt"), []byte("nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	files, err := v.ListFiles(ctx)
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	if len(files) != 4 {
		t.Fatalf("expected 4 markdown files (.md, .markdown, .MARKDOWN, symlink), got %+v", files)
	}
	got := make(map[string]bool, len(files))
	for _, f := range files {
		got[f.RelPath] = true
	}
	for _, want := range []string{"01-Notes/std.md", "01-Notes/alt.markdown", "01-Notes/upper.MARKDOWN", "01-Notes/sym.markdown"} {
		if !got[want] {
			t.Fatalf("expected %q in ListFiles output, got %+v", want, files)
		}
	}
	if dl := v.DeepLink("01-Notes/alt.markdown"); dl != "obsidian://open?vault=Team%20Vault&file=01-Notes%2Falt" {
		t.Fatalf("unexpected DeepLink for .markdown file: %q", dl)
	}
}

func TestLocalVaultRenameAndDeleteSafety(t *testing.T) {
	ctx := context.Background()
	vaultRoot := filepath.Join(t.TempDir(), "vault")

	v, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(vaultRoot, "01-Notes")
	emptyDir := filepath.Join(vaultRoot, "01-Notes", "empty-dir")
	if err := os.MkdirAll(emptyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(notesDir, "real.md")
	if err := os.WriteFile(realFile, []byte("# Real\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	internalLink := filepath.Join(notesDir, "internal-link.md")
	if err := os.Symlink(realFile, internalLink); err != nil {
		t.Fatal(err)
	}

	// MutationRename rejects confined internal symlink source without moving target.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationRename, RelPath: "01-Notes/internal-link.md", NewRelPath: "01-Notes/renamed.md"},
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid renaming symlink source, got %v", err)
	}
	if _, statErr := os.Stat(realFile); statErr != nil {
		t.Fatalf("expected real.md preserved after rejected symlink rename, statErr=%v", statErr)
	}

	// MutationRename rejects directory source.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationRename, RelPath: "01-Notes/empty-dir", NewRelPath: "01-Notes/renamed-dir"},
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid renaming directory, got %v", err)
	}

	// MutationDelete rejects directory target and symlink target.
	for _, rel := range []string{"01-Notes/empty-dir", "01-Notes/internal-link.md"} {
		if _, err := v.ApplyMutations(ctx, []VaultMutation{
			{Kind: MutationDelete, RelPath: rel},
		}); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid deleting %q, got %v", rel, err)
		}
	}
	if _, statErr := os.Stat(emptyDir); statErr != nil {
		t.Fatalf("expected empty-dir preserved after rejected delete, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(realFile); statErr != nil {
		t.Fatalf("expected real.md preserved after rejected symlink delete, statErr=%v", statErr)
	}
}

func TestLocalVaultApplyMutationsNoOverwrite(t *testing.T) {
	ctx := context.Background()
	vaultRoot := filepath.Join(t.TempDir(), "vault")

	v, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationWrite, RelPath: "01-Notes/existing.md", Content: []byte("ORIGINAL")},
		{Kind: MutationWrite, RelPath: "00-Drafts/draft.md", Content: []byte("DRAFT")},
	}); err != nil {
		t.Fatal(err)
	}

	// MutationWrite with NoOverwrite=true rejects existing target.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationWrite, RelPath: "01-Notes/existing.md", Content: []byte("OVERWRITE"), NoOverwrite: true},
	}); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected on write with NoOverwrite=true, got %v", err)
	}

	// MutationRename with NoOverwrite=true rejects existing target and preserves draft & target.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationRename, RelPath: "00-Drafts/draft.md", NewRelPath: "01-Notes/existing.md", Content: []byte("PROMOTED"), NoOverwrite: true},
	}); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected on rename with NoOverwrite=true, got %v", err)
	}
	gotTarget, err := v.ReadFile(ctx, "01-Notes/existing.md")
	if err != nil || string(gotTarget.Content) != "ORIGINAL" {
		t.Fatalf("expected existing target preserved, got %+v err=%v", gotTarget, err)
	}
	if _, err := v.ReadFile(ctx, "00-Drafts/draft.md"); err != nil {
		t.Fatalf("expected draft preserved after rejected rename, err=%v", err)
	}

	// In-place rename (cleanSrc == cleanDst) with NoOverwrite=true is allowed.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationRename, RelPath: "00-Drafts/draft.md", NewRelPath: "00-Drafts/draft.md", Content: []byte("DRAFT_UPDATED"), NoOverwrite: true},
	}); err != nil {
		t.Fatalf("expected in-place rename allowed, got %v", err)
	}

	// Explicit overwrite (NoOverwrite=false) succeeds.
	if _, err := v.ApplyMutations(ctx, []VaultMutation{
		{Kind: MutationRename, RelPath: "00-Drafts/draft.md", NewRelPath: "01-Notes/existing.md", Content: []byte("PROMOTED"), NoOverwrite: false},
	}); err != nil {
		t.Fatalf("expected rename with NoOverwrite=false to succeed, got %v", err)
	}
	gotAfter, err := v.ReadFile(ctx, "01-Notes/existing.md")
	if err != nil || string(gotAfter.Content) != "PROMOTED" {
		t.Fatalf("expected target overwritten when NoOverwrite=false, got %+v err=%v", gotAfter, err)
	}
}

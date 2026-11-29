package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
)

func TestSyncVaultIncrementalRebuildAndMalformedResilience(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	noteA := filepath.Join(vaultDir, "01-Notes", "note-a.md")
	noteB := filepath.Join(vaultDir, "00-Drafts", "note-b.md")
	if err := os.MkdirAll(filepath.Dir(noteA), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(noteB), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(noteA, []byte(`---
title: Note Alpha
status: published
curation_tier: published
tags: [go, sqlite]
summary: Alpha architecture
---

See [[00-Drafts/note-b]] for details.

`+"```markdown\n[[ignored-in-fence]]\n```\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noteB, []byte(`---
status: draft
---

# Draft Heading

Draft body without explicit title or curation_tier.
`), 0o600); err != nil {
		t.Fatal(err)
	}

	embedCalls := 0
	syncer := NewSyncer(
		st,
		WithTokenizer(func(text string) string {
			return strings.Join(strings.Fields(strings.ToLower(text)), " ")
		}),
		WithEmbedder(func(_ context.Context, _ store.KBNote, _ []byte) error {
			embedCalls++
			// Fail-Open: error here must NOT abort SyncVault.
			return errors.New("embedding endpoint unavailable")
		}),
	)

	stats1, err := syncer.SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("first SyncVault failed: %v", err)
	}
	if stats1.Scanned != 2 || stats1.Indexed != 2 || stats1.Skipped != 0 || stats1.Deleted != 0 || embedCalls != 2 {
		t.Fatalf("unexpected first sync stats: %+v embedCalls=%d", stats1, embedCalls)
	}

	gotA, okA, err := st.GetKBNote(ctx, "default", "01-Notes/note-a.md")
	if err != nil || !okA {
		t.Fatalf("GetKBNote A failed: ok=%v err=%v", okA, err)
	}
	if !strings.Contains(gotA.WikiLinksJSON, "00-Drafts/note-b") || strings.Contains(gotA.WikiLinksJSON, "ignored-in-fence") {
		t.Fatalf("unexpected wikilinks_json on note-a: %q", gotA.WikiLinksJSON)
	}

	gotB, okB, err := st.GetKBNote(ctx, "default", "00-Drafts/note-b.md")
	if err != nil || !okB {
		t.Fatalf("GetKBNote B failed: ok=%v err=%v", okB, err)
	}
	if gotB.Title != "Draft Heading" || gotB.Status != store.KBStatusDraft || gotB.CurationTier != store.KBTierRawCandidate {
		t.Fatalf("unexpected derived metadata for draft note-b: %+v", gotB)
	}

	// Incremental skip preserves updated_at when mtime & sha256 match.
	time.Sleep(1100 * time.Millisecond)
	stats2, err := syncer.SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("second SyncVault failed: %v", err)
	}
	if stats2.Scanned != 2 || stats2.Skipped != 2 || stats2.Indexed != 0 {
		t.Fatalf("expected 2 skipped notes on unchanged sync, got %+v", stats2)
	}
	gotA2, _, _ := st.GetKBNote(ctx, "default", "01-Notes/note-a.md")
	if gotA2.UpdatedAt != gotA.UpdatedAt {
		t.Fatalf("expected updated_at preserved on skipped note: before=%q after=%q", gotA.UpdatedAt, gotA2.UpdatedAt)
	}

	// Modify note-a, delete note-b, and add malformed frontmatter note bad-fm.md.
	if err := os.WriteFile(noteA, []byte("---\ntitle: Note Alpha Modified\nstatus: published\n---\nUpdated content.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(noteB); err != nil {
		t.Fatal(err)
	}
	badFM := filepath.Join(vaultDir, "01-Notes", "bad-fm.md")
	if err := os.WriteFile(badFM, []byte("---\ntitle: [unclosed-yaml-array\nstatus: published\n---\nBody still indexed.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stats3, err := syncer.SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("third SyncVault should remain resilient to malformed frontmatter: %v", err)
	}
	if stats3.Scanned != 2 || stats3.Indexed != 2 || stats3.Deleted != 1 || stats3.Errors != 1 || len(stats3.Warnings) != 1 {
		t.Fatalf("unexpected third sync stats: %+v", stats3)
	}
	if _, foundB, _ := st.GetKBNote(ctx, "default", "00-Drafts/note-b.md"); foundB {
		t.Fatalf("expected deleted note-b removed from kb_notes")
	}

	// Clear FTS and verify rebuild=true restores FTS entries even for unchanged files.
	if err := st.ClearKBNotesFTS(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	stats4, err := syncer.SyncVault(ctx, vault, true)
	if err != nil {
		t.Fatalf("rebuild SyncVault failed: %v", err)
	}
	if stats4.Indexed != 2 || stats4.Skipped != 0 {
		t.Fatalf("expected rebuild to reindex all 2 files, got %+v", stats4)
	}
}

func TestSyncVaultFenceAwareFallbackHeading(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(vaultDir, "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(notesDir, "fence-then-heading.md"), []byte(""+
		"```bash\n"+
		"# shell comment must not be title\n"+
		"echo ok\n"+
		"```\n\n"+
		"# Real Prose Heading\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(notesDir, "code-only-fallback.md"), []byte(""+
		"~~~python\n"+
		"# python comment must not be title\n"+
		"print('hi')\n"+
		"~~~\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(notesDir, "nested-fence.md"), []byte(""+
		"````markdown\n"+
		"```\n"+
		"# nested code comment\n"+
		"```\n"+
		"````\n"+
		"# Outer Heading\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	syncer := NewSyncer(st)
	stats, err := syncer.SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}
	if stats.Indexed != 3 {
		t.Fatalf("expected 3 indexed notes, got %+v", stats)
	}

	cases := []struct {
		relPath   string
		wantTitle string
	}{
		{"01-Notes/fence-then-heading.md", "Real Prose Heading"},
		{"01-Notes/code-only-fallback.md", "code-only-fallback"},
		{"01-Notes/nested-fence.md", "Outer Heading"},
	}
	for _, tc := range cases {
		note, ok, err := st.GetKBNote(ctx, "default", tc.relPath)
		if err != nil || !ok {
			t.Fatalf("GetKBNote(%q) failed: ok=%v err=%v", tc.relPath, ok, err)
		}
		if note.Title != tc.wantTitle {
			t.Fatalf("%s: expected title %q, got %q", tc.relPath, tc.wantTitle, note.Title)
		}
	}
}

func TestSyncVaultIndexesDotMarkdownExtensionAndStemTitle(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(vaultDir, "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "alt-note.markdown"), []byte("Body without heading or frontmatter title.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stats, err := NewSyncer(st).SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}
	if stats.Scanned != 1 || stats.Indexed != 1 {
		t.Fatalf("expected 1 scanned and 1 indexed .markdown note, got %+v", stats)
	}
	got, ok, err := st.GetKBNote(ctx, "default", "01-Notes/alt-note.markdown")
	if err != nil || !ok {
		t.Fatalf("expected 01-Notes/alt-note.markdown in kb_notes, ok=%v err=%v", ok, err)
	}
	if got.Title != "alt-note" {
		t.Fatalf("expected fallback stem title %q, got %q", "alt-note", got.Title)
	}
}

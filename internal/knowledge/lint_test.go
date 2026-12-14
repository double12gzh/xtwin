package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type stubLintVault struct {
	id      string
	files   []VaultFile
	readErr map[string]error
}

func (v *stubLintVault) ID() string   { return v.id }
func (v *stubLintVault) Mode() string { return config.VaultModeLocal }
func (v *stubLintVault) ListFiles(ctx context.Context) ([]VaultFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return v.files, nil
}
func (v *stubLintVault) ReadFile(ctx context.Context, relPath string) (VaultFile, error) {
	if err := ctx.Err(); err != nil {
		return VaultFile{}, err
	}
	if err, ok := v.readErr[relPath]; ok {
		return VaultFile{}, err
	}
	for _, f := range v.files {
		if f.RelPath == relPath {
			return f, nil
		}
	}
	return VaultFile{}, errcode.ErrTaskNotFound
}
func (v *stubLintVault) ApplyMutations(context.Context, []VaultMutation) (WritebackResult, error) {
	return WritebackResult{}, nil
}
func (v *stubLintVault) DeepLink(relPath string) string { return relPath }
func (v *stubLintVault) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "stub_" + v.id, State: sdk.HealthHealthy}
}

func TestLintEmptyAndCleanVaultJSONSerialization(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	linter := NewLinter(nil, WithLintVaults(vault))
	emptyReport, err := linter.Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint empty vault failed: %v", err)
	}
	if emptyReport.Scanned != 0 || emptyReport.IssueCount != 0 || emptyReport.Issues == nil {
		t.Fatalf("unexpected empty report: %#v", emptyReport)
	}

	rawEmpty, err := json.Marshal(emptyReport)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEmpty), `"issues":[]`) {
		t.Fatalf("expected non-null empty issues array in JSON, got: %s", string(rawEmpty))
	}

	// Add clean linked notes.
	notesDir := filepath.Join(vaultDir, "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "alpha.md"), []byte("---\ntitle: Alpha\nstatus: published\nvalid_until: \"2099-12-31\"\n---\nLink to [[beta]].\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "beta.md"), []byte("# Beta\nPlain markdown note without frontmatter.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleanReport, err := linter.Run(ctx, "")
	if err != nil {
		t.Fatalf("lint clean vault failed: %v", err)
	}
	if cleanReport.Scanned != 2 || cleanReport.IssueCount != 0 || cleanReport.VaultID != "default" {
		t.Fatalf("unexpected clean report: %#v", cleanReport)
	}
}

func TestLintBrokenWikiLinksAndFencedCodeExclusion(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	files := map[string]string{
		"01-Notes/real-target.md": "# Real Target\nTarget content.\n",
		"01-Notes/sub/sibling.md": "# Sibling\nSibling content.\n",
		"01-Notes/sub/nested.md": `---
title: Nested Note
status: published
---
Valid links:
- [[real-target]]
- [[01-Notes/real-target]]
- [[real-target.md]]
- [[real-target#section|alias]]
- [[../real-target]]
- [[sibling]]
- [[sub/sibling]]
- [[#same-note-heading]]
- ![[assets/diagram.png]]
- ` + "`[[fake-inline-code]]`" + `

` + "```markdown\n[[fake-backtick-fence]]\n```\n\n~~~\n[[fake-tilde-fence]]\n~~~\n",
		"01-Notes/broken.md": `---
title: Broken Links
status: published
---
Broken: [[missing-doc]], duplicate [[missing-doc]], nested [[folder/missing#sec|alias]], embed ![[missing-embed]].
`,
	}

	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Summary.BrokenWikiLinks != 3 || report.IssueCount != 3 {
		t.Fatalf("expected exactly 3 broken wikilink issues, got %#v", report)
	}

	targets := make(map[string]LintIssue, len(report.Issues))
	for _, iss := range report.Issues {
		if iss.Kind != LintIssueBrokenWikiLink || iss.Severity != LintSeverityWarning {
			t.Fatalf("unexpected issue metadata: %#v", iss)
		}
		if iss.RelPath != "01-Notes/broken.md" || strings.TrimSpace(iss.Hint) == "" {
			t.Fatalf("unexpected issue path or empty hint: %#v", iss)
		}
		targets[iss.Target] = iss
	}
	for _, want := range []string{"missing-doc", "folder/missing", "missing-embed"} {
		if _, ok := targets[want]; !ok {
			t.Fatalf("expected broken target %q in %#v", want, report.Issues)
		}
	}
}

func TestLintInvalidFrontmatterResilience(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	files := map[string]string{
		"01-Notes/unterminated.md": "---\ntitle: Unterminated\n# missing closing fence\n",
		"01-Notes/bad-yaml.md":     "---\ntitle: [unclosed\ntoken: sk-secret1234567890abcdef\n---\nAlso links [[missing-after-bad-fm]].\n",
		"01-Notes/non-map.md":      "---\n- item1\n- item2\n---\nBody.\n",
		"01-Notes/bad-status.md":   "---\ntitle: Bad Status\nstatus: invalid_state\n---\nBody.\n",
		"01-Notes/bad-date.md":     "---\ntitle: Bad Date\nvalid_until: not-a-date\n---\nBody.\n",
		"01-Notes/valid-peer.md":   "---\ntitle: Valid Peer\nstatus: published\n---\nAll good.\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Scanned != 6 {
		t.Fatalf("expected 6 scanned files, got %d", report.Scanned)
	}
	if report.Summary.InvalidFrontmatter != 5 {
		t.Fatalf("expected 5 invalid_frontmatter issues, got %#v", report.Summary)
	}
	if report.Summary.BrokenWikiLinks != 1 {
		t.Fatalf("expected 1 broken_wikilink extracted after closed bad frontmatter, got %#v", report.Summary)
	}
	for _, iss := range report.Issues {
		if iss.RelPath == "01-Notes/valid-peer.md" {
			t.Fatalf("valid-peer.md should not have issues: %#v", iss)
		}
		if strings.Contains(iss.Message, "sk-secret1234567890abcdef") {
			t.Fatalf("expected secret redaction in message, got: %s", iss.Message)
		}
		if iss.Kind == LintIssueInvalidFrontmatter && iss.Severity != LintSeverityError {
			t.Fatalf("expected error severity for invalid_frontmatter, got %#v", iss)
		}
		if strings.TrimSpace(iss.Hint) == "" {
			t.Fatalf("expected non-empty hint on issue %#v", iss)
		}
	}
}

func TestLintExpiredValidUntil(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	files := map[string]string{
		"01-Notes/expired.md":    "---\ntitle: Expired\nstatus: published\nvalid_until: \"2026-06-14\"\n---\nOld.\n",
		"01-Notes/due-today.md":  "---\ntitle: Today\nstatus: published\nvalid_until: \"2026-06-15\"\n---\nValid today.\n",
		"01-Notes/future.md":     "---\ntitle: Future\nstatus: published\nvalid_until: \"2026-06-16\"\n---\nValid.\n",
		"01-Notes/archived.md":   "---\ntitle: Archived\nstatus: archived\nvalid_until: \"2020-01-01\"\n---\nArchived.\n",
		"01-Notes/superseded.md": "---\ntitle: Superseded\nstatus: superseded\nvalid_until: \"2020-01-01\"\n---\nSuperseded.\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(
		nil,
		WithLintVaults(vault),
		WithLintNow(func() time.Time { return now }),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.IssueCount != 1 || report.Summary.ExpiredNotes != 1 {
		t.Fatalf("expected 1 expired_note issue, got %#v", report)
	}
	iss := report.Issues[0]
	if iss.Kind != LintIssueExpiredNote || iss.RelPath != "01-Notes/expired.md" || iss.ValidUntil != "2026-06-14" || strings.TrimSpace(iss.Hint) == "" {
		t.Fatalf("unexpected expired issue: %#v", iss)
	}
}

func TestLintZombieNotes(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	files := map[string]string{
		"01-Notes/fresh.md":         "---\ntitle: Fresh\nstatus: published\n---\nFresh.\n",
		"01-Notes/old-mtime.md":     "---\ntitle: Old Mtime\nstatus: published\n---\nOld disk mtime.\n",
		"01-Notes/old-updated.md":   "---\ntitle: Old Updated\nstatus: published\n---\nBackdated DB updated_at.\n",
		"01-Notes/old-with-hit.md":  "---\ntitle: Old With Hit\nstatus: published\n---\nRecently retrieved.\n",
		"01-Notes/old-stale-hit.md": "---\ntitle: Old Stale Hit\nstatus: published\n---\nOnly retrieved long ago.\n",
		"01-Notes/old-archived.md":  "---\ntitle: Old Archived\nstatus: archived\n---\nArchived.\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC()
	oldTime := now.Add(-100 * 24 * time.Hour)
	for _, rel := range []string{"01-Notes/old-mtime.md", "01-Notes/old-with-hit.md", "01-Notes/old-stale-hit.md", "01-Notes/old-archived.md"} {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.Chtimes(abs, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	// Backdate updated_at on old-updated.md via UpsertKBNote to simulate aged index metadata.
	oldUpdatedNote, found, err := st.GetKBNote(ctx, "default", "01-Notes/old-updated.md")
	if err != nil || !found {
		t.Fatalf("expected old-updated.md in store: found=%v err=%v", found, err)
	}
	oldUpdatedNote.UpdatedAt = oldTime.Format(time.RFC3339)
	if _, err := st.UpsertKBNote(ctx, oldUpdatedNote, store.KBNoteFTSTokens{TitleTok: "old updated"}); err != nil {
		t.Fatal(err)
	}

	// Record telemetry for old-with-hit (recent) and old-stale-hit (simulated 120d before a future 'now').
	if err := st.RecordKBTelemetry(ctx,
		store.KBTelemetryEntry{
			RequestID: "req-recent",
			VaultID:   "default",
			RelPath:   "01-Notes/old-with-hit.md",
			Score:     0.9,
			Source:    store.KBTelemetrySourceSearch,
		},
	); err != nil {
		t.Fatal(err)
	}

	// Also test at a future 'now' (+100d) vs current 'now':
	// First run at 'now': old-mtime, old-updated, old-stale-hit should be flagged; fresh, old-with-hit, old-archived should NOT.
	report, err := NewLinter(
		st,
		WithLintVaults(vault),
		WithLintNow(func() time.Time { return now }),
		WithLintStaleDays(90),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Summary.ZombieNotes != 3 || report.IssueCount != 3 {
		t.Fatalf("expected 3 zombie notes, got %#v", report)
	}
	zombies := make(map[string]LintIssue, 3)
	for _, iss := range report.Issues {
		if iss.Kind != LintIssueZombieNote || iss.LastUpdated == "" || strings.TrimSpace(iss.Hint) == "" {
			t.Fatalf("unexpected zombie issue: %#v", iss)
		}
		zombies[iss.RelPath] = iss
	}
	for _, want := range []string{"01-Notes/old-mtime.md", "01-Notes/old-updated.md", "01-Notes/old-stale-hit.md"} {
		if _, ok := zombies[want]; !ok {
			t.Fatalf("expected zombie issue for %q, got %#v", want, report.Issues)
		}
	}

	// If now advances +100 days with a 30-day zombie threshold, old-with-hit's telemetry expires outside the 30-day window.
	futureNow := now.Add(100 * 24 * time.Hour)
	futureReport, err := NewLinter(
		st,
		WithLintVaults(vault),
		WithLintNow(func() time.Time { return futureNow }),
		WithZombieThreshold(30*24*time.Hour),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("future lint failed: %v", err)
	}
	if futureReport.Summary.ZombieNotes != 5 {
		t.Fatalf("expected all 5 non-archived notes to become zombies 100d later with 30d threshold, got %#v", futureReport)
	}
}

func TestLintMultiVaultDeterministicOrderAndErrors(t *testing.T) {
	ctx := context.Background()

	var nilLinter *Linter
	if _, err := nilLinter.Run(ctx, ""); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for nil linter, got %v", err)
	}

	vaultA := &stubLintVault{
		id: "vault-a",
		files: []VaultFile{
			{RelPath: "b.md", Content: []byte("[[missing-b]]")},
			{RelPath: "a.md", Content: []byte("[[missing-a]]")},
		},
	}
	vaultB := &stubLintVault{
		id: "vault-b",
		files: []VaultFile{
			{RelPath: "unreadable.md"},
			{RelPath: "ok.md", Content: []byte("# OK\n")},
		},
		readErr: map[string]error{
			"unreadable.md": errors.New("open failed token=sk-supersecret1234567890"),
		},
	}

	linter := NewLinter(nil, WithLintVaults(vaultB, vaultA))

	if _, err := linter.Run(ctx, "unknown-vault"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown vault, got %v", err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := linter.Run(cancelledCtx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	report, err := linter.Run(ctx, "")
	if err != nil {
		t.Fatalf("multi-vault lint failed: %v", err)
	}
	if report.VaultCount != 2 || report.Scanned != 4 || report.IssueCount != 3 {
		t.Fatalf("unexpected multi-vault report: %#v", report)
	}
	if report.Summary.BrokenWikiLinks != 2 || report.Summary.ReadErrors != 1 {
		t.Fatalf("unexpected multi-vault summary: %#v", report.Summary)
	}
	// Deterministic sort: vault-a/a.md, vault-a/b.md, vault-b/unreadable.md
	if report.Issues[0].VaultID != "vault-a" || report.Issues[0].RelPath != "a.md" ||
		report.Issues[1].VaultID != "vault-a" || report.Issues[1].RelPath != "b.md" ||
		report.Issues[2].VaultID != "vault-b" || report.Issues[2].Kind != LintIssueReadError {
		t.Fatalf("unexpected issue sort order: %#v", report.Issues)
	}
	if strings.Contains(report.Issues[2].Message, "sk-supersecret1234567890") {
		t.Fatalf("expected secret redaction in read_error message, got: %s", report.Issues[2].Message)
	}
}

func TestLintStaleDaysOverflowGuard(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "fresh.md"), []byte("---\ntitle: Fresh\nstatus: published\n---\nFresh.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(vaultDir, "hundred-days.md")
	if err := os.WriteFile(oldPath, []byte("---\ntitle: Aged\nstatus: published\n---\nAged.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	oldTime := now.Add(-100 * 24 * time.Hour)
	if err := os.Chtimes(oldPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	for _, hugeDays := range []int{MaxLintStaleDays + 1, 200000, math.MaxInt} {
		linter := NewLinter(
			st,
			WithLintVaults(vault),
			WithLintNow(func() time.Time { return now }),
			WithLintStaleDays(hugeDays),
		)
		if linter.zombieThreshold <= 0 {
			t.Fatalf("expected positive zombieThreshold for days=%d, got %v", hugeDays, linter.zombieThreshold)
		}
		report, err := linter.Run(ctx, "default")
		if err != nil {
			t.Fatalf("lint failed for days=%d: %v", hugeDays, err)
		}
		if report.Summary.ZombieNotes != 0 || report.IssueCount != 0 {
			t.Fatalf("expected 0 false zombies for huge stale days=%d, got %#v", hugeDays, report)
		}
	}
}

func TestLintBodyHorizontalRuleAfterClosedInvalidFrontmatter(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"bad-fm-body-hr.md":  "---\ntitle: [unclosed\n---\n---\n[[missing-between-hr]]\n---\n",
		"bad-fm-hr-fence.md": "---\ntitle: [unclosed\n---\n---\n```markdown\n[[fake-in-fence-after-hr]]\n```\n[[missing-after-hr-and-fence]]\n---\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(vaultDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Summary.InvalidFrontmatter != 2 || report.Summary.BrokenWikiLinks != 2 {
		t.Fatalf("expected 2 invalid_frontmatter and 2 broken_wikilink issues, got %#v", report)
	}

	brokenTargets := make(map[string]struct{}, 2)
	for _, iss := range report.Issues {
		if iss.Kind == LintIssueBrokenWikiLink {
			brokenTargets[iss.Target] = struct{}{}
		}
	}
	for _, want := range []string{"missing-between-hr", "missing-after-hr-and-fence"} {
		if _, ok := brokenTargets[want]; !ok {
			t.Fatalf("expected broken_wikilink %q, got %#v", want, report.Issues)
		}
	}
	if _, leaked := brokenTargets["fake-in-fence-after-hr"]; leaked {
		t.Fatalf("fenced wikilink should not be flagged: %#v", report.Issues)
	}
}

func TestLintRootNoteNormalizedRelativeWikiLinks(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	files := map[string]string{
		"sub/doc.md":    "# Doc\nTarget note.\n",
		"root.md":       "Valid: [[sub/./doc]] and [[other/../sub/doc]].\nBroken: [[../outside-root]].\n",
		"sub/nested.md": "Valid: [[../sub/doc]].\nBroken: [[../../outside-root]].\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Summary.BrokenWikiLinks != 2 || report.IssueCount != 2 {
		t.Fatalf("expected exactly 2 escaping broken_wikilink issues, got %#v", report)
	}

	got := make(map[string]string, 2)
	for _, iss := range report.Issues {
		got[iss.RelPath] = iss.Target
	}
	if got["root.md"] != "../outside-root" || got["sub/nested.md"] != "../../outside-root" {
		t.Fatalf("unexpected broken targets: %#v", report.Issues)
	}
}

func TestLintDottedNonEmbedWikiLinks(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	files := map[string]string{
		"assets/dot.note.md": "# Dot Note\nExists.\n",
		"notes.md":           "Valid: [[dot.note]], ![[diagram.png]], ![[assets/spec.pdf]].\nBroken: [[missing.v2]], [[rfc.004]], ![[missing-embed]].\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Summary.BrokenWikiLinks != 3 || report.IssueCount != 3 {
		t.Fatalf("expected 3 broken_wikilink issues, got %#v", report)
	}

	got := make(map[string]struct{}, 3)
	for _, iss := range report.Issues {
		got[iss.Target] = struct{}{}
	}
	for _, want := range []string{"missing.v2", "rfc.004", "missing-embed"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("expected broken_wikilink %q, got %#v", want, report.Issues)
		}
	}
}

func TestLintScansAndResolvesDotMarkdownNotes(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	files := map[string]string{
		"01-Notes/target.markdown": "# Target\nValid markdown target.\n",
		"01-Notes/source.markdown": "Valid: [[target]].\nBroken: [[missing-alt-link]].\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := NewLinter(nil, WithLintVaults(vault)).Run(ctx, "default")
	if err != nil {
		t.Fatalf("lint failed: %v", err)
	}
	if report.Scanned != 2 || report.Summary.BrokenWikiLinks != 1 {
		t.Fatalf("expected 2 .markdown notes scanned and 1 broken wikilink, got %#v", report)
	}
	if report.Issues[0].RelPath != "01-Notes/source.markdown" || report.Issues[0].Target != "missing-alt-link" {
		t.Fatalf("unexpected lint issue: %#v", report.Issues[0])
	}
}

func TestLintCodeDriftSeverityAndIgnorePrefixes(t *testing.T) {
	ctx := context.Background()
	vaultDir := filepath.Join(t.TempDir(), "vault")
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "real.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noteContent := "---\ntitle: Drift Check\nstatus: published\n---\nMissing `scripts/old.go` and `src/missing.go`, existing `pkg/real.go`.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "drift.md"), []byte(noteContent), 0o600); err != nil {
		t.Fatal(err)
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Default / warning severity with prefix exclusion.
	repWarn, err := NewLinter(
		nil,
		WithLintVaults(vault),
		WithLintCodeRoots(repoDir),
		WithLintIgnoreCodePrefixes("scripts/"),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("warning lint failed: %v", err)
	}
	if repWarn.Summary.CodeDrift != 1 || repWarn.Issues[0].Target != "src/missing.go" || repWarn.Issues[0].Severity != LintSeverityWarning {
		t.Fatalf("unexpected warning report: %#v", repWarn)
	}

	// Info severity preserves count and marks Severity=info.
	repInfo, err := NewLinter(
		nil,
		WithLintVaults(vault),
		WithLintCodeRoots(repoDir),
		WithLintCodeDriftSeverity("info"),
		WithLintIgnoreCodePrefixes("scripts/"),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("info lint failed: %v", err)
	}
	if repInfo.Summary.CodeDrift != 1 || len(repInfo.Issues) != 1 || repInfo.Issues[0].Severity != LintSeverityInfo {
		t.Fatalf("unexpected info report: %#v", repInfo)
	}

	// Off disables code_drift scanning completely.
	repOff, err := NewLinter(
		nil,
		WithLintVaults(vault),
		WithLintCodeRoots(repoDir),
		WithLintCodeDriftSeverity("off"),
	).Run(ctx, "default")
	if err != nil {
		t.Fatalf("off lint failed: %v", err)
	}
	if repOff.Summary.CodeDrift != 0 || repOff.IssueCount != 0 {
		t.Fatalf("expected 0 code_drift issues when off, got %#v", repOff)
	}
}

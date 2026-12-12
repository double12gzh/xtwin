package knowledge

import (
	"errors"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestParseAndRenderFrontmatterLossless(t *testing.T) {
	raw := []byte(`---
title: Obsidian Integration Guide
aliases:
  - Obsidian Tips
  - Vault Linking
status: published
cssclasses:
  - wide-page
curation_tier: published
created: "2026-01-15"
valid_until: 2027-06-30
tags: [obsidian, knowledge]
summary: Deep linking and lossless frontmatter
---

Body paragraph with [[01-Notes/other]].

---

Section after horizontal rule.
`)

	doc, err := ParseDocument(raw)
	if err != nil {
		t.Fatalf("ParseDocument failed: %v", err)
	}
	if !doc.HasFrontmatter {
		t.Fatalf("expected HasFrontmatter=true")
	}
	if doc.Frontmatter.Title != "Obsidian Integration Guide" {
		t.Fatalf("unexpected title: %q", doc.Frontmatter.Title)
	}
	if doc.Frontmatter.ValidUntil != "2027-06-30" {
		t.Fatalf("expected !!timestamp valid_until normalized to 2027-06-30, got %q", doc.Frontmatter.ValidUntil)
	}
	if len(doc.Frontmatter.Tags) != 2 || doc.Frontmatter.Tags[0] != "obsidian" || doc.Frontmatter.Tags[1] != "knowledge" {
		t.Fatalf("unexpected tags: %#v", doc.Frontmatter.Tags)
	}

	if err := doc.SetField(FMKeyStatus, store.KBStatusArchived); err != nil {
		t.Fatalf("SetField status failed: %v", err)
	}
	if err := doc.SetField(FMKeySupersededBy, "01-Notes/new-guide.md"); err != nil {
		t.Fatalf("SetField superseded_by failed: %v", err)
	}

	renderedBytes, err := doc.Render()
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	rendered := string(renderedBytes)

	if !strings.Contains(rendered, "status: archived") {
		t.Fatalf("expected status: archived in rendered output:\n%s", rendered)
	}
	for _, want := range []string{"Obsidian Tips", "Vault Linking", "wide-page", `"2026-01-15"`, "tags: [obsidian, knowledge]", "Section after horizontal rule."} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected %q preserved in rendered output:\n%s", want, rendered)
		}
	}

	// Verify exact key order preserved and new field appended at end.
	ordered := []string{"title:", "aliases:", "status:", "cssclasses:", "curation_tier:", "created:", "valid_until:", "tags:", "summary:", "superseded_by:"}
	lastIdx := -1
	for _, key := range ordered {
		idx := strings.Index(rendered, key)
		if idx <= lastIdx {
			t.Fatalf("expected %q after index %d, got %d in:\n%s", key, lastIdx, idx, rendered)
		}
		lastIdx = idx
	}
}

func TestParseDocumentEdgeCases(t *testing.T) {
	t.Run("BOMAndCRLF", func(t *testing.T) {
		raw := []byte("\xEF\xBB\xBF---\r\ntitle: CRLF Note\r\nstatus: draft\r\n---\r\n\r\nHello CRLF\r\n")
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument failed: %v", err)
		}
		if doc.LineEnding != "\r\n" || doc.Frontmatter.Title != "CRLF Note" || doc.Frontmatter.Status != "draft" {
			t.Fatalf("unexpected doc: %+v", doc)
		}
		if err := doc.SetField(FMKeyCurationTier, store.KBTierCurated); err != nil {
			t.Fatal(err)
		}
		out, err := doc.Render()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(out), "\xEF\xBB\xBF---\r\n") || !strings.Contains(string(out), "curation_tier: curated\r\n") {
			t.Fatalf("expected BOM and CRLF preserved, got %q", string(out))
		}
	})

	t.Run("EmptyFrontmatter", func(t *testing.T) {
		doc, err := ParseDocument([]byte("---\n---\nOnly body\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !doc.HasFrontmatter || doc.Body != "Only body\n" {
			t.Fatalf("unexpected doc: %+v", doc)
		}
		out, err := doc.Render()
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != "---\n---\nOnly body\n" {
			t.Fatalf("unexpected rendered empty frontmatter: %q", string(out))
		}
	})

	t.Run("NoFrontmatterWithHorizontalRule", func(t *testing.T) {
		raw := []byte("# Heading\n\n---\n\nParagraph below hr.\n")
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if doc.HasFrontmatter || doc.Body != string(raw) {
			t.Fatalf("expected HasFrontmatter=false and verbatim body, got %+v", doc)
		}
	})

	t.Run("MalformedAndUnterminated", func(t *testing.T) {
		cases := [][]byte{
			[]byte("---\ntitle: [unclosed\n---\nbody\n"),
			[]byte("---\ntitle: missing closer\nbody\n"),
			[]byte("---\n- list-not-map\n---\nbody\n"),
			[]byte("---\nstatus: invalid_status\n---\nbody\n"),
			[]byte("---\nvalid_until: not-a-date\n---\nbody\n"),
		}
		for i, tc := range cases {
			if _, err := ParseDocument(tc); !errors.Is(err, errcode.ErrParamInvalid) {
				t.Fatalf("case %d: expected ErrParamInvalid, got %v", i, err)
			}
		}
	})
}

func TestExtractAndRewriteWikiLinksFenceAware(t *testing.T) {
	md := `---
title: Link Test [[ignored-in-frontmatter]]
status: published
---

See [[00-Drafts/guide]] and [[00-Drafts/guide#step-1|Step One]] and ![[assets/diagram.png]].
Do not rewrite [[00-Drafts/guide-v2]] or inline ` + "`[[00-Drafts/guide]]`" + ` or ` + "``[[00-Drafts/guide]]``" + `.

` + "```markdown\n[[00-Drafts/guide]]\n[[fake-backtick]]\n```\n" + `
` + "````md\n```\n[[00-Drafts/guide]]\n```\n````\n" + `
~~~
[[00-Drafts/guide]]
[[fake-tilde]]
~~~

Trailing link: [[00-Drafts/guide.md|Guide MD]].
`

	targets := ExtractWikiLinkTargets(md)
	wantTargets := []string{"00-Drafts/guide", "assets/diagram.png", "00-Drafts/guide-v2"}
	if len(targets) != len(wantTargets) {
		t.Fatalf("expected targets %v, got %v", wantTargets, targets)
	}
	for i := range wantTargets {
		if targets[i] != wantTargets[i] {
			t.Fatalf("target[%d]: expected %q, got %q", i, wantTargets[i], targets[i])
		}
	}

	links := ExtractWikiLinks(md)
	if len(links) != 5 {
		t.Fatalf("expected 5 extracted wikilinks, got %d: %+v", len(links), links)
	}
	if links[1].Heading != "step-1" || links[1].Alias != "Step One" {
		t.Fatalf("unexpected heading/alias on link[1]: %+v", links[1])
	}
	if !links[2].Embed {
		t.Fatalf("expected embed=true on ![[assets/diagram.png]]")
	}

	rewritten, changed := RewriteWikiLinks(md, "00-Drafts/guide", "01-Notes/guide")
	if !changed {
		t.Fatalf("expected RewriteWikiLinks changed=true")
	}
	for _, mustContain := range []string{
		"[[ignored-in-frontmatter]]",
		"See [[01-Notes/guide]] and [[01-Notes/guide#step-1|Step One]]",
		"[[00-Drafts/guide-v2]]",
		"`[[00-Drafts/guide]]`",
		"``[[00-Drafts/guide]]``",
		"```markdown\n[[00-Drafts/guide]]\n[[fake-backtick]]\n```",
		"````md\n```\n[[00-Drafts/guide]]\n```\n````",
		"~~~\n[[00-Drafts/guide]]\n[[fake-tilde]]\n~~~",
		"[[01-Notes/guide.md|Guide MD]]",
	} {
		if !strings.Contains(rewritten, mustContain) {
			t.Fatalf("expected %q in rewritten markdown:\n%s", mustContain, rewritten)
		}
	}

	// No-op rewrite returns changed=false.
	if _, noChange := RewriteWikiLinks(md, "00-Drafts/nonexistent", "01-Notes/x"); noChange {
		t.Fatalf("expected changed=false for unmatched target")
	}

	// Explicit .markdown extension is normalized on extraction and preserved on rewrite.
	altMD := "See [[00-Drafts/alt-note.markdown]] and [[00-Drafts/alt-note.MARKDOWN#sec|Alt]].\n"
	altTargets := ExtractWikiLinkTargets(altMD)
	if len(altTargets) != 1 || altTargets[0] != "00-Drafts/alt-note" {
		t.Fatalf("expected .markdown wikilink target normalized to %q, got %#v", "00-Drafts/alt-note", altTargets)
	}
	altRewritten, altChanged := RewriteWikiLinks(altMD, "00-Drafts/alt-note.markdown", "01-Notes/alt-note.markdown")
	if !altChanged || !strings.Contains(altRewritten, "[[01-Notes/alt-note.markdown]]") || !strings.Contains(altRewritten, "[[01-Notes/alt-note.markdown#sec|Alt]]") {
		t.Fatalf("expected .markdown wikilinks rewritten with extension preserved, changed=%v got:\n%s", altChanged, altRewritten)
	}
}

func TestParseDocumentYAMLNullHandling(t *testing.T) {
	t.Run("NullAndTildeScalarsAndSequences", func(t *testing.T) {
		raw := []byte(`---
title: null
status: null
curation_tier: ~
tags: null
summary: null
valid_until: null
superseded_by: ~
source_refs: ~
---
Body content.
`)
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument rejected !!null fields: %v", err)
		}
		if doc.Frontmatter.Title != "" || doc.Frontmatter.Status != "" || doc.Frontmatter.CurationTier != "" ||
			doc.Frontmatter.Summary != "" || doc.Frontmatter.ValidUntil != "" || doc.Frontmatter.SupersededBy != "" {
			t.Fatalf("expected empty strings for !!null scalars, got %+v", doc.Frontmatter)
		}
		if len(doc.Frontmatter.Tags) != 0 || len(doc.Frontmatter.SourceRefs) != 0 {
			t.Fatalf("expected empty slices for !!null sequences, got tags=%#v refs=%#v", doc.Frontmatter.Tags, doc.Frontmatter.SourceRefs)
		}
	})

	t.Run("NullElementsSkippedInSequence", func(t *testing.T) {
		raw := []byte(`---
tags:
  - go
  - null
  - ~
  - sqlite
source_refs: [doc-a, null, ~]
---
Body.
`)
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument failed: %v", err)
		}
		if len(doc.Frontmatter.Tags) != 2 || doc.Frontmatter.Tags[0] != "go" || doc.Frontmatter.Tags[1] != "sqlite" {
			t.Fatalf("expected !!null elements skipped in tags, got %#v", doc.Frontmatter.Tags)
		}
		if len(doc.Frontmatter.SourceRefs) != 1 || doc.Frontmatter.SourceRefs[0] != "doc-a" {
			t.Fatalf("expected !!null elements skipped in source_refs, got %#v", doc.Frontmatter.SourceRefs)
		}
	})

	t.Run("QuotedStringNullStillValidated", func(t *testing.T) {
		raw := []byte("---\nstatus: \"null\"\n---\nBody.\n")
		if _, err := ParseDocument(raw); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected quoted \"null\" status to fail validation with ErrParamInvalid, got %v", err)
		}
	})
}

func TestCommentOnlyFrontmatterPreserved(t *testing.T) {
	t.Run("UnmutatedVerbatimLF", func(t *testing.T) {
		raw := []byte("---\n# keep this comment\n# second line\n---\nBody\n")
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument failed: %v", err)
		}
		out, err := doc.Render()
		if err != nil {
			t.Fatalf("Render failed: %v", err)
		}
		if string(out) != string(raw) {
			t.Fatalf("expected verbatim comment-only frontmatter:\ngot:\n%q\nwant:\n%q", string(out), string(raw))
		}
	})

	t.Run("UnmutatedVerbatimCRLF", func(t *testing.T) {
		raw := []byte("---\r\n# keep CRLF comment\r\n---\r\nBody\r\n")
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument failed: %v", err)
		}
		out, err := doc.Render()
		if err != nil {
			t.Fatalf("Render failed: %v", err)
		}
		if string(out) != string(raw) {
			t.Fatalf("expected verbatim CRLF comment-only frontmatter:\ngot:\n%q\nwant:\n%q", string(out), string(raw))
		}
	})

	t.Run("MutatedPreservesComments", func(t *testing.T) {
		raw := []byte("---\n# keep this comment\n# second line\n---\nBody\n")
		doc, err := ParseDocument(raw)
		if err != nil {
			t.Fatalf("ParseDocument failed: %v", err)
		}
		if err := doc.SetField(FMKeyStatus, store.KBStatusPublished); err != nil {
			t.Fatalf("SetField failed: %v", err)
		}
		out, err := doc.Render()
		if err != nil {
			t.Fatalf("Render failed: %v", err)
		}
		rendered := string(out)
		for _, want := range []string{"# keep this comment", "# second line", "status: published", "Body\n"} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("expected %q in rendered output:\n%s", want, rendered)
			}
		}
		reparsed, err := ParseDocument(out)
		if err != nil {
			t.Fatalf("re-parse rendered output failed: %v", err)
		}
		if reparsed.Frontmatter.Status != store.KBStatusPublished {
			t.Fatalf("expected status=published after re-parse, got %+v", reparsed.Frontmatter)
		}
	})
}

func TestFrontmatterAndWikiLinksSanitizeInvisibleUnicode(t *testing.T) {
	raw := []byte("---\n" +
		"title: \"Runbook\u200b \u202eTitle\U000E0001\"\n" +
		"custom_owner: \"sre\u2066-team\u2069\u061c\"\n" +
		"status: \"published\u200c\"\n" +
		"curation_tier: \"published\u2060\"\n" +
		"tags:\n" +
		"  - \"ops\u200d\"\n" +
		"  - \"kb\ufeff\"\n" +
		"summary: \"Clean\u200e summary\U000E007F\"\n" +
		"---\n\n" +
		"See [[00-Drafts/tar\u200bget-note]] and body\u202e text\U000E0041.\n")

	doc, err := ParseDocument(raw)
	if err != nil {
		t.Fatalf("ParseDocument failed: %v", err)
	}
	if doc.Frontmatter.Title != "Runbook Title" {
		t.Fatalf("unexpected title: %q", doc.Frontmatter.Title)
	}
	if doc.Frontmatter.Status != store.KBStatusPublished || doc.Frontmatter.CurationTier != store.KBTierPublished {
		t.Fatalf("unexpected status/tier: %+v", doc.Frontmatter)
	}
	if doc.Frontmatter.Summary != "Clean summary" {
		t.Fatalf("unexpected summary: %q", doc.Frontmatter.Summary)
	}
	if len(doc.Frontmatter.Tags) != 2 || doc.Frontmatter.Tags[0] != "ops" || doc.Frontmatter.Tags[1] != "kb" {
		t.Fatalf("unexpected tags: %#v", doc.Frontmatter.Tags)
	}
	if err := doc.SetField("custom_note", "val\u202e\U000E0020"); err != nil {
		t.Fatalf("SetField failed: %v", err)
	}
	out, err := doc.Render()
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if guard.ContainsInvisibleUnicode(string(out)) {
		t.Fatalf("expected rendered output free of invisible Unicode, got %q", string(out))
	}
	if !strings.Contains(string(out), "custom_owner: \"sre-team\"") && !strings.Contains(string(out), "custom_owner: sre-team") {
		t.Fatalf("expected sanitized custom_owner preserved, got:\n%s", string(out))
	}
	targets := ExtractWikiLinkTargets(string(raw))
	if len(targets) != 1 || targets[0] != "00-Drafts/target-note" {
		t.Fatalf("expected sanitized wikilink target, got %#v", targets)
	}
}

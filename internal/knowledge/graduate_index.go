package knowledge

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// IndexResult summarizes compact _index.md catalog generation for a vault.
type IndexResult struct {
	VaultID      string          `json:"vault_id"`
	IndexRelPath string          `json:"index_rel_path"`
	EntryCount   int             `json:"entry_count"`
	Ref          string          `json:"ref,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	Writeback    WritebackResult `json:"writeback"`
}

// GenerateIndex writes or updates the compact `_index.md` catalog at the root of vaultID
// listing active published notes as deterministic 1-line entries (`- [[<rel_path>]] — <title>: <1-sentence summary> [tags]`).
func (g *Governor) GenerateIndex(ctx context.Context, vaultID, actor string) (IndexResult, error) {
	if g == nil {
		return IndexResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return IndexResult{}, err
	}
	draftsDir, publishedDir, _, err := resolveVaultDirs(vCfg)
	if err != nil {
		return IndexResult{}, err
	}
	if g.syncer != nil {
		if _, syncErr := g.syncer.SyncVault(ctx, vault, false); syncErr != nil {
			logger.Warn(ctx, "fail-open kb sync before index generation failed",
				zap.String("vault_id", vault.ID()),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return IndexResult{}, err
	}

	type catalogRow struct {
		relPath string
		line    string
	}
	today := time.Now().UTC().Format(dateLayoutISO)
	rows := make([]catalogRow, 0, len(files))

	for _, f := range files {
		if IsCatalogIndexPath(f.RelPath) {
			continue
		}
		if draftsDir != publishedDir && isPathInsideDir(f.RelPath, draftsDir) {
			continue
		}
		vf := f
		if len(vf.Content) == 0 {
			loaded, readErr := vault.ReadFile(ctx, f.RelPath)
			if readErr != nil {
				continue
			}
			vf = loaded
		}
		if line, ok := buildCatalogIndexLine(vf, today); ok {
			rows = append(rows, catalogRow{relPath: vf.RelPath, line: line})
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].relPath < rows[j].relPath
	})

	var body strings.Builder
	fmt.Fprintf(&body, "\n# Knowledge Index (%s)\n\n", vault.ID())
	if len(rows) == 0 {
		body.WriteString("_No published notes indexed yet._\n")
	} else {
		for _, r := range rows {
			body.WriteString(r.line)
			body.WriteByte('\n')
		}
	}

	indexDoc := Document{
		Body:       body.String(),
		LineEnding: defaultLineEnding,
	}
	if err := indexDoc.SetFields(map[string]any{
		FMKeyTitle:   fmt.Sprintf("Knowledge Index (%s)", vault.ID()),
		FMKeyStatus:  store.KBStatusPublished,
		FMKeySummary: "Compact first-hop catalog of published knowledge vault notes.",
	}); err != nil {
		return IndexResult{}, err
	}
	rendered, err := indexDoc.Render()
	if err != nil {
		return IndexResult{}, err
	}

	effActor := nonEmptyStr(actor, defaultActorOperator)
	wb, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: CatalogIndexRelPath,
			Content: rendered,
			Reason:  "kb.index",
			Author:  effActor,
		},
	})
	if err != nil {
		return IndexResult{}, err
	}

	return IndexResult{
		VaultID:      vault.ID(),
		IndexRelPath: CatalogIndexRelPath,
		EntryCount:   len(rows),
		Ref:          wb.Ref,
		Mode:         wb.Mode,
		Writeback:    wb,
	}, nil
}

func buildCatalogIndexLine(vf VaultFile, today string) (string, bool) {
	doc, parseErr := ParseDocument(vf.Content)
	if parseErr != nil {
		return "", false
	}
	status := strings.TrimSpace(doc.Frontmatter.Status)
	if status == "" {
		status = store.KBStatusPublished
	}
	if status != store.KBStatusPublished {
		return "", false
	}
	tier := strings.TrimSpace(doc.Frontmatter.CurationTier)
	if tier == store.KBTierRawCandidate || tier == store.KBTierSuperseded {
		return "", false
	}
	if vu := strings.TrimSpace(doc.Frontmatter.ValidUntil); vu != "" && vu < today {
		return "", false
	}

	title := strings.TrimSpace(doc.Frontmatter.Title)
	if title == "" {
		title = extractFirstMarkdownHeading(doc.Body)
	}
	if title == "" {
		title = filenameStem(vf.RelPath)
	}
	summary := firstSentence(doc.Frontmatter.Summary, 120)
	if summary == "" {
		summary = firstSentence(stripMarkdownHeadings(doc.Body), 120)
	}

	var line strings.Builder
	fmt.Fprintf(&line, "- [[%s]] — %s", vf.RelPath, title)
	if summary != "" {
		fmt.Fprintf(&line, ": %s", summary)
	}
	if len(doc.Frontmatter.Tags) > 0 {
		cleanedTags := make([]string, 0, len(doc.Frontmatter.Tags))
		for _, t := range doc.Frontmatter.Tags {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				cleanedTags = append(cleanedTags, trimmed)
			}
		}
		if len(cleanedTags) > 0 {
			fmt.Fprintf(&line, " [%s]", strings.Join(cleanedTags, ", "))
		}
	}
	return line.String(), true
}

func firstSentence(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if collapsed == "" {
		return ""
	}
	for i, r := range collapsed {
		if r == '.' || r == '!' || r == '?' || r == '。' || r == '！' || r == '？' {
			nextIdx := i + len(string(r))
			if nextIdx == len(collapsed) || collapsed[nextIdx] == ' ' {
				return truncateRunes(strings.TrimSpace(collapsed[:nextIdx]), maxRunes)
			}
		}
	}
	return truncateRunes(collapsed, maxRunes)
}

func stripMarkdownHeadings(body string) string {
	lines := make([]string, 0, 3)
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") || strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			continue
		}
		lines = append(lines, trim)
		if len(lines) >= 3 {
			break
		}
	}
	return strings.Join(lines, " ")
}

package knowledge

import (
	"context"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Knowledge lint issue kinds.
const (
	LintIssueBrokenWikiLink     = "broken_wikilink"
	LintIssueInvalidFrontmatter = "invalid_frontmatter"
	LintIssueExpiredNote        = "expired_note"
	LintIssueZombieNote         = "zombie_note"
	LintIssueCodeDrift          = "code_drift"
	LintIssueReadError          = "read_error"
)

// Knowledge lint issue severities.
const (
	LintSeverityError   = "error"
	LintSeverityWarning = "warning"
	LintSeverityInfo    = "info"
	LintSeverityOff     = "off"
)

// Default knowledge lint thresholds and bounds.
const (
	DefaultLintStaleDays   = 90
	DefaultZombieThreshold = DefaultLintStaleDays * 24 * time.Hour
	// MaxLintStaleDays is the maximum day count representable in signed 64-bit time.Duration without overflow.
	MaxLintStaleDays = int(math.MaxInt64 / int64(24*time.Hour))
)

// LintIssue describes one actionable knowledge-vault hygiene finding.
type LintIssue struct {
	Kind        string `json:"kind"`
	Severity    string `json:"severity"`
	VaultID     string `json:"vault_id"`
	RelPath     string `json:"rel_path"`
	Target      string `json:"target,omitempty"`
	RawLink     string `json:"raw_link,omitempty"`
	ValidUntil  string `json:"valid_until,omitempty"`
	LastUpdated string `json:"last_updated,omitempty"`
	Message     string `json:"message"`
	Hint        string `json:"hint"`
}

// LintSummary aggregates issue counts by lint kind across a vault or report.
type LintSummary struct {
	BrokenWikiLinks    int `json:"broken_wikilinks"`
	InvalidFrontmatter int `json:"invalid_frontmatter"`
	ExpiredNotes       int `json:"expired_notes"`
	ZombieNotes        int `json:"zombie_notes"`
	CodeDrift          int `json:"code_drift,omitempty"`
	ReadErrors         int `json:"read_errors,omitempty"`
	Total              int `json:"total"`
}

// VaultLintResult summarizes the lint pass for a single VaultProvider.
type VaultLintResult struct {
	VaultID    string      `json:"vault_id"`
	Scanned    int         `json:"scanned"`
	IssueCount int         `json:"issue_count"`
	Summary    LintSummary `json:"summary"`
	DurationMS int64       `json:"duration_ms"`
}

// LintReport captures the complete output of Linter.Run.
// Issues is always initialized non-nil so clean or empty vaults serialize "issues": [].
type LintReport struct {
	VaultID    string            `json:"vault_id,omitempty"`
	VaultCount int               `json:"vault_count"`
	Vaults     []VaultLintResult `json:"vaults,omitempty"`
	Scanned    int               `json:"scanned"`
	IssueCount int               `json:"issue_count"`
	Issues     []LintIssue       `json:"issues"`
	Summary    LintSummary       `json:"summary"`
	DurationMS int64             `json:"duration_ms"`
}

// LintOption configures optional behavior on Linter.
type LintOption func(*Linter)

// WithLintVaults registers VaultProvider instances to inspect during Linter.Run.
func WithLintVaults(vaults ...VaultProvider) LintOption {
	return func(l *Linter) {
		for _, v := range vaults {
			if v == nil {
				continue
			}
			id := strings.TrimSpace(v.ID())
			if id == "" {
				continue
			}
			if _, exists := l.vaults[id]; !exists {
				l.vaultOrder = append(l.vaultOrder, id)
			}
			l.vaults[id] = v
		}
	}
}

// WithLintNow overrides the clock function used for expiry and zombie age checks.
func WithLintNow(nowFn func() time.Time) LintOption {
	return func(l *Linter) {
		if nowFn != nil {
			l.nowFn = nowFn
		}
	}
}

// WithZombieThreshold overrides the inactivity duration after which zero-hit notes are flagged as zombies.
func WithZombieThreshold(d time.Duration) LintOption {
	return func(l *Linter) {
		if d > 0 {
			l.zombieThreshold = d
		}
	}
}

// WithLintStaleDays overrides the zombie inactivity threshold in days.
// Values above MaxLintStaleDays are capped to prevent int64 time.Duration overflow.
func WithLintStaleDays(days int) LintOption {
	return func(l *Linter) {
		if days <= 0 {
			return
		}
		if days > MaxLintStaleDays {
			days = MaxLintStaleDays
		}
		l.zombieThreshold = time.Duration(days) * 24 * time.Hour
	}
}

// WithLintCodeRoots configures local repository/agent CWD directories used to verify referenced source files.
func WithLintCodeRoots(roots ...string) LintOption {
	return func(l *Linter) {
		l.codeRoots = normalizeExistingCodeRoots(roots)
	}
}

// WithLintRemoteFiles configures cross-machine repository file inventories (project -> relative paths)
// collected from remote nodes (e.g. via `node.Client.RepoInventory`) to verify referenced source files.
func WithLintRemoteFiles(filesByProject map[string][]string) LintOption {
	return func(l *Linter) {
		if len(filesByProject) == 0 {
			return
		}
		if l.remoteFiles == nil {
			l.remoteFiles = make(map[string]struct{})
		}
		for proj, files := range filesByProject {
			cleanProj := strings.Trim(strings.TrimSpace(proj), "/")
			for _, f := range files {
				norm, ok := normalizeCodeRefPath(f)
				if !ok {
					continue
				}
				l.remoteFiles[norm] = struct{}{}
				if cleanProj != "" {
					l.remoteFiles[cleanProj+"/"+norm] = struct{}{}
				}
			}
		}
	}
}

// WithLintCodeDriftSeverity sets severity ("warning", "info", or "off") for code_drift findings.
func WithLintCodeDriftSeverity(severity string) LintOption {
	return func(l *Linter) {
		switch strings.ToLower(strings.TrimSpace(severity)) {
		case LintSeverityInfo:
			l.codeDriftSeverity = LintSeverityInfo
		case LintSeverityOff, "disabled", "none":
			l.codeDriftSeverity = LintSeverityOff
		default:
			l.codeDriftSeverity = LintSeverityWarning
		}
	}
}

// WithLintIgnoreCodePrefixes configures relative code-path prefixes ignored by code_drift checks.
func WithLintIgnoreCodePrefixes(prefixes ...string) LintOption {
	return func(l *Linter) {
		for _, raw := range prefixes {
			norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "./")
			if norm != "" {
				l.ignoreCodePrefixes = append(l.ignoreCodePrefixes, norm)
			}
		}
	}
}

// Linter inspects Markdown knowledge vaults for broken wikilinks, invalid YAML frontmatter,
// expired valid_until notes, code-reference drift, and zero-hit zombie notes.
type Linter struct {
	store              store.KnowledgeStore
	vaults             map[string]VaultProvider
	vaultOrder         []string
	codeRoots          []string
	remoteFiles        map[string]struct{}
	codeDriftSeverity  string
	ignoreCodePrefixes []string
	nowFn              func() time.Time
	zombieThreshold    time.Duration
}

// NewLinter constructs a Linter with an optional telemetry store and functional options.
func NewLinter(st store.KnowledgeStore, opts ...LintOption) *Linter {
	if store.IsNil(st) {
		st = nil
	}
	l := &Linter{
		store:             st,
		vaults:            make(map[string]VaultProvider),
		codeDriftSeverity: LintSeverityWarning,
		nowFn:             func() time.Time { return time.Now().UTC() },
		zombieThreshold:   DefaultZombieThreshold,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// Run executes all configured lint checks across vaultID (or all registered vaults when vaultID is empty).
func (l *Linter) Run(ctx context.Context, vaultID string) (LintReport, error) {
	if l == nil {
		return LintReport{}, errcode.ErrParamMissing.WithMsg("linter is required")
	}
	if err := ctx.Err(); err != nil {
		return LintReport{}, err
	}

	selected, trimmedVaultID, err := l.selectVaults(vaultID)
	if err != nil {
		return LintReport{}, err
	}

	start := time.Now()
	now := l.nowFn().UTC()

	report := LintReport{
		VaultCount: len(selected),
		Issues:     make([]LintIssue, 0),
	}
	if trimmedVaultID != "" {
		report.VaultID = trimmedVaultID
	} else if len(selected) == 1 {
		report.VaultID = selected[0].ID()
	}
	if len(selected) > 0 {
		report.Vaults = make([]VaultLintResult, 0, len(selected))
	}

	for _, vault := range selected {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return LintReport{}, ctxErr
		}
		vRes, vIssues, vErr := l.lintVault(ctx, vault, now)
		if vErr != nil {
			return LintReport{}, vErr
		}
		report.Vaults = append(report.Vaults, vRes)
		report.Scanned += vRes.Scanned
		report.Issues = append(report.Issues, vIssues...)
		addLintSummary(&report.Summary, vRes.Summary)
	}

	sortLintIssues(report.Issues)
	report.IssueCount = len(report.Issues)
	report.Summary.Total = report.IssueCount
	report.DurationMS = time.Since(start).Milliseconds()
	return report, nil
}

func (l *Linter) selectVaults(vaultID string) ([]VaultProvider, string, error) {
	trimmed := strings.TrimSpace(vaultID)
	if trimmed != "" {
		v, ok := l.vaults[trimmed]
		if !ok || v == nil {
			return nil, "", errcode.ErrParamInvalid.
				WithMsg(fmt.Sprintf("unknown knowledge vault %q", trimmed)).
				WithHint("check knowledge.vaults[].id in config.yaml")
		}
		return []VaultProvider{v}, trimmed, nil
	}

	selected := make([]VaultProvider, 0, len(l.vaultOrder))
	for _, id := range l.vaultOrder {
		if v, ok := l.vaults[id]; ok && v != nil {
			selected = append(selected, v)
		}
	}
	return selected, "", nil
}

func (l *Linter) lintVault(ctx context.Context, vault VaultProvider, now time.Time) (VaultLintResult, []LintIssue, error) {
	vStart := time.Now()
	files, err := vault.ListFiles(ctx)
	if err != nil {
		return VaultLintResult{}, nil, err
	}

	idx, activeFiles := buildVaultTargetIndex(files)
	today := now.UTC().Format(dateLayoutISO)

	var (
		issues  []LintIssue
		summary LintSummary
	)

	for _, vf := range files {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return VaultLintResult{}, nil, ctxErr
		}
		if len(vf.Content) == 0 {
			full, readErr := vault.ReadFile(ctx, vf.RelPath)
			if readErr != nil {
				issue := LintIssue{
					Kind:     LintIssueReadError,
					Severity: LintSeverityError,
					VaultID:  vault.ID(),
					RelPath:  vf.RelPath,
					Message:  logger.RedactSecrets(readErr.Error()),
					Hint:     fmt.Sprintf("verify file permissions and symlink confinement for %q, then re-run 'xtwin kb lint'", vf.RelPath),
				}
				issues = append(issues, issue)
				summary.ReadErrors++
				continue
			}
			vf = full
		}

		contentStr := string(vf.Content)
		doc, parseErr := ParseDocument(vf.Content)
		var links []WikiLink

		if parseErr != nil {
			issues = append(issues, LintIssue{
				Kind:     LintIssueInvalidFrontmatter,
				Severity: LintSeverityError,
				VaultID:  vault.ID(),
				RelPath:  vf.RelPath,
				Message:  logger.RedactSecrets(parseErr.Error()),
				Hint:     fmt.Sprintf("fix the YAML frontmatter in %q (ensure a valid YAML mapping between '---' delimiters, valid status/curation_tier, and YYYY-MM-DD valid_until)", vf.RelPath),
			})
			summary.InvalidFrontmatter++

			clean := strings.TrimPrefix(contentStr, utf8BOM)
			_, _, bodyStart, closed, _ := scanFrontmatterOffsets(clean)
			if closed && bodyStart < len(clean) {
				links = extractWikiLinksFromBody(clean[bodyStart:])
			}
		} else {
			if doc.Frontmatter.ValidUntil != "" &&
				doc.Frontmatter.Status != store.KBStatusArchived &&
				doc.Frontmatter.Status != store.KBStatusSuperseded &&
				doc.Frontmatter.ValidUntil < today {
				issues = append(issues, LintIssue{
					Kind:       LintIssueExpiredNote,
					Severity:   LintSeverityWarning,
					VaultID:    vault.ID(),
					RelPath:    vf.RelPath,
					ValidUntil: doc.Frontmatter.ValidUntil,
					Message:    fmt.Sprintf("note expired on %s (today is %s)", doc.Frontmatter.ValidUntil, today),
					Hint:       fmt.Sprintf("review %q, extend 'valid_until', or mark status as 'archived' or 'superseded'", vf.RelPath),
				})
				summary.ExpiredNotes++
			}
			if l.codeDriftSeverity != LintSeverityOff &&
				(len(l.codeRoots) > 0 || len(l.remoteFiles) > 0) &&
				!IsCatalogIndexPath(vf.RelPath) &&
				doc.Frontmatter.Status != store.KBStatusArchived &&
				doc.Frontmatter.Status != store.KBStatusSuperseded {
				codeRefs := ExtractDocumentCodeRefs(doc)
				sev := LintSeverityWarning
				if l.codeDriftSeverity == LintSeverityInfo {
					sev = LintSeverityInfo
				}
				for _, missingRef := range findMissingCodeRefsWithRemote(codeRefs, l.codeRoots, l.remoteFiles) {
					if hasAnyCodePrefix(missingRef, l.ignoreCodePrefixes) {
						continue
					}
					issues = append(issues, LintIssue{
						Kind:     LintIssueCodeDrift,
						Severity: sev,
						VaultID:  vault.ID(),
						RelPath:  vf.RelPath,
						Target:   missingRef,
						Message:  fmt.Sprintf("referenced code path %q was not found in configured code roots", missingRef),
						Hint:     fmt.Sprintf("verify whether %q was moved or deleted and update %q accordingly", missingRef, vf.RelPath),
					})
					summary.CodeDrift++
				}
			}
			links = ExtractWikiLinks(contentStr)
		}

		brokenIssues := checkBrokenWikiLinks(vault.ID(), vf.RelPath, links, idx)
		issues = append(issues, brokenIssues...)
		summary.BrokenWikiLinks += len(brokenIssues)
	}

	if l.store != nil {
		zombieIssues, zombieErr := l.detectZombieNotes(ctx, vault.ID(), activeFiles, now)
		if zombieErr != nil {
			return VaultLintResult{}, nil, zombieErr
		}
		issues = append(issues, zombieIssues...)
		summary.ZombieNotes += len(zombieIssues)
	}

	summary.Total = len(issues)
	return VaultLintResult{
		VaultID:    vault.ID(),
		Scanned:    len(files),
		IssueCount: len(issues),
		Summary:    summary,
		DurationMS: time.Since(vStart).Milliseconds(),
	}, issues, nil
}

func (l *Linter) detectZombieNotes(
	ctx context.Context,
	vaultID string,
	activeFiles map[string]VaultFile,
	now time.Time,
) ([]LintIssue, error) {
	threshold := l.zombieThreshold
	if threshold <= 0 {
		threshold = DefaultZombieThreshold
	}
	cutoff := now.UTC().Add(-threshold)
	notes, err := l.store.ListKBNotes(ctx, vaultID)
	if err != nil {
		return nil, err
	}
	counts, err := l.store.ListKBTelemetryCounts(ctx, vaultID, cutoff)
	if err != nil {
		return nil, err
	}

	issues := make([]LintIssue, 0)
	for _, note := range notes {
		vf, exists := activeFiles[note.RelPath]
		if !exists {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(note.Status))
		if status == store.KBStatusArchived || status == store.KBStatusSuperseded {
			continue
		}
		if counts[note.RelPath] > 0 {
			continue
		}

		effectiveTS, ok := effectiveNoteTimestamp(note.UpdatedAt, vf.ModTimeNS)
		if !ok || !effectiveTS.Before(cutoff) {
			continue
		}

		issues = append(issues, LintIssue{
			Kind:        LintIssueZombieNote,
			Severity:    LintSeverityWarning,
			VaultID:     vaultID,
			RelPath:     note.RelPath,
			LastUpdated: effectiveTS.UTC().Format(time.RFC3339),
			Message:     fmt.Sprintf("note %q has zero retrieval hits since %s (last updated %s)", note.RelPath, cutoff.UTC().Format(dateLayoutISO), effectiveTS.UTC().Format(dateLayoutISO)),
			Hint:        fmt.Sprintf("verify relevance of %q, link or refresh its content, or archive it via: xtwin kb archive %q", note.RelPath, note.RelPath),
		})
	}
	return issues, nil
}

func checkBrokenWikiLinks(vaultID, relPath string, links []WikiLink, idx vaultTargetIndex) []LintIssue {
	if len(links) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(links))
	issues := make([]LintIssue, 0, len(links))
	for _, wl := range links {
		target := strings.TrimSpace(wl.Target)
		if target == "" {
			continue
		}
		ext := strings.ToLower(path.Ext(target))
		if wl.Embed && ext != "" && ext != markdownExtension && ext != markdownAltExtension {
			continue
		}
		key := strings.ToLower(target)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		if idx.resolves(relPath, target) {
			continue
		}

		issues = append(issues, LintIssue{
			Kind:     LintIssueBrokenWikiLink,
			Severity: LintSeverityWarning,
			VaultID:  vaultID,
			RelPath:  relPath,
			Target:   target,
			RawLink:  wl.Raw,
			Message:  fmt.Sprintf("broken wikilink %s: target %q not found in vault %q", wl.Raw, target, vaultID),
			Hint:     fmt.Sprintf("create %q or update/remove %s in %q", trimMarkdownExtension(target)+markdownExtension, wl.Raw, relPath),
		})
	}
	return issues
}

type vaultTargetIndex struct {
	relNoExtLower     map[string]struct{}
	stemsLower        map[string]struct{}
	relNoExtListLower []string
}

func buildVaultTargetIndex(files []VaultFile) (vaultTargetIndex, map[string]VaultFile) {
	idx := vaultTargetIndex{
		relNoExtLower:     make(map[string]struct{}, len(files)),
		stemsLower:        make(map[string]struct{}, len(files)),
		relNoExtListLower: make([]string, 0, len(files)),
	}
	activeFiles := make(map[string]VaultFile, len(files))

	for _, vf := range files {
		activeFiles[vf.RelPath] = vf
		noExtLower := strings.ToLower(trimMarkdownExtension(vf.RelPath))
		if _, exists := idx.relNoExtLower[noExtLower]; !exists {
			idx.relNoExtLower[noExtLower] = struct{}{}
			idx.relNoExtListLower = append(idx.relNoExtListLower, noExtLower)
		}
		stem := path.Base(noExtLower)
		if stem != "" && stem != "." {
			idx.stemsLower[stem] = struct{}{}
		}
	}
	return idx, activeFiles
}

func (idx vaultTargetIndex) resolves(sourceRelPath, target string) bool {
	norm := strings.ToLower(strings.TrimPrefix(trimMarkdownExtension(strings.TrimSpace(target)), "/"))
	if norm == "" {
		return false
	}

	cleaned := path.Clean(norm)
	if !isEscapingRelPath(cleaned) {
		if _, ok := idx.relNoExtLower[cleaned]; ok {
			return true
		}
	}

	srcDir := path.Dir(sourceRelPath)
	if srcDir != "." && srcDir != "" {
		relCandidate := strings.ToLower(path.Clean(path.Join(srcDir, norm)))
		if !isEscapingRelPath(relCandidate) {
			if _, ok := idx.relNoExtLower[relCandidate]; ok {
				return true
			}
		}
	}

	if isEscapingRelPath(cleaned) {
		return false
	}

	if strings.Contains(cleaned, "/") {
		suffix := "/" + cleaned
		for _, candidate := range idx.relNoExtListLower {
			if strings.HasSuffix(candidate, suffix) {
				return true
			}
		}
		return false
	}

	_, ok := idx.stemsLower[cleaned]
	return ok
}

func isEscapingRelPath(cleaned string) bool {
	return cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../")
}

func extractWikiLinksFromBody(body string) []WikiLink {
	if body == "" {
		return nil
	}
	var links []WikiLink
	scanMarkdownBody(body, func(line string) string {
		scanLineWikiLinks(line, false, "", "", func(wl WikiLink) string {
			links = append(links, wl)
			return wl.Raw
		})
		return line
	})
	return links
}

func effectiveNoteTimestamp(rawUpdatedAt string, modTimeNS int64) (time.Time, bool) {
	updatedAt, hasUpdatedAt := parseLintTimestamp(rawUpdatedAt)
	hasModTime := modTimeNS > 0
	var fileModTime time.Time
	if hasModTime {
		fileModTime = time.Unix(0, modTimeNS).UTC()
	}

	switch {
	case hasUpdatedAt && hasModTime:
		if fileModTime.Before(updatedAt) {
			return fileModTime, true
		}
		return updatedAt, true
	case hasUpdatedAt:
		return updatedAt, true
	case hasModTime:
		return fileModTime, true
	default:
		return time.Time{}, false
	}
}

func parseLintTimestamp(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, dateLayoutISO} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func addLintSummary(dst *LintSummary, src LintSummary) {
	dst.BrokenWikiLinks += src.BrokenWikiLinks
	dst.InvalidFrontmatter += src.InvalidFrontmatter
	dst.ExpiredNotes += src.ExpiredNotes
	dst.ZombieNotes += src.ZombieNotes
	dst.CodeDrift += src.CodeDrift
	dst.ReadErrors += src.ReadErrors
}

var (
	reInlineBacktickCodeRef = regexp.MustCompile("`((?:internal|cmd|pkg|src|lib|app|api|web|tests|test|configs|scripts)/[A-Za-z0-9_./-]+\\.[A-Za-z0-9]+(?::\\d+|#L\\d+(?:-L?\\d+)?)?)`")
	reCodeRefLineSuffix     = regexp.MustCompile(`(?::\d+|#L\d+(?:-L?\d+)?)$`)
)

func normalizeExistingCodeRoots(roots []string) []string {
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(roots))
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		info, statErr := os.Stat(abs)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}

func normalizeCodeRefPath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	s = reCodeRefLineSuffix.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, `\`, "/")
	s = strings.TrimPrefix(s, "./")
	if s == "" || strings.HasPrefix(s, "/") || filepath.IsAbs(s) {
		return "", false
	}
	if len(s) >= 2 && s[1] == ':' {
		return "", false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(s)
	if isEscapingRelPath(cleaned) || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// ExtractDocumentCodeRefs extracts deduplicated repo-relative source paths from YAML code_refs
// and inline backtick spans outside fenced code blocks.
func ExtractDocumentCodeRefs(doc Document) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		norm, ok := normalizeCodeRefPath(raw)
		if !ok {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, ref := range doc.Frontmatter.CodeRefs {
		add(ref)
	}
	scanMarkdownBody(doc.Body, func(line string) string {
		matches := reInlineBacktickCodeRef.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			if len(m) >= 2 {
				add(m[1])
			}
		}
		return line
	})
	return out
}

// FindMissingCodeRefs checks each normalized repo-relative code path against configured codeRoots.
// When codeRoots is empty, it returns nil (no false positives in unconfigured workspaces).
func FindMissingCodeRefs(refs, codeRoots []string) []string {
	return findMissingCodeRefsWithRemote(refs, codeRoots, nil)
}

func findMissingCodeRefsWithRemote(refs, codeRoots []string, remoteFiles map[string]struct{}) []string {
	if len(refs) == 0 || (len(codeRoots) == 0 && len(remoteFiles) == 0) {
		return nil
	}
	missing := make([]string, 0, len(refs))
	for _, ref := range refs {
		if len(remoteFiles) > 0 {
			if _, ok := remoteFiles[ref]; ok {
				continue
			}
		}
		if len(codeRoots) > 0 && codeRefExistsInAnyRoot(ref, codeRoots) {
			continue
		}
		missing = append(missing, ref)
	}
	return missing
}

func codeRefExistsInAnyRoot(cleanRef string, codeRoots []string) bool {
	for _, root := range codeRoots {
		if codeRefExistsUnderRoot(root, cleanRef) {
			return true
		}
		base := filepath.Base(root)
		if base != "" && base != "." && strings.HasPrefix(cleanRef, base+"/") {
			trimmed := strings.TrimPrefix(cleanRef, base+"/")
			if trimmed != "" && codeRefExistsUnderRoot(root, trimmed) {
				return true
			}
		}
	}
	return false
}

func codeRefExistsUnderRoot(absRoot, cleanRef string) bool {
	target := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(cleanRef)))
	rel, err := filepath.Rel(absRoot, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	_, statErr := os.Stat(target)
	return statErr == nil
}

func hasAnyCodePrefix(ref string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(ref, p) {
			return true
		}
	}
	return false
}

func sortLintIssues(issues []LintIssue) {
	sort.Slice(issues, func(i, j int) bool {
		a, b := issues[i], issues[j]
		if a.VaultID != b.VaultID {
			return a.VaultID < b.VaultID
		}
		if a.RelPath != b.RelPath {
			return a.RelPath < b.RelPath
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		return a.Message < b.Message
	})
}

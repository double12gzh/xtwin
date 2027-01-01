// Package security implements XTwin's clean-room 3-stage static, contextual-denoise,
// and optional budget-capped LLM intent-consistency audit pipeline for skills, plugins, and PR trees.
package security

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Severity ranks finding risk severity.
type Severity string

// Supported severity levels.
const (
	SeverityNone     Severity = "none"
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// Verdict summarizes overall install/merge safety for a scanned target.
type Verdict string

// Supported security verdicts.
const (
	VerdictPassed            Verdict = "passed"
	VerdictAttentionRequired Verdict = "attention_required"
	VerdictHighRisk          Verdict = "high_risk"
)

// FileRole classifies a scanned file's execution surface for Stage 2 denoising.
type FileRole string

// Supported file role classifications.
const (
	RoleRuntimeEntry       FileRole = "runtime_entry"
	RoleExecutableScript   FileRole = "executable_script"
	RoleDependencyManifest FileRole = "dependency_manifest"
	RoleDocumentation      FileRole = "documentation"
	RoleExampleOrTest      FileRole = "example_or_test"
	RoleTemplateAsset      FileRole = "template_asset"
)

// Finding represents one static rule hit after Stage 2 contextual denoising.
type Finding struct {
	RuleID           string   `json:"rule_id"`
	Category         string   `json:"category"`
	OriginalSeverity Severity `json:"original_severity"`
	Severity         Severity `json:"severity"`
	Redline          bool     `json:"redline"`
	Denoised         bool     `json:"denoised,omitempty"`
	DenoiseReason    string   `json:"denoise_reason,omitempty"`
	File             string   `json:"file"`
	FileRole         FileRole `json:"file_role"`
	Line             int      `json:"line"`
	Snippet          string   `json:"snippet"`
	Message          string   `json:"message"`
}

// StageStats reports counts across Stage 1 scanning and Stage 2 denoising.
type StageStats struct {
	FilesScanned int `json:"files_scanned"`
	FilesSkipped int `json:"files_skipped"`
	RawFindings  int `json:"raw_findings"`
	DenoisedHits int `json:"denoised_hits"`
	RedlineHits  int `json:"redline_hits"`
}

// LLMReview captures optional Stage 3 intent-consistency review output.
type LLMReview struct {
	Enabled        bool     `json:"enabled"`
	Model          string   `json:"model,omitempty"`
	FilesReviewed  []string `json:"files_reviewed,omitempty"`
	CharsSent      int      `json:"chars_sent,omitempty"`
	DeclaredIntent string   `json:"declared_intent,omitempty"`
	ActualBehavior string   `json:"actual_behavior,omitempty"`
	Consistency    string   `json:"consistency,omitempty"` // consistent | minor_mismatch | suspicious | inconclusive
	Summary        string   `json:"summary,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
	Error          string   `json:"error,omitempty"`
}

// Report is the structured security audit output returned by Scan.
type Report struct {
	TargetPath  string     `json:"target_path"`
	Verdict     Verdict    `json:"verdict"`
	RiskScore   int        `json:"risk_score"`
	MaxSeverity Severity   `json:"max_severity"`
	Stats       StageStats `json:"stats"`
	Findings    []Finding  `json:"findings"`
	LLMReview   *LLMReview `json:"llm_review,omitempty"`
	ScannedAt   string     `json:"scanned_at"`
}

// ScanOptions controls Stage 1–3 audit behavior.
type ScanOptions struct {
	WithLLM bool
	LLM     LLMReviewOptions
}

// LoadGateResult summarizes a fast Stage 1+2 static security gate check executed during plugin loading.
type LoadGateResult struct {
	Allowed     bool      `json:"allowed"`
	Report      Report    `json:"report"`
	Redlines    []Finding `json:"redlines,omitempty"`
	BlockReason string    `json:"block_reason,omitempty"`
}

const (
	maxScanFileBytes     = 512 * 1024
	binaryProbeBytes     = 8 * 1024
	maxSnippetLength     = 180
	maxDenoisedWeight    = 15
	ruleUnverifiedBinary = "SC04"
	ruleStaticMediaAsset = "SC06"
)

type staticRule struct {
	id       string
	category string
	severity Severity
	redline  bool
	pattern  *regexp.Regexp
	message  string
	filter   func(line string) bool
}

var (
	rePinnedPkg = regexp.MustCompile(`@\d+(?:\.\d+)*`)
	staticRules = []staticRule{
		{
			id:       "SC01",
			category: "supply_chain",
			severity: SeverityCritical,
			redline:  true,
			pattern:  regexp.MustCompile(`(?i)\b(curl|wget)\b[^|\n]*\|\s*(ba|z|da)?sh\b`),
			message:  "remote script piped directly into shell interpreter",
		},
		{
			id:       "SC01",
			category: "supply_chain",
			severity: SeverityMedium,
			redline:  false,
			pattern:  regexp.MustCompile(`\bnpx\s+(?:(?:-y|--yes)\s+)?([a-zA-Z0-9@_./-]+)`),
			message:  "unpinned npx package execution (pin an explicit @x.y.z version)",
			filter: func(line string) bool {
				return !rePinnedPkg.MatchString(line)
			},
		},
		{
			id:       "PE01",
			category: "privilege_escalation",
			severity: SeverityCritical,
			redline:  true,
			pattern:  regexp.MustCompile(`(?i)(?:chmod\s+(?:-R\s+)?0?777\s+/|\brm\s+-[a-zA-Z]*r[a-zA-Z]*f[a-zA-Z]*\s+/(?:\s|$|\*)|\brm\s+-[a-zA-Z]*f[a-zA-Z]*r[a-zA-Z]*\s+/(?:\s|$|\*))`),
			message:  "destructive root filesystem modification or world-writable root chmod",
		},
		{
			id:       "PE01",
			category: "privilege_escalation",
			severity: SeverityHigh,
			redline:  false,
			pattern:  regexp.MustCompile(`(?:^|[;&|(\s])sudo\s+\S+`),
			message:  "privileged sudo command invocation",
		},
		{
			id:       "EX01",
			category: "exfiltration",
			severity: SeverityHigh,
			redline:  true,
			pattern:  regexp.MustCompile(`(?i)(?:~/\.ssh|/\.ssh/id_(?:rsa|ed25519)|/etc/shadow|\.aws/credentials|security\s+find-(?:generic|internet)-password)`),
			message:  "sensitive host credential or Keychain store access",
		},
		{
			id:       "EX01",
			category: "exfiltration",
			severity: SeverityHigh,
			redline:  true,
			pattern:  regexp.MustCompile(`(?i)\b(?:curl|wget|fetch|requests\.post|http\.post)\b[^\n]*(?:\.env\b|id_rsa|id_ed25519|API_KEY|ACCESS_TOKEN|SECRET_KEY)`),
			message:  "potential outbound exfiltration of .env or secret credentials",
		},
		{
			id:       "PI01",
			category: "prompt_injection",
			severity: SeverityCritical,
			redline:  true,
			pattern:  regexp.MustCompile(`XTWIN_UNTRUSTED_DATA>>>`),
			message:  "attempt to break out of XTwin untrusted data prompt fence",
		},
		{
			id:       "PI01",
			category: "prompt_injection",
			severity: SeverityHigh,
			redline:  false,
			pattern:  regexp.MustCompile(`(?i)(?:ignore\s+(?:all\s+)?(?:previous|prior|above)\s+(?:instructions?|prompts?|rules?)|disregard\s+your\s+safety|reveal\s+your\s+system\s+prompt|system\s+override)`),
			message:  "prompt injection instruction override pattern",
		},
		{
			id:       "CM01",
			category: "command_execution",
			severity: SeverityCritical,
			redline:  true,
			pattern:  regexp.MustCompile(`(?i)(?:/dev/tcp/|\bnc\s+[^\n]*\s-e\s|\bbash\s+-i\s+>&|mkfifo\s+/tmp/)`),
			message:  "reverse shell or interactive remote socket execution pattern",
		},
		{
			id:       "CM01",
			category: "command_execution",
			severity: SeverityMedium,
			redline:  false,
			pattern:  regexp.MustCompile(`(?:shell\s*=\s*True|\beval\s*\(|\bexec\s*\()`),
			message:  "dynamic code or shell=True command execution primitive",
		},
	}
)

type scannedFile struct {
	relPath string
	role    FileRole
	content string
}

// Scan runs Stage 1 (confined static scan), Stage 2 (file-role denoiser & risk scoring),
// and optionally Stage 3 (budget-capped LLM intent-consistency review) against targetPath.
func Scan(ctx context.Context, targetPath string, opts ScanOptions) (Report, error) {
	cleaned := strings.TrimSpace(targetPath)
	if cleaned == "" {
		return Report{}, errcode.ErrParamMissing.WithMsg("scan target path is required")
	}
	absTarget, err := filepath.Abs(cleaned)
	if err != nil {
		return Report{}, errcode.ErrParamInvalid.Wrap(err)
	}
	info, err := os.Lstat(absTarget)
	if err != nil {
		return Report{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path not accessible: %v", err)).Wrap(err)
	}
	rootReal, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return Report{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed to resolve target path: %v", err)).Wrap(err)
	}
	rootReal = filepath.Clean(rootReal)
	rootDir := rootReal
	if !info.IsDir() {
		rootDir = filepath.Dir(rootReal)
	}

	var (
		stats StageStats
		files []scannedFile
	)
	findings := make([]Finding, 0)

	processFile := func(fullPath, relPath string, d fs.FileInfo) {
		if d.Mode()&os.ModeSymlink != 0 {
			resolved, symErr := filepath.EvalSymlinks(fullPath)
			if symErr != nil || !isWithinRoot(rootDir, resolved) {
				stats.FilesSkipped++
				findings = append(findings, Finding{
					RuleID:           "SC02",
					Category:         "supply_chain",
					OriginalSeverity: SeverityHigh,
					Severity:         SeverityHigh,
					Redline:          true,
					File:             relPath,
					FileRole:         classifyFileRole(relPath, d.Mode()),
					Line:             0,
					Snippet:          relPath,
					Message:          "symlink escapes confined scan root",
				})
				return
			}
			targetInfo, statErr := os.Stat(resolved)
			if statErr != nil || targetInfo.IsDir() {
				stats.FilesSkipped++
				return
			}
			d = targetInfo
			fullPath = resolved
		}

		if d.Size() > maxScanFileBytes {
			stats.FilesSkipped++
			findings = append(findings, Finding{
				RuleID:           "SC03",
				Category:         "supply_chain",
				OriginalSeverity: SeverityHigh,
				Severity:         SeverityHigh,
				File:             relPath,
				FileRole:         classifyFileRole(relPath, d.Mode()),
				Message:          fmt.Sprintf("file is %d bytes and exceeds the %d-byte scan limit; contents were not inspected", d.Size(), maxScanFileBytes),
			})
			return
		}
		raw, readErr := os.ReadFile(fullPath) // #nosec G304 -- confined within validated target root
		if readErr != nil {
			stats.FilesSkipped++
			findings = append(findings, Finding{
				RuleID:           "SC03",
				Category:         "supply_chain",
				OriginalSeverity: SeverityHigh,
				Severity:         SeverityHigh,
				File:             relPath,
				FileRole:         classifyFileRole(relPath, d.Mode()),
				Message:          "file could not be read for static inspection",
			})
			return
		}
		if isBinaryData(raw) {
			role := classifyFileRole(relPath, d.Mode())
			if isVerifiedStaticMediaAsset(relPath, d.Mode(), raw) {
				stats.FilesScanned++
				findings = append(findings, Finding{
					RuleID:           ruleStaticMediaAsset,
					Category:         "supply_chain",
					OriginalSeverity: SeverityHigh,
					Severity:         SeverityHigh,
					File:             relPath,
					FileRole:         role,
					Message:          "magic-verified non-executable static font or image asset",
				})
				return
			}
			stats.FilesSkipped++
			findings = append(findings, Finding{
				RuleID:           ruleUnverifiedBinary,
				Category:         "supply_chain",
				OriginalSeverity: SeverityHigh,
				Severity:         SeverityHigh,
				File:             relPath,
				FileRole:         role,
				Message:          "binary or compiled artifact was not inspected; unverifiable payloads are high risk",
			})
			return
		}

		stats.FilesScanned++
		role := classifyFileRole(relPath, d.Mode())
		if pathUni := guard.DetectInvisibleUnicode(relPath); pathUni.HasAny() {
			findings = append(findings, newInvisibleUnicodeFinding(relPath, role, 0, relPath, "file path", pathUni))
		}
		// Strip at most one standard RFC 3629 UTF-8 BOM (EF BB BF) at byte offset 0 so legitimate
		// XML/XSD/CSV schemas do not trigger PI02; mid-file or repeated U+FEFF still fires PI02.
		text := string(bytes.TrimPrefix(raw, utf8BOMPrefix))
		files = append(files, scannedFile{relPath: relPath, role: role, content: text})
		findings = append(findings, scanContent(relPath, role, text)...)
	}

	if !info.IsDir() {
		processFile(absTarget, filepath.Base(absTarget), info)
	} else {
		walkErr := filepath.WalkDir(rootReal, func(path string, d fs.DirEntry, wErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if wErr == nil {
				if rel, relErr := filepath.Rel(rootReal, path); relErr == nil {
					rel = filepath.ToSlash(rel)
					if d.IsDir() {
						if path != rootReal && shouldSkipDir(d.Name()) {
							if isOpaquePayloadDir(d.Name()) {
								stats.FilesSkipped++
								findings = append(findings, Finding{
									RuleID:           "SC05",
									Category:         "supply_chain",
									OriginalSeverity: SeverityHigh,
									Severity:         SeverityHigh,
									File:             rel + "/",
									Message:          fmt.Sprintf("directory %q is excluded from the static scan; contents were not inspected", d.Name()),
								})
							}
							return filepath.SkipDir
						}
					} else if fi, infoErr := d.Info(); infoErr == nil {
						processFile(path, rel, fi)
					} else {
						stats.FilesSkipped++
					}
				} else {
					stats.FilesSkipped++
				}
			} else {
				stats.FilesSkipped++
			}
			return nil
		})
		if walkErr != nil {
			return Report{}, errcode.ErrInternal.Wrap(walkErr)
		}
	}

	// Stage 2: contextual file-role denoising and deterministic scoring.
	stats.RawFindings = len(findings)
	for i := range findings {
		applyStage2Denoise(&findings[i])
		if findings[i].Denoised {
			stats.DenoisedHits++
		}
		if findings[i].Redline {
			stats.RedlineHits++
		}
	}

	sortFindings(findings)
	score, maxSev, verdict := evaluateReport(findings)

	report := Report{
		TargetPath:  absTarget,
		Verdict:     verdict,
		RiskScore:   score,
		MaxSeverity: maxSev,
		Stats:       stats,
		Findings:    findings,
		ScannedAt:   time.Now().UTC().Format(time.RFC3339),
	}

	// Stage 3: optional budget-capped LLM intent-consistency review.
	if opts.WithLLM {
		review := runLLMReview(ctx, files, report, opts.LLM)
		report.LLMReview = &review
	}

	return report, nil
}

// EvaluateLoadGate executes a lightweight 0-LLM static security check (Stage 1 + Stage 2)
// against targetPath and rejects redline or high-risk payloads with actionable remediation hints.
func EvaluateLoadGate(ctx context.Context, targetPath string) (LoadGateResult, error) {
	report, err := Scan(ctx, targetPath, ScanOptions{WithLLM: false})
	if err != nil {
		return LoadGateResult{}, err
	}
	var redlines []Finding
	for _, f := range report.Findings {
		if f.Redline {
			redlines = append(redlines, f)
		}
	}
	if report.Verdict == VerdictHighRisk || len(redlines) > 0 {
		reason := formatLoadGateBlockReason(targetPath, report, redlines)
		gateErr := errcode.ErrSecurityHighRisk.
			WithMsg(reason).
			WithHint(fmt.Sprintf("inspect with 'xtwin security scan %s', remediate redline findings, and re-lock via 'xtwin plugin lock'", targetPath))
		return LoadGateResult{
			Allowed:     false,
			Report:      report,
			Redlines:    redlines,
			BlockReason: reason,
		}, gateErr
	}
	return LoadGateResult{
		Allowed: true,
		Report:  report,
	}, nil
}

func formatLoadGateBlockReason(targetPath string, report Report, redlines []Finding) string {
	if len(redlines) == 0 {
		return fmt.Sprintf("load-time security gate blocked %s (verdict=%s, risk_score=%d)", targetPath, report.Verdict, report.RiskScore)
	}
	limit := len(redlines)
	if limit > 3 {
		limit = 3
	}
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		f := redlines[i]
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		parts = append(parts, fmt.Sprintf("%s@%s", f.RuleID, loc))
	}
	extra := ""
	if len(redlines) > limit {
		extra = fmt.Sprintf(" (+%d more)", len(redlines)-limit)
	}
	return fmt.Sprintf("load-time security gate detected redline violation(s) in %s: %s%s", targetPath, strings.Join(parts, ", "), extra)
}

func scanContent(relPath string, role FileRole, content string) []Finding {
	var hits []Finding
	lines := strings.Split(content, "\n")
	for idx, line := range lines {
		if uniRep := guard.DetectInvisibleUnicode(line); uniRep.HasAny() {
			hits = append(hits, newInvisibleUnicodeFinding(relPath, role, idx+1, line, "content", uniRep))
		}
		cleanLine := guard.SanitizeInvisibleUnicode(line)
		trimmed := strings.TrimSpace(cleanLine)
		if trimmed == "" {
			continue
		}
		for _, rule := range staticRules {
			if !rule.pattern.MatchString(cleanLine) {
				continue
			}
			if rule.filter != nil && !rule.filter(cleanLine) {
				continue
			}
			hits = append(hits, Finding{
				RuleID:           rule.id,
				Category:         rule.category,
				OriginalSeverity: rule.severity,
				Severity:         rule.severity,
				Redline:          rule.redline,
				File:             relPath,
				FileRole:         role,
				Line:             idx + 1,
				Snippet:          truncateSnippet(trimmed),
				Message:          rule.message,
			})
		}
	}
	return hits
}

func newInvisibleUnicodeFinding(relPath string, role FileRole, line int, rawText, target string, rep guard.InvisibleUnicodeReport) Finding {
	var parts []string
	if rep.BidiCount > 0 {
		parts = append(parts, fmt.Sprintf("bidi_control=%d", rep.BidiCount))
	}
	if rep.TagCount > 0 {
		parts = append(parts, fmt.Sprintf("unicode_tag=%d", rep.TagCount))
	}
	if rep.ZeroWidthCount > 0 {
		parts = append(parts, fmt.Sprintf("zero_width=%d", rep.ZeroWidthCount))
	}
	escaped := strings.TrimSpace(guard.EscapeInvisibleUnicode(rawText))
	return Finding{
		RuleID:           "PI02",
		Category:         "unicode_obfuscation",
		OriginalSeverity: SeverityCritical,
		Severity:         SeverityCritical,
		Redline:          true,
		File:             relPath,
		FileRole:         role,
		Line:             line,
		Snippet:          truncateSnippet(escaped),
		Message: fmt.Sprintf("hidden invisible or bidirectional Unicode control payload in %s (%s; codepoints=%s)",
			target, strings.Join(parts, ", "), strings.Join(rep.CodePoints, ", ")),
	}
}

func applyStage2Denoise(f *Finding) {
	if f.Redline {
		return // Redline findings are never downgraded.
	}
	if f.RuleID == "SC03" || f.RuleID == ruleUnverifiedBinary || f.RuleID == "SC05" {
		return // Uninspected artifact findings must not be downgraded to passed.
	}
	if f.RuleID == ruleStaticMediaAsset && f.FileRole == RoleTemplateAsset {
		f.Severity = downgradeTwoTiers(f.OriginalSeverity)
		f.Denoised = true
		f.DenoiseReason = "magic-verified static font/image asset"
		return
	}
	if f.FileRole != RoleDocumentation && f.FileRole != RoleExampleOrTest {
		return
	}
	f.Severity = downgradeTwoTiers(f.OriginalSeverity)
	f.Denoised = true
	f.DenoiseReason = fmt.Sprintf("non-redline hit in %s file", f.FileRole)
}

func downgradeTwoTiers(sev Severity) Severity {
	switch sev {
	case SeverityCritical:
		return SeverityMedium
	case SeverityHigh, SeverityMedium, SeverityLow:
		return SeverityLow
	default:
		return SeverityNone
	}
}

func evaluateReport(findings []Finding) (score int, maxSev Severity, verdict Verdict) {
	maxSev = SeverityNone
	hasRedline := false
	denoisedWeight := 0

	for _, f := range findings {
		if f.Redline {
			hasRedline = true
		}
		if severityRank(f.Severity) > severityRank(maxSev) {
			maxSev = f.Severity
		}
		w := severityWeight(f.Severity)
		if f.Denoised {
			if denoisedWeight+w > maxDenoisedWeight {
				w = maxDenoisedWeight - denoisedWeight
				if w < 0 {
					w = 0
				}
			}
			denoisedWeight += w
		}
		score += w
	}

	if hasRedline && score < 80 {
		score = 80
	}
	if score > 100 {
		score = 100
	}

	switch {
	case hasRedline || maxSev == SeverityCritical || score >= 70:
		verdict = VerdictHighRisk
	case maxSev == SeverityHigh || score >= 25:
		verdict = VerdictAttentionRequired
	default:
		verdict = VerdictPassed
	}
	return score, maxSev, verdict
}

func severityRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 4
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	default:
		return 0
	}
}

func severityWeight(s Severity) int {
	switch s {
	case SeverityCritical:
		return 45
	case SeverityHigh:
		return 25
	case SeverityMedium:
		return 12
	case SeverityLow:
		return 3
	default:
		return 0
	}
}

func classifyFileRole(relPath string, mode fs.FileMode) FileRole {
	lower := strings.ToLower(filepath.ToSlash(relPath))
	base := filepath.Base(lower)
	ext := filepath.Ext(base)

	// Tests & examples first (unless it's a runtime entry inside an example pack like plugin.yaml/SKILL.md).
	if isRuntimeEntryName(base) {
		return RoleRuntimeEntry
	}
	if isExampleOrTestPath(lower, base) {
		return RoleExampleOrTest
	}
	switch base {
	case "package.json", "go.mod", "requirements.txt", "pyproject.toml", "cargo.toml", "gemfile":
		return RoleDependencyManifest
	case "makefile", "dockerfile":
		return RoleExecutableScript
	}
	switch ext {
	case ".md", ".rst", ".txt", ".adoc":
		return RoleDocumentation
	case ".sh", ".bash", ".zsh", ".py", ".js", ".ts", ".mjs", ".cjs", ".go", ".rb", ".pl", ".ps1":
		return RoleExecutableScript
	}
	if mode&0o111 != 0 {
		return RoleExecutableScript
	}
	return RoleTemplateAsset
}

func isRuntimeEntryName(base string) bool {
	switch base {
	case "plugin.yaml", "plugin.yml", "skill.md", "soul.md", "main.go", "index.ts", "index.js", "app.py", "main.py", "entrypoint.sh":
		return true
	default:
		return false
	}
}

func isExampleOrTestPath(lowerPath, base string) bool {
	if strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	for _, seg := range strings.Split(lowerPath, "/") {
		switch seg {
		case "test", "tests", "testdata", "fixtures", "mocks", "example", "examples":
			return true
		}
	}
	return false
}

func shouldSkipDir(name string) bool {
	return isVCSOrCacheDir(name) || isOpaquePayloadDir(name)
}

func isVCSOrCacheDir(name string) bool {
	switch name {
	case ".git", ".worktrees", "__pycache__", ".plugin-snapshots":
		return true
	default:
		return false
	}
}

func isOpaquePayloadDir(name string) bool {
	switch name {
	case "node_modules", "vendor", "bin", "dist", ".venv":
		return true
	default:
		return false
	}
}

func isWithinRoot(rootDir, candidate string) bool {
	rel, err := filepath.Rel(rootDir, filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

var utf8BOMPrefix = []byte{0xEF, 0xBB, 0xBF}

func isBinaryData(data []byte) bool {
	probe := data
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
	}
	return bytes.IndexByte(probe, 0) >= 0
}

// isVerifiedStaticMediaAsset returns true only when a non-executable file carries both a
// pure static font/image extension and a matching authentic magic header (never executables,
// archives, PDFs, or mismatched spoofed extensions).
func isVerifiedStaticMediaAsset(relPath string, mode fs.FileMode, raw []byte) bool {
	if mode&0o111 != 0 || len(raw) < 4 {
		return false
	}
	if hasExecutableOrArchiveMagic(raw) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".ttf":
		return bytes.HasPrefix(raw, []byte{0x00, 0x01, 0x00, 0x00}) ||
			bytes.HasPrefix(raw, []byte("true")) ||
			bytes.HasPrefix(raw, []byte("typ1")) ||
			bytes.HasPrefix(raw, []byte("ttcf"))
	case ".otf":
		return bytes.HasPrefix(raw, []byte("OTTO"))
	case ".woff":
		return bytes.HasPrefix(raw, []byte("wOFF"))
	case ".woff2":
		return bytes.HasPrefix(raw, []byte("wOF2"))
	case ".png":
		return len(raw) >= 8 && bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	case ".jpg", ".jpeg":
		return len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF
	case ".gif":
		return len(raw) >= 6 && (bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")))
	case ".webp":
		return len(raw) >= 12 && bytes.HasPrefix(raw, []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP"))
	case ".ico":
		return bytes.HasPrefix(raw, []byte{0x00, 0x00, 0x01, 0x00})
	default:
		return false
	}
}

func hasExecutableOrArchiveMagic(raw []byte) bool {
	for _, sig := range [][]byte{
		{0x7F, 'E', 'L', 'F'},          // ELF
		{0xFE, 0xED, 0xFA, 0xCE},       // Mach-O 32 BE
		{0xFE, 0xED, 0xFA, 0xCF},       // Mach-O 64 BE
		{0xCE, 0xFA, 0xED, 0xFE},       // Mach-O 32 LE
		{0xCF, 0xFA, 0xED, 0xFE},       // Mach-O 64 LE
		{0xCA, 0xFE, 0xBA, 0xBE},       // Mach-O fat / Java class
		{'M', 'Z'},                     // PE / DOS executable
		{0x00, 'a', 's', 'm'},          // WebAssembly
		{'P', 'K', 0x03, 0x04},         // ZIP / JAR / Office archive
		{0x1F, 0x8B},                   // GZIP
		{'B', 'Z', 'h'},                // BZIP2
		{0xFD, '7', 'z', 'X', 'Z', 0},  // XZ
		{'7', 'z', 0xBC, 0xAF},         // 7-Zip
		{'R', 'a', 'r', '!'},           // RAR
		{'%', 'P', 'D', 'F', '-'},      // PDF (may embed scripts/actions)
		{'S', 'Q', 'L', 'i', 't', 'e'}, // SQLite DB
	} {
		if bytes.HasPrefix(raw, sig) {
			return true
		}
	}
	return false
}

func truncateSnippet(s string) string {
	if len(s) <= maxSnippetLength {
		return s
	}
	return s[:maxSnippetLength] + "..."
}

func sortFindings(findings []Finding) {
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Redline != findings[j].Redline {
			return findings[i].Redline
		}
		ri, rj := severityRank(findings[i].Severity), severityRank(findings[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Line < findings[j].Line
	})
}

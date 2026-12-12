// Package gitutil provides hardened Git subprocess environment sanitization and
// local .git/config security inspection to prevent host-env contamination and RCE/exfiltration directives.
package gitutil

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	gitTerminalPromptZero      = "GIT_TERMINAL_PROMPT=0"
	maxGitConfigBytes          = 1024 * 1024
	maxGitIncludeDepth         = 4
	resolveMainCheckoutTimeout = 5 * time.Second
)

var strippedGitEnvKeys = map[string]struct{}{
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_COMMON_DIR":                   {},
	"GIT_PREFIX":                       {},
	"GIT_SUPER_PREFIX":                 {},
	"GIT_NAMESPACE":                    {},
	"GIT_CONFIG_PARAMETERS":            {},
	"GIT_CONFIG_COUNT":                 {},
	"GIT_SSH_COMMAND":                  {},
	"GIT_ASKPASS":                      {},
	"SSH_ASKPASS":                      {},
	"GIT_TERMINAL_PROMPT":              {},
}

// CleanGitEnv strips all 14 host-contaminating Git/SSH environment variables (plus GIT_CONFIG_KEY_*/VALUE_*
// and existing GIT_TERMINAL_PROMPT) from base and appends GIT_TERMINAL_PROMPT=0.
func CleanGitEnv(base []string) []string {
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			continue
		}
		upperKey := strings.ToUpper(strings.TrimSpace(key))
		if _, blocked := strippedGitEnvKeys[upperKey]; blocked {
			continue
		}
		if strings.HasPrefix(upperKey, "GIT_CONFIG_KEY_") || strings.HasPrefix(upperKey, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, gitTerminalPromptZero)
	return out
}

// ResolveMainCheckout normalizes repoPath (main checkout, subdirectory, or linked git worktree)
// to its canonical main repository root via `git rev-parse --path-format=absolute --git-common-dir`.
// For bare repositories it returns the bare repository root itself rather than its parent directory.
// When repoPath is empty, non-existent, or not inside a Git repository, it safely falls back to the
// cleaned absolute path (or empty string if repoPath is blank).
func ResolveMainCheckout(ctx context.Context, repoPath string) string {
	return resolveMainCheckout(ctx, repoPath, true)
}

func resolveMainCheckout(ctx context.Context, repoPath string, allowPathFormat bool) string {
	trimmed := strings.TrimSpace(repoPath)
	if trimmed == "" {
		return ""
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	cleanAbs := filepath.Clean(absPath)

	info, statErr := os.Stat(cleanAbs)
	if statErr != nil || !info.IsDir() {
		return cleanAbs
	}

	if ctx == nil || ctx.Err() != nil {
		return cleanAbs
	}

	runCtx, cancel := withBoundedTimeout(ctx, resolveMainCheckoutTimeout)
	defer cancel()

	cleanEnv := CleanGitEnv(os.Environ())
	var (
		commonDir string
		isBare    bool
		ok        bool
		notRepo   bool
	)
	if allowPathFormat {
		commonDir, isBare, ok, notRepo = runRevParseCommonDir(runCtx, cleanEnv, cleanAbs, true)
	}
	if !ok && !notRepo {
		// Fallback for git builds without --path-format=absolute.
		commonDir, isBare, ok, _ = runRevParseCommonDir(runCtx, cleanEnv, cleanAbs, false)
	}
	if !ok || commonDir == "" {
		return cleanAbs
	}

	return normalizeCommonDirToMainCheckout(cleanAbs, commonDir, isBare)
}

func withBoundedTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func runRevParseCommonDir(ctx context.Context, cleanEnv []string, dir string, withPathFormat bool) (commonDir string, isBare, ok, notRepo bool) {
	args := []string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "rev-parse"}
	if withPathFormat {
		args = append(args, "--path-format=absolute")
	}
	args = append(args, "--git-common-dir", "--is-bare-repository")

	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- sanitized local git rev-parse with stripped git env and disabled hooks
	cmd.Env = cleanEnv
	cmd.Stdin = nil

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errLower := strings.ToLower(stderr.String())
		return "", false, false, strings.Contains(errLower, "not a git repository")
	}

	raw := strings.ReplaceAll(strings.TrimSpace(stdout.String()), "\r\n", "\n")
	if raw == "" {
		return "", false, false, false
	}
	lines := strings.Split(raw, "\n")
	commonDir = strings.TrimSpace(lines[0])
	if commonDir == "" {
		return "", false, false, false
	}
	if len(lines) >= 2 {
		isBare = strings.EqualFold(strings.TrimSpace(lines[1]), "true")
	}
	return commonDir, isBare, true, false
}

func normalizeCommonDirToMainCheckout(baseDir, rawCommonDir string, isBare bool) string {
	commonDir := strings.TrimSpace(rawCommonDir)
	if commonDir == "" {
		return baseDir
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(baseDir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil && strings.TrimSpace(resolved) != "" {
		commonDir = filepath.Clean(resolved)
	}
	if !isBare && filepath.Base(commonDir) == ".git" {
		parent := filepath.Dir(commonDir)
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil && strings.TrimSpace(resolvedParent) != "" {
			return filepath.Clean(resolvedParent)
		}
		return parent
	}
	return commonDir
}

// ScanDangerousRepoConfig inspects the enclosing Git repository's .git/config (including linked worktree
// and common repository configs) and rejects RCE or credential-exfiltration directives with ErrSecurityHighRisk.
func ScanDangerousRepoConfig(repoDir string) error {
	trimmed := strings.TrimSpace(repoDir)
	if trimmed == "" {
		return nil
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("failed resolving repository path").Wrap(err)
	}

	repoRoot, dotGitPath, dotGitInfo, found, err := locateEnclosingDotGit(filepath.Clean(absDir))
	if err != nil {
		return err
	}
	if !found {
		return nil
	}

	if dotGitInfo.IsDir() {
		allowedRoots := []string{repoRoot, dotGitPath}
		return scanGitDirConfigs(dotGitPath, allowedRoots)
	}
	if !dotGitInfo.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry has unsupported file mode")
	}

	rawGitFile, err := readRegularFileBounded(dotGitPath, 64*1024)
	if err != nil {
		return err
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(rawGitFile)), "\n")
	firstLine = strings.TrimSpace(strings.TrimSuffix(firstLine, "\r"))
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") {
		return errcode.ErrSecurityHighRisk.WithMsg("invalid .git worktree pointer file")
	}
	gitDirRef := strings.TrimSpace(firstLine[len("gitdir:"):])
	if gitDirRef == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("empty gitdir target in .git file")
	}
	gitDir := gitDirRef
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	if dirFi, statErr := os.Lstat(gitDir); statErr == nil && dirFi.Mode()&os.ModeSymlink != 0 {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir must not be a symlink")
	}

	allowedRoots := []string{repoRoot, gitDir}
	var resolvedCommonDir string
	commonDirFile := filepath.Join(gitDir, "commondir")
	if cfi, statErr := os.Lstat(commonDirFile); statErr == nil {
		if cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir must be a regular non-symlink file")
		}
		rawCommon, readErr := readRegularFileBounded(commonDirFile, 64*1024)
		if readErr != nil {
			return readErr
		}
		commonRef := strings.TrimSpace(string(rawCommon))
		if commonRef != "" {
			commonDir := commonRef
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
			commonDir = filepath.Clean(commonDir)
			if commonFi, cStatErr := os.Lstat(commonDir); cStatErr == nil && commonFi.Mode()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg("repository commondir target must not be a symlink")
			}
			resolvedCommonDir = commonDir
			allowedRoots = append(allowedRoots, commonDir)
		}
	}

	if err := scanGitDirConfigs(gitDir, allowedRoots); err != nil {
		return err
	}
	if resolvedCommonDir != "" {
		if err := scanGitDirConfigs(resolvedCommonDir, allowedRoots); err != nil {
			return err
		}
	}
	return nil
}

func locateEnclosingDotGit(startDir string) (repoRoot, dotGitPath string, fi os.FileInfo, found bool, err error) {
	cur := startDir
	for {
		candidate := filepath.Join(cur, ".git")
		info, lstatErr := os.Lstat(candidate)
		if lstatErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", "", nil, false, errcode.ErrSecurityHighRisk.WithMsg("repository .git entry must not be a symlink")
			}
			return cur, candidate, info, true, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", nil, false, nil
		}
		cur = parent
	}
}

func scanGitDirConfigs(gitDir string, allowedRoots []string) error {
	for _, name := range []string{"config", "config.worktree"} {
		cfgPath := filepath.Join(gitDir, name)
		if err := inspectGitConfigFile(cfgPath, name, allowedRoots, 0, true); err != nil {
			return err
		}
	}
	return nil
}

func inspectGitConfigFile(cfgPath, displayLabel string, allowedRoots []string, depth int, ignoreMissing bool) error {
	if depth > maxGitIncludeDepth {
		return errcode.ErrSecurityHighRisk.WithMsg("git config include nesting exceeds maximum depth")
	}
	fi, err := os.Lstat(cfgPath)
	if os.IsNotExist(err) {
		if ignoreMissing {
			return nil
		}
		return errcode.ErrSecurityHighRisk.WithMsg("included git config file not found")
	}
	if err != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("failed inspecting git config metadata")
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("git %s must be a regular non-symlink file", displayLabel))
	}
	raw, err := readRegularFileBounded(cfgPath, maxGitConfigBytes)
	if err != nil {
		return err
	}
	return inspectGitConfigContent(string(raw), filepath.Dir(cfgPath), allowedRoots, depth)
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- Lstat-verified regular local .git metadata file
	if err != nil {
		return nil, errcode.ErrSecurityHighRisk.WithMsg("failed opening git metadata file")
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, errcode.ErrSecurityHighRisk.WithMsg("failed reading git metadata file")
	}
	if int64(len(data)) > maxBytes {
		return nil, errcode.ErrSecurityHighRisk.WithMsg("git config file exceeds safe size limit")
	}
	return data, nil
}

func inspectGitConfigContent(content, baseDir string, allowedRoots []string, depth int) error {
	logicalLines := parseLogicalGitConfigLines(content)
	var section, subsection string

	for _, rawLine := range logicalLines {
		line := strings.TrimSpace(rawLine)
		for line != "" {
			if strings.HasPrefix(line, "[") {
				sec, sub, rest, ok := parseSectionHeader(line)
				if !ok {
					break
				}
				section = sec
				subsection = sub
				line = strings.TrimSpace(rest)
				continue
			}
			key, val, hasEq := parseConfigAssignment(line)
			if key != "" {
				if (section == "include" || section == "includeif") && key == "path" {
					if err := inspectIncludedGitConfig(val, hasEq, baseDir, allowedRoots, depth); err != nil {
						return err
					}
					break
				}
				if err := checkDangerousDirective(section, subsection, key, val, hasEq); err != nil {
					return err
				}
			}
			break
		}
	}
	return nil
}

func inspectIncludedGitConfig(rawPath string, hasEq bool, baseDir string, allowedRoots []string, depth int) error {
	trimmed := strings.TrimSpace(rawPath)
	if !hasEq || trimmed == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("invalid git config include.path directive")
	}
	if strings.HasPrefix(trimmed, "~") {
		return errcode.ErrSecurityHighRisk.WithMsg("unconfined home-relative git config include.path rejected")
	}
	resolved := trimmed
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(baseDir, resolved)
	}
	resolved = filepath.Clean(resolved)
	if !isPathWithinAllowedRoots(resolved, allowedRoots) {
		return errcode.ErrSecurityHighRisk.WithMsg("unconfined git config include.path outside repository rejected")
	}
	return inspectGitConfigFile(resolved, "included config", allowedRoots, depth+1, true)
}

func isPathWithinAllowedRoots(target string, allowedRoots []string) bool {
	cleanTarget := filepath.Clean(target)
	for _, root := range allowedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, cleanTarget)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func parseLogicalGitConfigLines(content string) []string {
	var (
		lines    []string
		cur      strings.Builder
		inQuotes bool
		escaped  bool
	)
	n := len(content)
	for i := 0; i < n; i++ {
		ch := content[i]
		if escaped {
			if ch == '\n' {
				escaped = false
				continue
			}
			if ch == '\r' && i+1 < n && content[i+1] == '\n' {
				i++
				escaped = false
				continue
			}
			cur.WriteByte('\\')
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			cur.WriteByte(ch)
			continue
		}
		if !inQuotes && (ch == '#' || ch == ';') {
			for i < n && content[i] != '\n' {
				i++
			}
			lines = append(lines, cur.String())
			cur.Reset()
			continue
		}
		if ch == '\n' {
			lines = append(lines, strings.TrimSuffix(cur.String(), "\r"))
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if escaped {
		cur.WriteByte('\\')
	}
	if cur.Len() > 0 {
		lines = append(lines, strings.TrimSuffix(cur.String(), "\r"))
	}
	return lines
}

func parseSectionHeader(line string) (section, subsection, rest string, ok bool) {
	inQuotes := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inQuotes {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && ch == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	inner := strings.TrimSpace(line[1:closeIdx])
	rest = line[closeIdx+1:]

	if qIdx := strings.IndexByte(inner, '"'); qIdx >= 0 {
		secPart := strings.TrimSpace(inner[:qIdx])
		subPart := unescapeGitSubsection(strings.TrimSpace(inner[qIdx:]))
		return strings.ToLower(secPart), subPart, rest, true
	}
	// Legacy [section.subsection] form.
	if secPart, subPart, hasDot := strings.Cut(inner, "."); hasDot {
		return strings.ToLower(strings.TrimSpace(secPart)), strings.TrimSpace(subPart), rest, true
	}
	return strings.ToLower(inner), "", rest, true
}

func unescapeGitSubsection(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"") {
		s = s[1 : len(s)-1]
	}
	var b strings.Builder
	b.Grow(len(s))
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func parseConfigAssignment(line string) (key, val string, hasEq bool) {
	rawKey, rawVal, foundEq := strings.Cut(line, "=")
	if !foundEq {
		return strings.ToLower(strings.TrimSpace(line)), "", false
	}
	k := strings.ToLower(strings.TrimSpace(rawKey))
	v := parseGitConfigValue(rawVal)
	return k, v, true
}

// parseGitConfigValue decodes Git config value quoting, adjacent quote concatenation (e.g. "al"ways),
// and backslash escapes matching git's config.c parse_value semantics.
func parseGitConfigValue(raw string) string {
	trimmedLeft := strings.TrimLeft(raw, " \t")
	var (
		b            strings.Builder
		inQuotes     bool
		escaped      bool
		pendingSpace strings.Builder
	)
	for i := 0; i < len(trimmedLeft); i++ {
		ch := trimmedLeft[i]
		if escaped {
			if pendingSpace.Len() > 0 {
				b.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			switch ch {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			default:
				b.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			if pendingSpace.Len() > 0 {
				b.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && (ch == ' ' || ch == '\t') {
			pendingSpace.WriteByte(ch)
			continue
		}
		if pendingSpace.Len() > 0 {
			b.WriteString(pendingSpace.String())
			pendingSpace.Reset()
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func checkDangerousDirective(section, subsection, key, val string, hasEq bool) error {
	switch section {
	case "core":
		switch key {
		case "fsmonitor":
			if !hasEq {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous git config directive rejected: core.fsmonitor")
			}
			lv := strings.ToLower(strings.TrimSpace(val))
			if lv != "" && lv != "false" && lv != "0" && lv != "no" && lv != "off" {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous git config directive rejected: core.fsmonitor")
			}
		case "sshcommand", "askpass", "editor", "pager":
			if !hasEq || strings.TrimSpace(val) != "" {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("dangerous git config directive rejected: core.%s", key))
			}
		}
	case "http":
		if key == "extraheader" && (!hasEq || strings.TrimSpace(val) != "") {
			return errcode.ErrSecurityHighRisk.WithMsg("dangerous git config directive rejected: http.extraheader")
		}
	case "protocol":
		if (subsection == "" || strings.EqualFold(strings.TrimSpace(subsection), "ext")) &&
			key == "allow" && (!hasEq || strings.EqualFold(strings.TrimSpace(val), "always")) {
			return errcode.ErrSecurityHighRisk.WithMsg("dangerous git config directive rejected: protocol.ext.allow=always")
		}
	}
	return nil
}

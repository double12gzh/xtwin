package guard

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	gitTerminalPromptKey  = "GIT_TERMINAL_PROMPT"
	gitTerminalPromptZero = "GIT_TERMINAL_PROMPT=0"
	approvalModeWrite     = "write"
)

var dangerousEnvPrefixes = []string{
	"LD_",
	"DYLD_",
	"GIT_CONFIG_",
	"BASH_FUNC_",
}

var dangerousEnvExactKeys = map[string]struct{}{
	// Node.js runtime injection.
	"NODE_OPTIONS": {},
	"NODE_PATH":    {},

	// Python runtime injection.
	"PYTHONPATH":    {},
	"PYTHONSTARTUP": {},
	"PYTHONHOME":    {},
	"PYTHONINSPECT": {},

	// Ruby runtime injection.
	"RUBYOPT":  {},
	"RUBYLIB":  {},
	"RUBYPATH": {},

	// Perl runtime injection.
	"PERL5OPT": {},
	"PERL5LIB": {},
	"PERLLIB":  {},

	// JVM and .NET runtime injection.
	"JAVA_TOOL_OPTIONS":    {},
	"_JAVA_OPTIONS":        {},
	"JDK_JAVA_OPTIONS":     {},
	"DOTNET_STARTUP_HOOKS": {},

	// POSIX/Zsh shell startup and execution hijack.
	"BASH_ENV":       {},
	"ENV":            {},
	"ZDOTDIR":        {},
	"SHELLOPTS":      {},
	"BASHOPTS":       {},
	"FPATH":          {},
	"IFS":            {},
	"CDPATH":         {},
	"PS4":            {},
	"PROMPT_COMMAND": {},

	// Git and SSH execution/configuration hijack.
	"GIT_CONFIG":                       {},
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_COMMON_DIR":                   {},
	"GIT_PREFIX":                       {},
	"GIT_SUPER_PREFIX":                 {},
	"GIT_NAMESPACE":                    {},
	"GIT_SSH":                          {},
	"GIT_SSH_COMMAND":                  {},
	"GIT_EXEC_PATH":                    {},
	"GIT_ASKPASS":                      {},
	"SSH_ASKPASS":                      {},
	"GIT_PROXY_COMMAND":                {},
	"GIT_EXTERNAL_DIFF":                {},
	"GIT_TEMPLATE_DIR":                 {},
	gitTerminalPromptKey:               {},
}

var mutatingSubprocessTools = map[string]struct{}{
	"write":         {},
	"edit":          {},
	"multi_edit":    {},
	"multiedit":     {},
	"patch":         {},
	"apply_patch":   {},
	"bash":          {},
	"sh":            {},
	"shell":         {},
	"exec":          {},
	"run":           {},
	"terminal":      {},
	"rm":            {},
	"delete":        {},
	"remove":        {},
	"create":        {},
	"mkdir":         {},
	"mv":            {},
	"cp":            {},
	"notebook_edit": {},
	"notebookedit":  {},
}

var mutatingMCPSuffixes = []string{
	"__write",
	"__edit",
	"__delete",
	"__remove",
	"__exec",
	"__run",
	"__patch",
	"__create",
	"__update",
	"__rm",
}

// SubprocessLockdownPolicy holds reusable executor-level sandbox constraints
// applied by PrepareSubprocessLockdown before spawning child processes.
type SubprocessLockdownPolicy struct {
	AllowedRoots  []string
	ReadOnlyRoots []string
	ToolBoundary  []string
	EnvAllowlist  []string
}

// Clone returns a deep copy of p so callers can share policies safely across goroutines.
func (p SubprocessLockdownPolicy) Clone() SubprocessLockdownPolicy {
	return SubprocessLockdownPolicy{
		AllowedRoots:  cloneStringSlice(p.AllowedRoots),
		ReadOnlyRoots: cloneStringSlice(p.ReadOnlyRoots),
		ToolBoundary:  cloneStringSlice(p.ToolBoundary),
		EnvAllowlist:  cloneStringSlice(p.EnvAllowlist),
	}
}

// SubprocessEnvSpec configures environment variable sanitization for a child CLI process.
type SubprocessEnvSpec struct {
	BaseEnv      []string
	ExplicitEnv  map[string]string
	ExtraEnv     []string
	EnvAllowlist []string
	StripKeys    []string
	WorkerBinDir string
	OutboxToken  string
}

// SubprocessLockdownSpec configures pre-launch sandbox validation and environment lockdown
// across all subprocess-based executors (cli, pi, omp, and ACP).
type SubprocessLockdownSpec struct {
	ExecutorName   string
	CWD            string
	RequireCWD     bool
	AllowedRoots   []string
	ReadOnlyRoots  []string
	ReadOnly       bool
	ApprovalMode   string
	ToolsAllowlist []string
	ExcludeTools   []string
	ToolBoundary   []string
	BaseEnv        []string
	ExplicitEnv    map[string]string
	ExtraEnv       []string
	EnvAllowlist   []string
	StripKeys      []string
	WorkerBinDir   string
	OutboxToken    string
}

// SubprocessLockdownResult contains the validated working directory, sanitized child environment,
// and the list of stripped environment variable keys.
type SubprocessLockdownResult struct {
	CWD         string
	Env         []string
	StrippedEnv []string
}

// IsReadOnlyDispatch reports whether dispatch metadata enforces read-only execution.
func IsReadOnlyDispatch(meta map[string]string) bool {
	if len(meta) == 0 {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta[MetaKeyReadOnly]), MetaFlagTrue) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(meta[MetaKeyStopBoundary]), StopBoundaryReadOnly)
}

// IsDangerousSubprocessEnvKey reports whether key matches a loader, runtime, shell startup,
// or Git/SSH execution-injection environment variable blocked by default lockdown.
func IsDangerousSubprocessEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, prefix := range dangerousEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	_, blocked := dangerousEnvExactKeys[upper]
	return blocked
}

// SanitizeSubprocessEnv strips dangerous loader/runtime/shell/git injection variables and internal
// privilege tokens from BaseEnv and ExplicitEnv while passing through explicitly allowlisted keys.
func SanitizeSubprocessEnv(spec SubprocessEnvSpec) (env, stripped []string) {
	allowSet := buildUpperKeySet(spec.EnvAllowlist)
	stripSet := buildUpperKeySet(append([]string{config.EnvOutboxAuthToken}, spec.StripKeys...))

	entries := make([]string, 0, len(spec.BaseEnv)+len(spec.ExplicitEnv)+len(spec.ExtraEnv)+1)
	indexByKey := make(map[string]int, len(spec.BaseEnv)+len(spec.ExplicitEnv)+len(spec.ExtraEnv)+1)

	setEntry := func(k, v string) {
		if idx, exists := indexByKey[k]; exists {
			entries[idx] = k + "=" + v
			return
		}
		indexByKey[k] = len(entries)
		entries = append(entries, k+"="+v)
	}

	for _, raw := range spec.BaseEnv {
		k, v, hasEq := strings.Cut(raw, "=")
		trimmedK := strings.TrimSpace(k)
		if !hasEq || trimmedK == "" || strings.ContainsRune(trimmedK, '\x00') {
			continue
		}
		upperK := strings.ToUpper(trimmedK)
		if _, internalBlocked := stripSet[upperK]; internalBlocked {
			stripped = append(stripped, trimmedK)
			continue
		}
		if IsDangerousSubprocessEnvKey(upperK) {
			if _, allowed := allowSet[upperK]; !allowed {
				stripped = append(stripped, trimmedK)
				continue
			}
		}
		setEntry(trimmedK, v)
	}

	if len(spec.ExplicitEnv) > 0 {
		keys := make([]string, 0, len(spec.ExplicitEnv))
		for k := range spec.ExplicitEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			trimmedK := strings.TrimSpace(k)
			if trimmedK == "" || strings.ContainsRune(trimmedK, '=') || strings.ContainsRune(trimmedK, '\x00') {
				continue
			}
			upperK := strings.ToUpper(trimmedK)
			if _, internalBlocked := stripSet[upperK]; internalBlocked {
				stripped = append(stripped, trimmedK)
				continue
			}
			if IsDangerousSubprocessEnvKey(upperK) {
				if _, allowed := allowSet[upperK]; !allowed {
					stripped = append(stripped, trimmedK)
					continue
				}
			}
			setEntry(trimmedK, spec.ExplicitEnv[k])
		}
	}

	if _, hasPrompt := indexByKey[gitTerminalPromptKey]; !hasPrompt {
		entries = append(entries, gitTerminalPromptZero)
		indexByKey[gitTerminalPromptKey] = len(entries) - 1
	}

	for _, raw := range spec.ExtraEnv {
		k, v, hasEq := strings.Cut(raw, "=")
		trimmedK := strings.TrimSpace(k)
		if !hasEq || trimmedK == "" || strings.ContainsRune(trimmedK, '\x00') {
			continue
		}
		setEntry(trimmedK, v)
	}

	if strings.TrimSpace(spec.WorkerBinDir) != "" || strings.TrimSpace(spec.OutboxToken) != "" {
		entries = config.ApplyCommandGuardEnv(entries, spec.WorkerBinDir, spec.OutboxToken)
	}
	return entries, stripped
}

// PrepareSubprocessLockdown validates CWD, repository git config safety, read-only boundaries,
// tool allowlists, and sanitizes the child environment before spawning a subprocess executor.
func PrepareSubprocessLockdown(spec SubprocessLockdownSpec) (SubprocessLockdownResult, error) {
	cwd, err := validateSubprocessCWD(spec.CWD, spec.RequireCWD, spec.AllowedRoots, spec.ReadOnlyRoots, spec.ReadOnly)
	if err != nil {
		return SubprocessLockdownResult{}, err
	}
	if err := validateSubprocessToolBoundary(spec.ReadOnly, spec.ApprovalMode, spec.ToolsAllowlist, spec.ExcludeTools, spec.ToolBoundary); err != nil {
		return SubprocessLockdownResult{}, err
	}
	env, stripped := SanitizeSubprocessEnv(SubprocessEnvSpec{
		BaseEnv:      spec.BaseEnv,
		ExplicitEnv:  spec.ExplicitEnv,
		ExtraEnv:     spec.ExtraEnv,
		EnvAllowlist: spec.EnvAllowlist,
		StripKeys:    spec.StripKeys,
		WorkerBinDir: spec.WorkerBinDir,
		OutboxToken:  spec.OutboxToken,
	})
	return SubprocessLockdownResult{
		CWD:         cwd,
		Env:         env,
		StrippedEnv: stripped,
	}, nil
}

func validateSubprocessCWD(rawCWD string, requireCWD bool, allowedRoots, readOnlyRoots []string, readOnly bool) (string, error) {
	trimmed := strings.TrimSpace(rawCWD)
	if trimmed == "" {
		if requireCWD {
			return "", errcode.ErrParamMissing.WithMsg("subprocess working directory is required")
		}
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errcode.ErrParamInvalid.WithMsg("subprocess working directory contains invalid NUL byte")
	}
	absCWD, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg("failed resolving subprocess working directory").Wrap(err)
	}
	absCWD = filepath.Clean(absCWD)

	info, err := os.Stat(absCWD)
	if err != nil {
		return "", errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("subprocess working directory %q does not exist or is not accessible", absCWD)).
			Wrap(err)
	}
	if !info.IsDir() {
		return "", errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("subprocess working directory %q must be a directory", absCWD))
	}

	if len(allowedRoots) > 0 || len(readOnlyRoots) > 0 {
		evalCWD, evalErr := filepath.EvalSymlinks(absCWD)
		if evalErr != nil {
			return "", errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("failed resolving subprocess working directory %q", absCWD)).
				Wrap(evalErr)
		}
		evalCWD = filepath.Clean(evalCWD)

		if len(allowedRoots) > 0 && !isWithinAnyResolvedRoot(evalCWD, allowedRoots) {
			return "", errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("subprocess working directory %q escapes allowed workspace roots", absCWD)).
				WithHint("set CWD inside an approved workspace or repository root")
		}
		if len(readOnlyRoots) > 0 && !readOnly && isWithinAnyResolvedRoot(evalCWD, readOnlyRoots) {
			return "", errcode.ErrGateBlocked.
				WithMsg(fmt.Sprintf("mutating execution blocked inside read-only directory %q", absCWD)).
				WithHint("enable read_only mode or target a writable workspace directory")
		}
	}

	if err := gitutil.ScanDangerousRepoConfig(absCWD); err != nil {
		return "", err
	}
	return absCWD, nil
}

func isWithinAnyResolvedRoot(evalTarget string, roots []string) bool {
	for _, rawRoot := range roots {
		trimmed := strings.TrimSpace(rawRoot)
		if trimmed == "" {
			continue
		}
		absRoot, err := filepath.Abs(filepath.Clean(trimmed))
		if err != nil {
			continue
		}
		resolvedRoot := absRoot
		if evalRoot, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil && strings.TrimSpace(evalRoot) != "" {
			resolvedRoot = filepath.Clean(evalRoot)
		}
		rel, relErr := filepath.Rel(resolvedRoot, evalTarget)
		if relErr != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

func validateSubprocessToolBoundary(readOnly bool, approvalMode string, toolsAllowlist, excludeTools, toolBoundary []string) error {
	cleanTools, err := validateToolTokens(toolsAllowlist, "tools_allowlist")
	if err != nil {
		return err
	}
	if _, err := validateToolTokens(excludeTools, "exclude_tools"); err != nil {
		return err
	}

	if toolBoundary != nil {
		cleanBoundary, err := validateToolTokens(toolBoundary, "tool_boundary")
		if err != nil {
			return err
		}
		matcher := compileSubprocessToolMatcher(cleanBoundary)
		if len(cleanTools) == 0 {
			if !matcher.allowAll {
				return errcode.ErrUnauthorized.
					WithMsg("unbounded tool execution exceeds configured tool boundary").
					WithHint("configure an explicit tools_allowlist within the permitted tool boundary")
			}
		} else {
			for _, tool := range cleanTools {
				if !matcher.allows(tool) {
					return errcode.ErrUnauthorized.
						WithMsg(fmt.Sprintf("tool %q exceeds configured tool boundary", tool)).
						WithHint("remove tools outside the allowed tool boundary")
				}
			}
		}
	}

	if readOnly {
		if strings.EqualFold(strings.TrimSpace(approvalMode), approvalModeWrite) {
			return errcode.ErrGateBlocked.
				WithMsg("write approval_mode is forbidden in read_only mode").
				WithHint("use read-only or interactive approval_mode when read_only is active")
		}
		for _, tool := range cleanTools {
			if isMutatingSubprocessTool(tool) {
				return errcode.ErrGateBlocked.
					WithMsg(fmt.Sprintf("mutating tool %q is forbidden in read_only mode", tool)).
					WithHint("restrict tools_allowlist to read-only inspection tools")
			}
		}
	}
	return nil
}

func validateToolTokens(raw []string, fieldName string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "-") || hasUnsafeToolTokenChars(trimmed) {
			return nil, errcode.ErrParamInvalid.
				WithMsg(fmt.Sprintf("invalid tool identifier %q in %s", trimmed, fieldName))
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func hasUnsafeToolTokenChars(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < 0x20 || ch == 0x7f {
			return true
		}
		switch ch {
		case ' ', '\t', ',', ';', '|', '&', '$', '`', '<', '>', '\'', '"', '\\':
			return true
		}
	}
	return false
}

func isMutatingSubprocessTool(tool string) bool {
	lower := strings.ToLower(strings.TrimSpace(tool))
	if lower == "*" {
		return true
	}
	if _, mut := mutatingSubprocessTools[lower]; mut {
		return true
	}
	for _, suffix := range mutatingMCPSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

type subprocessToolMatcher struct {
	allowAll bool
	exact    map[string]struct{}
	prefixes []string
}

func compileSubprocessToolMatcher(patterns []string) subprocessToolMatcher {
	var m subprocessToolMatcher
	for _, pat := range patterns {
		if pat == "*" {
			m.allowAll = true
			continue
		}
		if strings.HasSuffix(pat, "__*") && len(pat) > len("__*") {
			m.prefixes = append(m.prefixes, strings.TrimSuffix(pat, "*"))
			continue
		}
		if m.exact == nil {
			m.exact = make(map[string]struct{}, len(patterns))
		}
		m.exact[pat] = struct{}{}
	}
	return m
}

func (m subprocessToolMatcher) allows(tool string) bool {
	if m.allowAll {
		return true
	}
	if _, ok := m.exact[tool]; ok {
		return true
	}
	for _, prefix := range m.prefixes {
		if len(tool) > len(prefix) && strings.HasPrefix(tool, prefix) {
			return true
		}
	}
	return false
}

func buildUpperKeySet(keys []string) map[string]struct{} {
	if len(keys) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if upper := strings.ToUpper(strings.TrimSpace(k)); upper != "" {
			set[upper] = struct{}{}
		}
	}
	return set
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

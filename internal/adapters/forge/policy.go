package forge

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	defaultBaseBranch = "main"

	branchReasonExplicit    = "explicit"
	branchReasonContextRule = "context_rule"
	branchReasonEnv         = "env"
	branchReasonThread      = "thread"
	branchReasonDefault     = "default"
)

var (
	safeBranchPattern      = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,200}$`)
	safeProjectPathPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+$`)
	gitLabMRPathPattern    = regexp.MustCompile(`^/(.+?)/-/merge_requests/([1-9]\d*)(?:/.*)?$`)
	gitHubPRPathPattern    = regexp.MustCompile(`^/([^/]+)/([^/]+)/pull/([1-9]\d*)(?:/.*)?$`)
	gitCodePRPathPattern   = regexp.MustCompile(`^/(.+?)/(?:merge_requests|pulls)/([1-9]\d*)(?:/.*)?$`)
	crossRepoRefPattern    = regexp.MustCompile(`(?i)\brefs\s+([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)#([1-9]\d*)`)
	bareRepoIssuePattern   = regexp.MustCompile(`^([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)#([1-9]\d*)$`)
	bareHashIssuePattern   = regexp.MustCompile(`^#([1-9]\d*)$`)
	issueURLPattern        = regexp.MustCompile(`https?://[^\s<>"]+/([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)/(?:-/)?issues/([1-9]\d*)`)
)

// BaseResolution describes the deterministically selected base branch and why it was chosen.
type BaseResolution struct {
	Base   string `json:"base"`
	Reason string `json:"reason"`
}

// URLOrigin represents a normalized http(s) origin (scheme://host:port).
type URLOrigin struct {
	Scheme string
	Host   string
	Port   int
}

// String returns the canonical scheme://host:port representation.
func (o URLOrigin) String() string {
	return fmt.Sprintf("%s://%s:%d", o.Scheme, o.Host, o.Port)
}

// ParsedMRURL holds coordinates extracted from a Forge PR/MR web URL.
type ParsedMRURL struct {
	OriginURL string
	Owner     string
	Repo      string
	Number    int
}

// IssueRef identifies a Forge issue repository and number, optionally carrying its source URL.
type IssueRef struct {
	Owner   string
	Repo    string
	Number  int
	HTMLURL string
}

// ProjectPath returns "owner/repo".
func (r IssueRef) ProjectPath() string {
	return projectPath(r.Owner, r.Repo)
}

// CrossRepoRef returns the canonical non-closing `Refs <owner/repo>#<number>` marker.
func (r IssueRef) CrossRepoRef() string {
	return fmt.Sprintf("Refs %s#%d", r.ProjectPath(), r.Number)
}

// ValidateBranchRef verifies a branch name is well-formed and free of unsafe Git ref sequences.
func ValidateBranchRef(name string) (string, error) {
	val := strings.TrimSpace(name)
	if val == "" ||
		strings.Contains(val, "..") ||
		strings.Contains(val, "//") ||
		strings.Contains(val, "@{") ||
		strings.HasPrefix(val, "/") ||
		strings.HasPrefix(val, "-") ||
		strings.HasPrefix(val, ".") ||
		strings.HasSuffix(val, "/") ||
		strings.HasSuffix(val, ".") ||
		strings.HasSuffix(val, ".lock") ||
		!safeBranchPattern.MatchString(val) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid branch reference %q", name))
	}
	return val, nil
}

// ResolveBaseBranch deterministically resolves the target base branch for a repository using:
// 1. explicitBase (validated against allowed_bases if configured)
// 2. RepoConfig.ContextRules matched against threadContext or env context tokens
// 3. Env-derived base (XTWIN_TARGET_BASE / TARGET_BASE / MR_TARGET_BASE / XTWIN_ENV / TARGET_ENV)
// 4. Thread-derived direct token match against allowed_bases
// 5. RepoConfig.DefaultBranch (or "main" when allowed_bases is empty).
func ResolveBaseBranch(repoCfg config.RepoConfig, explicitBase, threadContext string, env map[string]string) (BaseResolution, error) {
	allowedSet, err := buildAllowedBaseSet(repoCfg.AllowedBases)
	if err != nil {
		return BaseResolution{}, err
	}

	if trimmed := strings.TrimSpace(explicitBase); trimmed != "" {
		candidate, bErr := ValidateBranchRef(trimmed)
		if bErr != nil {
			return BaseResolution{}, bErr
		}
		if err := ensureBaseAllowed(candidate, allowedSet); err != nil {
			return BaseResolution{}, err
		}
		return BaseResolution{Base: candidate, Reason: branchReasonExplicit}, nil
	}

	tokens := extractContextTokens(threadContext, env, repoCfg.Env)
	if len(repoCfg.ContextRules) > 0 && len(tokens) > 0 {
		matched := make(map[string]struct{})
		for _, rule := range repoCfg.ContextRules {
			ctxKey := strings.TrimSpace(rule.Context)
			if ctxKey == "" {
				continue
			}
			if tokenMatches(tokens, ctxKey) {
				baseVal, bErr := ValidateBranchRef(rule.Base)
				if bErr != nil {
					return BaseResolution{}, bErr
				}
				if err := ensureBaseAllowed(baseVal, allowedSet); err != nil {
					return BaseResolution{}, err
				}
				matched[baseVal] = struct{}{}
			}
		}
		if len(matched) > 1 {
			return BaseResolution{}, errcode.ErrParamInvalid.WithMsg(
				fmt.Sprintf("thread/env context matched conflicting base branches: %v", sortedKeys(matched)),
			)
		}
		if len(matched) == 1 {
			for b := range matched {
				return BaseResolution{Base: b, Reason: branchReasonContextRule}, nil
			}
		}
	}

	if envBase := lookupEnvValue(env, repoCfg.Env, "XTWIN_TARGET_BASE", "TARGET_BASE", "MR_TARGET_BASE"); envBase != "" {
		candidate, bErr := ValidateBranchRef(envBase)
		if bErr != nil {
			return BaseResolution{}, bErr
		}
		if err := ensureBaseAllowed(candidate, allowedSet); err != nil {
			return BaseResolution{}, err
		}
		return BaseResolution{Base: candidate, Reason: branchReasonEnv}, nil
	}

	if len(allowedSet) > 0 && len(tokens) > 0 {
		matchedAllowed := make(map[string]struct{})
		for allowed := range allowedSet {
			if tokenMatches(tokens, allowed) {
				matchedAllowed[allowed] = struct{}{}
			}
		}
		if len(matchedAllowed) > 1 {
			return BaseResolution{}, errcode.ErrParamInvalid.WithMsg(
				fmt.Sprintf("thread/env context matched multiple allowed_bases: %v", sortedKeys(matchedAllowed)),
			)
		}
		if len(matchedAllowed) == 1 {
			for b := range matchedAllowed {
				reason := branchReasonThread
				if strings.TrimSpace(threadContext) == "" {
					reason = branchReasonEnv
				}
				return BaseResolution{Base: b, Reason: reason}, nil
			}
		}
	}

	if def := strings.TrimSpace(repoCfg.DefaultBranch); def != "" {
		candidate, bErr := ValidateBranchRef(def)
		if bErr != nil {
			return BaseResolution{}, bErr
		}
		if err := ensureBaseAllowed(candidate, allowedSet); err != nil {
			return BaseResolution{}, err
		}
		return BaseResolution{Base: candidate, Reason: branchReasonDefault}, nil
	}

	if len(allowedSet) == 0 {
		return BaseResolution{Base: defaultBaseBranch, Reason: branchReasonDefault}, nil
	}
	return BaseResolution{}, errcode.ErrParamMissing.WithMsg(
		fmt.Sprintf("no default_branch or matching context/env base resolved within allowed_bases %v", sortedKeys(allowedSet)),
	)
}

func buildAllowedBaseSet(allowed []string) (map[string]struct{}, error) {
	if len(allowed) == 0 {
		return nil, nil
	}
	set := make(map[string]struct{}, len(allowed))
	for _, raw := range allowed {
		val, err := ValidateBranchRef(raw)
		if err != nil {
			return nil, err
		}
		set[val] = struct{}{}
	}
	return set, nil
}

func ensureBaseAllowed(candidate string, allowedSet map[string]struct{}) error {
	if len(allowedSet) == 0 {
		return nil
	}
	if _, ok := allowedSet[candidate]; !ok {
		return errcode.ErrParamInvalid.WithMsg(
			fmt.Sprintf("target base branch %q is not in allowed_bases %v", candidate, sortedKeys(allowedSet)),
		)
	}
	return nil
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func extractContextTokens(threadContext string, overrideEnv, repoEnv map[string]string) []string {
	var rawParts []string
	if strings.TrimSpace(threadContext) != "" {
		rawParts = append(rawParts, threadContext)
	}
	for _, key := range []string{"XTWIN_CONTEXT", "TARGET_CONTEXT", "XTWIN_ENV", "TARGET_ENV"} {
		if v := lookupEnvValue(overrideEnv, repoEnv, key); v != "" {
			rawParts = append(rawParts, v)
		}
	}
	if len(rawParts) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var tokens []string
	addTok := func(tok string) {
		t := strings.TrimSpace(tok)
		if t == "" {
			return
		}
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			tokens = append(tokens, t)
		}
	}
	for _, part := range rawParts {
		fields := strings.FieldsFunc(part, func(r rune) bool {
			switch r {
			case ' ', '\t', '\r', '\n', ',', ';', '|', '[', ']', '(', ')':
				return true
			default:
				return false
			}
		})
		for _, f := range fields {
			addTok(f)
			if k, v, ok := strings.Cut(f, "="); ok && v != "" {
				_ = k
				addTok(v)
			}
			if k, v, ok := strings.Cut(f, ":"); ok && v != "" {
				_ = k
				addTok(v)
			}
		}
	}
	return tokens
}

func tokenMatches(tokens []string, needle string) bool {
	n := strings.TrimSpace(needle)
	if n == "" {
		return false
	}
	for _, tok := range tokens {
		if strings.EqualFold(tok, n) {
			return true
		}
	}
	return false
}

// ParseURLOrigin parses an http(s) URL into its normalized (scheme, host, effective port) origin.
// It rejects non-http(s) schemes, control characters, missing hosts, and embedded credentials.
func ParseURLOrigin(rawURL string) (URLOrigin, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || hasControlChar(trimmed) {
		return URLOrigin{}, errcode.ErrParamInvalid.WithMsg("empty or malformed URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return URLOrigin{}, errcode.ErrParamInvalid.WithMsg("invalid URL").Wrap(err)
	}
	if u.User != nil {
		return URLOrigin{}, errcode.ErrSecurityHighRisk.WithMsg("URL must not contain embedded credentials")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return URLOrigin{}, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("unsupported URL scheme %q (expected http or https)", scheme))
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return URLOrigin{}, errcode.ErrParamInvalid.WithMsg("URL missing hostname")
	}
	port := 80
	if scheme == "https" {
		port = 443
	}
	if rawPort := strings.TrimSpace(u.Port()); rawPort != "" {
		p, pErr := strconv.Atoi(rawPort)
		if pErr != nil || p <= 0 || p > 65535 {
			return URLOrigin{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid URL port %q", rawPort))
		}
		port = p
	}
	return URLOrigin{Scheme: scheme, Host: host, Port: port}, nil
}

// ValidateSameOrigin verifies that targetURL shares the exact scheme://host:port origin
// as allowedOriginURL before attaching Forge authentication credentials.
func ValidateSameOrigin(targetURL, allowedOriginURL string) error {
	targetOrigin, err := ParseURLOrigin(targetURL)
	if err != nil {
		return err
	}
	allowedOrigin, err := ParseURLOrigin(allowedOriginURL)
	if err != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("configured forge origin is missing or invalid").Wrap(err)
	}
	if targetOrigin != allowedOrigin {
		return errcode.ErrSecurityHighRisk.WithMsg(
			fmt.Sprintf("refused forge credentials for cross-origin URL %s (expected %s)", targetOrigin.String(), allowedOrigin.String()),
		)
	}
	return nil
}

// ParseForgeMRURL parses an external GitLab/GitHub/GitCode PR/MR web URL into its origin,
// repository coordinates, and numeric PR/MR IID.
func ParseForgeMRURL(rawURL string) (ParsedMRURL, error) {
	origin, err := ParseURLOrigin(rawURL)
	if err != nil {
		return ParsedMRURL{}, err
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ParsedMRURL{}, errcode.ErrParamInvalid.Wrap(err)
	}
	path := u.Path
	var rawProj string
	var numStr string
	switch {
	case gitLabMRPathPattern.MatchString(path):
		m := gitLabMRPathPattern.FindStringSubmatch(path)
		rawProj, numStr = m[1], m[2]
	case gitHubPRPathPattern.MatchString(path):
		m := gitHubPRPathPattern.FindStringSubmatch(path)
		rawProj, numStr = m[1]+"/"+m[2], m[3]
	case gitCodePRPathPattern.MatchString(path):
		m := gitCodePRPathPattern.FindStringSubmatch(path)
		rawProj, numStr = m[1], m[2]
	default:
		return ParsedMRURL{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unrecognized forge PR/MR URL path %q", path))
	}
	unescapedProj, unescErr := url.PathUnescape(rawProj)
	if unescErr == nil {
		rawProj = unescapedProj
	}
	owner, repo, splitErr := splitProjectPath(rawProj)
	if splitErr != nil {
		return ParsedMRURL{}, splitErr
	}
	num, numErr := strconv.Atoi(numStr)
	if numErr != nil || num <= 0 {
		return ParsedMRURL{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid PR/MR number %q", numStr))
	}
	return ParsedMRURL{
		OriginURL: origin.String(),
		Owner:     owner,
		Repo:      repo,
		Number:    num,
	}, nil
}

// FormatCrossRepoRef formats a safe non-closing cross-repo reference (`Refs <proj>#<iid>`).
func FormatCrossRepoRef(project string, number int) (string, error) {
	proj := strings.Trim(strings.TrimSpace(project), "/")
	if proj == "" || strings.Contains(proj, "..") || !safeProjectPathPattern.MatchString(proj) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid forge project path %q", project))
	}
	if number <= 0 {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", number))
	}
	return fmt.Sprintf("Refs %s#%d", proj, number), nil
}

// ParseLinkedIssueRefs extracts deduplicated Forge issue references from task/PR text or source_ref.
// Supported forms: `Refs <owner/repo>#<iid>`, `<owner/repo>#<iid>` (exact ref), `#<iid>` (exact ref
// when defaultOwner/defaultRepo are known), and Forge issue URLs (`/-/issues/<iid>` or `/issues/<iid>`).
func ParseLinkedIssueRefs(text, defaultOwner, defaultRepo string) []IssueRef {
	raw := strings.TrimSpace(text)
	if raw == "" {
		return nil
	}
	var out []IssueRef
	seen := make(map[string]struct{})
	addRef := func(owner, repo string, num int, htmlURL string) {
		if owner == "" || repo == "" || num <= 0 {
			return
		}
		key := strings.ToLower(projectPath(owner, repo)) + "#" + strconv.Itoa(num)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, IssueRef{
			Owner:   owner,
			Repo:    repo,
			Number:  num,
			HTMLURL: htmlURL,
		})
	}

	for _, m := range crossRepoRefPattern.FindAllStringSubmatch(raw, -1) {
		owner, repo, err := splitProjectPath(m[1])
		if err != nil {
			continue
		}
		if num, nErr := strconv.Atoi(m[2]); nErr == nil && num > 0 {
			addRef(owner, repo, num, "")
		}
	}
	for _, m := range issueURLPattern.FindAllStringSubmatch(raw, -1) {
		owner, repo, err := splitProjectPath(m[1])
		if err != nil {
			continue
		}
		if num, nErr := strconv.Atoi(m[2]); nErr == nil && num > 0 {
			addRef(owner, repo, num, m[0])
		}
	}
	if m := bareRepoIssuePattern.FindStringSubmatch(raw); len(m) == 3 {
		if owner, repo, err := splitProjectPath(m[1]); err == nil {
			if num, nErr := strconv.Atoi(m[2]); nErr == nil && num > 0 {
				addRef(owner, repo, num, "")
			}
		}
	}
	if defaultOwner != "" && defaultRepo != "" {
		if m := bareHashIssuePattern.FindStringSubmatch(raw); len(m) == 2 {
			if num, nErr := strconv.Atoi(m[1]); nErr == nil && num > 0 {
				addRef(strings.Trim(defaultOwner, "/"), strings.Trim(defaultRepo, "/"), num, "")
			}
		}
	}
	return out
}

// BuildPrefilledCreateMRURL builds a 1-click browser fallback URL for creating a PR/MR
// when Forge API credentials are not configured.
func BuildPrefilledCreateMRURL(kind, webBase, owner, repo, head, base, title string, draft bool) string {
	cleanBase := strings.TrimRight(strings.TrimSpace(webBase), "/")
	proj := projectPath(owner, repo)
	if cleanBase == "" || proj == "" {
		return ""
	}
	cleanHead := strings.TrimSpace(head)
	cleanTarget := strings.TrimSpace(base)
	cleanTitle := strings.TrimSpace(title)
	if (draft || hasDraftPrefix(cleanTitle)) && cleanTitle != "" && !hasDraftPrefix(cleanTitle) {
		cleanTitle = "Draft: " + cleanTitle
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindGitHub:
		if cleanTarget == "" {
			cleanTarget = defaultBaseBranch
		}
		q := url.Values{}
		q.Set("expand", "1")
		if cleanTitle != "" {
			q.Set("title", cleanTitle)
		}
		return fmt.Sprintf("%s/%s/compare/%s...%s?%s",
			cleanBase, proj, url.PathEscape(cleanTarget), url.PathEscape(cleanHead), q.Encode())
	case KindGitCode:
		q := url.Values{}
		if cleanHead != "" {
			q.Set("source_branch", cleanHead)
		}
		if cleanTarget != "" {
			q.Set("target_branch", cleanTarget)
		}
		if cleanTitle != "" {
			q.Set("title", cleanTitle)
		}
		return fmt.Sprintf("%s/%s/merge_requests/new?%s", cleanBase, proj, q.Encode())
	default:
		// GitLab canonical prefilled MR creation URL.
		q := url.Values{}
		if cleanHead != "" {
			q.Set("merge_request[source_branch]", cleanHead)
		}
		if cleanTarget != "" {
			q.Set("merge_request[target_branch]", cleanTarget)
		}
		if cleanTitle != "" {
			q.Set("merge_request[title]", cleanTitle)
		}
		return fmt.Sprintf("%s/%s/-/merge_requests/new?%s", cleanBase, proj, q.Encode())
	}
}

func splitProjectPath(raw string) (string, string, error) {
	proj := strings.Trim(strings.TrimSpace(raw), "/")
	if proj == "" || strings.Contains(proj, "..") || !safeProjectPathPattern.MatchString(proj) {
		return "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid forge project path %q", raw))
	}
	idx := strings.LastIndex(proj, "/")
	if idx <= 0 || idx >= len(proj)-1 {
		return "", "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid forge project path %q", raw))
	}
	return proj[:idx], proj[idx+1:], nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

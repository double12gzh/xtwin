// Package forge implements pluggable sdk.Forge adapters for GitHub, GitCode, and GitLab
// plus configurable branch/PR naming convention validators and quick-action sanitization.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// KindGitHub identifies the GitHub REST API v3 adapter.
	KindGitHub = "github"
	// KindGitCode identifies the GitCode REST API v5 adapter.
	KindGitCode = "gitcode"
	// KindGitLab identifies the GitLab REST API v4 adapter.
	KindGitLab = "gitlab"

	defaultGitHubTokenEnv  = "GITHUB_TOKEN"  //nolint:gosec // G101: env var name, not a secret value
	defaultGitCodeTokenEnv = "GITCODE_TOKEN" //nolint:gosec // G101: env var name, not a secret value
	defaultGitLabTokenEnv  = "GITLAB_TOKEN"  //nolint:gosec // G101: env var name, not a secret value

	defaultGitLabAPIBase = "https://gitlab.com/api/v4"
	defaultGitLabWebBase = "https://gitlab.com"
	gitLabMRSegment      = "merge_requests"

	stateOpen    = "open"
	stateOpened  = "opened"
	stateMerged  = "merged"
	redactedMask = "***"
)

//nolint:gosec // G101: regex pattern for secret redaction, not a hardcoded credential
var forgeSecretPattern = regexp.MustCompile(`(?:glpat-[A-Za-z0-9_-]+|gh[po]_[A-Za-z0-9_]+|github_pat_[A-Za-z0-9_]+)`)

// Client is a pooled REST client implementing sdk.Forge for GitHub, GitCode, and GitLab.
type Client struct {
	kind              string
	apiBase           string
	webBase           string
	tokenEnv          string
	token             string
	blockQuickActions bool
	httpClient        *http.Client
}

// NewGitHub creates a pooled GitHub REST API v3 sdk.Forge client.
func NewGitHub(token, tokenEnv, apiBase string) *Client {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.github.com"
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitHubTokenEnv
	}
	return newClient(KindGitHub, apiBase, "https://github.com", tokenEnv, token)
}

// NewGitCode creates a pooled GitCode REST API v5 sdk.Forge client.
func NewGitCode(token, tokenEnv, apiBase string) *Client {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.gitcode.com/api/v5"
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitCodeTokenEnv
	}
	return newClient(KindGitCode, apiBase, "https://gitcode.com", tokenEnv, token)
}

// NewGitLab creates a pooled GitLab REST API v4 sdk.Forge client.
func NewGitLab(token, tokenEnv, apiBase string) *Client {
	trimmedBase := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if trimmedBase == "" {
		trimmedBase = defaultGitLabAPIBase
	}
	webBase := strings.TrimSuffix(trimmedBase, "/api/v4")
	if webBase == "" {
		webBase = defaultGitLabWebBase
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitLabTokenEnv
	}
	return newClient(KindGitLab, trimmedBase, webBase, tokenEnv, token)
}

// ForRepo constructs the matching sdk.Forge adapter from a workspace RepoConfig.
func ForRepo(repo config.RepoConfig) (sdk.Forge, error) {
	kind := strings.ToLower(strings.TrimSpace(repo.Forge))
	if kind == "" {
		kind = KindGitHub
	}
	tokenEnv := strings.TrimSpace(repo.TokenEnv)
	var client *Client
	switch kind {
	case KindGitHub:
		if tokenEnv == "" {
			tokenEnv = defaultGitHubTokenEnv
		}
		client = NewGitHub(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	case KindGitCode:
		if tokenEnv == "" {
			tokenEnv = defaultGitCodeTokenEnv
		}
		client = NewGitCode(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	case KindGitLab:
		if tokenEnv == "" {
			tokenEnv = defaultGitLabTokenEnv
		}
		client = NewGitLab(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported forge %q (expected github, gitcode, or gitlab)", kind))
	}
	client.SetBlockQuickActions(repo.ShouldBlockQuickActions())
	return client, nil
}

func newClient(kind, apiBase, webBase, tokenEnv, token string) *Client {
	return &Client{
		kind:              kind,
		apiBase:           strings.TrimRight(strings.TrimSpace(apiBase), "/"),
		webBase:           strings.TrimRight(webBase, "/"),
		tokenEnv:          tokenEnv,
		token:             strings.TrimSpace(token),
		blockQuickActions: true,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// SetBlockQuickActions toggles pre-write slash quick-action sanitization on CreatePR.
func (c *Client) SetBlockQuickActions(block bool) {
	c.blockQuickActions = block
}

// Name returns the forge identifier ("github", "gitcode", or "gitlab").
func (c *Client) Name() string { return c.kind }

// ListPRs lists pull/merge requests for owner/repo filtered by state ("open", "opened", "closed", "merged", "all").
func (c *Client) ListPRs(ctx context.Context, owner, repo, state string, limit int) ([]sdk.PRSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var (
		endpoint string
		query    map[string]string
	)
	if c.kind == KindGitLab {
		glState := strings.ToLower(strings.TrimSpace(state))
		if glState == "" || glState == stateOpen {
			glState = stateOpened
		}
		endpoint = c.gitLabProjectURL(owner, repo, gitLabMRSegment)
		query = map[string]string{
			"state":    glState,
			"per_page": strconv.Itoa(limit),
		}
	} else {
		if state == "" {
			state = stateOpen
		}
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, owner, repo)
		query = map[string]string{
			"state":    state,
			"per_page": strconv.Itoa(limit),
		}
	}
	var rawList []map[string]any
	err := c.doJSON(ctx, http.MethodGet, endpoint, query, nil, &rawList)
	if err != nil {
		return nil, err
	}
	out := make([]sdk.PRSummary, 0, len(rawList))
	for _, item := range rawList {
		out = append(out, c.normalizePR(item, owner, repo))
	}
	return out, nil
}

// GetPR fetches a single pull/merge request by number (or GitLab iid).
func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (sdk.PRSummary, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("%s/%d", gitLabMRSegment, number))
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &raw); err != nil {
		return sdk.PRSummary{}, err
	}
	return c.normalizePR(raw, owner, repo), nil
}

// CreatePR opens a new pull/merge request, sanitizing dangerous slash quick actions when enabled.
func (c *Client) CreatePR(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, error) {
	body := req.Body
	if c.blockQuickActions && body != "" {
		sanitized, blocked := SanitizeForgeMarkdown(body)
		if len(blocked) > 0 {
			logger.Warn(ctx, "sanitized quick actions in forge pull request body", zap.Strings("commands", blocked))
		}
		body = sanitized
	}

	var (
		endpoint string
		payload  map[string]any
	)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(req.Owner, req.Repo, gitLabMRSegment)
		payload = map[string]any{
			"title":         req.Title,
			"source_branch": req.Head,
			"target_branch": req.Base,
			"description":   body,
			"draft":         req.Draft || hasDraftPrefix(req.Title),
		}
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, req.Owner, req.Repo)
		payload = map[string]any{
			"title": req.Title,
			"head":  req.Head,
			"base":  req.Base,
			"body":  body,
			"draft": req.Draft,
		}
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPost, endpoint, nil, payload, &raw); err != nil {
		return sdk.PRSummary{}, err
	}
	return c.normalizePR(raw, req.Owner, req.Repo), nil
}

// ListComments retrieves comments/notes on a pull/merge request.
func (c *Client) ListComments(ctx context.Context, owner, repo string, number int) ([]sdk.PRComment, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBase, owner, repo, number)
	switch c.kind {
	case KindGitCode:
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments", c.apiBase, owner, repo, number)
	case KindGitLab:
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("%s/%d/notes", gitLabMRSegment, number))
	}
	var rawList []map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &rawList); err != nil {
		return nil, err
	}
	out := make([]sdk.PRComment, 0, len(rawList))
	for _, m := range rawList {
		author := ""
		if u, ok := m["user"].(map[string]any); ok {
			author = firstStr(anyStr(u["login"]), anyStr(u["username"]), anyStr(u["name"]))
		} else if a, ok := m["author"].(map[string]any); ok {
			author = firstStr(anyStr(a["username"]), anyStr(a["login"]), anyStr(a["name"]))
		}
		out = append(out, sdk.PRComment{
			ID:        anyStr(m["id"]),
			Author:    author,
			Body:      anyStr(m["body"]),
			CreatedAt: anyStr(m["created_at"]),
		})
	}
	return out, nil
}

// Health checks token configuration for the forge client without exposing secret values.
func (c *Client) Health(_ context.Context) sdk.HealthReport {
	if c.token == "" {
		return sdk.HealthReport{
			Name:       c.kind,
			Kind:       string(sdk.PluginKindForge),
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("token env %s is not set for %s", c.tokenEnv, c.apiBase),
			ActionHint: fmt.Sprintf("export %s in your workspace .env to enable %s PR operations", c.tokenEnv, c.kind),
		}
	}
	return sdk.HealthReport{
		Name:   c.kind,
		Kind:   string(sdk.PluginKindForge),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for %s (token env %s present)", c.apiBase, c.tokenEnv),
	}
}

func (c *Client) doJSON(ctx context.Context, method, rawURL string, query map[string]string, body any, out any) error {
	if c.token == "" {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s token missing (env %s)", c.kind, c.tokenEnv)).
			WithHint(fmt.Sprintf("set %s in your workspace .env file", c.tokenEnv))
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	if len(query) > 0 {
		q := u.Query()
		for k, v := range query {
			if v != "" {
				q.Set(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	var reqBody io.Reader
	if body != nil {
		b, mErr := json.Marshal(body)
		if mErr != nil {
			return errcode.ErrInternal.Wrap(mErr)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if c.kind == KindGitLab {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.kind == KindGitHub {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return errcode.ErrExecutorFailed.WithMsg(c.redactErrorText(err.Error())).Wrap(err)
	}
	defer resp.Body.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := c.redactErrorText(strings.TrimSpace(string(rawBytes)))
		if len(snippet) > 240 {
			snippet = truncateUTF8Bytes(snippet, 240, "...")
		}
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s API HTTP %d (%s %s): %s", c.kind, resp.StatusCode, method, u.Path, snippet)).
			WithHint(fmt.Sprintf("verify %s permissions and repository owner/name in config.yaml", c.tokenEnv))
	}
	if out == nil || len(bytes.TrimSpace(rawBytes)) == 0 {
		return nil
	}
	return json.Unmarshal(rawBytes, out)
}

func (c *Client) redactErrorText(raw string) string {
	if raw == "" {
		return ""
	}
	out := logger.RedactSecrets(raw)
	if len(c.token) >= 6 {
		out = strings.ReplaceAll(out, c.token, redactedMask)
	}
	return forgeSecretPattern.ReplaceAllString(out, redactedMask)
}

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	prefix := s[:limit]
	for prefix != "" {
		r, size := utf8.DecodeLastRuneInString(prefix)
		if r == utf8.RuneError && size == 1 {
			prefix = prefix[:len(prefix)-1]
			continue
		}
		break
	}
	return prefix + suffix
}

func (c *Client) gitLabProjectURL(owner, repo, suffix string) string {
	proj := url.PathEscape(projectPath(owner, repo))
	if suffix == "" {
		return fmt.Sprintf("%s/projects/%s", c.apiBase, proj)
	}
	return fmt.Sprintf("%s/projects/%s/%s", c.apiBase, proj, strings.TrimLeft(suffix, "/"))
}

func projectPath(owner, repo string) string {
	o := strings.Trim(strings.TrimSpace(owner), "/")
	r := strings.Trim(strings.TrimSpace(repo), "/")
	if o == "" {
		return r
	}
	if r == "" {
		return o
	}
	return o + "/" + r
}

func hasDraftPrefix(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(lower, "draft:") || strings.HasPrefix(lower, "wip:")
}

func (c *Client) normalizePR(raw map[string]any, owner, repo string) sdk.PRSummary {
	num := anyInt(raw["iid"])
	if num == 0 {
		num = anyInt(raw["number"])
	}
	state := strings.ToLower(anyStr(raw["state"]))
	mergedAt := anyStr(raw["merged_at"])
	mergeCommitSHA := strings.TrimSpace(anyStr(raw["merge_commit_sha"]))
	squashCommitSHA := strings.TrimSpace(anyStr(raw["squash_commit_sha"]))
	merged, _ := raw["merged"].(bool)
	if !merged && (mergedAt != "" || state == stateMerged || (state != stateOpened && state != stateOpen && (mergeCommitSHA != "" || squashCommitSHA != ""))) {
		merged = true
	}
	headRef := ""
	if h, ok := raw["head"].(map[string]any); ok {
		headRef = anyStr(h["ref"])
	}
	if headRef == "" {
		headRef = anyStr(raw["source_branch"])
	}
	baseRef := ""
	if b, ok := raw["base"].(map[string]any); ok {
		baseRef = anyStr(b["ref"])
	}
	if baseRef == "" {
		baseRef = anyStr(raw["target_branch"])
	}
	htmlURL := firstStr(anyStr(raw["html_url"]), anyStr(raw["web_url"]))
	if htmlURL == "" && num > 0 {
		if c.kind == KindGitLab {
			htmlURL = fmt.Sprintf("%s/%s/-/merge_requests/%d", c.webBase, projectPath(owner, repo), num)
		} else {
			htmlURL = fmt.Sprintf("%s/%s/%s/pull/%d", c.webBase, owner, repo, num)
		}
	}
	return sdk.PRSummary{
		Forge:     c.kind,
		Owner:     owner,
		Repo:      repo,
		Number:    num,
		Title:     anyStr(raw["title"]),
		State:     state,
		Merged:    merged,
		MergedAt:  mergedAt,
		Head:      headRef,
		Base:      baseRef,
		HTMLURL:   htmlURL,
		UpdatedAt: anyStr(raw["updated_at"]),
	}
}

// ValidateBranchName verifies a branch follows `<prefix>/<type>/<ISSUE-num>-<slug>` when configured.
func ValidateBranchName(branch, branchPrefix, issuePrefix string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return errcode.ErrParamMissing.WithMsg("branch name is empty")
	}
	pfx := strings.Trim(strings.TrimSpace(branchPrefix), "/")
	ipfx := strings.ToUpper(strings.TrimSpace(issuePrefix))
	if pfx == "" {
		pfx = "agent"
	}
	pattern := `^` + regexp.QuoteMeta(pfx) + `/(feat|fix|bug|hotfix|refactor|chore|docs|test|perf)/`
	if ipfx != "" {
		pattern += regexp.QuoteMeta(ipfx) + `-\d+-[a-z0-9][a-z0-9-]*$`
	} else {
		pattern += `[a-z0-9][a-z0-9-]*$`
	}
	if !regexp.MustCompile(pattern).MatchString(branch) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("branch %q does not match expected pattern %s", branch, pattern))
	}
	return nil
}

func anyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return fmt.Sprintf("%v", x)
	}
}

func anyInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
